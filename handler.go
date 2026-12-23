package suzu

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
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

		opusCh, bodyEvent, readDone := newOpusChannel(ctx, *s.config, r.Body, packetReaderOptions)

		// ハンドラーが return するときは、リクエストのボディを読む goroutine が終了するまで待つ
		//
		// net/http の Handler の契約では、ServeHTTP の終了後、または終了と並行して Request.Body を
		// 読むことは正しくない。defer は後から登録したものが先に実行されるため、この defer は
		// 上の defer cancel() より先に実行される。
		// 次の順に実行する。
		//   1. cancel(): opusCh への送信で止まっている読み込みの goroutine を ctx.Done() で終了させる
		//      ボディを閉じるだけでは、送信で止まっている goroutine は終了しない
		//   2. r.Body.Close(): ボディを閉じる。net/http の r.Body の Close は複数回呼んでも安全である
		//      closeOnDone も ctx の終了時に r.Body を閉じるが、どちらが先でも問題ない
		//   3. readDone が閉じるのを待つ: ボディを読む goroutine の終了を待つ
		// 待つのはボディを読む goroutine だけとする。ボディを読むのは readPacket の goroutine だけであり、
		// ResponseWriter を使うのはこのハンドラーの goroutine だけである。
		defer func() {
			cancel()
			if err := r.Body.Close(); err != nil {
				zlog.Error().
					Err(err).
					Str("channel_id", h.SoraChannelID).
					Str("connection_id", h.SoraConnectionID).
					Send()
			}
			<-readDone
		}()

		serviceHandler, err := getServiceHandler(serviceType, *s.config, h.SoraChannelID, h.SoraConnectionID, sampleRate, channelCount, languageCode, onResultFunc)
		if err != nil {
			zlog.Error().
				Err(err).
				Str("channel_id", h.SoraChannelID).
				Str("connection_id", h.SoraConnectionID).
				Send()
			return newHTTPError(http.StatusInternalServerError)
		}
		// AWS のハンドラーに Server が保持する Amazon Transcribe のクライアントを渡す
		s.prepareHandlerConfig(serviceHandler)

		// Ogg ファイルを保存するかどうかを決める前に、ファイル名を検証する
		//
		// sora-session-id と sora-connection-id はクライアントが指定できるため、値にパスの
		// 区切り文字や ".." を含む場合は、 ogg_dir の外にファイルを作成させないよう、
		// ファイルを開く前にエラーにする。検証は保存しないサービスでも同じ基準で行う。
		oggFilePath, err := oggFilePath(s.config.OggDir, h)
		if err != nil {
			zlog.Error().
				Err(err).
				Str("channel_id", h.SoraChannelID).
				Str("connection_id", h.SoraConnectionID).
				Send()
			return newHTTPError(http.StatusInternalServerError)
		}

		// 保存した音声を失わないよう、 Ogg ファイルはリクエストの中で 1 回だけ開く
		//
		// 外部サービスへの接続し直し (リトライ) では Handle が繰り返し呼ばれ、
		// 同じ ID でのリクエストのやり直しでも同じファイル名になる。ファイルを試行の
		// ループの外で 1 回だけ開き、試行をまたいで同じファイルを使い続ける。
		// openOggFile は既存のファイルを切り詰めず、同じファイル名の処理を排他している。
		//
		// test と dump では、何も書かれていない空のファイルが ogg_dir に残るため開かない。
		// 開くかどうかは isOggFileOutputTarget で判定する。
		var oggFile *os.File
		// 最後に試行した書き込みの goroutine の終了を待つ関数
		//
		// Handle が返した release をここに記録し、ファイルを閉じる前と、次の試行を
		// 始める前に呼ぶ。 release は、書き込みの goroutine が EOS のページの書き直しを
		// 終えるまで待つ。 release は 1 回しか処理しないため、何度呼んでもよい。
		var waitWriterDone func()
		if s.config.EnableOggFileOutput && isOggFileOutputTarget(serviceType) {
			var closeOggFile func()
			oggFile, closeOggFile, err = openOggFile(oggFilePath)
			if err != nil {
				zlog.Error().
					Err(err).
					Str("channel_id", h.SoraChannelID).
					Str("connection_id", h.SoraConnectionID).
					Send()
				return newHTTPError(http.StatusInternalServerError)
			}

			// Ogg ファイルは、リクエストの終了時に必ず閉じ、同じファイル名の排他を解く
			//
			// defer は後から登録したものが先に実行される。この defer は、 ctx を cancel する
			// 上の defer や、ボディの読み込みの終了を待つ上の defer より後に登録しているため、
			// それらより先に実行される。
			//
			// ファイルを閉じる前に waitWriterDone を呼び、書き込みの goroutine が EOS の
			// ページの書き直しを終えるまで待つ。待ちとファイルの Close をこの 1 つの defer で
			// 行うため、試行の closure の defer の実行順に頼らず、書き込みが終わってから
			// ファイルを閉じる。ここでの Close は、音声を 1 ページも書かなかった場合
			// (試行が 1 回も行われなかった場合など) も含めて必ず行う。
			defer func() {
				if waitWriterDone != nil {
					waitWriterDone()
				}
				closeOggFile()
			}()
		}

		// リクエストのボディの読み取りのエラーを、Handle の戻りを待たずに切断として扱う
		// Handle が外部サービスへの接続待ちで止まっている間は、読み取りのエラーが oggReader の
		// 内側に閉じていて Handle に届かないため、ここで検出したら cancel して Handle を打ち切る
		//
		// 外部サービスへ音声を送るサービスだけを対象にする。dump は受信した音声をダンプして
		// 同じ内容を結果として返すサービスであり、クライアントが音声の送信を終えてボディが
		// 終わるのが正常な終わり方である。この場合に打ち切ると、結果を返せなくなる。
		// クライアントの切断を検出する。Handle の戻りを待たずに検出するため、
		// 通知の読み手を別の goroutine で起動する。
		//
		// 通知は 1 回だけの値として受け取るため、readPacket 側が送信で止まることはない。
		dc := &disconnect{}
		if isDisconnectDetectTarget(serviceType) {
			go func() {
				// 切断として扱うのは、音声の送信の途中で接続が切れた場合だけとする
				//
				// io.EOF は、クライアントが音声の送信を終えたこと (ボディの終わり) であり、
				// 切断ではない。既存のリリース版と同じく、EOF は Handle の戻り値の分類に任せ、
				// 200 で終わる経路を変えない。
				//
				// 通知を受け取る前に ctx が終わった場合も、切断ではないため確定させない。
				determine := func(err error) bool {
					if errors.Is(err, io.EOF) {
						return false
					}
					dc.determine(err)
					return true
				}

				// ctx の終了を先に見ると、切断の通知と Handle の即時のエラーが
				// 同時に起きたときに、どちらを結果にするかが実行順で変わる
				// 通知が来ていれば、ctx が終わっていても切断として確定する
				select {
				case err := <-bodyEvent.events():
					if !determine(err) {
						return
					}
					// 確定を記録してから cancel する。Handle がキャンセル由来の
					// エラーを返す時点で、切断の原因が確定している状態にする
					logBodyReadError(err, h)
					cancel()
					return
				default:
				}

				select {
				case <-ctx.Done():
					return
				case err := <-bodyEvent.events():
					if !determine(err) {
						return
					}
					logBodyReadError(err, h)
					cancel()
				}
			}()
		}

		// サーバへの接続・結果の送信処理
		// サーバへの再接続が期待できる限りは、再接続を試みる
		for {
			// 1 回の試行を実行する
			//
			// 試行が終わった時点 (リトライする場合と、リクエストの終了時) に、 Handle が返した
			// release を呼び、音声を書き込む goroutine が EOS のページの書き直しを終えるまで待つ。
			// 次の試行が同じファイルに書き始める前に、ファイルの末尾を確定させる必要がある。
			//
			// 戻り値が true の場合は、同じリクエストの中で接続し直して試行を繰り返す。
			// false の場合は、戻り値の error を createSpeechHandler の戻り値として返す。
			retry, resultErr := func() (bool, error) {
				zlog.Info().
					Str("channel_id", h.SoraChannelID).
					Str("connection_id", h.SoraConnectionID).
					Int("retry_count", serviceHandler.GetRetryCount()).
					Msg("NEW-REQUEST")

				// リトライ時にこれ以降の処理のみを cancel する
				serviceHandlerCtx, cancelServiceHandler := context.WithCancel(ctx)
				defer cancelServiceHandler()

				// Ogg ファイルは試行ごとには開き直さず、同じファイルを使い続ける
				reader, release, err := serviceHandler.Handle(serviceHandlerCtx, opusCh, oggFile, h)
				if release != nil {
					// この試行の書き込みの goroutine の終了を待つ関数を記録する
					// リトライの前とファイルを閉じる前に、この関数で待つ
					waitWriterDone = release
				}
				if reader != nil {
					defer reader.Close()
				}
				if err != nil {
					// クライアントの切断が確定している場合は、Handle の戻り値ではなく切断として終了する
					//
					// 切断で cancel した場合、Handle が返すエラーはキャンセル由来に変わるため、
					// そのまま分類すると実行順で結果がぶれる。また、クライアントはすでに接続を
					// 切っているため、応答を返す先も、外部サービスへ再接続して送る音声もない。
					//
					// io.EOF は音声の送信の正常な終わりであり、切断ではないため対象外とする
					// この場合の Handle の戻り値は、これまでどおり分類する
					// EOF は確定させないため、ここでの確認は保険として残す
					if disconnected, cause := dc.result(); disconnected && !errors.Is(cause, io.EOF) {
						zlog.Debug().
							Err(cause).
							Str("channel_id", h.SoraChannelID).
							Str("connection_id", h.SoraConnectionID).
							Msg("CLIENT-DISCONNECTED")
						w.WriteHeader(http.StatusOK)
						return false, nil
					}

					// EOF の場合は、クライアントとの接続が切れたため終了
					if errors.Is(err, io.EOF) {
						w.WriteHeader(http.StatusOK)
						return false, nil
					}

					// StopAudioStreaming API を実行せずに接続が切れた場合など
					if errors.Is(err, context.Canceled) {
						w.WriteHeader(http.StatusOK)
						return false, nil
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
									return true, nil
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
									return false, fmt.Errorf("%s", "retry interrupted")
								}
							}
						}
						// SuzuError の場合はその Status Code を返す
						statusCode := err.Code
						// Status Code として不正な値が設定されている場合は 500 にする
						// 許容する範囲は 200 から 999 とする
						// 1xx は最終レスポンスのステータスコードにならないため許容しない (createSpeechHandler は HTTP/2 のみを受け付ける)
						if statusCode < 200 || statusCode > 999 {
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
						return false, nil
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
							return false, err
						}

						// 切断前にクライアントに type: error のエラーメッセージを返す
						if _, err := w.Write(errMessage); err != nil {
							zlog.Error().
								Err(err).
								Str("channel_id", h.SoraChannelID).
								Str("connection_id", h.SoraConnectionID).
								Send()
							return false, err
						}
						flushResponse(w, h)
					}

					// SuzuError 以外の場合は、原因をアクセスログの error に残すためにエラーをそのまま返す
					// ヘッダー未送信ならアダプターが 500 に変換する
					// SuzuConfError の場合と、外部サービスとの接続成功後に切断されて再接続した場合はヘッダーを送信済みのため、200 のまま終了する
					return false, err
				}
				// 外部サービスへの接続成功後にヘッダを送信する
				flushResponse(w, h)

				for {
					buf := make([]byte, FrameSize)
					n, err := reader.Read(buf)
					if err != nil {
						if errors.Is(err, io.EOF) {
							w.WriteHeader(http.StatusOK)
							return false, nil
						} else if strings.Contains(err.Error(), "client disconnected") {
							// http.http2errClientDisconnected を使用したエラーの場合は、クライアントから切断されたため終了
							// TODO: エラーレベルを見直す
							zlog.Error().
								Err(err).
								Str("channel_id", h.SoraChannelID).
								Str("connection_id", h.SoraConnectionID).
								Send()
							return false, err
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
									return false, err
								}

								if _, err := w.Write(errMessage); err != nil {
									zlog.Error().
										Err(err).
										Str("channel_id", h.SoraChannelID).
										Str("connection_id", h.SoraConnectionID).
										Send()
									return false, err
								}
								flushResponse(w, h)
								return false, ErrServerDisconnected
							}

							if s.config.MaxRetry > serviceHandler.GetRetryCount() {
								// サーバから切断されたが再度接続できる可能性があるため、接続を試みる

								serviceHandler.UpdateRetryCount()

								// TODO: 必要な場合は連続のリトライを避けるために少し待つ処理を追加する
								reader.Close()
								cancelServiceHandler()
								return true, nil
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
									return false, err
								}

								if _, err := w.Write(errMessage); err != nil {
									zlog.Error().
										Err(err).
										Str("channel_id", h.SoraChannelID).
										Str("connection_id", h.SoraConnectionID).
										Send()
									return false, err
								}
								flushResponse(w, h)

								// max_retry を超えた場合は終了
								w.WriteHeader(http.StatusOK)
								return false, nil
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
								return false, err
							}

							if _, err := w.Write(errMessage); err != nil {
								zlog.Error().
									Err(err).
									Str("channel_id", h.SoraChannelID).
									Str("connection_id", h.SoraConnectionID).
									Send()
								return false, err
							}
							flushResponse(w, h)

							return false, orgErr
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
							return false, err
						}
						flushResponse(w, h)
					}
				}
			}()

			// この試行の書き込みの goroutine が EOS のページの書き直しを終えるまで待つ
			//
			// リトライする場合は、次の試行が同じファイルに書き始める前に待つ。
			// リクエストの終わりには、この後にファイルを閉じるため、閉じる前に待つ。
			if waitWriterDone != nil {
				waitWriterDone()
			}

			if retry {
				// 同じリクエストの中で接続し直して、次の試行の音声を同じファイルに書き続ける
				continue
			}
			return resultErr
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

// errInvalidOggPage は、 EOS に書き直すページが、記録したページと一致しないときのエラー
//
// ページが書かれている途中であるか、記録した位置が別のページを指している。
// そのまま書き直すと、ファイルにあるページを壊す。
var errInvalidOggPage = errors.New("ogg page to write the end of stream does not match the page on the file")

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

// isOggFileOutputTarget は、音声を Ogg に変換してファイルに保存するサービスかを返す
//
// test と dump は音声を Ogg に変換しないため対象外とする。
// awsv2 は aws と同じ Amazon Transcribe のハンドラーに登録されているため対象に含める。
// isDisconnectDetectTarget とは別の判定であり、対象の集合も異なる。
func isOggFileOutputTarget(serviceType string) bool {
	switch serviceType {
	case "aws", "awsv2", "gcp":
		return true
	default:
		return false
	}
}

// openOggFile は、音声を保存する Ogg ファイルを開く
//
// ファイルを開くのはこの関数だけで、 opus2ogg は受け取ったファイルに書くだけである。
// ファイルを閉じるのは、この関数が返す 2 つ目の戻り値の関数である
// (createSpeechHandler の defer が呼ぶ)。
//
// 接続し直しで同じファイル名になった場合もそれまでの音声を残すため、既存のファイルは
// 切り詰めずに末尾へ追記する。 os.Create は既存のファイルを長さ 0 に切り詰めるため使わない。
// O_APPEND を付けないのは、 writeEndOfStreamPage が最後のページを WriteAt で EOS に
// 書き直すためである。 O_APPEND を付けて開いたファイルへの WriteAt は、末尾へ追記せず
// エラー ("os: invalid use of WriteAt on file opened with O_APPEND") を返す。
//
// 書き込みと読み出しの両方を許可するのは、 writeEndOfStreamPage が最後のページを ReadAt で
// 読み、ページの値を作り直して WriteAt で書き直すためである。 O_WRONLY で開くと読み出しが
// EBADF になり、音声を 1 つ以上保存したセッションの終了時に EOS を書けない。
//
// 新しく作るファイルの権限は、利用者が決めた ogg_dir の下に、デバッグ用の音声を
// 保存するファイルとして、所有者以外が書き換えられない 0644 にする。
//
// 同じファイル名のリクエストが重なると、別々に開いたファイルに互いのページが
// 書き込まれ、ページが混ざる。そのため、ファイルを開く前に同じファイル名の処理を
// 排他する。戻り値の release は、ファイルを閉じて排他を解く。呼び出し元は、
// そのリクエストの終了時に 1 回だけ呼ぶ。
func openOggFile(oggFilePath string) (*os.File, func(), error) {
	release := lockOggFile(oggFilePath)

	f, err := os.OpenFile(oggFilePath, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		release()
		return nil, nil, err
	}

	// 既存のファイルの末尾に追記する位置へ移動する
	//
	// 開いた直後の書き込みの位置は先頭のため、既存の音声を上書きしないよう末尾へ移動する。
	// 通常は失敗しないが、失敗した場合に開いたファイルを残さないよう、閉じてからエラーを返す。
	// 失敗した場合も、排他を解く。
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		// 開いたファイルの後始末と、シークのエラーの両方を残す
		if cerr := f.Close(); cerr != nil {
			release()
			return nil, nil, fmt.Errorf("failed to seek to the end of the file: %w (close: %v)", err, cerr)
		}
		release()
		return nil, nil, err
	}

	var closeOnce sync.Once
	closeFile := func() {
		closeOnce.Do(func() {
			// この fd を閉じるのはここだけなので、 os.ErrClosed は返らない
			if err := f.Close(); err != nil {
				zlog.Error().
					Err(err).
					Str("ogg_file", oggFilePath).
					Send()
			}
			release()
		})
	}

	return f, closeFile, nil
}

// oggFileLocks は、同じファイル名の処理を排他するためのロック
//
// キーはファイルのパスである。ロックは使っているリクエストがなくなり次第、
// 取り除く。複数の Server で同じ ogg_dir を指す場合も、この 1 つの表で排他する。
var oggFileLocks = struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}{locks: map[string]chan struct{}{}}

// lockOggFile は、同じファイル名の処理を排他し、排他を解く関数を返す
//
// 排他しているリクエストが終わるまで待つ。ファイル名のパスごとに排他するため、
// 別のファイル名のリクエストは待たされない。
// 戻り値の関数は複数回呼んでも安全である。
func lockOggFile(oggFilePath string) func() {
	lock := make(chan struct{})

	// 既に同じファイル名のロックがある場合は、そのロックが解かれるまで待つ
	oggFileLocks.mu.Lock()
	for {
		existing, ok := oggFileLocks.locks[oggFilePath]
		if !ok {
			oggFileLocks.locks[oggFilePath] = lock
			oggFileLocks.mu.Unlock()
			break
		}
		// ロックが外れるのを待つ
		oggFileLocks.mu.Unlock()
		<-existing
		oggFileLocks.mu.Lock()
	}

	// ロックを解除する
	//
	// 解除する前に、同じファイル名の待っているリクエストを起こすため、チャネルを閉じる。
	// チャネルを閉じた後に、次のリクエストが同じファイル名のロックを取れるようにする。
	var once sync.Once
	return func() {
		once.Do(func() {
			oggFileLocks.mu.Lock()
			delete(oggFileLocks.locks, oggFilePath)
			close(lock)
			oggFileLocks.mu.Unlock()
		})
	}
}

// opus2ogg は、受信した音声を Ogg に変換して返す
//
// oggFile が nil でない場合は、変換した Ogg を oggFile にも書く。
// oggFile は createSpeechHandler が開いたものをそのまま受け取り、ここでは閉じない。
//
// 戻り値の release は、この関数が作った io.Pipe の書き手を閉じ、音声を書き込む goroutine が
// 終わるまで待つ。書き込みの goroutine は、終わるときに OggWriter.Close から設定した処理を
// 呼び、 writeEndOfStreamPage が最後のページを EOS に書き直して、ファイルの末尾を確定させる。
// これが終わる前に次の試行が同じファイルに書き始めると、後の試行のページが書きかけのまま
// 残る。そのため、呼び出し元は次の試行を始める前に release を呼んで待つ。
//
// OggWriter にファイルを渡さない (fd を設定しない)。 OggWriter.Close には、最後のページを
// EOS に書き直す writeEndOfStreamPage を呼ぶ処理を渡す。ファイルの読み書きは
// writeEndOfStreamPage が行う。
func opus2ogg(ctx context.Context, opusCh chan opus, sampleRate uint32, channelCount uint16, oggFile *os.File, header soraHeader) (io.ReadCloser, func(), error) {
	oggReader, oggWriter := io.Pipe()

	// コンテキストが閉じられたときに oggWriter を閉じる
	closeOnDone(ctx, oggWriter)

	// 音声を書き込む goroutine が、 EOS のページの書き直しまで終えたときに閉じる
	writerDone := make(chan struct{})

	// release を呼んだときに閉じる。書き込みの goroutine が opusCh の受信で止まっている
	// 場合も、この閉じるのを待つことで止められる
	released := make(chan struct{})

	// この pipe の書き手を、1 回だけ閉じ、書き込みの goroutine の終了を待つ
	//
	// 書き込みの goroutine は、音声の受信と pipe への書き込みのどちらかで止まっている場合がある。
	// そのため、読み手も閉じ、 released を閉じて書き込みの goroutine に終了を伝える。
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(released)
			// 書き手を閉じただけでは、音声を書き込む goroutine は EOS の書き直しを終えていない
			// 場合がある。ファイルの末尾が確定するまで待つ
			oggWriter.CloseWithError(io.EOF)
			oggReader.Close()
			<-writerDone
		})
	}

	// ページの書き込み先
	//
	// ファイルと pipe の両方に書く。ファイルへの書き込みが成功した後に pipe への書き込みが
	// 失敗した場合、ファイルにはページが丸ごと残っている。この場合に書き込みを失敗として
	// OggWriter に伝えると、最後のページの記録が取り消され、 EOS のページが書かれないまま
	// ファイルにページが残る。次の試行のページは、 EOS の無いページの後ろに続くことになる。
	// そのため、ファイルへの書き込みが成功していれば、 pipe への書き込みが失敗しても
	// OggWriter には成功として伝え、 pipe の失敗は書き込みの goroutine に別に伝える。
	var pageWriter io.Writer
	var pipeWriteFailed error
	if oggFile != nil {
		pageWriter = &oggPageWriter{file: oggFile, pipe: oggWriter, pipeErr: &pipeWriteFailed}
	} else {
		pageWriter = oggWriter
	}

	// 最後のページを EOS に書き直す処理
	//
	// ファイルは試行をまたいで使い続けるため、 OggWriter にファイルを渡さず (fd を設定せず)、
	// 書き直すページの値もこの関数側で記録する。 oggFile が nil でない場合は、 OggWriter.Close に
	// writeEndOfStreamPage を呼ぶ処理を渡す。ファイルの読み書きは writeEndOfStreamPage が行う。
	var lastPage *oggPage
	var writeEndOfStream func() error
	if oggFile != nil {
		lastPage = &oggPage{}
		writeEndOfStream = func() error {
			return writeEndOfStreamPage(oggFile, *lastPage)
		}
	}

	go func() {
		defer close(writerDone)
		o, err := NewWithoutHeader(pageWriter, sampleRate, channelCount)
		if err != nil {
			oggWriter.CloseWithError(err)
			return
		}
		// この試行の EOS の書き直しを任せる
		//
		// この関数は OggWriter に fd を設定しない。 writeEndOfStream を設定した場合は、
		// OggWriter.Close がこの処理を呼んで戻る (fd も stream も触れない)。
		// oggFile が nil のときは writeEndOfStream が nil であり、その場合は書き込み先の
		// pipe の書き手 (io.Closer) を閉じて戻る。最後のページを EOS に書き直すために、
		// Close を呼ぶ前にここで設定しておく。
		o.writeEndOfStream = writeEndOfStream
		defer func() {
			// 最後に書き込みに成功したページを記録しておく
			//
			// 書き込みの位置は、このファイルにページを書いた後の位置になる
			if lastPage != nil {
				offset, err := oggFile.Seek(0, io.SeekCurrent)
				if err != nil {
					// 記録できない場合は、 EOS のページを書き直せない
					// エラーを捨てると、 EOS のページが書かれなかったことに気づけないため記録する
					zlog.Error().
						Err(err).
						Str("channel_id", header.SoraChannelID).
						Str("connection_id", header.SoraConnectionID).
						Send()
				} else {
					*lastPage = oggPage{
						written:     o.lastPageWritten,
						fileOffset:  offset,
						payloadSize: o.lastPayloadSize,
						index:       o.lastPageIndex,
						granulePos:  o.lastGranulePos,
						headerType:  o.lastHeaderType,
						serial:      o.serial,
					}
				}
			}
			// OggWriter.Close は、設定された書き直しの処理 (writeEndOfStreamPage) を呼ぶ
			// エラーを捨てると、ファイルの書き込みに失敗したことに気づけないため記録する
			// ファイルを閉じるのは createSpeechHandler の defer である
			if err := o.Close(); err != nil {
				zlog.Error().
					Err(err).
					Str("channel_id", header.SoraChannelID).
					Str("connection_id", header.SoraConnectionID).
					Send()
			}
		}()

		// 最初の音声データの受信時に、Ogg ヘッダを書き込み、その後に音声データを書き込む
		select {
		case <-released:
			oggWriter.CloseWithError(io.EOF)
			return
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
			if pipeWriteFailed != nil {
				oggWriter.CloseWithError(pipeWriteFailed)
				return
			}

			if err := o.Write(&opusPacket); err != nil {
				oggWriter.CloseWithError(err)
				return
			}
			if pipeWriteFailed != nil {
				oggWriter.CloseWithError(pipeWriteFailed)
				return
			}
		}

		// 以降は受信した音声データを書き込む
		for {
			select {
			case <-released:
				oggWriter.CloseWithError(io.EOF)
				return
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
				if pipeWriteFailed != nil {
					oggWriter.CloseWithError(pipeWriteFailed)
					return
				}
			}
		}
	}()

	return oggReader, release, nil
}

// oggPageWriter は、ファイルと pipe の両方にページを書く writer
//
// ファイルへの書き込みが成功した後に pipe への書き込みが失敗した場合、ファイルには
// ページが丸ごと残っている。 OggWriter には成功として伝え、 pipe の失敗は pipeErr に
// 記録する。ファイルへの書き込みが失敗した場合は、そのエラーを OggWriter に伝える。
type oggPageWriter struct {
	file    *os.File
	pipe    io.Writer
	pipeErr *error
}

// Write は、ページをファイルと pipe に順に書き、 OggWriter に返すエラーを決める
func (w *oggPageWriter) Write(p []byte) (int, error) {
	if _, err := w.file.Write(p); err != nil {
		return 0, err
	}

	if _, err := w.pipe.Write(p); err != nil {
		*w.pipeErr = err
	}
	return len(p), nil
}

// opus データを格納する構造体
type opus struct {
	Payload []byte
	Err     error
}

// oggPage は、 OggWriter が最後に書き込みに成功したページの値
//
// 試行ごとの OggWriter はファイルを閉じないため、 EOS のページの書き直しは、
// ファイルを共有しているこのパッケージの関数で行う。そのために必要な値を記録する。
type oggPage struct {
	// written が false の場合は、書き込みに成功したページがなく、 EOS の書き直しをしない
	written bool
	// fileOffset は、ページを書いた直後の位置。次のページはここから書かれる
	fileOffset int64
	// payloadSize は、 createPage に渡したペイロードの長さ。
	// 最後のページが OpusHead や OpusTags の場合は、その長さになる
	payloadSize int
	// index は、試行ごとの OggWriter がページに振る番号
	index uint32
	// granulePos は、音声のページでは previousGranulePosition の値。
	// ID ヘッダーとコメントヘッダーのページでは 0 になる
	granulePos uint64
	// headerType は、ページのヘッダーの種別。 ID ヘッダーは BOS (0x02)、
	// コメントヘッダーと音声のページは 0x00 である
	headerType uint8
	// serial は、その試行のストリームに振るシリアル番号
	serial uint32
}

// writeEndOfStreamPage は、記録したページを EOS を立てて書き直す
//
// 書き込みに成功したページがない場合は、書き直すページが存在しないため何もしない。
// ファイルの記録した位置にあるページが記録したページと一致しない場合は、ページが
// 書かれている途中であるか、記録した位置が別のページを指している。書き直すとファイルを
// 壊すため、エラーを返して何もしない。
//
// この関数は受け取ったファイルを閉じない。閉じるのは createSpeechHandler の defer である。
func writeEndOfStreamPage(f *os.File, page oggPage) error {
	if !page.written {
		return nil
	}

	// ページは、ヘッダー (pageHeaderSize)、セグメントの表、ペイロードで構成される
	// セグメントは最大 255 バイトであり、 createPage と同じ式で数を求める
	segmentCount := page.payloadSize/255 + 1
	pageOffset := page.fileOffset - int64(page.payloadSize+pageHeaderSize+segmentCount)

	header := make([]byte, pageHeaderSize)
	if _, err := f.ReadAt(header, pageOffset); err != nil {
		return err
	}
	if string(header[0:4]) != pageHeaderSignature ||
		header[5] != page.headerType ||
		binary.LittleEndian.Uint64(header[6:]) != page.granulePos ||
		binary.LittleEndian.Uint32(header[14:]) != page.serial ||
		binary.LittleEndian.Uint32(header[18:]) != page.index ||
		int(header[26]) != segmentCount {
		return errInvalidOggPage
	}

	payload := make([]byte, page.payloadSize)
	if _, err := f.ReadAt(payload, pageOffset+int64(pageHeaderSize+segmentCount)); err != nil {
		return err
	}

	// ページの値は、ファイルに書かれているページの値と一致させる必要がある
	// ヘッダーの種別に EOS を足すため、 BOS のページは BOS を残す
	headerType := page.headerType | pageHeaderTypeEndOfStream
	data := createEndOfStreamPage(payload, headerType, page.granulePos, page.index, page.serial)

	// 書き直しはページの位置に対して行う
	if _, err := f.WriteAt(data, pageOffset); err != nil {
		return err
	}

	// 次の試行が続きのページを書けるよう、書き込みの位置をページの末尾へ戻す
	_, err := f.Seek(page.fileOffset, io.SeekStart)
	return err
}

// isDisconnectDetectTarget は、クライアントの切断を検出するサービスかを返す
//
// 外部サービスへ音声を送るサービスだけを対象とする。dump と test は、受信した音声を
// 結果として返すサービスであり、クライアントが音声の送信を終えてボディが終わるのが
// 正常な終わり方である。切断として打ち切ると、結果を返せなくなる。
func isDisconnectDetectTarget(serviceType string) bool {
	return serviceType == "aws" || serviceType == "gcp"
}

// disconnect は、クライアントの切断の検出結果を 1 回だけ確定させる
//
// 検出した原因を確定してから ctx を cancel するために使う。確定は cancel() より先に行うため、
// Handle がキャンセル由来のエラーを返した時点では、必ず determine 済みである。
// これにより、Handle の戻り値がキャンセル由来かどうかで結果がぶれない。
type disconnect struct {
	mu   sync.Mutex
	err  error
	done bool
}

// determine は最初に確定した原因だけを残す。複数回呼んでも安全
func (d *disconnect) determine(err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.done {
		return
	}
	d.err = err
	d.done = true
}

// result は確定したかと、確定した原因を返す
func (d *disconnect) result() (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.done, d.err
}

// logBodyReadError は、リクエストのボディの読み取りのエラーで切断を検出したことを記録する
//
// debug ではなく info で残すのは、切断はリクエストの失敗として扱うためである
// アクセスログだけでは、読み取りのエラーで打ち切ったことが分からない
func logBodyReadError(err error, h soraHeader) {
	zlog.Info().
		Err(err).
		Str("channel_id", h.SoraChannelID).
		Str("connection_id", h.SoraConnectionID).
		Msg("BODY-READ-FAILED")
}

// bodyReadEvent は、リクエストのボディの Read が返したエラーの通知
//
// channel ではなく、1 回だけ書き込める通知を使う。読み手がいない状態でも書き込みで
// 止まることはなく、読み手は通知された後に取り出せる。
// channel を使うと、読み手がいないまま送信側が止まる (または送信を諦める) ことになり、
// opusCh の読み手が止まっている状態で切断を検出できなくなる。
type bodyReadEvent struct {
	once sync.Once
	ch   chan error
}

// newBodyReadEvent は、通知を受け取る *bodyReadEvent を返す
func newBodyReadEvent() *bodyReadEvent {
	return &bodyReadEvent{ch: make(chan error, 1)}
}

// notify は最初の 1 回だけエラーを通知する。読み手がいなくても止まらない
func (e *bodyReadEvent) notify(err error) {
	e.once.Do(func() { e.ch <- err })
}

// events は通知を受け取る channel を返す
func (e *bodyReadEvent) events() <-chan error {
	return e.ch
}

// 受信した Payload を読み込み、オプション関数に従った opus データを受け取る channel を返す
//
// あわせて、リクエストのボディの読み取りのエラーを通知する *bodyReadEvent を返す
// 呼び出し元は、外部サービスへの接続待ちで Handle が止まっている間も、events() で切断を検出できる
// newOpusChannel は、受信した Payload の channel と、リクエストのボディの読み込みの後始末に使う値を返す
//
// bodyEvent はボディの Read が返したエラーを通知し、readDone はボディを読む goroutine が
// 終了したときに閉じる。ハンドラーは readDone が閉じるのを待ってから return する
func newOpusChannel(ctx context.Context, c Config, r io.ReadCloser, fs []packetReaderOption) (chan opus, *bodyReadEvent, <-chan struct{}) {
	// 受信した Payload を読み込み、読み込んだデータを受け取る channel を返す
	// 通知先はオプション関数の連鎖の外側で返し、packetReaderOption のシグネチャは変えない
	packetCh, bodyEvent, readDone := readPacket(ctx, r)
	opusCh := packetCh

	// 読み込み時の追加処理を順番に適用する
	for _, f := range fs {
		opusCh = f(ctx, c, opusCh)
	}

	return opusCh, bodyEvent, readDone
}

// 受信した Payload を読み込み、読み込んだデータを受け取る channel を返す
//
// あわせて、リクエストのボディの Read が返したエラーを通知する *bodyReadEvent と、
// 読み込みの goroutine が終了したときに閉じる channel を返す
// PAYLOAD-TOO-LARGE のようにオプション関数が作るエラーは切断ではないため通知しない
//
// 読み込みの終了を呼び出し元が待てるようにするのは、net/http の Handler の契約を守るためである
// ServeHTTP の終了後、または終了と並行して Request.Body を読むことは正しくない
// ハンドラーは、この channel が閉じるのを待ってから return する
func readPacket(ctx context.Context, opusReader io.ReadCloser) (chan opus, *bodyReadEvent, <-chan struct{}) {
	ch := make(chan opus)
	bodyEvent := newBodyReadEvent()
	// 読み込みの goroutine が終了したときに閉じる
	readDone := make(chan struct{})

	// コンテキストが閉じられたときに opusReader を閉じる
	closeOnDone(ctx, opusReader)

	go func() {
		defer close(readDone)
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
				// ch の読み手がいてもいなくても止まらないよう、送信ではなく記録する
				// Handle は oggReader を通して読み取りのエラーを受け取るため、記録しても
				// 既存の読み取りのエラーの伝わり方は変わらない
				bodyEvent.notify(err)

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

	return ch, bodyEvent, readDone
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
