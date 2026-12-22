package suzu

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// oggOutputHandleForTest は、渡された Ogg ファイルに opus2ogg で音声を書き込む
// サービスハンドラー
//
// createSpeechHandler から渡される oggFile に、 opus2ogg を使って音声を書く。
// これにより、 createSpeechHandler を通した Ogg ファイルの寿命と、同じファイル名の
// リクエストのやり直しの振る舞いを確認できる。
type oggOutputHandleForTest struct{}

// Handle は、渡された Ogg ファイルに、音声の channel から受信した音声を書き込む
//
// 音声は、リクエストのボディから音声の channel に流れる。 body が終わると音声の channel が
// 閉じられ、 opus2ogg は残りを書き終えて reader を閉じる。
func (h *oggOutputHandleForTest) Handle(ctx context.Context, opusCh chan opus, oggFile *os.File, header soraHeader) (*io.PipeReader, func(), error) {
	// createSpeechHandler が開いた Ogg ファイルに、 opus2ogg で音声を書く
	oggReader, release, err := opus2ogg(ctx, opusCh, 48000, 1, oggFile, header)
	if err != nil {
		return nil, nil, err
	}

	// 結果として、 Ogg のデータをそのまま流す reader を返す
	// Ogg のデータを読み切ると、 reader を閉じる
	r, w := io.Pipe()
	go func() {
		_, _ = io.Copy(w, oggReader)
		_ = w.Close()
	}()
	return r, release, nil
}

func (h *oggOutputHandleForTest) UpdateRetryCount() int  { return 0 }
func (h *oggOutputHandleForTest) GetRetryCount() int     { return 0 }
func (h *oggOutputHandleForTest) ResetRetryCount() int   { return 0 }
func (h *oggOutputHandleForTest) IsRetryTarget(any) bool { return false }

// TestCreateSpeechHandlerKeepsAudioOnReconnect は、同じ sora-session-id と sora-connection-id で
// createSpeechHandler を 2 回通したときに、1 回目のリクエストの音声が残ることを確認する
//
// 接続し直しでは、 createSpeechHandler が同じ名前で Ogg ファイルを開き直す。ファイルを
// 切り詰めずに末尾へ追記することで、1 回目の音声が残る。
func TestCreateSpeechHandlerKeepsAudioOnReconnect(t *testing.T) {
	// NewServer が AWS のクライアントを作るため、 AWS の環境変数をテスト用の値にする
	setAwsEnvForTest(t, "")

	oggDir := t.TempDir()
	config := Config{
		ListenAddr:          "127.0.0.1",
		DisableSilentPacket: true,
		EnableOggFileOutput: true,
		OggDir:              oggDir,
	}

	// aws のサービスハンドラーを、テスト用のハンドラーに置き換える
	//
	// テストの途中で失敗しても戻すよう、 defer で戻す
	NewServiceHandlerFuncs.register("aws", func(Config, string, string, uint32, uint16, string, any) serviceHandlerInterface {
		return &oggOutputHandleForTest{}
	})
	defer NewServiceHandlerFuncs.register("aws", NewAmazonTranscribeV2Handler)

	payloads := [][]byte{{0xFC, 0xFF, 0x01}, {0xFC, 0xFF, 0x02}}
	for i, payload := range payloads {
		s, err := NewServer(&config, "aws")
		require.NoError(t, err, "サーバーの生成 (%d 回目)", i+1)

		mux := http.NewServeMux()
		handleRoute(mux, http.MethodPost, "/speech", s.createSpeechHandler("aws", nil), false)
		handler := newMainHandler(mux, true)

		// 同じ sora-session-id と sora-connection-id のリクエストを送る
		// ボディに音声を 1 つ入れる
		handler.ServeHTTP(httptest.NewRecorder(), newSpeechRequest(bytes.NewReader(payload)))
	}

	path := oggFilePathForCloseTest(t, oggDir, soraHeader{
		SoraSessionID:    "test-session-id",
		SoraConnectionID: "test-connection-id",
	})
	data, err := os.ReadFile(path)
	require.NoError(t, err, "Ogg ファイルの読み込み")

	// 2 回のリクエストの音声が、それぞれ Ogg のストリームとして残っている
	pages, err := parseOggPagesForCloseTest(data)
	require.NoError(t, err, "Ogg ページの分割")
	assert.Equal(t, 2, strings.Count(string(data), idPageSignature), "OpusHead の数")
	assert.Equal(t, 2, strings.Count(string(data), commentPageSignature), "OpusTags の数")

	// 音声のページは、リクエストごとに 1 枚ずつ書かれる
	audioPages := []oggPageForCloseTest{}
	for _, page := range pages {
		if strings.HasPrefix(string(page.Payload), idPageSignature) || strings.HasPrefix(string(page.Payload), commentPageSignature) {
			continue
		}
		audioPages = append(audioPages, page)
	}
	require.Len(t, audioPages, 2, "音声のページ")
	assert.Equal(t, payloads[0], audioPages[0].Payload, "1 回目の音声のペイロード")
	assert.Equal(t, payloads[1], audioPages[1].Payload, "2 回目の音声のペイロード")

	// 各リクエストの音声のページは、 EOS になっている
	assert.NotZero(t, audioPages[0].HeaderType&pageHeaderTypeEndOfStream, "1 回目の音声のページの EOS")
	assert.NotZero(t, audioPages[1].HeaderType&pageHeaderTypeEndOfStream, "2 回目の音声のページの EOS")

	// リクエストの終了後に、ファイルのディスクリプタが閉じられている
	assert.False(t, isFileOpenForCloseTest(t, path), "Ogg ファイルのファイルディスクリプタ")

}

// waitOrderHandleForTest は、 release が待たされるあいだファイルが閉じられないことを
// 確認するためのサービスハンドラー
//
// Handle は、すぐに EOF になる reader と、 releaseGate が閉じられるまで戻らない release を返す。
// createSpeechHandler がファイルを閉じる前に release を呼ぶことを、 release の呼び出し中に
// ファイルが開いたままであることで確認できる。
type waitOrderHandleForTest struct {
	// releaseStarted は、 release が呼ばれたときに閉じる
	releaseStarted chan struct{}
	// releaseGate は、 release が戻ってよいときに閉じる
	releaseGate chan struct{}
	// once は、 releaseStarted を 1 回だけ閉じるためのもの
	once sync.Once
}

// Handle は、すぐに EOF になる reader と、呼ばれると releaseGate を待つ release を返す
func (h *waitOrderHandleForTest) Handle(ctx context.Context, opusCh chan opus, oggFile *os.File, header soraHeader) (*io.PipeReader, func(), error) {
	r, w := io.Pipe()
	_ = w.Close()
	return r, func() {
		h.once.Do(func() { close(h.releaseStarted) })
		<-h.releaseGate
	}, nil
}

func (h *waitOrderHandleForTest) UpdateRetryCount() int  { return 0 }
func (h *waitOrderHandleForTest) GetRetryCount() int     { return 0 }
func (h *waitOrderHandleForTest) ResetRetryCount() int   { return 0 }
func (h *waitOrderHandleForTest) IsRetryTarget(any) bool { return false }

// TestCreateSpeechHandlerClosesFileAfterRelease は、 Ogg ファイルが、
// 書き込みの goroutine の終了を待つ release が戻ってから閉じられることを確認する
//
// ファイルを閉じるのは release より前であってはならない。閉じるのが release より前だと、
// 書き込みの goroutine がファイルに書いている最中にファイルが閉じられる。
func TestCreateSpeechHandlerClosesFileAfterRelease(t *testing.T) {
	// NewServer が AWS のクライアントを作るため、 AWS の環境変数をテスト用の値にする
	setAwsEnvForTest(t, "")

	h := &waitOrderHandleForTest{
		releaseStarted: make(chan struct{}),
		releaseGate:    make(chan struct{}),
	}
	NewServiceHandlerFuncs.register("aws", func(Config, string, string, uint32, uint16, string, any) serviceHandlerInterface {
		return h
	})
	defer NewServiceHandlerFuncs.register("aws", NewAmazonTranscribeV2Handler)

	oggDir := t.TempDir()
	config := Config{
		ListenAddr:          "127.0.0.1",
		DisableSilentPacket: true,
		EnableOggFileOutput: true,
		OggDir:              oggDir,
	}
	s, err := NewServer(&config, "aws")
	require.NoError(t, err, "サーバーの生成")

	mux := http.NewServeMux()
	handleRoute(mux, http.MethodPost, "/speech", s.createSpeechHandler("aws", nil), false)
	handler := newMainHandler(mux, true)

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(httptest.NewRecorder(), newSpeechRequest(http.NoBody))
	}()

	// release が呼ばれるまで待つ
	select {
	case <-h.releaseStarted:
	case <-time.After(10 * time.Second):
		t.Fatal("release が呼ばれなかった")
	}

	path := oggFilePathForCloseTest(t, oggDir, soraHeader{
		SoraSessionID:    "test-session-id",
		SoraConnectionID: "test-connection-id",
	})

	// release が戻るまでは、ファイルのディスクリプタが開いたままである
	assert.True(t, isFileOpenForCloseTest(t, path), "release の完了前の Ogg ファイルのファイルディスクリプタ")

	// release を戻すと、ハンドラーが終わり、ファイルが閉じられる
	close(h.releaseGate)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("ハンドラーが戻らなかった")
	}

	assert.False(t, isFileOpenForCloseTest(t, path), "ハンドラーの終了後の Ogg ファイルのファイルディスクリプタ")
}
