package suzu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/pion/rtp/codecs"
	zlog "github.com/rs/zerolog/log"
)

const (
	FrameSize = 1024 * 10
)

var (
	// TODO: 分かりにくい場合はエラー名を変更する
	// このエラーの場合は再接続を試みる
	ErrServerDisconnected = fmt.Errorf("SERVER-DISCONNECTED")
)

type TranscriptionResult struct {
	Message string `json:"message,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Type    string `json:"type"`
}

func NewSuzuErrorResponse(err error) TranscriptionResult {
	return TranscriptionResult{
		Type:   "error",
		Reason: err.Error(),
	}
}

// soraHeader は Sora が付与するリクエストヘッダーの値
type soraHeader struct {
	SoraChannelID                  string
	SoraSessionID                  string
	SoraConnectionID               string
	SoraAudioStreamingLanguageCode string
}

// newSoraHeader は Sora が付与するリクエストヘッダーを取り出す
func newSoraHeader(h http.Header) soraHeader {
	return soraHeader{
		SoraChannelID:                  h.Get("sora-channel-id"),
		SoraSessionID:                  h.Get("sora-session-id"),
		SoraConnectionID:               h.Get("sora-connection-id"),
		SoraAudioStreamingLanguageCode: h.Get("sora-audio-streaming-language-code"),
	}
}

func getServiceHandler(serviceType string, config Config, channelID, connectionID string, sampleRate uint32, channelCount uint16, languageCode string, onResultFunc any) (serviceHandlerInterface, error) {
	newHandlerFunc, err := NewServiceHandlerFuncs.get(serviceType)
	if err != nil {
		return nil, err
	}

	return (*newHandlerFunc)(config, channelID, connectionID, sampleRate, channelCount, languageCode, onResultFunc), nil
}

// createSpeechHandler は Sora から HTTP/2 で音声ストリーミングを受け付けるハンドラーを返す
// 受信した音声を serviceType に応じたサービスのハンドラーに渡し、結果を受信するたびにクライアントへ逐次送信する
// リトライしない、またはリトライの上限に達した SuzuError のステータスコードはここで WriteHeader で書き込み、
// それ以外のエラーは原則として返してアダプターに任せる
// ただし外部サービスのエラーを type: error の結果として送信した後は、エラーを返さずに終了する経路もある
func (s *Server) createSpeechHandler(serviceType string, onResultFunc func(context.Context, io.WriteCloser, string, string, string, any) error) errorHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		zlog.Debug().Msg("CONNECTING")
		// http/2 じゃなかったらエラー
		if r.ProtoMajor != 2 {
			zlog.Error().
				Msg("INVALID-HTTP-PROTOCOL")
			return newHTTPError(http.StatusBadRequest)
		}

		h := newSoraHeader(r.Header)
		defer func() {
			zlog.Debug().
				Str("channel_id", h.SoraChannelID).
				Str("connection_id", h.SoraConnectionID).
				Msg("DISCONNECTED")
		}()

		languageCode, err := GetLanguageCode(serviceType, h.SoraAudioStreamingLanguageCode, nil)
		if err != nil {
			zlog.Error().
				Err(err).
				Str("channel_id", h.SoraChannelID).
				Str("connection_id", h.SoraConnectionID).
				Send()
			return newHTTPError(http.StatusInternalServerError)
		}

		zlog.Debug().
			Str("channel_id", h.SoraChannelID).
			Str("connection_id", h.SoraConnectionID).
			Str("language_code", h.SoraAudioStreamingLanguageCode).
			Msg("CONNECTED")

		w.Header().Set("Content-Type", "application/json")

		ctx := r.Context()
		// TODO: context.WithCancelCause(ctx) に変更する
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()

		// TODO: sora-audio-sample-rate などのヘッダーから取得する
		sampleRate := uint32(s.config.SampleRate)
		channelCount := uint16(s.config.ChannelCount)

		// 読み込み時の追加処理のオプション関数指定
		packetReaderOptions := newPacketReaderOptions(*s.config)

		opusCh := newOpusChannel(ctx, *s.config, r.Body, packetReaderOptions)

		serviceHandler, err := getServiceHandler(serviceType, *s.config, h.SoraChannelID, h.SoraConnectionID, sampleRate, channelCount, languageCode, onResultFunc)
		if err != nil {
			zlog.Error().
				Err(err).
				Str("channel_id", h.SoraChannelID).
				Str("connection_id", h.SoraConnectionID).
				Send()
			return newHTTPError(http.StatusInternalServerError)
		}

		// サーバへの接続・結果の送信処理
		// サーバへの再接続が期待できる限りは、再接続を試みる
		for {
			zlog.Info().
				Str("channel_id", h.SoraChannelID).
				Str("connection_id", h.SoraConnectionID).
				Int("retry_count", serviceHandler.GetRetryCount()).
				Msg("NEW-REQUEST")

			// リトライ時にこれ以降の処理のみを cancel する
			serviceHandlerCtx, cancelServiceHandler := context.WithCancel(ctx)
			defer cancelServiceHandler()

			reader, err := serviceHandler.Handle(serviceHandlerCtx, opusCh, h)
			if err != nil {
				// EOF の場合は、クライアントとの接続が切れたため終了
				if errors.Is(err, io.EOF) {
					w.WriteHeader(http.StatusOK)
					return nil
				}

				// StopAudioStreaming API を実行せずに接続が切れた場合など
				if errors.Is(err, context.Canceled) {
					w.WriteHeader(http.StatusOK)
					return nil
				}

				zlog.Error().
					Err(err).
					Str("channel_id", h.SoraChannelID).
					Str("connection_id", h.SoraConnectionID).
					Send()

				if err, ok := err.(*SuzuError); ok {
					if err.IsRetry() {
						if s.config.MaxRetry > serviceHandler.GetRetryCount() {
							serviceHandler.UpdateRetryCount()

							// リトライ対象のエラーのため、クライアントとの接続は切らずにリトライする
							retryTimer := time.NewTimer(time.Duration(s.config.RetryIntervalMs) * time.Millisecond)

						retry:
							select {
							case <-retryTimer.C:
								zlog.Debug().
									Err(err).
									Str("channel_id", h.SoraChannelID).
									Str("connection_id", h.SoraConnectionID).
									Msg("retry")
								// Handle がエラーを返した場合、戻り値の reader は nil であり閉じるリソースはない
								// 外部サービスとの接続に成功した後に切断されて再接続する分岐の reader.Close() は、接続に成功した reader を閉じているため必要
								cancelServiceHandler()
								continue
							case _, ok := <-opusCh:
								if ok {
									// channel が閉じるか、または、リトライのタイマーが発火するまで繰り返す
									goto retry
								}
								retryTimer.Stop()
								zlog.Debug().
									Err(err).
									Str("channel_id", h.SoraChannelID).
									Str("connection_id", h.SoraConnectionID).
									Msg("retry interrupted")
								// リトライする前にクライアントとの接続でエラーが発生した場合は終了する
								return fmt.Errorf("%s", "retry interrupted")
							}
						}
					}
					// SuzuError の場合はその Status Code を返す
					statusCode := err.Code
					// Status Code として不正な値が設定されている場合は 500 にする
					// 許容する範囲は 3 桁の整数とする（net/http の許容範囲）
					if statusCode < 100 || statusCode > 999 {
						zlog.Error().
							Int("status_code", statusCode).
							Str("channel_id", h.SoraChannelID).
							Str("connection_id", h.SoraConnectionID).
							Msg("INVALID-STATUS-CODE")
						statusCode = http.StatusInternalServerError
					}
					// 外部サービスとの接続成功後に切断されて再接続した場合はヘッダーを送信済みのため、
					// この WriteHeader は無視されて 200 のまま終了する
					// エラーを返さないため、この場合の原因はアクセスログの error には出力されず、上の error レベルのログでだけ確認できる
					w.WriteHeader(statusCode)
					return nil
				}

				// SuzuConfError の場合は、設定不備等で復帰が困難な場合を想定しているため、
				// type: error のエラーメッセージをクライアントに返して、リトライ対象から外す
				var suzuConfErr *SuzuConfError
				if errors.As(err, &suzuConfErr) {
					errMessage, err := json.Marshal(NewSuzuErrorResponse(suzuConfErr))
					if err != nil {
						zlog.Error().
							Err(err).
							Str("channel_id", h.SoraChannelID).
							Str("connection_id", h.SoraConnectionID).
							Send()
						return err
					}

					// 切断前にクライアントに type: error のエラーメッセージを返す
					if _, err := w.Write(errMessage); err != nil {
						zlog.Error().
							Err(err).
							Str("channel_id", h.SoraChannelID).
							Str("connection_id", h.SoraConnectionID).
							Send()
						return err
					}
					flushResponse(w, h)
				}

				// SuzuError 以外の場合は、原因をアクセスログの error に残すためにエラーをそのまま返す
				// ヘッダー未送信ならアダプターが 500 に変換する
				// SuzuConfError の場合と、外部サービスとの接続成功後に切断されて再接続した場合はヘッダーを送信済みのため、200 のまま終了する
				return err
			}
			defer reader.Close()
			// 外部サービスへの接続成功後にヘッダを送信する
			flushResponse(w, h)

			for {
				buf := make([]byte, FrameSize)
				n, err := reader.Read(buf)
				if err != nil {
					if errors.Is(err, io.EOF) {
						w.WriteHeader(http.StatusOK)
						return nil
					} else if strings.Contains(err.Error(), "client disconnected") {
						// http.http2errClientDisconnected を使用したエラーの場合は、クライアントから切断されたため終了
						// TODO: エラーレベルを見直す
						zlog.Error().
							Err(err).
							Str("channel_id", h.SoraChannelID).
							Str("connection_id", h.SoraConnectionID).
							Send()
						return err
					} else if errors.Is(err, ErrServerDisconnected) {
						errs := err.(interface{ Unwrap() []error }).Unwrap()
						// 元の err を取得する
						err := errs[0]

						if s.config.MaxRetry < 1 {
							// サーバから切断されたが再接続させない設定の場合
							zlog.Error().
								Err(ErrServerDisconnected).
								Err(err).
								Str("channel_id", h.SoraChannelID).
								Str("connection_id", h.SoraConnectionID).
								Send()

							errMessage, err := json.Marshal(NewSuzuErrorResponse(err))
							if err != nil {
								zlog.Error().
									Err(err).
									Str("channel_id", h.SoraChannelID).
									Str("connection_id", h.SoraConnectionID).
									Send()
								return err
							}

							if _, err := w.Write(errMessage); err != nil {
								zlog.Error().
									Err(err).
									Str("channel_id", h.SoraChannelID).
									Str("connection_id", h.SoraConnectionID).
									Send()
								return err
							}
							flushResponse(w, h)
							return ErrServerDisconnected
						}

						if s.config.MaxRetry > serviceHandler.GetRetryCount() {
							// サーバから切断されたが再度接続できる可能性があるため、接続を試みる

							serviceHandler.UpdateRetryCount()

							// TODO: 必要な場合は連続のリトライを避けるために少し待つ処理を追加する
							reader.Close()
							cancelServiceHandler()
							break
						} else {
							zlog.Error().
								Err(err).
								Str("channel_id", h.SoraChannelID).
								Str("connection_id", h.SoraConnectionID).
								Send()

							errMessage, err := json.Marshal(NewSuzuErrorResponse(err))
							if err != nil {
								zlog.Error().
									Err(err).
									Str("channel_id", h.SoraChannelID).
									Str("connection_id", h.SoraConnectionID).
									Send()
								return err
							}

							if _, err := w.Write(errMessage); err != nil {
								zlog.Error().
									Err(err).
									Str("channel_id", h.SoraChannelID).
									Str("connection_id", h.SoraConnectionID).
									Send()
								return err
							}
							flushResponse(w, h)

							// max_retry を超えた場合は終了
							w.WriteHeader(http.StatusOK)
							return nil
						}
					} else {
						zlog.Debug().
							Err(err).
							Str("channel_id", h.SoraChannelID).
							Str("connection_id", h.SoraConnectionID).
							Send()

						orgErr := err

						// サーバから切断されたが再度の接続が期待できないため type: error のエラーメッセージをクライアントに送信する
						errMessage, err := json.Marshal(NewSuzuErrorResponse(err))
						if err != nil {
							zlog.Error().
								Err(err).
								Str("channel_id", h.SoraChannelID).
								Str("connection_id", h.SoraConnectionID).
								Send()
							return err
						}

						if _, err := w.Write(errMessage); err != nil {
							zlog.Error().
								Err(err).
								Str("channel_id", h.SoraChannelID).
								Str("connection_id", h.SoraConnectionID).
								Send()
							return err
						}
						flushResponse(w, h)

						return orgErr
					}
				}

				// メッセージが空でない場合はクライアントに結果を送信する
				if n > 0 {
					if _, err := w.Write(buf[:n]); err != nil {
						zlog.Error().
							Err(err).
							Str("channel_id", h.SoraChannelID).
							Str("connection_id", h.SoraConnectionID).
							Send()
						return err
					}
					flushResponse(w, h)
				}
			}
		}
	}
}

// flushResponse はバッファしているレスポンスをクライアントに送信する
// 送信に失敗しても処理は変えない
// クライアントとの切断は、その後の書き込みや外部サービスからの読み込みで検出する
func flushResponse(w http.ResponseWriter, h soraHeader) {
	if err := http.NewResponseController(w).Flush(); err != nil {
		zlog.Debug().
			Err(err).
			Str("channel_id", h.SoraChannelID).
			Str("connection_id", h.SoraConnectionID).
			Msg("FLUSH-FAILED")
	}
}

// errInvalidOggFileName は、Ogg ファイルの名前に使うヘッダーの値がパスの区切り文字や ".." を含むときのエラー
var errInvalidOggFileName = errors.New("sora-session-id and sora-connection-id must not contain path separators or \"..\"")

// oggFilePath は、sora-session-id と sora-connection-id から Ogg ファイルのパスを組み立てる
// ヘッダーの値はクライアントが指定できるため、ogg_dir の外にファイルを作成させないよう、値にパスの区切り文字と ".." を許可しない
// path.Join は ".." を正規化するため、区切り文字だけを禁止しても ogg_dir より上のディレクトリを指せる
func oggFilePath(oggDir string, header soraHeader) (string, error) {
	if containsPathSeparatorOrParentDir(header.SoraSessionID) || containsPathSeparatorOrParentDir(header.SoraConnectionID) {
		return "", errInvalidOggFileName
	}

	fileName := fmt.Sprintf("%s-%s.ogg", header.SoraSessionID, header.SoraConnectionID)
	return path.Join(oggDir, fileName), nil
}

// containsPathSeparatorOrParentDir は、値がパスの区切り文字 ("/" と "\\") または ".." を含むかを返す
// "\\" は Windows でパスの区切り文字として扱われるため、区切り文字として扱う
func containsPathSeparatorOrParentDir(value string) bool {
	return strings.ContainsAny(value, "/\\") || strings.Contains(value, "..")
}

func opus2ogg(ctx context.Context, opusCh chan opus, sampleRate uint32, channelCount uint16, c Config, header soraHeader) (io.ReadCloser, error) {
	oggReader, oggWriter := io.Pipe()

	// コンテキストが閉じられたときに oggWriter を閉じる
	closeOnDone(ctx, oggWriter)

	writers := []io.Writer{}

	var f *os.File
	if c.EnableOggFileOutput {
		filePath, err := oggFilePath(c.OggDir, header)
		if err != nil {
			return nil, err
		}

		f, err = os.Create(filePath)
		if err != nil {
			return nil, err
		}
		writers = append(writers, f)
	}
	writers = append(writers, oggWriter)

	multiWriter := io.MultiWriter(writers...)

	go func() {
		o, err := NewWithoutHeader(multiWriter, sampleRate, channelCount)
		if err != nil {
			oggWriter.CloseWithError(err)
			return
		}
		defer o.Close()

		if c.EnableOggFileOutput {
			o.fd = f
		}

		// 最初の音声データの受信時に、Ogg ヘッダを書き込み、その後に音声データを書き込む
		select {
		case <-ctx.Done():
			oggWriter.CloseWithError(ctx.Err())
			return
		case opus, ok := <-opusCh:
			if !ok {
				oggWriter.CloseWithError(io.EOF)
				return
			}

			if opus.Err != nil {
				oggWriter.CloseWithError(opus.Err)
				return
			}

			opusPacket := codecs.OpusPacket{}
			_, err := opusPacket.Unmarshal(opus.Payload)
			if err != nil {
				oggWriter.CloseWithError(err)
				return
			}

			// Ogg ヘッダを書き込む
			if err := o.WriteHeaders(); err != nil {
				oggWriter.CloseWithError(err)
				return
			}

			if err := o.Write(&opusPacket); err != nil {
				oggWriter.CloseWithError(err)
				return
			}
		}

		// 以降は受信した音声データを書き込む
		for {
			select {
			case <-ctx.Done():
				oggWriter.CloseWithError(ctx.Err())
				return
			case opus, ok := <-opusCh:
				if !ok {
					oggWriter.CloseWithError(io.EOF)
					return
				}

				if opus.Err != nil {
					oggWriter.CloseWithError(opus.Err)
					return
				}

				opusPacket := codecs.OpusPacket{}
				_, err := opusPacket.Unmarshal(opus.Payload)
				if err != nil {
					oggWriter.CloseWithError(err)
					return
				}

				if err := o.Write(&opusPacket); err != nil {
					oggWriter.CloseWithError(err)
					return
				}
			}
		}
	}()

	return oggReader, nil
}

// opus データを格納する構造体
type opus struct {
	Payload []byte
	Err     error
}

// 受信した Payload を読み込み、オプション関数に従った opus データを受け取る channel を返す
func newOpusChannel(ctx context.Context, c Config, r io.ReadCloser, fs []packetReaderOption) chan opus {
	// 受信した Payload を読み込み、読み込んだデータを受け取る channel を返す
	packetCh := readPacket(ctx, r)
	opusCh := packetCh

	// 読み込み時の追加処理を順番に適用する
	for _, f := range fs {
		opusCh = f(ctx, c, opusCh)
	}

	return opusCh
}

// 受信した Payload を読み込み、読み込んだデータを受け取る channel を返す
func readPacket(ctx context.Context, opusReader io.ReadCloser) chan opus {
	ch := make(chan opus)

	// コンテキストが閉じられたときに opusReader を閉じる
	closeOnDone(ctx, opusReader)

	go func() {
		defer close(ch)

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			buf := make([]byte, FrameSize)
			n, err := opusReader.Read(buf)
			if err != nil {
				select {
				case <-ctx.Done():
					return
				case ch <- opus{Err: err}:
					return
				}
			}

			if n > 0 {
				payload := make([]byte, n)
				copy(payload, buf[:n])
				select {
				case <-ctx.Done():
					return
				case ch <- opus{Payload: payload}:
				}
			}
		}
	}()

	return ch
}

func silentPacket() []byte {
	return []byte{252, 255, 254}
}

func opusChannelToIOReadCloser(ctx context.Context, ch <-chan opus) io.ReadCloser {
	r, w := io.Pipe()

	// コンテキストが閉じられたときに writer を閉じる
	closeOnDone(ctx, w)

	go func() {
		defer w.Close()

		for {
			select {
			case <-ctx.Done():
				w.CloseWithError(ctx.Err())
				return
			case opus, ok := <-ch:
				if !ok {
					w.CloseWithError(io.EOF)
					return
				}
				if opus.Err != nil {
					w.CloseWithError(opus.Err)
					return
				}

				_, err := w.Write(opus.Payload)
				if err != nil {
					w.CloseWithError(err)
					return
				}
			}
		}
	}()

	return r
}

// receiveFirstAudioData は、音声データを 1 つだけ受信するための関数です
func receiveFirstAudioData(r io.ReadCloser) ([]byte, error) {
	for {
		buf := make([]byte, FrameSize)
		n, err := r.Read(buf)
		if err != nil {
			return nil, err
		}

		if n > 0 {
			// データを取得できた場合は終了
			return buf[:n], nil
		}
	}
}

// context が閉じられたときに io.Closer を閉じるヘルパー関数です
func closeOnDone(ctx context.Context, closer io.Closer) {
	go func() {
		// context が閉じられるのを待つ
		<-ctx.Done()
		// io.Closer を閉じる
		closer.Close()
	}()
}
