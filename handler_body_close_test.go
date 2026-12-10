package suzu

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockingBodyForHandlerTest は、テスト用のリクエストボディ
//
// 1 つ目の Read で音声を 1 つ返し、2 つ目以降の Read は Close が呼ばれるまでブロックする。
// ハンドラーが return した時点で 2 つ目の Read が終了しているかを確認するために使う。
// モックではなく、テストの確認に必要な最小限の実装である。
type blockingBodyForHandlerTest struct {
	// mu は、以下のフィールドを保護する
	mu sync.Mutex
	// readCount は、Read が呼ばれた回数
	readCount int
	// secondReadStarted は、2 つ目の Read が開始したときに閉じる
	secondReadStarted chan struct{}
	// secondReadDone は、2 つ目の Read が終了したときに閉じる
	secondReadDone chan struct{}
	// closed は、Close が呼ばれたときに閉じる
	closed chan struct{}
	// closeOnce は、closed を一度だけ閉じるために使う
	closeOnce sync.Once
}

func newBlockingBodyForHandlerTest() *blockingBodyForHandlerTest {
	return &blockingBodyForHandlerTest{
		secondReadStarted: make(chan struct{}),
		secondReadDone:    make(chan struct{}),
		closed:            make(chan struct{}),
	}
}

// Read は、1 つ目は音声を返し、2 つ目以降は Close が呼ばれるまでブロックする
func (b *blockingBodyForHandlerTest) Read(p []byte) (int, error) {
	b.mu.Lock()
	b.readCount++
	n := b.readCount
	b.mu.Unlock()

	if n == 1 {
		// TOC とフレームの長さを持つ 1 フレームの Opus パケット
		copy(p, []byte{0xFC, 0xFF, 0xFE})
		return 3, nil
	}

	if n == 2 {
		// 2 つ目の Read が開始したことを通知する
		close(b.secondReadStarted)
		defer close(b.secondReadDone)
	}

	// Close が呼ばれるまでブロックする
	<-b.closed

	return 0, io.ErrClosedPipe
}

// Close は、ブロックしている Read を終了させる
//
// net/http の Request.Body と同じく、複数回呼んでも安全にする。
func (b *blockingBodyForHandlerTest) Close() error {
	b.closeOnce.Do(func() {
		close(b.closed)
	})
	return nil
}

// startSecondReadForHandlerTest は、2 つ目の Read が開始するまで待つ
func startSecondReadForHandlerTest(t *testing.T, body *blockingBodyForHandlerTest) {
	t.Helper()

	select {
	case <-body.secondReadStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("2 つ目の Read が開始しなかった")
	}
}

// TestCreateSpeechHandlerWaitsForBodyRead は、ハンドラーが return した時点で、
// リクエストのボディを読む goroutine が終了していることを確認する
//
// net/http の Handler の契約では、ServeHTTP の終了後、または終了と並行して
// Request.Body を読むことは正しくない。ハンドラーは、読み込みの goroutine の終了を
// 待ってから return する必要がある。
//
// 音声を 1 つ受信した後に return する経路として、onResultFunc がエラーを返す経路を使う。
func TestCreateSpeechHandlerWaitsForBodyRead(t *testing.T) {
	config := Config{
		ListenAddr:          "127.0.0.1",
		DisableSilentPacket: true,
	}
	s, err := NewServer(&config, "test")
	require.NoError(t, err, "サーバーの生成")

	body := newBlockingBodyForHandlerTest()

	req := httptest.NewRequest(http.MethodPost, "/speech", nil)
	// ボディを、テスト用の実装に差し替える
	req.Body = body
	req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
	req.Proto = "HTTP/2.0"
	req.ProtoMajor = 2
	req.ProtoMinor = 0
	rec := httptest.NewRecorder()

	// onResultFunc は、2 つ目の Read が開始してからエラーを返す
	// これにより、ハンドラーが読み込みの goroutine を残したまま return する経路を通る
	onResultFunc := func(ctx context.Context, w io.WriteCloser, channelID, connectionID, languageCode string, results any) error {
		startSecondReadForHandlerTest(t, body)
		return errors.New("テスト用の結果の処理の失敗")
	}

	h := s.createSpeechHandler("test", onResultFunc)

	// ハンドラーを実行する
	handlerDone := make(chan struct{})
	go func() {
		defer close(handlerDone)
		_ = h(rec, req)
	}()

	select {
	case <-handlerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("ハンドラーが戻らなかった")
	}

	// ハンドラーが return した時点で、2 つ目の Read が終了していることを確認する
	select {
	case <-body.secondReadDone:
	case <-time.After(time.Second):
		t.Fatal("ハンドラーが戻った時点で、リクエストのボディの読み込みが終了していなかった")
	}

	assert.Equal(t, http.StatusOK, rec.Code, "ステータスコード")
}

// TestBlockingBodyForHandlerTestCloseIsSafe は、テスト用のボディの Close が
// 複数回呼んでも安全であることを確認する
//
// net/http の Request.Body と同じ性質を満たしていることを確かめる
func TestBlockingBodyForHandlerTestCloseIsSafe(t *testing.T) {
	body := newBlockingBodyForHandlerTest()

	// 2 つ目の Read を開始させる
	go func() {
		_, _ = body.Read(make([]byte, FrameSize))
		_, _ = body.Read(make([]byte, FrameSize))
	}()
	startSecondReadForHandlerTest(t, body)

	assert.NoError(t, body.Close(), "1 回目の Close")
	assert.NoError(t, body.Close(), "2 回目の Close")

	select {
	case <-body.secondReadDone:
	case <-time.After(time.Second):
		t.Fatal("Close の後に Read が終了しなかった")
	}
}

// TestReadPacketReturnsReadDone は、readPacket が返す channel が、
// ボディを読む goroutine が終了したときに閉じることを確認する
func TestReadPacketReturnsReadDone(t *testing.T) {
	body := newBlockingBodyForHandlerTest()

	ctx, cancel := context.WithCancel(t.Context())
	opusCh, _, readDone := readPacket(ctx, body)

	// 読み込みの goroutine が 1 つ目の音声を ch へ送れるよう、ch を読む
	go func() {
		for range opusCh {
		}
	}()

	// 2 つ目の Read が開始するまで待つ
	startSecondReadForHandlerTest(t, body)

	// ctx を終了すると、closeOnDone がボディを閉じ、読み込みの goroutine が終了する
	cancel()

	select {
	case <-readDone:
	case <-time.After(10 * time.Second):
		t.Fatal("ctx を終了しても、読み込みの goroutine が終了しなかった")
	}

	// 読み込みの回数は、1 つ目の Read と 2 つ目の Read の 2 回である
	body.mu.Lock()
	defer body.mu.Unlock()
	assert.Equal(t, 2, body.readCount, "Read の回数")
}
