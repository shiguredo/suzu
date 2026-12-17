package suzu

import (
	"context"
	"encoding/json"
	"io"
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
