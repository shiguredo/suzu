package suzu

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// oggPageForCloseTest は、テストで確認する Ogg のページ
type oggPageForCloseTest struct {
	// HeaderType は、ページのヘッダーの種別
	// 4 は EOS (End of Stream)、2 は BOS (Beginning of Stream) を表す
	HeaderType uint8
	// Segments は、セグメントの表 (lacing values)
	Segments []byte
	// Payload は、ページのペイロード
	Payload []byte
}

// parseOggPagesForCloseTest は、Ogg のデータをページに分割する
//
// ページのヘッダーの種別とセグメントの表も返す。EOS のページを確認するために使う
func parseOggPagesForCloseTest(data []byte) ([]oggPageForCloseTest, error) {
	pages := []oggPageForCloseTest{}

	offset := 0
	for offset < len(data) {
		// ページのヘッダーは、固定長の部分 (pageHeaderSize) とセグメントの表で構成される
		if len(data[offset:]) < pageHeaderSize {
			return nil, errors.New("ページのヘッダーが途中で切れている")
		}

		header := data[offset:]
		// ページの先頭は、"OggS" で始まる
		// 位置がずれている場合は、ここで気づける
		if string(header[:4]) != "OggS" {
			return nil, errors.New("OggS で始まらない")
		}

		// セグメントの表の長さは、ヘッダーの 26 バイト目に入っている
		segmentCount := int(header[26])
		pageHeaderLength := pageHeaderSize + segmentCount
		if len(header) < pageHeaderLength {
			return nil, errors.New("セグメントの表が途中で切れている")
		}

		segments := make([]byte, segmentCount)
		copy(segments, header[pageHeaderSize:pageHeaderLength])

		// ペイロードの長さは、セグメントの表の値の合計になる
		payloadLength := 0
		for _, s := range segments {
			payloadLength += int(s)
		}

		pageLength := pageHeaderLength + payloadLength
		if len(header) < pageLength {
			return nil, errors.New("ペイロードが途中で切れている")
		}

		payload := make([]byte, payloadLength)
		copy(payload, header[pageHeaderLength:pageLength])

		// ヘッダーの種別は、ヘッダーの 5 バイト目に入っている
		pages = append(pages, oggPageForCloseTest{
			HeaderType: header[5],
			Segments:   segments,
			Payload:    payload,
		})

		// 次のページまで進む
		offset += pageLength
	}

	return pages, nil
}

// oggFilePathForCloseTest は、テストで使う Ogg ファイルのパスを返す
//
// ファイル名は、sora-session-id と sora-connection-id を "-" でつないだものになる
func oggFilePathForCloseTest(t *testing.T, oggDir string, header soraHeader) string {
	t.Helper()

	path := filepath.Join(oggDir, header.SoraSessionID+"-"+header.SoraConnectionID+".ogg")
	return path
}

// isFileOpenForCloseTest は、指定したファイルが開いているかを返す
//
// /dev/fd の各エントリを開いて Stat し、対象のファイルと同じデバイスと inode を持つかを調べる。
// Darwin では、開いているファイルディスクリプタへの Readlink が失敗するため、
// リンクの参照先ではなく、デバイスと inode で照合する。
// 開けないファイルディスクリプタ (権限がない、既に閉じている) は対象外として飛ばす。
func isFileOpenForCloseTest(t *testing.T, path string) bool {
	t.Helper()

	target, err := os.Stat(path)
	if err != nil {
		t.Fatalf("対象のファイルを確認できない: %v", err)
	}

	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatalf("/dev/fd の読み取りに失敗しました: %v", err)
	}

	for _, entry := range entries {
		f, err := os.Open(filepath.Join("/dev/fd", entry.Name()))
		if err != nil {
			// 閉じた、または開けないファイルディスクリプタ
			continue
		}

		info, statErr := f.Stat()
		f.Close()
		if statErr != nil {
			continue
		}

		if os.SameFile(target, info) {
			return true
		}
	}

	return false
}

// waitUntilLastPageIsEOSForCloseTest は、Ogg ファイルの最後のページが EOS になるまで待つ
//
// opus2ogg の書き込みの goroutine が EOS のページを書き直すまで、ページは EOS にならない。
// テストからは書き直しの完了を直接観測できないため、 EOS のページが書かれるまで別に待つ。
//
// EOS はヘッダーの種別のビットで表すため、BOS のビットが立ったままでも EOS と判定できるよう、
// 等値ではなくビットの有無で確認する。
func waitUntilLastPageIsEOSForCloseTest(t *testing.T, path string) []oggPageForCloseTest {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		// Close の書き込みが途中の場合、ページとして解釈できないことがある
		data, err := os.ReadFile(path)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}

		pages, err := parseOggPagesForCloseTest(data)
		if err != nil || len(pages) == 0 {
			time.Sleep(10 * time.Millisecond)
			continue
		}

		// 最後のページに EOS のビットが立っていれば、書き終えている
		if pages[len(pages)-1].HeaderType&pageHeaderTypeEndOfStream != 0 {
			return pages
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("Ogg ファイルの最後のページが EOS にならなかった: %s", path)
	return nil
}

// waitUntilOggPageCountForCloseTest は、 Ogg ファイルに指定した数のページが書かれるまで待つ
//
// 音声を送った後にページが書かれたことを、時間の経過ではなく、ファイルの内容で確認するために使う。
// 書かれるまでに時間がかかる場合もあるため、時間で待つのではなく、ページが揃うまで待つ。
func waitUntilOggPageCountForCloseTest(t *testing.T, path string, count int) []oggPageForCloseTest {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		// 書き込みの途中の場合、ページとして解釈できないことがある
		data, err := os.ReadFile(path)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}

		pages, err := parseOggPagesForCloseTest(data)
		if err != nil {
			time.Sleep(10 * time.Millisecond)
			continue
		}

		if len(pages) >= count {
			return pages
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("Ogg ファイルのページが %d 枚にならなかった: %s", count, path)
	return nil
}

// serveSpeechHandlerWithOggFileForCloseTest は、 Ogg ファイルの出力を有効にした
// createSpeechHandler を起動し、音声を送らずにリクエストのボディを終える
//
// 音声を送らずにボディを終えると、外部サービスに接続する前に io.EOF で終わるため、
// 外部サービスには接続しない。
//
// oggDir は、 Ogg ファイルの出力先である。
// 戻り値は、 Ogg ファイルのパスである。
func serveSpeechHandlerWithOggFileForCloseTest(t *testing.T, oggDir string) string {
	t.Helper()

	// 外部サービスに接続しにいかないよう、 AWS のエンドポイントを応答を返さない宛先にする
	setAwsEnvForTest(t, startSilentServerForTest(t))

	config := Config{
		ListenAddr:          "127.0.0.1",
		AwsRegion:           "us-east-1",
		EnableOggFileOutput: true,
		OggDir:              oggDir,
		// 無音パケットを挿入すると音声が流れ、外部サービスへの接続に進むため無効にする
		DisableSilentPacket: true,
	}
	s, err := NewServer(&config, "aws")
	require.NoError(t, err, "サーバーの生成")

	header := soraHeader{
		SoraChannelID:    "ogg-test",
		SoraSessionID:    "OGGCLOSETEST00000000000001",
		SoraConnectionID: "OGGCLOSETEST00000000000001",
	}

	// 音声を送らずに、すぐボディを終える
	req := newSpeechRequest(http.NoBody)
	req.Header.Set("sora-session-id", header.SoraSessionID)
	req.Header.Set("sora-connection-id", header.SoraConnectionID)

	handler := s.createSpeechHandler("aws", nil)

	// ハンドラーが戻らないまま終わらない場合にテストが止まらないよう、終了を待つ goroutine を分ける
	handlerDone := make(chan int)
	go func() {
		rec := httptest.NewRecorder()
		_ = handler(rec, req)
		handlerDone <- rec.Code
	}()

	// 音声を送らずにボディを終えると、外部サービスに接続する前に io.EOF で終わる
	select {
	case code := <-handlerDone:
		// 外部サービスには接続しないため、結果は送らずに 200 で終わる
		require.Equal(t, http.StatusOK, code, "ステータスコード")
	case <-time.After(10 * time.Second):
		t.Fatal("ハンドラーが戻らなかった")
	}

	return oggFilePathForCloseTest(t, config.OggDir, header)
}

// TestOggFileOutputKeepsAudioOnRetry は、外部サービスへの接続の試行が失敗してリトライした場合に、
// 前の試行の音声と後の試行の音声が同じ Ogg ファイルに残ることを確認する
//
// 接続し直しでは、 createSpeechHandler が開いた同じファイルを試行をまたいで使い続ける。
// 試行ごとに OggWriter がファイルを閉じたり、書き込みの位置がファイルの途中に残ったりすると、
// 後の試行の音声が保存されない。
//
// 外部サービスを経由せずに試行を再現するため、同じファイルを開いたまま opus2ogg を 2 回呼ぶ。
// 1 回目の試行は、外部サービスから切断された試行として ctx を終了させて中断する。
// 2 回目の試行は、残りの音声を送って正常に終える。
func TestOggFileOutputKeepsAudioOnRetry(t *testing.T) {
	oggDir := t.TempDir()
	header := soraHeader{
		SoraChannelID:    "ogg-test",
		SoraSessionID:    "RETRYTEST000000000000001",
		SoraConnectionID: "RETRYTEST000000000000001",
	}

	// createSpeechHandler と同じく、リクエストの中で 1 回だけ開く
	oggFile, closeOggFile, err := openOggFile(oggFilePathForCloseTest(t, oggDir, header))
	require.NoError(t, err, "Ogg ファイルの作成")
	defer closeOggFile()

	// 1 回目の試行は、音声を 1 つ受信した後に切断されて終わる
	retryCtx, retryCancel := context.WithCancel(t.Context())
	firstCh := make(chan opus)
	firstReader, firstRelease, err := opus2ogg(retryCtx, firstCh, 48000, 1, oggFile, header)
	require.NoError(t, err, "1 回目の opus2ogg")

	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		buf := make([]byte, 4096)
		for {
			if _, err := firstReader.Read(buf); err != nil {
				return
			}
		}
	}()

	firstCh <- opus{Payload: []byte{0xFC, 0xFF, 0x01}}

	// 音声のページが書かれるまで待つ
	//
	// 音声を送った後にページが書かれたことを確かめてから、 ctx を終了させて中断する。
	// 書き込まれる前に中断すると、音声が保存される経路を通らない。
	waitUntilOggPageCountForCloseTest(t, oggFilePathForCloseTest(t, oggDir, header), 3)

	// 外部サービスから切断された試行として、 ctx を終了させて中断する
	//
	// 試行が終わったら、 createSpeechHandler は reader を閉じてから release を呼び、
	// 書き込みの goroutine が EOS のページを書き終えるまで待ってから次の試行を始める。
	// ここでも同じ順に後始末する。 release を呼ばずに次の試行を始めると、書きかけのページが残る。
	retryCancel()
	firstReader.Close()
	firstRelease()

	select {
	case <-firstDone:
	case <-time.After(10 * time.Second):
		t.Fatal("1 回目の opus2ogg の goroutine が終了しなかった")
	}

	// 試行が終わっても、ファイルは閉じられていないことを確認する
	//
	// ファイルを閉じるのは createSpeechHandler の defer だけである。試行ごとの OggWriter が
	// 閉じると、2 回目の試行は同じファイルに書けない。
	path := oggFilePathForCloseTest(t, oggDir, header)
	assert.True(t, isFileOpenForCloseTest(t, path), "1 回目の試行の後の Ogg ファイルのファイルディスクリプタ")

	// 2 回目の試行は、同じファイルに続きを書いて正常に終える
	secondCh := make(chan opus)
	secondReader, secondRelease, err := opus2ogg(t.Context(), secondCh, 48000, 1, oggFile, header)
	require.NoError(t, err, "2 回目の opus2ogg")

	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		buf := make([]byte, 4096)
		for {
			if _, err := secondReader.Read(buf); err != nil {
				return
			}
		}
	}()

	secondCh <- opus{Payload: []byte{0xFC, 0xFF, 0x02}}
	close(secondCh)

	select {
	case <-secondDone:
	case <-time.After(10 * time.Second):
		t.Fatal("2 回目の opus2ogg の goroutine が終了しなかった")
	}
	secondRelease()
	secondReader.Close()

	data, err := os.ReadFile(path)
	require.NoError(t, err, "Ogg ファイルの読み込み")

	// 2 回の試行の音声が、それぞれ Ogg のストリームとして残っている
	pages, err := parseOggPagesForCloseTest(data)
	require.NoError(t, err, "Ogg ページの分割")

	// 試行ごとに OpusHead と OpusTags が 1 つずつ書かれる
	heads := 0
	tags := 0
	audioPages := []oggPageForCloseTest{}
	for _, page := range pages {
		switch {
		case strings.HasPrefix(string(page.Payload), idPageSignature):
			heads++
		case strings.HasPrefix(string(page.Payload), commentPageSignature):
			tags++
		default:
			audioPages = append(audioPages, page)
		}
	}
	assert.Equal(t, 2, heads, "OpusHead の数")
	assert.Equal(t, 2, tags, "OpusTags の数")

	// 音声のページは、試行ごとに 1 枚ずつ書かれる
	require.Len(t, audioPages, 2, "音声のページ")
	assert.Equal(t, []byte{0xFC, 0xFF, 0x01}, audioPages[0].Payload, "1 回目の試行の音声のペイロード")
	assert.Equal(t, []byte{0xFC, 0xFF, 0x02}, audioPages[1].Payload, "2 回目の試行の音声のペイロード")

	// 各試行の音声のページは、 EOS になっている
	assert.NotZero(t, audioPages[0].HeaderType&pageHeaderTypeEndOfStream, "1 回目の試行の音声のページの EOS")
	assert.NotZero(t, audioPages[1].HeaderType&pageHeaderTypeEndOfStream, "2 回目の試行の音声のページの EOS")
}

// TestOggFileOutputAppendsToExistingFile は、既存の Ogg ファイルを切り詰めずに
// 末尾から書き始めることを確認する
//
// 音声が残る理由は、既存のファイルを切り詰めずに末尾から書くことである。
func TestOggFileOutputAppendsToExistingFile(t *testing.T) {
	// 既存のファイルとして、音声の代わりに任意のバイト列を書いておく
	path := filepath.Join(t.TempDir(), "APPENDTEST00000000000001-APPENDTEST00000000000001.ogg")
	existing := []byte("既存のファイルの内容")
	require.NoError(t, os.WriteFile(path, existing, 0o644), "既存のファイルの作成")

	f, closeOggFile, err := openOggFile(path)
	require.NoError(t, err, "Ogg ファイルの作成")
	defer closeOggFile()

	// 書き込みの位置が、既存の内容の末尾になっていることを確認する
	offset, err := f.Seek(0, io.SeekCurrent)
	require.NoError(t, err, "書き込みの位置の確認")
	assert.Equal(t, int64(len(existing)), offset, "書き込みの位置")

	// 書き込みの後も、既存の内容が残っていることを確認する
	_, err = f.Write([]byte("追記"))
	require.NoError(t, err, "追記")

	data, err := os.ReadFile(path)
	require.NoError(t, err, "Ogg ファイルの読み込み")
	assert.Equal(t, append(existing, []byte("追記")...), data, "Ogg ファイルの内容")
}

// TestOggFileOutputClosesFileDescriptor は、 Ogg ファイルの出力を有効にしたリクエストが
// 終わった後に、ファイルディスクリプタが閉じられていることを確認する
//
// ファイルを閉じるのは openOggFile が返す関数であり、 createSpeechHandler の defer が呼ぶ。
// ハンドラーが戻った時点でファイルのディスクリプタが閉じていることを確認する。
//
// 音声を 1 つ以上保存した場合のディスクリプタも、 TestCreateSpeechHandlerKeepsAudioOnReconnect
// (ogg_file_reconnect_test.go) で閉じられることを確認している。
func TestOggFileOutputClosesFileDescriptor(t *testing.T) {
	path := serveSpeechHandlerWithOggFileForCloseTest(t, t.TempDir())

	// ハンドラーが戻った時点で、ファイルのディスクリプタが閉じられていることを確認する
	assert.False(t, isFileOpenForCloseTest(t, path), "Ogg ファイルのファイルディスクリプタ")
}

// TestOggFileOutputWritesEOSForLargePayload は、ペイロードが 255 バイト以上のページでも、
// 最後のページが正しい位置に EOS として書かれていることを確認する
//
// writeEndOfStreamPage は、ページの位置をページのセグメント数を使って計算する必要がある。
// 1 セグメントのページを前提にすると、ペイロードが 255 バイト以上のページでは
// 書き込みの位置がずれる。
func TestOggFileOutputWritesEOSForLargePayload(t *testing.T) {
	// 255 バイトを超える音声を送る
	//
	// Opus のパケットは、先頭の 1 バイトが TOC、その後ろがフレームである。
	// 500 バイトの音声を送ることで、ページのペイロードが 255 バイト以上になる
	// 修正前は、シーク位置を lastPayloadSize+pageHeaderSize+1 で求めていたため、
	// ページに 2 つ以上のセグメントがある場合に書き込みの位置がずれていた
	//
	// 最初の 3 バイトを Opus のパケットとして、残りを埋める。すべて 0 で埋めると
	// フレームの長さが 0 のパケットになり、 OggWriter が書き込みの対象にしない
	payload := make([]byte, 500)
	copy(payload, []byte{0xFC, 0xFF, 0xFE})

	oggDir := t.TempDir()
	header := soraHeader{
		SoraChannelID:    "ogg-test",
		SoraSessionID:    "LARGEPAYLOAD0000000000001",
		SoraConnectionID: "LARGEPAYLOAD0000000000001",
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opusCh := make(chan opus)

	filePath, err := oggFilePath(oggDir, header)
	require.NoError(t, err, "Ogg ファイルのパス")

	f, closeOggFile, err := openOggFile(filePath)
	require.NoError(t, err, "Ogg ファイルの作成")
	defer closeOggFile()

	reader, release, err := opus2ogg(ctx, opusCh, 48000, 1, f, header)
	require.NoError(t, err, "opus2ogg")
	defer reader.Close()
	defer release()

	// Ogg のデータを読み捨てる
	//
	// opus2ogg は io.Pipe で Ogg のデータを返す。読み手がいないと書き込みが止まり、
	// 音声の channel を閉じても goroutine が終了しない
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := reader.Read(buf); err != nil {
				return
			}
		}
	}()

	opusCh <- opus{Payload: payload}

	// 音声の channel を閉じる
	//
	// ctx を終了させるのではなく channel を閉じるのは、音声の送信が正常に終わった経路
	// (io.EOF) を通すためである。ctx を終了させると、ファイルを書き終える前に終了する
	close(opusCh)

	path := oggFilePathForCloseTest(t, oggDir, header)

	// goroutine がファイルを書き終えるまで待つ
	pages := waitUntilLastPageIsEOSForCloseTest(t, path)

	last := pages[len(pages)-1]
	assert.NotZero(t, last.HeaderType&pageHeaderTypeEndOfStream, "最後のページの EOS")

	// ペイロードが 255 バイト以上のページでは、セグメントの表が 2 つ以上になる
	// EOS のページのセグメントの表が、ページの実際の長さと合っているかを確認する
	total := 0
	for _, s := range last.Segments {
		total += int(s)
	}
	assert.Equal(t, total, len(last.Payload), "セグメントの表とペイロードの長さ")
	// 500 バイトのペイロードは、255 バイトのセグメント 1 つと 245 バイトのセグメント 1 つで表される
	assert.Equal(t, 500, total, "ペイロードの長さ")

	// ページが途切れずに読めていることを確認する (位置がずれていれば OggS で始まらない)
	data, err := os.ReadFile(path)
	require.NoError(t, err, "Ogg ファイルの読み込み")
	assert.Equal(t, "OggS", string(data[:4]), "先頭のページ")
}

// TestOggFileOutputWithoutAudioDoesNotLogError は、音声を 1 つも受信せずに終わった場合でも、
// ファイルが閉じられ、エラーのログが出ないことを確認する
//
// 音声を受信する前に ctx が終わる、channel が閉じる、エラーを受け取るのいずれでも、
// OggWriter はページを 1 枚も書かない。
// その状態で最後のページを書き直そうとすると、空のファイルへのシークが失敗し、
// 正常な終了がエラーのログになる。
//
// 修正前は、この経路で seek のエラーが error レベルのログに出ていた。
// ファイルは閉じられていたが、ログだけを見ると閉じ損ねたように見えていた。
func TestOggFileOutputWithoutAudioDoesNotLogError(t *testing.T) {
	// このテストの範囲だけのログを取る
	logs := captureLog(t)

	oggDir := t.TempDir()
	header := soraHeader{
		SoraChannelID:    "ogg-test",
		SoraSessionID:    "NOAUDIO000000000000000001",
		SoraConnectionID: "NOAUDIO000000000000000001",
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opusCh := make(chan opus)

	// 音声を送らずに channel を閉じる
	close(opusCh)

	filePath, err := oggFilePath(oggDir, header)
	require.NoError(t, err, "Ogg ファイルのパス")

	f, closeOggFile, err := openOggFile(filePath)
	require.NoError(t, err, "Ogg ファイルの作成")
	defer closeOggFile()

	reader, release, err := opus2ogg(ctx, opusCh, 48000, 1, f, header)
	require.NoError(t, err, "opus2ogg")
	defer reader.Close()

	// reader を読み捨てると、opus2ogg の goroutine が終了する
	readLoopDone := make(chan struct{})
	go func() {
		defer close(readLoopDone)
		buf := make([]byte, 4096)
		for {
			if _, err := reader.Read(buf); err != nil {
				return
			}
		}
	}()

	// opus2ogg の goroutine が終了するまで待つ
	select {
	case <-readLoopDone:
	case <-time.After(10 * time.Second):
		t.Fatal("opus2ogg の goroutine が終了しなかった")
	}

	// release を呼んで、書き込みの goroutine が OggWriter.Close まで終わるのを待つ
	//
	// release を defer のままにすると、 reader を読み捨てた時点で読み取りの goroutine が
	// 終わり、 OggWriter.Close のログより前に、エラーのログの確認が通ってしまう。
	release()

	// エラーのログが出ていないことを確認する
	//
	// ログのレベルは level フィールドに入る
	var errorEntries []map[string]any
	for _, entry := range logEntriesForTest(logs) {
		if entry["level"] == "error" {
			errorEntries = append(errorEntries, entry)
		}
	}
	assert.Empty(t, errorEntries, "エラーのログ")
}

// writeFailureAfterForTest は、ファイルへの書き込みには成功し、その後で失敗する writer
//
// io.MultiWriter の 2 つ目の writer (pipe) が閉じている場合を再現するために使う。
// モックではなく、テストの確認に必要な最小限の実装である。
//
// io.MultiWriter は、1 つ目の writer への書き込みが成功した後に 2 つ目へ書き込む。
// そのため 2 つ目が失敗すると、1 つ目のファイルにはページが揃い、呼び出し元には
// エラーが返る。この状態では、書き込みに失敗したページがファイルに残っている。
type writeFailureAfterForTest struct {
	// failOn は、この回数目の書き込みで失敗する (1 から数える)
	// それより前の書き込みは、ファイルへ成功する
	failOn int
	// calls は、Write が呼ばれた回数
	calls int
	// file は、書き込みを転送する先
	file *os.File
}

// Write は、failOn 回目の書き込みだけ、ファイルに書いた後にエラーを返す
//
// ファイルへは書き込んでからエラーを返すため、呼び出し元が失敗したと判断したページが
// ファイルには残る。io.MultiWriter の 2 つ目の writer が失敗した場合と同じ状態になる。
func (w *writeFailureAfterForTest) Write(p []byte) (int, error) {
	w.calls++
	n, err := w.file.Write(p)
	if err != nil {
		return n, err
	}
	if w.calls == w.failOn {
		// ファイルには書いたが、2 つ目の writer が失敗したものとして扱う
		return n, errors.New("テスト用の書き込みの失敗")
	}
	return n, nil
}

// TestOggWriterPageWriteFailureDoesNotOverwrite は、ページの書き込みがファイルに届いた後に
// 失敗した場合に、EOS のページでファイルにあるページを上書きしないことを確認する
//
// この状態は、io.MultiWriter の 2 つ目の writer (pipe) が閉じている場合に起きる。
// ファイルにはページが残るが、呼び出し元にはエラーが返る。
//
// 書き込みに失敗したページは、ファイルにあるページと値が一致しない場合がある。
// そのため、最後に書き込みに成功したページの値を記録し、失敗した場合は記録を取り消している。
// 取り消した場合、Close はシークも上書きもせずにファイルを閉じる。
func TestOggWriterPageWriteFailureDoesNotOverwrite(t *testing.T) {
	t.Run("ID ヘッダーのページの書き込みに失敗する", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "hdr-*.ogg")
		require.NoError(t, err, "ファイルの作成")
		name := f.Name()

		// 1 回目の書き込み (ID ヘッダーのページ) はファイルに届いた後に失敗する
		w := &writeFailureAfterForTest{failOn: 1, file: f}
		o, err := NewWithoutHeader(w, 48000, 1)
		require.NoError(t, err, "OggWriter の生成")
		o.fd = f

		require.Error(t, o.WriteHeaders(), "WriteHeaders")

		// 書き込みに成功したページがないため、シークせずにファイルを閉じる
		require.NoError(t, o.Close(), "Close")

		data, err := os.ReadFile(name)
		require.NoError(t, err, "Ogg ファイルの読み込み")

		// ID ヘッダーのページはファイルに残っているが、EOS で上書きされない
		// 上書きが起きると、ページの番号や granule がファイルの内容と食い違う
		pages, err := parseOggPagesForCloseTest(data)
		require.NoError(t, err, "Ogg ページの分割")
		require.Len(t, pages, 1, "Ogg のページ")

		assert.Equal(t, uint8(pageHeaderTypeBeginningOfStream), pages[0].HeaderType, "ページのヘッダーの種別")
		assert.Equal(t, "OpusHead", string(pages[0].Payload[:8]), "ID ヘッダー")
	})

	t.Run("コメントヘッダーのページの書き込みに失敗する", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "hdr-*.ogg")
		require.NoError(t, err, "ファイルの作成")
		name := f.Name()

		// 2 回目の書き込み (コメントヘッダーのページ) はファイルに届いた後に失敗する
		w := &writeFailureAfterForTest{failOn: 2, file: f}
		o, err := NewWithoutHeader(w, 48000, 1)
		require.NoError(t, err, "OggWriter の生成")
		o.fd = f

		require.Error(t, o.WriteHeaders(), "WriteHeaders")

		require.NoError(t, o.Close(), "Close")

		data, err := os.ReadFile(name)
		require.NoError(t, err, "Ogg ファイルの読み込み")

		pages, err := parseOggPagesForCloseTest(data)
		require.NoError(t, err, "Ogg ページの分割")
		require.Len(t, pages, 2, "Ogg のページ")

		// ID ヘッダーは BOS のまま、コメントヘッダーは EOS になっていない
		assert.Equal(t, uint8(pageHeaderTypeBeginningOfStream), pages[0].HeaderType, "ID ヘッダーのページの種別")
		assert.Zero(t, pages[1].HeaderType&pageHeaderTypeEndOfStream, "コメントヘッダーのページの EOS")

		// 上書きが起きていれば、コメントヘッダーのページが EOS のページで置き換わり、
		// ページの数やペイロードが変わる
		assert.Equal(t, "OpusTags", string(pages[1].Payload[:8]), "コメントヘッダー")
	})
}

// TestOggFileOutputWritesEOSAfterPipeFailure は、ファイルへの書き込みが成功した後に
// pipe への書き込みが失敗した場合でも、最後のページが EOS になって保存されることを確認する
//
// 読み手がいらない音声を書くと、 oggPageWriter でファイルへの書き込みは成功した後に
// pipe への書き込みが失敗する。書き込みの失敗として OggWriter に伝えれば、最後のページの
// 記録が取り消され、 EOS のページが書かれないまま、ファイルにページが残る。
// 次の試行のページは、 EOS の無いページの後ろに続くことになる。
func TestOggFileOutputWritesEOSAfterPipeFailure(t *testing.T) {
	oggDir := t.TempDir()
	header := soraHeader{
		SoraChannelID:    "ogg-test",
		SoraSessionID:    "PIPEFAILURE0000000000001",
		SoraConnectionID: "PIPEFAILURE0000000000001",
	}
	path := oggFilePathForCloseTest(t, oggDir, header)

	oggFile, closeOggFile, err := openOggFile(path)
	require.NoError(t, err, "Ogg ファイルの作成")
	defer closeOggFile()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opusCh := make(chan opus)

	reader, release, err := opus2ogg(ctx, opusCh, 48000, 1, oggFile, header)
	require.NoError(t, err, "opus2ogg")

	// 読み手を閉じて、 pipe への書き込みが失敗するようにする
	reader.Close()

	// 音声を 1 つ送って、ファイルにはページが書かれるようにする
	opusCh <- opus{Payload: []byte{0xFC, 0xFF, 0x01}}
	close(opusCh)

	release()

	data, err := os.ReadFile(path)
	require.NoError(t, err, "Ogg ファイルの読み込み")
	pages, err := parseOggPagesForCloseTest(data)
	require.NoError(t, err, "Ogg ページの分割")
	require.NotEmpty(t, pages, "Ogg のページ")

	// 最後のページが EOS になっている
	last := pages[len(pages)-1]
	assert.NotZero(t, last.HeaderType&pageHeaderTypeEndOfStream, "最後のページの EOS")
}

// TestWriteEndOfStreamPageChecksGranuleAndHeaderType は、 writeEndOfStreamPage が
// ファイルにあるページの granule position とヘッダーの種別が記録と一致しない場合に、
// ページを書き換えずにエラーを返すことを確認する
//
// ページの長さ (セグメント数) と serial と index だけを確認した場合、 granule や
// ヘッダーの種別がファイルの値と食い違っていても書き直してしまい、ページの内容が壊れる。
func TestWriteEndOfStreamPageChecksGranuleAndHeaderType(t *testing.T) {
	payload := []byte{0xFC, 0xFF, 0xFE}
	serial := uint32(12345)
	index := uint32(1)
	granule := uint64(960)

	// ページを書き込む元のデータを作る
	page := oggPage{
		written:     true,
		payloadSize: len(payload),
		index:       index,
		granulePos:  granule,
		headerType:  pageHeaderTypeContinuationOfStream,
		serial:      serial,
	}
	data := createEndOfStreamPage(payload, page.headerType, page.granulePos, page.index, page.serial)
	page.fileOffset = int64(len(data))

	t.Run("granule position が一致しない", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "granule-*.ogg")
		require.NoError(t, err, "ファイルの作成")
		defer f.Close()

		// ファイルにあるページの granule position を変える
		corrupted := append([]byte(nil), data...)
		binary.LittleEndian.PutUint64(corrupted[6:], granule+1)
		_, err = f.Write(corrupted)
		require.NoError(t, err, "ページの書き込み")

		err = writeEndOfStreamPage(f, page)
		assert.ErrorIs(t, err, errInvalidOggPage, "granule position が一致しない場合のエラー")

		// ページは書き換えられていない
		got := make([]byte, len(corrupted))
		_, err = f.ReadAt(got, 0)
		require.NoError(t, err, "ページの読み込み")
		assert.Equal(t, corrupted, got, "ページの内容")
	})

	t.Run("ヘッダーの種別が一致しない", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "header-type-*.ogg")
		require.NoError(t, err, "ファイルの作成")
		defer f.Close()

		// ファイルにあるページのヘッダーの種別を変える
		corrupted := append([]byte(nil), data...)
		corrupted[5] = pageHeaderTypeBeginningOfStream
		_, err = f.Write(corrupted)
		require.NoError(t, err, "ページの書き込み")

		err = writeEndOfStreamPage(f, page)
		assert.ErrorIs(t, err, errInvalidOggPage, "ヘッダーの種別が一致しない場合のエラー")

		// ページは書き換えられていない
		got := make([]byte, len(corrupted))
		_, err = f.ReadAt(got, 0)
		require.NoError(t, err, "ページの読み込み")
		assert.Equal(t, corrupted, got, "ページの内容")
	})

	t.Run("serial が一致しない", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "serial-*.ogg")
		require.NoError(t, err, "ファイルの作成")
		defer f.Close()

		// ファイルにあるページの serial を変える
		corrupted := append([]byte(nil), data...)
		binary.LittleEndian.PutUint32(corrupted[14:], serial+1)
		_, err = f.Write(corrupted)
		require.NoError(t, err, "ページの書き込み")

		err = writeEndOfStreamPage(f, page)
		assert.ErrorIs(t, err, errInvalidOggPage, "serial が一致しない場合のエラー")

		// ページは書き換えられていない
		got := make([]byte, len(corrupted))
		_, err = f.ReadAt(got, 0)
		require.NoError(t, err, "ページの読み込み")
		assert.Equal(t, corrupted, got, "ページの内容")
	})

	t.Run("index が一致しない", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "index-*.ogg")
		require.NoError(t, err, "ファイルの作成")
		defer f.Close()

		// ファイルにあるページの index を変える
		corrupted := append([]byte(nil), data...)
		binary.LittleEndian.PutUint32(corrupted[18:], index+1)
		_, err = f.Write(corrupted)
		require.NoError(t, err, "ページの書き込み")

		err = writeEndOfStreamPage(f, page)
		assert.ErrorIs(t, err, errInvalidOggPage, "index が一致しない場合のエラー")

		// ページは書き換えられていない
		got := make([]byte, len(corrupted))
		_, err = f.ReadAt(got, 0)
		require.NoError(t, err, "ページの読み込み")
		assert.Equal(t, corrupted, got, "ページの内容")
	})

	t.Run("セグメント数が一致しない", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "segments-*.ogg")
		require.NoError(t, err, "ファイルの作成")
		defer f.Close()

		// ファイルにあるページのセグメント数を変える
		corrupted := append([]byte(nil), data...)
		corrupted[26]++
		_, err = f.Write(corrupted)
		require.NoError(t, err, "ページの書き込み")

		err = writeEndOfStreamPage(f, page)
		assert.ErrorIs(t, err, errInvalidOggPage, "セグメント数が一致しない場合のエラー")

		// ページは書き換えられていない
		got := make([]byte, len(corrupted))
		_, err = f.ReadAt(got, 0)
		require.NoError(t, err, "ページの読み込み")
		assert.Equal(t, corrupted, got, "ページの内容")
	})
}

// TestOggWriterCloseCallsWriteEndOfStreamOnce は、 writeEndOfStream がエラーを返しても、
// Close を 2 回呼んだときに 1 回しか呼ばれないことを確認する
//
// 本番の opus2ogg は Close を 1 回しか呼ばないが、 Close を複数回呼んでも同じ処理を
// 繰り返さないようにしておく。
func TestOggWriterCloseCallsWriteEndOfStreamOnce(t *testing.T) {
	o, err := NewWithoutHeader(io.Discard, 48000, 1)
	require.NoError(t, err, "OggWriter の生成")

	calls := 0
	o.writeEndOfStream = func() error {
		calls++
		return errInvalidOggPage
	}

	assert.ErrorIs(t, o.Close(), errInvalidOggPage, "1 回目の Close のエラー")
	assert.NoError(t, o.Close(), "2 回目の Close のエラー")
	assert.Equal(t, 1, calls, "writeEndOfStream の呼び出し回数")
}
