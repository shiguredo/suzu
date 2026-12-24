package suzu

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/transcribestreaming"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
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
		t.Fatalf("Amazon Transcribe の接続を開始したログが出なかった : %s", logs.String())
	}

	// クライアントの切断を再現するため、ボディの Read をエラーにする
	body.CloseBody()

	// 切断として確定し、記録されることを確認する
	entries := waitForLogEntryFrom(logs, "BODY-READ-FAILED", 10*time.Second)
	if !assert.Len(t, findLogs(entries, "BODY-READ-FAILED"), 1) {
		t.Fatalf("ボディの読み取りのエラーのログが 1 件なかった: %s", logs.String())
	}

	// 切断を検出した後に Handle が戻り、ハンドラーが終了することを確認する
	// 修正前は、接続の応答待ちで止まった SDK の writeLoop が戻らず、ハンドラーも終了しなかった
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

// setAwsEnvForTest は、 AWS SDK の環境変数をテスト用の値に固定する
// endpoint が空でない場合は、ローカルのテスト用の宛先へリクエストを送る
// 認証情報はローカルの宛先に送るための仮の値である
// endpoint が空の場合は、接続先の環境変数に空文字を設定する（ AWS SDK は空文字を未設定として扱う）
// HOME も一時ディレクトリにして、開発者の ~/.aws に依存しないようにする
// AWS_DEFAULTS_MODE も空にして、開発者の環境変数の値に依存しないようにする
func setAwsEnvForTest(t *testing.T, endpoint string) {
	t.Helper()

	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_ENDPOINT_URL_TRANSCRIBE_STREAMING", endpoint)
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access-key-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-access-key")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULTS_MODE", "")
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
		{"aws_http_response_header_timeout_ms が 0（無制限）の場合", 0},
		{"aws_http_response_header_timeout_ms が 60000 の場合", 60000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)

			// 応答を返さない宛先に接続させ、接続の応答待ちで止める
			setAwsEnvForTest(t, startSilentServerForTest(t))

			headerTimeoutMs := tc.headerTimeoutMs
			config := Config{
				ListenAddr:                     "127.0.0.1",
				AwsRegion:                      "us-east-1",
				DisableSilentPacket:            true,
				AwsHTTPResponseHeaderTimeoutMs: &headerTimeoutMs,
			}
			// 本番は NewServer が起動時に作るクライアントを共有する
			// ここでは Start を直接呼ぶため、同じように作ったクライアントを設定する
			client, err := NewAmazonTranscribeClientV2(config)
			if err != nil {
				t.Fatalf("クライアントの生成に失敗した : %v", err)
			}
			header := soraHeader{
				SoraChannelID:    "test-channel-id",
				SoraSessionID:    "test-session-id",
				SoraConnectionID: "test-connection-id",
			}
			at := NewAmazonTranscribeV2(config, "ja-JP", 48000, 1)
			at.awsTranscribeClient = client

			// opus2ogg で作った io.ReadCloser を Start に渡し、音声を 1 つ送らせる
			body := newBlockingBodyForTest(1)
			t.Cleanup(body.CloseBody)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			opusCh, _, _ := newOpusChannel(ctx, config, io.NopCloser(body), newPacketReaderOptions(config))
			reader, release, err := opus2ogg(ctx, opusCh, 48000, 1, nil, header)
			if err != nil {
				t.Fatalf("opus2ogg に失敗した : %v", err)
			}
			defer release()
			defer reader.Close()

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
				t.Fatalf("Amazon Transcribe の接続を開始したログが出なかった : %s", logs.String())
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

// startSilentHTTPSServerForTest は、 HTTPS (HTTP/2) で接続を受け付けるが、応答を返さない宛先を起動する
// httptest.Server の TLS を有効にし、 EnableHTTP2 で ALPN の h2 を使えるようにする
// サーバーの証明書を CA として SSL_CERT_FILE に書き出し、 AWS SDK の HTTP クライアントが証明書を検証できるようにする
//
// 返す channel には、ハンドラーに届いたリクエストのプロトコル (r.Proto) が 1 つだけ送られる
func startSilentHTTPSServerForTest(t *testing.T) (string, <-chan string) {
	t.Helper()

	// ハンドラーに届いたリクエストのプロトコルをテストに知らせる
	protoCh := make(chan string, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case protoCh <- r.Proto:
		default:
		}
		// 応答を返さず、クライアントが接続を切るまで待つ
		<-r.Context().Done()
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	// テスト用のサーバーの証明書を CA として SSL_CERT_FILE に設定する
	// Go 1.27 では、 darwin でも SSL_CERT_FILE が設定されている場合、システムの証明書の代わりにそのファイルをルートとして使う
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatalf("証明書の書き出しに失敗した : %v", err)
	}
	t.Setenv("SSL_CERT_FILE", caFile)

	return srv.URL, protoCh
}

// captureInputStreamWriterForTest は、 Finalize の並びの末尾で、 InitializeStreamWriter が設定した
// イベントストリームの入力パイプの書き手を記録するテスト用のミドルウェア
type captureInputStreamWriterForTest struct {
	// entered は HandleFinalize に入って書き手を記録したときに閉じる
	entered chan struct{}
	// writer は ctx から取得したパイプの書き手
	writer io.WriteCloser
}

// ID は smithy-go のミドルウェアの識別子を返す
func (m *captureInputStreamWriterForTest) ID() string {
	return "SuzuTestCaptureInputStreamWriter"
}

// HandleFinalize は ctx からパイプの書き手を取得して記録し、 next へそのまま渡す
func (m *captureInputStreamWriterForTest) HandleFinalize(
	ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler,
) (middleware.FinalizeOutput, middleware.Metadata, error) {
	// 並びの末尾で実行されるため、 InitializeStreamWriter が ctx に設定した書き手を取得できる
	m.writer = smithyhttp.GetInputStreamWriter(ctx)
	close(m.entered)
	return next.HandleFinalize(ctx, in)
}

// TestAmazonTranscribeV2StartClosesInputStreamWriterOnHTTP2Cancel は、 HTTPS (HTTP/2) で応答を返さない宛先に
// 接続している StartStreamTranscription の ctx を終了すると、イベントストリームの入力パイプの書き手が閉じられ、
// writeRequestBody の body.Read が戻ることを確認する
//
// HTTP/1.1 の経路は TestAmazonTranscribeV2StartReturnsOnContextCancel で確認する
// HTTP/2 の RoundTrip は writeLoopDone を待たずに ctx の終了で戻るため、書き手が閉じられることを直接確認する
func TestAmazonTranscribeV2StartClosesInputStreamWriterOnHTTP2Cancel(t *testing.T) {
	// HTTPS の無言サーバを立て、 AWS SDK の HTTP クライアントの接続先をそこに向ける
	endpoint, protoCh := startSilentHTTPSServerForTest(t)
	setAwsEnvForTest(t, endpoint)

	config := Config{
		ListenAddr:          "127.0.0.1",
		AwsRegion:           "us-east-1",
		DisableSilentPacket: true,
	}
	client, err := NewAmazonTranscribeClientV2(config)
	if err != nil {
		t.Fatalf("クライアントの生成に失敗した : %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Finalize の並びの末尾にテスト用のミドルウェアを追加し、 InitializeStreamWriter が設定した書き手を取得する
	capture := &captureInputStreamWriterForTest{entered: make(chan struct{})}
	apiOption := func(stack *middleware.Stack) error {
		return stack.Finalize.Add(capture, middleware.After)
	}

	at := NewAmazonTranscribeV2(config, "ja-JP", 48000, 1)
	input := NewStartStreamTranscriptionInputV2(at)

	done := make(chan error, 1)
	go func() {
		_, err := client.StartStreamTranscription(ctx, &input, transcribestreaming.WithAPIOptions(apiOption))
		done <- err
	}()

	select {
	case <-capture.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("Finalize ミドルウェアが呼ばれなかった")
	}

	// HTTPS の宛先に HTTP/2 で接続できている
	select {
	case proto := <-protoCh:
		assert.Equal(t, "HTTP/2.0", proto, "リクエストのプロトコル")
	case <-time.After(10 * time.Second):
		t.Fatal("サーバーにリクエストが届かなかった")
	}

	if capture.writer == nil {
		t.Fatal("InitializeStreamWriter が設定したパイプの書き手を取得できなかった")
	}

	// ctx を終了すると、 StartStreamTranscription は 10 秒以内にエラーを返して戻る
	cancel()
	select {
	case err := <-done:
		assert.Error(t, err, "ctx の終了で StartStreamTranscription はエラーを返す")
	case <-time.After(10 * time.Second):
		t.Fatal("ctx を終了しても StartStreamTranscription が戻らなかった")
	}

	// 書き手が閉じられていれば、 writeRequestBody の body.Read は io.EOF で戻る
	// 閉じられていない場合、 io.PipeWriter.Write は読み手に届くか、ブロックする
	writeErr := make(chan error, 1)
	go func() {
		_, err := capture.writer.Write([]byte("after cancel"))
		writeErr <- err
	}()
	select {
	case err := <-writeErr:
		assert.ErrorIs(t, err, io.ErrClosedPipe, "ctx を終了した後に書き手へ書き込むと io.ErrClosedPipe になる")
	case <-time.After(10 * time.Second):
		t.Fatal("書き手が閉じられなかった (Write が戻らなかった)")
	}
}
