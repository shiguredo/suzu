package suzu

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOpenOggFileSerializesSameFile は、同じファイル名の openOggFile が重なると、
// 前の openOggFile がファイルを閉じるまで、次の openOggFile が待つことを確認する
//
// 同じファイル名のリクエストが重なると、別々に開いたファイルに互いのページが
// 書き込まれ、ページが混ざる。そのため、同じファイル名の処理は排他する。
func TestOpenOggFileSerializesSameFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "LOCKTEST00000000000000000001-LOCKTEST00000000000000000001.ogg")

	// 1 つ目の openOggFile がファイルを開き、排他を取る
	f1, close1, err := openOggFile(path)
	require.NoError(t, err, "1 回目の openOggFile")
	require.NotNil(t, f1)

	// 2 つ目の openOggFile は、1 つ目が解放するまで待つ
	//
	// 2 つ目の goroutine が openOggFile を呼ぶところまで進んだことを started で確認してから、
	// 2 つ目がまだ戻っていないことを見る。 goroutine の開始が遅れて、呼ばれる前に
	// 「戻っていない」ことを見てしまうと、排他が無くてもテストが成功してしまう。
	started := make(chan struct{})
	opened2 := make(chan struct{})
	go func() {
		defer close(opened2)
		close(started)
		f2, close2, err := openOggFile(path)
		if err == nil {
			_ = f2
			close2()
		}
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("2 つ目の openOggFile の goroutine が開始しなかった")
	}

	// 1 つ目を解放する前は、2 つ目が開かないことを確認する
	select {
	case <-opened2:
		t.Fatal("1 つ目が開いている間に、2 つ目の openOggFile が戻った")
	case <-time.After(100 * time.Millisecond):
	}

	// 1 つ目を解放すると、2 つ目が開ける
	close1()
	select {
	case <-opened2:
	case <-time.After(10 * time.Second):
		t.Fatal("1 つ目を解放しても、2 つ目の openOggFile が戻らなかった")
	}
}

// TestOpenOggFileDifferentFilesDoNotWait は、別のファイル名の openOggFile は
// 互いに待たないことを確認する
func TestOpenOggFileDifferentFilesDoNotWait(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "A.ogg")
	pathB := filepath.Join(dir, "B.ogg")

	// pathA の排他を取ったまま、 pathB を開く
	_, closeA, err := openOggFile(pathA)
	require.NoError(t, err, "pathA の openOggFile")
	defer closeA()

	openedB := make(chan error, 1)
	go func() {
		_, closeB, err := openOggFile(pathB)
		if err == nil {
			closeB()
		}
		openedB <- err
	}()

	select {
	case err := <-openedB:
		assert.NoError(t, err, "pathB の openOggFile")
	case <-time.After(10 * time.Second):
		t.Fatal("別のファイル名の openOggFile が待たされた")
	}

	// pathA が解放されていなければ、ファイルはまだ存在する
	_, err = os.Stat(pathA)
	assert.NoError(t, err, "pathA が作成されていること")
}

// TestOpenOggFileConcurrentRequestsDoNotInterleave は、同じファイル名の 2 つの書き込みが
// 重なったときに、ページが混ざらずに、それぞれの Ogg ストリームとして並ぶことを確認する
//
// 同じファイル名のリクエストが重なると、別々に開いたファイルに互いのページが書き込まれ、
// ページが混ざる。排他により、後から来たリクエストは先のリクエストが終わってから書く。
func TestOpenOggFileConcurrentRequestsDoNotInterleave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "INTERLEAVE00000000000001-INTERLEAVE00000000000001.ogg")
	header := soraHeader{
		SoraChannelID:    "ogg-test",
		SoraSessionID:    "INTERLEAVE00000000000001",
		SoraConnectionID: "INTERLEAVE00000000000001",
	}

	// 2 つのリクエストを同時に始める。それぞれがファイルを開き、音声を 1 つ書いて終わる
	start := make(chan struct{})
	done := make(chan struct{}, 2)
	for i := 1; i <= 2; i++ {
		go func(payload byte) {
			defer func() { done <- struct{}{} }()
			<-start

			f, closeOggFile, err := openOggFile(path)
			if err != nil {
				t.Errorf("openOggFile: %v", err)
				return
			}
			defer closeOggFile()

			ch := make(chan opus)
			reader, release, err := opus2ogg(t.Context(), ch, 48000, 1, f, header)
			if err != nil {
				t.Errorf("opus2ogg: %v", err)
				return
			}
			go func() {
				buf := make([]byte, 4096)
				for {
					if _, err := reader.Read(buf); err != nil {
						return
					}
				}
			}()
			ch <- opus{Payload: []byte{0xFC, 0xFF, payload}}
			close(ch)
			// 書き込みの完了を待つ
			time.Sleep(100 * time.Millisecond)
			release()
			reader.Close()
		}(byte(i))
	}
	close(start)
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("書き込みの goroutine が終了しなかった")
		}
	}

	data, err := os.ReadFile(path)
	require.NoError(t, err, "Ogg ファイルの読み込み")
	pages, err := parseOggPagesForCloseTest(data)
	require.NoError(t, err, "Ogg ページの分割")

	// 各リクエストは、 OpusHead、 OpusTags、音声のページ (EOS) の 3 枚を書く
	require.Len(t, pages, 6, "Ogg のページ数")

	// 各ストリームは、 OpusHead で始まり、音声のページで終わる。
	// ページが混ざっていれば、ヘッダーの順序が崩れる。
	for stream := 0; stream < 2; stream++ {
		base := stream * 3
		assert.Equal(t, idPageSignature, string(pages[base].Payload[:8]), "ストリーム %d の OpusHead", stream)
		assert.Equal(t, commentPageSignature, string(pages[base+1].Payload[:8]), "ストリーム %d の OpusTags", stream)
		assert.NotZero(t, pages[base+2].HeaderType&pageHeaderTypeEndOfStream, "ストリーム %d の EOS", stream)
	}
}
