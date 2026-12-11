package suzu

import (
	"errors"

	"github.com/pion/rtp/codecs"
)

// errEmptyOpusPayload は、長さが 0 の Opus ペイロードを受け取ったときのエラー
var errEmptyOpusPayload = errors.New("empty opus payload")

// errShortOpusPayload は、code 3 の Opus ペイロードに必要な長さがないときのエラー
var errShortOpusPayload = errors.New("code 3 opus payload requires 2 bytes or more")

// Write は Opus パケットを 1 ページとして書き込む
// ペイロードの長さが不足している場合は、インデックスの範囲外参照で panic させずにエラーを返す
// この関数は opus2ogg の goroutine から呼ばれ、recover されないため、panic するとプロセス全体が終了する
func (i *OggWriter) Write(opusPacket *codecs.OpusPacket) error {
	payload := opusPacket.Payload

	// TOC バイトを読む前に、ペイロードが空でないことを確認する
	if len(payload) == 0 {
		return errEmptyOpusPayload
	}

	toc := payload[0]
	config := (toc & 0xf8) >> 3
	c := toc & 0x03

	var count uint64
	switch c {
	case 0:
		count = 1
	case 1, 2:
		count = 2
	case 3:
		// code 3 は 2 つ目のバイトにフレーム数を格納するため、2 バイト以上必要とする
		if len(payload) < 2 {
			return errShortOpusPayload
		}

		m := payload[1] & 0x3f
		count = uint64(m)
	}

	// TODO: 値の決定に他の要素が必要ないか確認する
	granulePosition := GranulePosition(config)

	i.previousGranulePosition += count * granulePosition

	// 書き込みに成功したページの値を記録する
	//
	// 書き込みに失敗したページは、ファイルに残っているページと値が一致しない場合がある
	i.recordPage(i.pageIndex, i.previousGranulePosition, pageHeaderTypeContinuationOfStream)
	data := i.createPage(payload, pageHeaderTypeContinuationOfStream, i.previousGranulePosition, i.pageIndex)
	if err := i.writeToStream(data); err != nil {
		i.clearPage()
		return err
	}
	i.pageIndex++
	return nil
}

// config         | frame size | PCM samples
// ---------------+------------+------------
// 16, 20, 24, 28 | 2.5 ms     |  120
// 17, 21, 25, 29 |   5 ms     |  240
// 0, 4, 8        |  10 ms     |  480
// 12, 14         |  10 ms     |  480
// 18, 22, 26, 30 |  10 ms     |  480
// 1, 5, 9        |  20 ms     |  960
// 13, 15         |  20 ms     |  960
// 19, 23, 27, 31 |  20 ms     |  960
// 2, 6, 10       |  40 ms     | 1920
// 3, 7, 11       |  60 ms     | 2880

func GranulePosition(config byte) uint64 {
	// TODO: 値の決定に他の要素が必要ないか確認する
	var granulePosition uint64
	switch config {
	case 16, 20, 24, 28:
		granulePosition = 120
	case 17, 21, 25, 29:
		granulePosition = 240
	case 0, 4, 8, 12, 14, 18, 22, 26, 30:
		granulePosition = 480
	case 1, 5, 9, 13, 15, 19, 23, 27, 31:
		granulePosition = 960
	case 2, 6, 10:
		granulePosition = 1920
	case 3, 7, 11:
		granulePosition = 2880
	}

	return granulePosition
}
