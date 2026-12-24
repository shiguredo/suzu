package suzu

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/transcribestreaming"
	"github.com/aws/aws-sdk-go-v2/service/transcribestreaming/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	zlog "github.com/rs/zerolog/log"
)

type AmazonTranscribeV2 struct {
	LanguageCode                      string
	MediaEncoding                     types.MediaEncoding
	MediaSampleRateHertz              int64
	EnablePartialResultsStabilization bool
	NumberOfChannels                  int64
	EnableChannelIdentification       bool
	PartialResultsStability           string
	Region                            string
	SessionID                         string
	Debug                             bool
	Config                            Config

	// Amazon Transcribe のクライアント
	// Server が保持するクライアントを prepareTranscribeHandler がハンドラーに渡し、
	// AmazonTranscribeV2Handler.Handle がハンドラーの awsTranscribeClient を設定する
	// テストでは構造体の awsTranscribeClient に直接設定する
	awsTranscribeClient *transcribestreaming.Client
}

func NewAmazonTranscribeV2(c Config, languageCode string, sampleRateHertz, audioChannelCount int64) *AmazonTranscribeV2 {
	return &AmazonTranscribeV2{
		Region:                            c.AwsRegion,
		LanguageCode:                      languageCode,
		MediaEncoding:                     types.MediaEncodingOggOpus,
		MediaSampleRateHertz:              sampleRateHertz,
		EnablePartialResultsStabilization: c.AwsEnablePartialResultsStabilization,
		PartialResultsStability:           c.AwsPartialResultsStability,
		NumberOfChannels:                  audioChannelCount,
		EnableChannelIdentification:       c.AwsEnableChannelIdentification,
		Config:                            c,
	}
}

func NewStartStreamTranscriptionInputV2(at *AmazonTranscribeV2) transcribestreaming.StartStreamTranscriptionInput {
	var numberOfChannels *int32
	if at.EnableChannelIdentification {
		c := int32(at.NumberOfChannels)
		numberOfChannels = &c
	}

	sampleRateHertz := int32(at.MediaSampleRateHertz)

	input := transcribestreaming.StartStreamTranscriptionInput{
		LanguageCode:                      types.LanguageCode(at.LanguageCode),
		MediaEncoding:                     at.MediaEncoding,
		MediaSampleRateHertz:              &sampleRateHertz,
		NumberOfChannels:                  numberOfChannels,
		EnablePartialResultsStabilization: at.EnablePartialResultsStabilization,
		EnableChannelIdentification:       at.EnableChannelIdentification,
	}

	if at.EnablePartialResultsStabilization {
		input.PartialResultsStability = types.PartialResultsStability(at.PartialResultsStability)
	}

	return input
}

func NewAmazonTranscribeClientV2(c Config) (*transcribestreaming.Client, error) {
	// AWS SDK の既定の Transport (awshttp.NewBuildableClient の GetTransport が返すもの) を基に、
	// config で値が設定された項目だけを上書きする
	// aws_http_* はポインタで持ち、 nil は未設定として AWS SDK の既定値を残す
	// 0 (真偽値は false) を指定した場合は、その値をそのまま設定する
	// (net/http の Transport では 0 が無制限になる項目があるため、 0 を未設定として扱わない)
	// 既定の Transport は Proxy が http.ProxyFromEnvironment で、タイムアウトと接続数の既定値も持つ
	// config.WithHTTPClient には *awshttp.BuildableClient を渡す
	// *http.Client を渡すと、 transcribestreaming の resolveHTTPClient が既定モードの設定を上書きしなくなる
	httpClient := awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
		if c.AwsHTTPDisableKeepAlives != nil {
			tr.DisableKeepAlives = *c.AwsHTTPDisableKeepAlives
		}
		if c.AwsHTTPIdleConnTimeoutSec != nil {
			tr.IdleConnTimeout = time.Duration(*c.AwsHTTPIdleConnTimeoutSec) * time.Second
		}
		if c.AwsHTTPMaxIdleConns != nil {
			tr.MaxIdleConns = *c.AwsHTTPMaxIdleConns
		}
		if c.AwsHTTPMaxIdleConnsPerHost != nil {
			tr.MaxIdleConnsPerHost = *c.AwsHTTPMaxIdleConnsPerHost
		}
		if c.AwsHTTPMaxConnsPerHost != nil {
			tr.MaxConnsPerHost = *c.AwsHTTPMaxConnsPerHost
		}
		if c.AwsHTTPResponseHeaderTimeoutMs != nil {
			tr.ResponseHeaderTimeout = time.Duration(*c.AwsHTTPResponseHeaderTimeoutMs) * time.Millisecond
		}
		if c.AwsHTTPExpectContinueTimeoutMs != nil {
			tr.ExpectContinueTimeout = time.Duration(*c.AwsHTTPExpectContinueTimeoutMs) * time.Millisecond
		}
		if c.AwsHTTPTLSHandshakeTimeoutMs != nil {
			tr.TLSHandshakeTimeout = time.Duration(*c.AwsHTTPTLSHandshakeTimeoutMs) * time.Millisecond
		}
	})

	// 起動時の処理のため、リクエストの ctx ではなく context.Background() を渡す
	ctx := context.Background()

	var clientLogMode aws.ClientLogMode
	if c.Debug {
		// ボディ付きのダンプ (aws.LogRequestWithBody / aws.LogResponseWithBody) は使わない
		// ストリーミングのボディは io.Pipe で音声が終わるまで EOF に達せず、SDK がボディを
		// EOF まで読もうとするとリクエストを送信できずに停止する
		// ボディなしの aws.LogRequest と aws.LogResponse は、ボディをダミーに差し替えるため停止しない
		clientLogMode = aws.LogSigning | aws.LogRetries | aws.LogRequest | aws.LogResponse | aws.LogDeprecatedUsage | aws.LogRequestEventMessage | aws.LogResponseEventMessage
	}

	loadOptions := []func(*config.LoadOptions) error{
		config.WithRegion(c.AwsRegion),
		config.WithHTTPClient(httpClient),
		config.WithClientLogMode(clientLogMode),
		// ctx の終了でイベントストリームのリクエストボディのパイプの書き手を閉じ、パイプの Read を終わらせる
		// HTTP/1.1 では writeLoop が、 HTTP/2 では writeRequestBody がパイプの Read で止まったままになるため
		//
		// aws-sdk-go-v2 の操作は、 smithy-go (AWS SDK が内部で使っているミドルウェアのフレームワーク) の
		// ミドルウェアのスタックで実行される。 config.WithAPIOptions で渡す関数は、操作ごとにスタックを
		// 組み立てたあとに呼ばれ、スタックにミドルウェアを追加できる
		config.WithAPIOptions([]func(*middleware.Stack) error{
			addCloseInputStreamWriterMiddleware,
		}),
	}

	if c.AwsProfile != "" {
		if c.AwsCredentialFile != "" {
			loadOptions = append(loadOptions, config.WithSharedCredentialsFiles([]string{c.AwsCredentialFile}))
		}
		loadOptions = append(loadOptions, config.WithSharedConfigProfile(c.AwsProfile))
	}

	cfg, err := config.LoadDefaultConfig(ctx, loadOptions...)
	if err != nil {
		return nil, err
	}

	client := transcribestreaming.NewFromConfig(cfg)
	return client, nil
}

// closeInputStreamWriterMiddleware は、 ctx が終了したら、イベントストリームのリクエストボディに
// smithy-go が設定したパイプの書き手 (io.PipeWriter) を閉じる Finalize ミドルウェア
//
// smithy-go のミドルウェアは、 AWS SDK (aws-sdk-go-v2) の操作を実行するときに、操作ごとに組み立てられる
// スタックの各段 (Initialize → Serialize → Build → Finalize → Deserialize の順) に並ぶ処理である
// 各ミドルウェアは next を呼んで次のミドルウェアに処理を渡し、戻り値を受け取る
// このミドルウェアは Finalize の段に追加される
//
// イベントストリームの操作では、 smithy-go の InitializeStreamWriter (Finalize の段のミドルウェア) が
// リクエストボディに io.Pipe を作り、パイプの書き手を ctx に設定する
// このミドルウェアは、それを smithyhttp.GetInputStreamWriter(ctx) で取得して、 ctx の終了時に閉じる
//
// イベントの SerializeEventMessage は応答のあとに始まるため、応答前はパイプへ書く側がいない
// HTTP/1.1 では、 net/http の persistConn.writeLoop はパイプの io.PipeReader.Read で止まり、接続を閉じても戻らない
// 書き手を閉じると Read が戻り、 writeLoopDone が閉じて roundTrip が戻る
// HTTPS (HTTP/2) では、 RoundTrip は writeLoopDone を待たず、 ctx の終了で戻る
// パイプの Read を解くのは、 HTTP/1.1 と同じく書き手の Close である
type closeInputStreamWriterMiddleware struct{}

func (m *closeInputStreamWriterMiddleware) ID() string {
	return "SuzuCloseInputStreamWriter"
}

// HandleFinalize は next.HandleFinalize を呼び、 ctx の終了時にパイプの書き手を閉じる
// smithy-go の Finalize ミドルウェアは、 Finalize の段を受けるハンドラーを next として受け取り、
// next.HandleFinalize を呼んで後段の処理 (ここでは初期化されたリクエストを送信する処理) に処理を渡す
// in.Request と ctx は変えず、署名・リトライ・エンドポイント解決などのミドルウェアには影響しない
func (m *closeInputStreamWriterMiddleware) HandleFinalize(
	ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler,
) (middleware.FinalizeOutput, middleware.Metadata, error) {
	// InitializeStreamWriter が ctx に設定したパイプの書き手を取得する
	// ctx が終了したら、AfterFunc が別の goroutine で書き手を閉じる
	writer := smithyhttp.GetInputStreamWriter(ctx)
	if writer == nil {
		return next.HandleFinalize(ctx, in)
	}
	stop := context.AfterFunc(ctx, func() {
		_ = writer.Close()
	})

	out, metadata, err := next.HandleFinalize(ctx, in)

	// ctx の終了と stop が競合すると、 ctx が終了しているのに AfterFunc の Close が走らない場合がある
	// cancelCtx の cancel は done を閉じてから子を同期で cancel するため、その間に stop が登録を外せてしまう
	// next.HandleFinalize が戻った時点で ctx が終了している場合は、ここで確実に書き手を閉じる
	// PipeWriter.Close は二度呼んでも nil を返す
	if ctx.Err() != nil {
		_ = writer.Close()
	}
	// next.HandleFinalize が戻った時点で、書き手を閉じる処理が未実行なら AfterFunc の登録を外す
	// stop は実行中の Close の完了は待たない
	stop()
	return out, metadata, err
}

// addCloseInputStreamWriterMiddleware は SDK の Finalize の並びの末尾に closeInputStreamWriterMiddleware を追加する
// stack は smithy-go のミドルウェアのスタックで、 Finalize の段のミドルウェアの並びは stack.Finalize にある
// middleware.After を指定すると、並びの末尾に追加される (並びの先頭から順に実行される)
//
// Finalize の並びの末尾は InitializeStreamWriter の直後であり、実行時に ctx からパイプの書き手を取得できる
// (SDK が操作のミドルウェアを登録したあとに APIOptions が呼ばれるため、 InitializeStreamWriter は登録済みである)
func addCloseInputStreamWriterMiddleware(stack *middleware.Stack) error {
	return stack.Finalize.Add(&closeInputStreamWriterMiddleware{}, middleware.After)
}

// audioSendEndReason は、音声の送信を担当する goroutine が終了した理由
type audioSendEndReason int

const (
	// audioSendEndSentAll は、音声をすべて送り終えたことを表す
	// この場合は writer だけを閉じて end-of-stream を送り、確定結果を受け取れるようにする
	audioSendEndSentAll audioSendEndReason = iota
	// audioSendEndCanceled は、ctx が終了したことを表す
	// この場合は送受信の両方を閉じる
	audioSendEndCanceled
	// audioSendEndFailed は、読み込みまたは送信のエラーで終わったことを表す
	// この場合は送受信の両方を閉じる
	audioSendEndFailed
)

// shouldCloseReader は、この終了理由で受信側のストリームも閉じるかを返す
//
// 音声をすべて送り終えた場合は、Amazon Transcribe が返す確定結果を受け取る必要があるため、
// 受信側は閉じない。writer だけを閉じて end-of-stream を送る。
// それ以外の理由で終わった場合は、これ以上受け取る結果がないため、送受信の両方を閉じる。
func (r audioSendEndReason) shouldCloseReader() bool {
	return r != audioSendEndSentAll
}

func (at *AmazonTranscribeV2) Start(ctx context.Context, r io.ReadCloser, header soraHeader) (*transcribestreaming.StartStreamTranscriptionEventStream, error) {
	// クライアントは Server が保持するものを引き継ぐ。
	// 音声の読み込みや開始ログの前に確認し、未設定なら I/O を行わずにエラーを返す
	// Start はクライアントを作らない
	client := at.awsTranscribeClient
	if client == nil {
		return nil, errors.New("aws transcribe client is not configured")
	}

	audioData, err := receiveFirstAudioData(r)
	if err != nil {
		return nil, err
	}

	zlog.Info().
		Str("channel_id", header.SoraChannelID).
		Str("connection_id", header.SoraConnectionID).
		Msg("Starting Amazon Transcribe stream")

	input := NewStartStreamTranscriptionInputV2(at)

	resp, err := client.StartStreamTranscription(ctx, &input)
	if err != nil {
		var respErr *awshttp.ResponseError
		if errors.As(err, &respErr) {
			code := respErr.HTTPStatusCode()
			message := err.Error()

			var retry bool
			if code == http.StatusTooManyRequests {
				retry = true
			}

			return nil, &SuzuError{
				Code:    code,
				Message: message,
				Retry:   retry,
			}
		}

		var oe *smithy.OperationError
		if errors.As(err, &oe) {
			// smithy.OperationError の場合は、リトライしない
			return nil, NewSuzuConfError(oe)
		}

		return nil, err
	}

	if resp.SessionId != nil {
		at.SessionID = *resp.SessionId
	}

	zlog.Info().
		Str("channel_id", header.SoraChannelID).
		Str("connection_id", header.SoraConnectionID).
		Str("session_id", at.SessionID).
		Msg("Started Amazon Transcribe stream")

	stream := resp.GetStream()

	// サーバに接続したので、音声データを送信する
	err = stream.Send(ctx, &types.AudioStreamMemberAudioEvent{
		Value: types.AudioEvent{
			AudioChunk: audioData,
		},
	})
	if err != nil {
		r.Close()
		stream.Close()

		return nil, err
	}

	// 音声の送信を担当する goroutine
	//
	// 音声の送信が正常に終わった場合は、writer だけを閉じて end-of-stream を送る。
	// stream.Close() は writer と reader の両方を閉じるため、呼ぶと Amazon Transcribe が
	// 返す確定結果を受け取れなくなる。reader の後始末は、Handle の goroutine に任せる。
	// 読み込みや送信のエラー、ctx の終了で終わる場合は、送受信の両方を閉じる。
	go func() {
		defer r.Close()

		// 終了した理由。正常に音声を送り終えた場合だけ、受信側を閉じない
		reason := audioSendEndSentAll

		defer func() {
			if !reason.shouldCloseReader() {
				// end-of-stream を送って writer だけを閉じる
				if err := stream.Writer.Close(); err != nil {
					zlog.Error().Err(err).Str("session_id", at.SessionID).Send()
				}
				return
			}

			if err := stream.Close(); err != nil {
				zlog.Error().Err(err).Str("session_id", at.SessionID).Send()
			}
		}()

		frame := make([]byte, FrameSize)
		for {
			select {
			case <-ctx.Done():
				reason = audioSendEndCanceled
				return
			default:
			}

			n, err := r.Read(frame)
			if err != nil {
				if errors.Is(err, io.EOF) {
					// 音声の送信を終えたため、残りの確定結果を受け取れるよう writer だけを閉じる
					return
				}

				if errors.Is(err, context.Canceled) {
					reason = audioSendEndCanceled
					return
				}

				zlog.Error().Err(err).Str("session_id", at.SessionID).Send()
				reason = audioSendEndFailed
				return
			}
			if n > 0 {
				err := stream.Send(ctx, &types.AudioStreamMemberAudioEvent{
					Value: types.AudioEvent{
						AudioChunk: frame[:n],
					},
				})
				if err != nil {
					zlog.Error().Err(err).Str("session_id", at.SessionID).Send()
					reason = audioSendEndFailed
					return
				}
			}
		}
	}()

	return stream, nil
}
