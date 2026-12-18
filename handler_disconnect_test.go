package suzu

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// blockingBodyForTest は、最初にいくつかの音声を返したあと、CloseBody が呼ばれるまで Read がブロックする io.Reader
//
// クライアントが音声を送ったあとで、接続を切らずにボディだけを終える状態を再現する。
// io.ReadCloser の Close を実装しないのは、net/http がリクエストボディを閉じたときに
// Read がエラーにならないようにするためである。切断はテストから CloseBody で起こす。
type blockingBodyForTest struct {
	// packets は最初に返す音声の数
	packets int
	// readDone は packets 個を返し終えたときに閉じる
	readDone chan struct{}
	// closed は CloseBody で閉じ、以降の Read をエラーにする
	closed chan struct{}
	mu     sync.Mutex
	sent   int
	once   sync.Once
}

// newBlockingBodyForTest は、最初に packets 個の音声を返す io.Reader を返す
func newBlockingBodyForTest(packets int) *blockingBodyForTest {
	return &blockingBodyForTest{
		packets:  packets,
		readDone: make(chan struct{}),
		closed:   make(chan struct{}),
	}
}

// Read は最初の packets 回だけ音声を返し、以降は CloseBody が呼ばれるまでブロックする
func (b *blockingBodyForTest) Read(p []byte) (int, error) {
	b.mu.Lock()
	sent := b.sent
	if sent < b.packets {
		b.sent++
	}
	b.mu.Unlock()

	if sent < b.packets {
		// TOC とフレームの長さを持つ 1 フレームの Opus パケット
		copy(p, []byte{0xFC, 0xFF, 0xFE})
		if sent == b.packets-1 {
			b.once.Do(func() { close(b.readDone) })
		}
		return 3, nil
	}

	<-b.closed
	return 0, io.ErrClosedPipe
}

// CloseBody は以降の Read をエラーにする。複数回呼んでも安全
func (b *blockingBodyForTest) CloseBody() {
	select {
	case <-b.closed:
	default:
		close(b.closed)
	}
}

// TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting は、外部サービスへの接続の
// 応答待ちの間に、リクエストのボディの読み取りがエラーになると、
// ハンドラーが切断を検出して記録し、終了することを確認する
//
// 検出して切断として確定し、 BODY-READ-FAILED が記録されることと、
// Handle が戻ってハンドラーが終了することを確認する。
func TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting(t *testing.T) {
	logs := captureLog(t)

	// 応答を返さない宛先に接続させ、接続の応答待ちで止める
	setAwsEnvForTest(t, startSilentServerForTest(t))

	config := Config{
		ListenAddr: "127.0.0.1",
		AwsRegion:  "us-east-1",
		// 無音パケットを挿入すると、ボディが止まっていても音声が流れてしまうため無効にする
		DisableSilentPacket: true,
	}
	s, err := NewServer(&config, "aws")
	if err != nil {
		t.Fatalf("サーバーの生成に失敗した: %v", err)
	}

	mux := http.NewServeMux()
	handleRoute(mux, http.MethodPost, "/speech", s.createSpeechHandler("aws", nil), false)
	handler := newMainHandler(mux, true)

	// 音声を 1 つ送ったあとに止まるボディを用意する
	body := newBlockingBodyForTest(1)
	t.Cleanup(body.CloseBody)

	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		handler.ServeHTTP(httptest.NewRecorder(), newSpeechRequest(body))
	}()

	// 音声を 1 つ読ませて、 SDK の接続の応答待ちまで進める
	select {
	case <-body.readDone:
	case <-time.After(10 * time.Second):
		t.Fatal("リクエストのボディの音声が読まれなかった")
	}
	if !waitForLogEntry(logs, "Starting Amazon Transcribe stream", 10*time.Second) {
		t.Fatalf("Amazon Transcribe の接続を開始したログが出なかった: %s", logs.String())
	}

	// クライアントの切断を再現するため、ボディの Read をエラーにする
	body.CloseBody()

	// 切断として確定し、記録されることを確認する
	entries := waitForLogEntryFrom(logs, "BODY-READ-FAILED", 10*time.Second)
	if !assert.Len(t, findLogs(entries, "BODY-READ-FAILED"), 1) {
		t.Fatalf("ボディの読み取りのエラーのログが 1 件なかった: %s", logs.String())
	}

	// 切断を検出した後に Handle が戻り、ハンドラーが終了することを確認する
	// 0063 の修正前は、接続の応答待ちで止まった SDK の writeLoop が戻らず、ハンドラーも終了しなかった
	select {
	case <-handlerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("切断を検出した後にハンドラーが戻らなかった")
	}
}

// TestCreateSpeechHandlerIgnoresBodyErrorForNonTargetService は、切断の検出の対象外の
// サービスでは、リクエストのボディの読み取りのエラーで打ち切らないことを確認する
//
// dump と test は、クライアントが音声の送信を終えてボディが終わるのが正常な終わり方である。
func TestCreateSpeechHandlerIgnoresBodyErrorForNonTargetService(t *testing.T) {
	for _, serviceType := range []string{"dump", "test"} {
		t.Run(serviceType, func(t *testing.T) {
			logs := captureLog(t)

			config := Config{
				ListenAddr: "127.0.0.1",
				// 無音パケットを挿入すると、ボディが止まっていても音声が流れてしまうため無効にする
				DisableSilentPacket: true,
			}
			s, err := NewServer(&config, serviceType)
			if err != nil {
				t.Fatalf("サーバーの生成に失敗した: %v", err)
			}

			mux := http.NewServeMux()
			handleRoute(mux, http.MethodPost, "/speech", s.createSpeechHandler(serviceType, nil), false)
			handler := newMainHandler(mux, true)

			body := newBlockingBodyForTest(1)
			t.Cleanup(body.CloseBody)

			handlerDone := make(chan struct{})
			go func() {
				defer close(handlerDone)
				handler.ServeHTTP(httptest.NewRecorder(), newSpeechRequest(body))
			}()

			select {
			case <-body.readDone:
			case <-time.After(10 * time.Second):
				t.Fatal("リクエストのボディの音声が読まれなかった")
			}

			body.CloseBody()

			// 対象外のサービスでは、切断としての記録は残らない
			select {
			case <-handlerDone:
			case <-time.After(10 * time.Second):
				t.Fatal("ボディの読み取りがエラーになったあとも、ハンドラーが戻らなかった")
			}
			assert.Empty(t, findLogs(logEntries(t, logs), "BODY-READ-FAILED"), "切断としての記録")
		})
	}
}

// newSpeechRequest は、テストで使う /speech へのリクエストを返す
// ハンドラーは HTTP/2 のリクエストだけを受け付けるため、プロトコルを HTTP/2.0 にする
func newSpeechRequest(body io.Reader) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/speech", http.NoBody)
	req.Body = io.NopCloser(body)
	req.Header.Set("sora-channel-id", "test-channel-id")
	req.Header.Set("sora-session-id", "test-session-id")
	req.Header.Set("sora-connection-id", "test-connection-id")
	req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
	req.Proto = "HTTP/2.0"
	req.ProtoMajor = 2
	req.ProtoMinor = 0
	return req
}

// waitForLogEntry は、message が一致するログが出力されるまで待ち、出力された場合は true を返す
//
// 他のテストが残した goroutine のログが混ざるため、message で絞り込む。
func waitForLogEntry(logs *logBuffer, message string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if len(findLogs(logEntriesForTest(logs), message)) > 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForLogEntryFrom は、message が一致するログが出力されるまで待ち、その時点までのログを返す
//
// ハンドラーは ServeHTTP が戻った後にアクセスログを書くため、テストが ServeHTTP の戻りを
// 受け取っただけでは、アクセスログがまだ書かれていない場合がある。
func waitForLogEntryFrom(logs *logBuffer, message string, timeout time.Duration) []map[string]any {
	deadline := time.Now().Add(timeout)
	for {
		entries := logEntriesForTest(logs)
		if len(findLogs(entries, message)) > 0 {
			return entries
		}
		if time.Now().After(deadline) {
			return entries
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// logEntriesForTest は、出力済みのログを JSON として解釈する。書き込みの途中の行は飛ばす
func logEntriesForTest(logs *logBuffer) []map[string]any {
	var entries []map[string]any
	for line := range strings.SplitSeq(logs.String(), "\n") {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		entries = append(entries, entry)
	}
	return entries
}

// startSilentServerForTest は、接続を受け付けてデータを読み続けるが、応答を返さない宛先を起動し、その URL を返す
//
// 外部サービスへの接続の応答待ちで止まる状態を再現するために使う。
func startSilentServerForTest(t *testing.T) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("待ち受けに失敗した: %v", err)
	}

	stop := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		ln.Close()
	})

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			// 接続を保持し、応答は返さない
			go func() {
				defer conn.Close()
				<-stop
			}()
		}
	}()

	return "http://" + ln.Addr().String()
}

// setAwsEnvForTest は、AWS SDK がローカルの宛先へリクエストを送れるように環境変数を設定する
// 認証情報はローカルの宛先に送るための仮の値である
func setAwsEnvForTest(t *testing.T, endpoint string) {
	t.Helper()

	t.Setenv("AWS_ENDPOINT_URL_TRANSCRIBE_STREAMING", endpoint)
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access-key-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-access-key")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
}

// TestCreateSpeechHandlerTreatsEOFAsNormalEnd は、クライアントが音声を送らずに
// ボディを終えた場合に、切断として扱わず既存どおり 200 で終わることを確認する
//
// io.EOF は音声の送信の正常な終わりであり、切断ではない。Handle が io.EOF を返せば、
// 既存のリリース版と同じく 200 で終わる。切断として確定して打ち切ると、この経路の
// 結果が実行順で変わってしまう。
func TestCreateSpeechHandlerTreatsEOFAsNormalEnd(t *testing.T) {
	// 送信先は AWS のエンドポイントに到達させないため、応答を返さないローカルの宛先にする
	setAwsEnvForTest(t, startSilentServerForTest(t))

	config := Config{
		ListenAddr:          "127.0.0.1",
		AwsRegion:           "us-east-1",
		DisableSilentPacket: true,
	}
	s, err := NewServer(&config, "aws")
	if err != nil {
		t.Fatalf("サーバーの生成に失敗した: %v", err)
	}

	mux := http.NewServeMux()
	handleRoute(mux, http.MethodPost, "/speech", s.createSpeechHandler("aws", nil), false)
	handler := newMainHandler(mux, true)

	// 音声を 1 つも送らずに、すぐボディを終える
	req := httptest.NewRequest(http.MethodPost, "/speech", http.NoBody)
	req.Header.Set("sora-channel-id", "test-channel-id")
	req.Header.Set("sora-session-id", "test-session-id")
	req.Header.Set("sora-connection-id", "test-connection-id")
	req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
	req.Proto = "HTTP/2.0"
	req.ProtoMajor = 2
	req.ProtoMinor = 0
	recorder := httptest.NewRecorder()

	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		handler.ServeHTTP(recorder, req)
	}()

	// 空のボディでは、 SDK に到達する前に opus2ogg が io.EOF で閉じるため、ハンドラーは戻る
	select {
	case <-handlerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("音声を送らずにボディを終えたのに、ハンドラーが戻らなかった")
	}

	// 既存のリリース版と同じく、EOF は 200 で終わる
	assert.Equal(t, http.StatusOK, recorder.Code, "ステータスコード")
}

// TestAmazonTranscribeV2StartReturnsOnContextCancel は、接続の応答待ちで止まっている
// AmazonTranscribeV2.Start に ctx の終了を伝えると、 aws_http_response_header_timeout_ms の
// 設定に関わらず 10 秒以内にエラーを返して戻ることを確認する
func TestAmazonTranscribeV2StartReturnsOnContextCancel(t *testing.T) {
	for _, tc := range []struct {
		name            string
		headerTimeoutMs int
	}{
		{"aws_http_response_header_timeout_ms が 0 (無制限) の場合", 0},
		{"aws_http_response_header_timeout_ms が 60000 の場合", 60000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)

			// 応答を返さない宛先に接続させ、接続の応答待ちで止める
			setAwsEnvForTest(t, startSilentServerForTest(t))

			config := Config{
				ListenAddr:                     "127.0.0.1",
				AwsRegion:                      "us-east-1",
				DisableSilentPacket:            true,
				AwsHTTPResponseHeaderTimeoutMs: tc.headerTimeoutMs,
			}
			header := soraHeader{
				SoraChannelID:    "test-channel-id",
				SoraSessionID:    "test-session-id",
				SoraConnectionID: "test-connection-id",
			}
			at := NewAmazonTranscribeV2(config, "ja-JP", 48000, 1)

			// opus2ogg で作った io.ReadCloser を Start に渡し、音声を 1 つ送らせる
			body := newBlockingBodyForTest(1)
			t.Cleanup(body.CloseBody)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			opusCh, _, _ := newOpusChannel(ctx, config, io.NopCloser(body), newPacketReaderOptions(config))
			reader, release, err := opus2ogg(ctx, opusCh, 48000, 1, nil, header)
			if err != nil {
				t.Fatalf("opus2ogg に失敗した: %v", err)
			}
			defer release()
			defer reader.Close()

			// Start は goroutine で呼ぶ
			done := make(chan error, 1)
			go func() {
				_, err := at.Start(ctx, reader, header)
				done <- err
			}()

			// 音声を 1 つ読ませて、 SDK の接続の応答待ちまで進める
			select {
			case <-body.readDone:
			case <-time.After(10 * time.Second):
				t.Fatal("音声が読まれなかった")
			}
			if !waitForLogEntry(logs, "Starting Amazon Transcribe stream", 10*time.Second) {
				t.Fatalf("Amazon Transcribe の接続を開始したログが出なかった: %s", logs.String())
			}

			// ctx を終了すると、 Start は 10 秒以内にエラーを返して戻る
			cancel()
			select {
			case err := <-done:
				assert.Error(t, err, "ctx の終了で Start はエラーを返す")
			case <-time.After(10 * time.Second):
				t.Fatal("ctx を終了しても Start が戻らなかった")
			}
		})
	}
}
