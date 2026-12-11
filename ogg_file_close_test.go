package suzu

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

// waitUntilFileClosedForCloseTest は、指定したファイルのファイルディスクリプタが
// 閉じられるまで待つ
//
// このプロセスのファイルディスクリプタだけを見るため、他のプロセスの影響は受けない。
// OggWriter.Close は別の goroutine で動くため、閉じられるまで待つ必要がある。
// 待っても閉じられない場合はテストを失敗させる。閉じ損ねを検出するのが目的である。
func waitUntilFileClosedForCloseTest(t *testing.T, path string) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if !isFileOpenForCloseTest(t, path) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("Ogg ファイルのファイルディスクリプタが閉じられなかった: %s", path)
}

// waitUntilLastPageIsEOSForCloseTest は、Ogg ファイルの最後のページが EOS になるまで待つ
//
// ファイルディスクリプタの確認が直ちに終わった場合、Close がまだ EOS のページを
// 書き終えていないことがある。書き終えるまで待ってから判定する。
// ファイルディスクリプタが閉じていることは、EOS のページを書き終えたことを意味しない。
// Close は EOS のページを書いてからファイルを閉じるが、その順序をテストから観測できないため、
// EOS のページが書かれるまで別に待つ。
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

// TestOggFileOutputClosesFileDescriptor は、Ogg ファイルの出力を有効にしたセッションが
// 終わった後に、ファイルディスクリプタが閉じられていることを確認する
//
// 修正前は、opus2ogg が先に pipe を閉じてから OggWriter.Close を呼んでいた。
// OggWriter.Close は EOS のページをファイルと pipe をまとめた io.MultiWriter に書くため、
// 閉じた pipe で失敗し、ファイルを閉じる処理に到達していなかった。
func TestOggFileOutputClosesFileDescriptor(t *testing.T) {
	oggDir := t.TempDir()

	c := Config{
		EnableOggFileOutput: true,
		OggDir:              oggDir,
	}
	header := soraHeader{
		SoraChannelID:    "ogg-test",
		SoraSessionID:    "CLOSEFDTEST00000000000001",
		SoraConnectionID: "CLOSEFDTEST00000000000001",
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opusCh := make(chan opus)

	reader, err := opus2ogg(ctx, opusCh, 48000, 1, c, header)
	require.NoError(t, err, "opus2ogg")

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

	// 音声を 1 つ送る
	//
	// 音声を受信しないと Ogg のページが 1 枚も書かれず、EOS を書く対象がない
	opusCh <- opus{Payload: []byte{0xFC, 0xFF, 0xFE}}

	// 音声の channel を閉じ、opus2ogg の goroutine を終わらせる
	//
	// ctx を終了させるのではなく channel を閉じるのは、音声の送信が正常に終わった経路
	// (io.EOF) を通すためである。ctx を終了させると、ファイルを書き終える前に終了する
	close(opusCh)

	path := oggFilePathForCloseTest(t, oggDir, header)

	// Ogg ファイルのファイルディスクリプタが閉じられるまで待つ
	waitUntilFileClosedForCloseTest(t, path)

	// 保存したファイルの最後のページが EOS になっていることを確認する
	pages := waitUntilLastPageIsEOSForCloseTest(t, path)
	last := pages[len(pages)-1]
	assert.NotZero(t, last.HeaderType&pageHeaderTypeEndOfStream, "最後のページの EOS")
}

// TestOggFileOutputWritesEOSForLargePayload は、ペイロードが 255 バイト以上のページでも、
// 最後のページが正しい位置に EOS として書かれていることを確認する
//
// OggWriter.Close のシーク位置は、ページのセグメント数を使って計算する必要がある。
// 1 セグメントのページを前提にすると、ペイロードが 255 バイト以上のページでは
// 書き込みの位置がずれる。
func TestOggFileOutputWritesEOSForLargePayload(t *testing.T) {
	oggDir := t.TempDir()

	c := Config{
		EnableOggFileOutput: true,
		OggDir:              oggDir,
	}
	header := soraHeader{
		SoraChannelID:    "ogg-test",
		SoraSessionID:    "LARGEPAYLOAD0000000000001",
		SoraConnectionID: "LARGEPAYLOAD0000000000001",
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opusCh := make(chan opus)

	reader, err := opus2ogg(ctx, opusCh, 48000, 1, c, header)
	require.NoError(t, err, "opus2ogg")

	// Ogg のデータを読み捨てる
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, err := reader.Read(buf); err != nil {
				return
			}
		}
	}()

	// 255 バイトを超える音声を送る
	//
	// Opus のパケットは、先頭の 1 バイトが TOC、その後ろがフレームである。
	// 500 バイトの音声を送ることで、ページのペイロードが 255 バイト以上になる
	// 修正前は、シーク位置を lastPayloadSize+pageHeaderSize+1 で求めていたため、
	// ページに 2 つ以上のセグメントがある場合に書き込みの位置がずれていた
	payload := make([]byte, 500)
	payload[0] = 0xFC
	payload[1] = 0xFF
	payload[2] = 0xFE
	opusCh <- opus{Payload: payload}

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
	oggDir := t.TempDir()

	c := Config{
		EnableOggFileOutput: true,
		OggDir:              oggDir,
	}
	header := soraHeader{
		SoraChannelID:    "ogg-test",
		SoraSessionID:    "NOAUDIO000000000000000001",
		SoraConnectionID: "NOAUDIO000000000000000001",
	}

	// このテストの範囲だけのログを取る
	logs := captureLog(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	opusCh := make(chan opus)

	// 音声を送らずに channel を閉じる
	close(opusCh)

	reader, err := opus2ogg(ctx, opusCh, 48000, 1, c, header)
	require.NoError(t, err, "opus2ogg")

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

	path := oggFilePathForCloseTest(t, oggDir, header)

	// ファイルのディスクリプタが閉じられることを確認する
	//
	// 音声がない場合でも、OggWriter はヘッダーのページを書かずに終わるため、
	// EOS を書く対象はない。ファイルが閉じられることだけを確認する
	waitUntilFileClosedForCloseTest(t, path)

	// reader の読み捨てが終わり、opus2ogg の goroutine が終了したことを確認する
	//
	// OggWriter.Close は、ファイルを閉じた後にエラーを返す。そのエラーは opus2ogg の
	// goroutine が記録するため、goroutine が終了してからログを確認する。
	select {
	case <-readLoopDone:
	case <-time.After(10 * time.Second):
		t.Fatal("opus2ogg の goroutine が終了しなかった")
	}

	// goroutine が終了しても、その最後のログの書き込みは並行して進む
	// ログが記録される余地のある短い時間だけ待ってから確認する
	time.Sleep(50 * time.Millisecond)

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
