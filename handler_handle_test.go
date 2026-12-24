package suzu

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// continuousHandleForTest は、 Handle が成功して reader を返した後も、
// セッションが続く間は音声を読み続けるサービスハンドラー
//
// Handle が成功した時点で release が呼ばれると、音声を送る側が reader を閉じられて止まる。
// そのため、 Handle が戻った後に音声を読めるかどうかで退行を検出できる。
type continuousHandleForTest struct {
	// releaseCount は、 release が呼ばれた回数
	releaseCount *int32
	// handleDone は、 Handle が戻ったことを通知する
	handleDone chan struct{}
	// afterHandleRead は、 Handle が戻った後に音声を読めたときに閉じる
	afterHandleRead chan struct{}
}

// Handle は、音声を受けるたびに結果を 1 つ書き続ける
func (h *continuousHandleForTest) Handle(ctx context.Context, opusCh chan opus, _ *os.File, _ soraHeader) (*io.PipeReader, func(), error) {
	r, w := io.Pipe()
	handleDone := h.handleDone
	close(handleDone)

	go func() {
		first := true
		for {
			select {
			case <-ctx.Done():
				_ = w.Close()
				return
			case _, ok := <-opusCh:
				if !ok {
					_ = w.Close()
					return
				}
				if !first {
					// Handle が戻った後に音声を読めた
					select {
					case <-h.afterHandleRead:
					default:
						close(h.afterHandleRead)
					}
				}
				first = false
				result := NewTestResult("ch_0", "result")
				if err := json.NewEncoder(w).Encode(result); err != nil {
					return
				}
			}
		}
	}()
	return r, func() { atomic.AddInt32(h.releaseCount, 1) }, nil
}

func (h *continuousHandleForTest) UpdateRetryCount() int  { return 0 }
func (h *continuousHandleForTest) GetRetryCount() int     { return 0 }
func (h *continuousHandleForTest) ResetRetryCount() int   { return 0 }
func (h *continuousHandleForTest) IsRetryTarget(any) bool { return false }

// TestCreateSpeechHandlerKeepsStreamingAfterHandleReturns は、 Handle が成功して reader を
// 返した後も、セッションが続く間は音声の読み取りと結果の受信が続くことを確認する
//
// Handle が成功した時点で release (音声を読み続ける側を止める処理) を呼ぶと、
// 送信側の reader が閉じられ、音声が流れなくなる。 release は、試行が終わった時点
// (リトライする場合とリクエストの終了時) にだけ呼ばれる必要がある。
func TestCreateSpeechHandlerKeepsStreamingAfterHandleReturns(t *testing.T) {
	releaseCount := int32(0)
	handleDone := make(chan struct{})
	afterHandleRead := make(chan struct{})
	NewServiceHandlerFuncs.register("test", func(Config, string, string, uint32, uint16, string, any) serviceHandlerInterface {
		return &continuousHandleForTest{
			releaseCount:    &releaseCount,
			handleDone:      handleDone,
			afterHandleRead: afterHandleRead,
		}
	})
	defer NewServiceHandlerFuncs.register("test", NewTestHandler)

	config := Config{
		ListenAddr:          "127.0.0.1",
		DisableSilentPacket: true,
	}
	s, err := NewServer(&config, "test")
	require.NoError(t, err, "サーバーの生成")

	h := s.createSpeechHandler("test", nil)

	// 3 つの音声を順に返すボディ
	body := newMultiPacketBodyForTest(3)
	req := newSpeechRequest(body)
	rec := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = h(rec, req)
	}()

	// Handle が戻るまで待つ
	select {
	case <-handleDone:
	case <-time.After(10 * time.Second):
		t.Fatal("Handle が呼ばれなかった")
	}

	// Handle が戻った時点で、 release はまだ呼ばれていない
	// (セッションは続いているため)
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, int32(0), atomic.LoadInt32(&releaseCount), "Handle 成功時の release の呼び出し回数")

	// Handle が戻った後も音声を読めている
	select {
	case <-afterHandleRead:
	case <-time.After(10 * time.Second):
		t.Fatal("Handle が戻った後に音声を読めなかった")
	}

	// ボディを終わらせてセッションを終える
	body.finish()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ハンドラーが戻らなかった")
	}

	// リクエストの終了時に release が呼ばれる
	assert.Equal(t, int32(1), atomic.LoadInt32(&releaseCount), "リクエスト終了時の release の呼び出し回数")
}

// multiPacketBodyForTest は、決まった数の音声を返したあと、 finish が呼ばれるまで Read がブロックするボディ
type multiPacketBodyForTest struct {
	remaining int
	finished  chan struct{}
	once      atomic.Bool
}

func newMultiPacketBodyForTest(packets int) *multiPacketBodyForTest {
	return &multiPacketBodyForTest{remaining: packets, finished: make(chan struct{})}
}

// Read は残りの音声があれば 1 つ返し、なければ finish が呼ばれるまでブロックする
func (b *multiPacketBodyForTest) Read(p []byte) (int, error) {
	if b.remaining > 0 {
		b.remaining--
		copy(p, []byte{0xFC, 0xFF, 0xFE})
		return 3, nil
	}
	<-b.finished
	return 0, io.EOF
}

// Close は、 net/http がリクエストボディを閉じたときに呼ばれる
func (b *multiPacketBodyForTest) Close() error { return nil }

// finish は、残りの Read を io.EOF で終わらせる
func (b *multiPacketBodyForTest) finish() {
	if b.once.CompareAndSwap(false, true) {
		close(b.finished)
	}
}

// TestAmazonTranscribeV2HandlerHandleReleasesOnStartFailure は、音声を 1 つ受け取った後に
// Start が失敗した場合に、 Handle が release を呼んで書き込みの goroutine の終了を待ってから
// 戻ることを確認する
//
// Start が失敗した場合に release を呼ばずに戻ると、書き込みの goroutine が動いたままになり、
// 同じファイルに次の試行が書き始めてしまう。
func TestAmazonTranscribeV2HandlerHandleReleasesOnStartFailure(t *testing.T) {
	// Start が応答を返す前に即座に失敗するよう、接続できない宛先に接続させる
	// 待ち受けを作ってすぐに閉じ、接続が拒否されるポートを使う
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("待ち受けの作成に失敗した: %v", err)
	}
	endpoint := "http://" + ln.Addr().String()
	ln.Close()
	setAwsEnvForTest(t, endpoint)

	config := Config{
		AwsRegion:           "us-east-1",
		DisableSilentPacket: true,
	}
	// 本番は NewServer が起動時に作るクライアントを共有する
	// ここでは Handle を直接呼ぶため、同じように作ったクライアントを設定する
	client, err := NewAmazonTranscribeClientV2(config)
	require.NoError(t, err, "クライアントの生成に失敗した")
	header := soraHeader{
		SoraChannelID:    "ogg-test",
		SoraSessionID:    "RELEASEFAILURE0000000001",
		SoraConnectionID: "RELEASEFAILURE0000000001",
	}
	h, ok := NewAmazonTranscribeV2Handler(config, header.SoraChannelID, header.SoraConnectionID, 48000, 1, "ja-JP", onResultFuncForTest).(*AmazonTranscribeV2Handler)
	require.True(t, ok, "AWS のサービスハンドラー")
	h.awsTranscribeClient = client

	oggDir := t.TempDir()
	path, err := oggFilePath(oggDir, header)
	require.NoError(t, err, "Ogg ファイルのパス")

	oggFile, closeOggFile, err := openOggFile(path)
	require.NoError(t, err, "Ogg ファイルの作成")
	defer closeOggFile()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	opusCh := make(chan opus)
	go func() {
		opusCh <- opus{Payload: []byte{0xFC, 0xFF, 0x01}}
	}()

	reader, release, err := h.Handle(ctx, opusCh, oggFile, header)
	require.Error(t, err, "Start が失敗した場合の Handle のエラー")
	assert.Nil(t, reader, "Handle の reader")
	assert.Nil(t, release, "Handle の release")

	// Handle が戻った時点で、書き込みの goroutine は終わっている
	// release を呼んで書き込みの goroutine の終了を待つと、ファイルに EOS のページがある
	data, err := os.ReadFile(path)
	require.NoError(t, err, "Ogg ファイルの読み込み")
	pages, err := parseOggPagesForCloseTest(data)
	require.NoError(t, err, "Ogg ページの分割")
	require.NotEmpty(t, pages, "Ogg のページ")
	last := pages[len(pages)-1]
	assert.NotZero(t, last.HeaderType&pageHeaderTypeEndOfStream, "最後のページの EOS")
}

// TestAmazonTranscribeV2HandlerHandleCallsStartStreamTranscriptionOnSharedClient は、
// AmazonTranscribeV2Handler.Handle が渡されたクライアントの StartStreamTranscription を呼ぶことを確認する
//
// 同じハンドラーで Handle を 2 回呼び、リトライで Handle が繰り返し呼ばれても
// 同じクライアントが使われることを確認する。
func TestAmazonTranscribeV2HandlerHandleCallsStartStreamTranscriptionOnSharedClient(t *testing.T) {
	probeErr := errors.New("probe")
	calls := 0
	client := sharedClientForProbeTest(&calls, probeErr)

	config := Config{}
	header := soraHeader{
		SoraChannelID:    "test-channel-id",
		SoraSessionID:    "test-session-id",
		SoraConnectionID: "test-connection-id",
	}
	h, ok := NewAmazonTranscribeV2Handler(config, header.SoraChannelID, header.SoraConnectionID, 48000, 1, "ja-JP", onResultFuncForTest).(*AmazonTranscribeV2Handler)
	require.True(t, ok, "AWS のサービスハンドラー")
	h.awsTranscribeClient = client

	opusCh := make(chan opus, 1)
	// リトライで Handle が繰り返し呼ばれるように、同じハンドラーで 2 回呼ぶ
	for i := 0; i < 2; i++ {
		opusCh <- opus{Payload: []byte{0xFC, 0xFF, 0x01}}
		reader, release, err := h.Handle(t.Context(), opusCh, nil, header)
		assert.ErrorIs(t, err, probeErr, "Handle は共有クライアントのエラーを返す (%d 回目)", i+1)
		assert.Nil(t, reader, "Handle の reader (%d 回目)", i+1)
		assert.Nil(t, release, "Handle の release (%d 回目)", i+1)
	}
	assert.Equal(t, 2, calls, "共有クライアントの StartStreamTranscription が 2 回呼ばれる")
}

// TestAmazonTranscribeV2HandlerHandleReturnsErrorWithoutSharedClient は、
// AmazonTranscribeV2Handler にクライアントが設定されていない場合に、 Handle が Start のエラーを返すことを確認する
//
// 本番の /speech は createSpeechHandler が prepareTranscribeHandler でクライアントを設定してから Handle を呼ぶため、
// この経路には入らない。 Handle を直接呼ぶテスト向けの防御である。
// Start は音声を読む前にエラーを返し、 Handle は opus2ogg の後始末（ release ）をしてからエラーを返す。
func TestAmazonTranscribeV2HandlerHandleReturnsErrorWithoutSharedClient(t *testing.T) {
	config := Config{}
	header := soraHeader{
		SoraChannelID:    "test-channel-id",
		SoraSessionID:    "test-session-id",
		SoraConnectionID: "test-connection-id",
	}
	h, ok := NewAmazonTranscribeV2Handler(config, header.SoraChannelID, header.SoraConnectionID, 48000, 1, "ja-JP", onResultFuncForTest).(*AmazonTranscribeV2Handler)
	require.True(t, ok, "AWS のサービスハンドラー")
	require.Nil(t, h.awsTranscribeClient, "ハンドラーに設定されていないクライアント")

	opusCh := make(chan opus, 1)
	opusCh <- opus{Payload: []byte{0xFC, 0xFF, 0x01}}
	reader, release, err := h.Handle(t.Context(), opusCh, nil, header)
	assert.EqualError(t, err, "aws transcribe client is not configured", "クライアントが未設定なら Handle は Start のエラーを返す")
	assert.Nil(t, reader, "Handle の reader")
	assert.Nil(t, release, "Handle の release")
}

// onResultFuncForTest は、テストで getServiceHandler や NewAmazonTranscribeV2Handler に渡す、
// 何もしない結果の送信関数
func onResultFuncForTest(context.Context, io.WriteCloser, string, string, string, any) error {
	return nil
}
