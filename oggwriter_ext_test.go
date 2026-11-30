package suzu

import (
	"bytes"
	"testing"

	"github.com/pion/rtp/codecs"
	"github.com/stretchr/testify/assert"
)

// newOggWriterForTest は、書き込み先をメモリにした OggWriter を生成する
// Write の長さの検証は、Ogg のページを書く前に行われるため、Ogg のヘッダーは書き込まない
// テストのログメッセージは日本語にする (AGENTS.md)
func newOggWriterForTest(t *testing.T, buf *bytes.Buffer) *OggWriter {
	t.Helper()

	writer, err := NewWithoutHeader(buf, 48000, 1)
	if err != nil {
		t.Fatalf("OggWriter の生成に失敗した: %v", err)
	}

	return writer
}

// TestOggWriterWriteShortPayload は、長さが不足した Opus ペイロードを書き込んだときに
// インデックスの範囲外参照で panic せず、エラーを返すことを確認する
// この関数は recover されない goroutine から呼ばれるため、panic するとプロセス全体が終了する
func TestOggWriterWriteShortPayload(t *testing.T) {
	t.Run("長さ 0 のペイロードは panic せずにエラーを返す", func(t *testing.T) {
		var buf bytes.Buffer
		writer := newOggWriterForTest(t, &buf)

		// ペイロードが空のとき、TOC バイトを読まずにエラーを返す
		err := writer.Write(&codecs.OpusPacket{Payload: []byte{}})
		if assert.Error(t, err) {
			assert.ErrorIs(t, err, errEmptyOpusPayload)
		}
		// エラーを返した場合はページを書かない
		assert.Equal(t, 0, buf.Len())
	})

	t.Run("長さ 1 で code 3 のペイロードは panic せずにエラーを返す", func(t *testing.T) {
		var buf bytes.Buffer
		writer := newOggWriterForTest(t, &buf)

		// 0x03 の下位 2 ビットが 3 のため、2 バイト目のフレーム数を読もうとする
		// 1 バイトしかないため、panic せずにエラーを返すこと
		err := writer.Write(&codecs.OpusPacket{Payload: []byte{0x03}})
		if assert.Error(t, err) {
			assert.ErrorIs(t, err, errShortOpusPayload)
		}
		assert.Equal(t, 0, buf.Len())
	})

	t.Run("code 0 の 1 バイトのペイロードは書き込める", func(t *testing.T) {
		var buf bytes.Buffer
		writer := newOggWriterForTest(t, &buf)

		// 0x00 の下位 2 ビットが 0 のため、2 バイト目を読まない
		// 1 バイト以上の code 0 から 2 のパケットは、従来どおりエラーにせずに書き込む
		err := writer.Write(&codecs.OpusPacket{Payload: []byte{0x00}})
		assert.NoError(t, err)
		// 1 ページ (ページヘッダーとセグメントテーブルとペイロード) が書き込まれる
		assert.Equal(t, pageHeaderSize+1+1, buf.Len())
	})

	t.Run("code 3 の 2 バイトのペイロードは書き込める", func(t *testing.T) {
		var buf bytes.Buffer
		writer := newOggWriterForTest(t, &buf)

		// 2 バイト以上あれば、2 バイト目のフレーム数を読める
		err := writer.Write(&codecs.OpusPacket{Payload: []byte{0x03, 0x02}})
		assert.NoError(t, err)
		assert.Equal(t, pageHeaderSize+1+2, buf.Len())
	})
}

// FuzzOggWriterWrite は、任意の Opus ペイロードで Write が panic しないことを確認する
// 対象は nil の *codecs.OpusPacket ではなく、ペイロードのバイト列であり、長さ 0 を含む
// 書き込み先はメモリのため、ファイルディスクリプタは使わない
func FuzzOggWriterWrite(f *testing.F) {
	// 修正の対象になった入力と、通常の音声パケットの代表例をシードにする
	f.Add([]byte{0x03})
	f.Add(silentPacket())
	f.Add([]byte{0x00})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, payload []byte) {
		var buf bytes.Buffer
		writer, err := NewWithoutHeader(&buf, 48000, 1)
		if err != nil {
			t.Fatalf("OggWriter の生成に失敗した: %v", err)
		}

		// payload は空になることがあるため、そのままでは nil にならないようにする
		// 空の場合は長さ 0 のペイロードとして扱う
		p := make([]byte, len(payload))
		copy(p, payload)

		// panic しなければよい。返したエラーは検証しない
		_ = writer.Write(&codecs.OpusPacket{Payload: p})
	})
}
