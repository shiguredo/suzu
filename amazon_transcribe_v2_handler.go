package suzu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/transcribestreaming"
	"github.com/aws/aws-sdk-go-v2/service/transcribestreaming/types"
	zlog "github.com/rs/zerolog/log"
)

func init() {
	NewServiceHandlerFuncs.register("aws", NewAmazonTranscribeV2Handler)
	// aws と awsv2 は同じハンドラを使用する
	// awsv1 と明示的に区別するために awsv2 を追加したため、awsv1 廃止時に不要になったが、後方互換性のために残す
	NewServiceHandlerFuncs.register("awsv2", NewAmazonTranscribeV2Handler)
}

// awsTranscribeClientHolder は、 Server に埋め込んで Amazon Transcribe のクライアントを保持する
//
// server.go は AWS と GCP のどちらのサービスでも使うファイルであり、 AWS SDK の型を持たせたくないため、
// AWS SDK の型を使うフィールドはこの AWS 用のファイルに定義し、 Server に埋め込む。
type awsTranscribeClientHolder struct {
	// Amazon Transcribe のクライアント
	// NewServer が生成する（ prepareTranscribeClient を参照）
	awsTranscribeClient *transcribestreaming.Client
}

// prepareTranscribeClient は、 NewServer が aws と awsv2 のときだけ Amazon Transcribe のクライアントを作り、
// Server が保持するように設定する
//
// Amazon Transcribe のクライアントは起動時に 1 回だけ作り、すべてのストリームとリトライで共有する。
// ストリームごとに作ると、 aws_http_* の接続数の上限やアイドル接続の再利用がプロセス全体に効かない。
// 生成に失敗した場合はエラーを返し、クライアントは設定しない。
// AWS 以外のサービスでは何もしない。
func (s *Server) prepareTranscribeClient(service string) error {
	if service != "aws" && service != "awsv2" {
		return nil
	}
	client, err := NewAmazonTranscribeClientV2(*s.config)
	if err != nil {
		return err
	}
	s.awsTranscribeClient = client
	return nil
}

// prepareTranscribeHandler は、 AWS のハンドラーに Server が保持する Amazon Transcribe のクライアントを渡す
//
// AWS 以外のハンドラーはクライアントを使わないため、何もしない。
func (s *Server) prepareTranscribeHandler(serviceHandler serviceHandlerInterface) {
	h, ok := serviceHandler.(*AmazonTranscribeV2Handler)
	if !ok {
		return
	}
	h.awsTranscribeClient = s.awsTranscribeClient
}

type AmazonTranscribeV2Handler struct {
	Config Config

	ChannelID    string
	ConnectionID string
	SampleRate   uint32
	ChannelCount uint16
	LanguageCode string
	RetryCount   int
	mu           sync.Mutex

	OnResultFunc func(context.Context, io.WriteCloser, string, string, string, any) error

	// Amazon Transcribe のクライアント
	// Server が保持するクライアントを prepareTranscribeHandler で受け取る
	awsTranscribeClient *transcribestreaming.Client
}

func NewAmazonTranscribeV2Handler(config Config, channelID, connectionID string, sampleRate uint32, channelCount uint16, languageCode string, onResultFunc any) serviceHandlerInterface {
	return &AmazonTranscribeV2Handler{
		Config:       config,
		ChannelID:    channelID,
		ConnectionID: connectionID,
		SampleRate:   sampleRate,
		ChannelCount: channelCount,
		LanguageCode: languageCode,
		RetryCount:   0,
		OnResultFunc: onResultFunc.(func(context.Context, io.WriteCloser, string, string, string, any) error),
	}
}

type AwsResultV2 struct {
	ChannelID *string `json:"channel_id,omitempty"`
	IsPartial *bool   `json:"is_partial,omitempty"`
	ResultID  *string `json:"result_id,omitempty"`
	TranscriptionResult
}

func NewAwsResultV2() AwsResultV2 {
	return AwsResultV2{
		TranscriptionResult: TranscriptionResult{
			Type: "aws",
		},
	}
}

func (ar *AwsResultV2) WithChannelID(channelID string) *AwsResultV2 {
	ar.ChannelID = &channelID
	return ar
}

func (ar *AwsResultV2) WithIsPartial(isPartial bool) *AwsResultV2 {
	ar.IsPartial = &isPartial
	return ar
}

func (ar *AwsResultV2) WithResultID(resultID string) *AwsResultV2 {
	ar.ResultID = &resultID
	return ar
}

func (ar *AwsResultV2) SetMessage(message string) *AwsResultV2 {
	ar.Message = message
	return ar
}

func (h *AmazonTranscribeV2Handler) UpdateRetryCount() int {
	defer h.mu.Unlock()
	h.mu.Lock()
	h.RetryCount++
	return h.RetryCount
}

func (h *AmazonTranscribeV2Handler) GetRetryCount() int {
	return h.RetryCount
}

func (h *AmazonTranscribeV2Handler) ResetRetryCount() int {
	defer h.mu.Unlock()
	h.mu.Lock()
	h.RetryCount = 0
	return h.RetryCount
}

func (h *AmazonTranscribeV2Handler) IsRetryTarget(args any) bool {
	switch err := args.(type) {
	case *types.LimitExceededException,
		*types.InternalFailureException:
		return true
	case error:
		// サーバから切断された場合は再接続を試みる
		if strings.Contains(err.Error(), "http2: server sent GOAWAY and closed the connection;") {
			return true
		}

		// retry_targets に設定されているエラーの場合はリトライする
		if isRetryTargetByConfig(h.Config, err.Error()) {
			return true
		}
	default:
	}

	return false
}

// Handle は Amazon Transcribe に接続して音声を送る
//
// oggFile は Ogg ファイルの保存先であり、保存しない場合は nil になる。
// oggFile に書くのは opus2ogg であり、ここではファイルを閉じない。
func (h *AmazonTranscribeV2Handler) Handle(ctx context.Context, opusCh chan opus, oggFile *os.File, header soraHeader) (*io.PipeReader, func(), error) {
	at := NewAmazonTranscribeV2(h.Config, h.LanguageCode, int64(h.SampleRate), int64(h.ChannelCount))
	at.awsTranscribeClient = h.awsTranscribeClient

	packetReader, release, err := opus2ogg(ctx, opusCh, h.SampleRate, h.ChannelCount, oggFile, header)
	if err != nil {
		return nil, nil, err
	}

	// Start に失敗した場合は、この試行の書き込みの goroutine を終わらせてから戻る
	//
	// Start に成功した場合は、 reader を送信の goroutine に渡す。その goroutine が受信を
	// 終えた時点で reader を閉じ、書き込みの goroutine も終わる。次の試行を始める前に
	// 書き込みの goroutine の終了を待てるよう、 release を呼び出し元に返す。
	stream, err := at.Start(ctx, packetReader, header)
	if err != nil {
		release()
		return nil, nil, err
	}

	// リクエストが成功した時点でリトライカウントをリセットする
	h.ResetRetryCount()

	r, w := io.Pipe()

	go func() {
		// 受信を終えたら、送受信の両方を閉じる
		//
		// 音声の送信を正常に終えた場合は、送信用の goroutine が writer だけを閉じている。
		// その場合も、残りの reader をここで閉じる必要がある。
		// stream.Close() は冪等なので、送信用の goroutine が先に閉じていても問題ない。
		defer func() {
			if err := stream.Close(); err != nil {
				zlog.Error().
					Err(err).
					Str("channel_id", h.ChannelID).
					Str("connection_id", h.ConnectionID).
					Str("session_id", at.SessionID).
					Send()
			}
		}()

		encoder := json.NewEncoder(w)

	L:
		for {
			select {
			case <-ctx.Done():
				// context がキャンセルされた場合は終了
				w.Close()
				return
			case event, ok := <-stream.Events():
				// チャネルが閉じた場合は、ストリームが正常に終了したことを表す
				// 閉じたチャネルからの受信はゼロ値 (nil) を返すため、ok で区別する
				if !ok {
					break L
				}

				switch e := event.(type) {
				case *types.TranscriptResultStreamMemberTranscriptEvent:
					if h.OnResultFunc != nil {
						// Transcript が省略された場合は、結果がないため送信しない
						var results []types.Result
						if e.Value.Transcript != nil {
							results = e.Value.Transcript.Results
						}

						if err := h.OnResultFunc(ctx, w, h.ChannelID, h.ConnectionID, h.LanguageCode, results); err != nil {
							if err := encoder.Encode(NewSuzuErrorResponse(err)); err != nil {
								zlog.Error().
									Err(err).
									Str("channel_id", h.ChannelID).
									Str("connection_id", h.ConnectionID).
									Str("session_id", at.SessionID).
									Send()
							}
							w.CloseWithError(err)
							return
						}
					} else {
						// 結果の組み立てと送信は、フィールドを省略した応答でも panic しないことを
						// 単体で確認できるよう、関数に切り出す
						for _, result := range buildResultsV2(at.Config, e.Value.Transcript) {
							if err := encoder.Encode(result); err != nil {
								w.CloseWithError(err)
								return
							}
						}
					}
				default:
					// 想定していないイベントの場合は、これ以上受け取らない
					break L
				}
			}
		}

		if err := stream.Err(); err != nil {
			zlog.Error().
				Err(err).
				Str("channel_id", h.ChannelID).
				Str("connection_id", h.ConnectionID).
				Str("session_id", at.SessionID).
				Int("retry_count", h.GetRetryCount()).
				Send()

			if ok := h.IsRetryTarget(err); ok {
				errWithSessionID := fmt.Errorf("%w (session_id: %s)", err, at.SessionID)
				err = errors.Join(errWithSessionID, ErrServerDisconnected)
			}

			w.CloseWithError(err)
			return
		}
		w.Close()
	}()

	return r, release, nil
}

func contentFilterByTranscribedTimeV2(config Config, item types.Item) bool {
	minimumTranscribedTime := config.MinimumTranscribedTime

	// minimumTranscribedTime が設定されていない場合はフィルタリングしない
	if minimumTranscribedTime <= 0 {
		return true
	}

	// 句読点の場合はフィルタリングしない
	if item.Type == types.ItemTypePunctuation {
		return true
	}

	// 発話時間が minimumTranscribedTime 未満の場合はフィルタリングする
	return (item.EndTime - item.StartTime) >= minimumTranscribedTime
}

func contentFilterByConfidenceScoreV2(config Config, item types.Item, isPartial bool) bool {
	minimumConfidenceScore := config.MinimumConfidenceScore

	// minimumConfidenceScore が設定されていない場合はフィルタリングしない
	if minimumConfidenceScore <= 0 {
		return true
	}

	// isPartial が true の場合はフィルタリングしない
	if isPartial {
		return true
	}

	// 句読点の場合はフィルタリングしない
	if item.Type == types.ItemTypePunctuation {
		return true
	}

	// Confidence が nil の場合はフィルタリングしない
	if item.Confidence == nil {
		return true
	}

	// 信頼スコアが minimumConfidenceScore 未満の場合はフィルタリングする
	return *item.Confidence >= minimumConfidenceScore
}

// buildResultsV2 は、受信した Transcript からクライアントへ送信する結果を組み立てる
//
// AWS の応答の Transcript、Result.ChannelId、Result.ResultId、Alternative.Transcript、
// Item.Content は省略される場合があり、その場合は nil になる。
// そのため、これらのフィールドは nil を確認して扱い、省略されても panic しないようにする。
// 省略された結果は、空文字列として扱い、結果そのものが組み立てられない場合は送信しない。
func buildResultsV2(config Config, transcript *types.Transcript) []AwsResultV2 {
	// Transcript が省略された場合は、結果がないため送信しない
	if transcript == nil {
		return nil
	}

	results := []AwsResultV2{}

	for _, res := range transcript.Results {
		if config.FinalResultOnly {
			// IsPartial: true の場合は結果を返さない
			if res.IsPartial {
				continue
			}
		}

		result := NewAwsResultV2()
		if config.AwsResultIsPartial {
			result.WithIsPartial(res.IsPartial)
		}
		if config.AwsResultChannelID {
			// ChannelId は省略される場合があり、その場合は nil になる
			result.WithChannelID(aws.ToString(res.ChannelId))
		}
		if config.AwsResultID {
			// ResultId は省略される場合があり、その場合は nil になる
			result.WithResultID(aws.ToString(res.ResultId))
		}

		for _, alt := range res.Alternatives {
			message, ok := buildMessageV2(config, alt, res.IsPartial)
			if !ok {
				continue
			}

			result.SetMessage(message)
			results = append(results, result)
		}
	}

	return results
}

func buildMessageV2(config Config, alt types.Alternative, isPartial bool) (string, bool) {
	var message string

	minimumTranscribedTime := config.MinimumTranscribedTime
	minimumConfidenceScore := config.MinimumConfidenceScore

	// 両方無効の場合には全てのメッセージを返す
	if (minimumTranscribedTime <= 0) && (minimumConfidenceScore <= 0) {
		// Transcript は省略される場合があり、その場合は nil になる
		// 応答のフィールドを省略した場合でも panic しないよう、空文字列として扱う
		return aws.ToString(alt.Transcript), true
	}

	items := alt.Items

	includePronunciation := false

	for _, item := range items {
		if !contentFilterByTranscribedTimeV2(config, item) {
			continue
		}

		if !contentFilterByConfidenceScoreV2(config, item, isPartial) {
			continue
		}

		if item.Type == types.ItemTypePronunciation {
			includePronunciation = true
		}

		// Content は省略される場合があり、その場合は nil になる
		// 応答のフィールドを省略した場合でも panic しないよう、空文字列として扱う
		message += aws.ToString(item.Content)
	}

	// 各評価の結果、句読点のみかメッセージが空の場合は次へ
	if !includePronunciation || (message == "") {
		return "", false
	}

	return message, true
}
