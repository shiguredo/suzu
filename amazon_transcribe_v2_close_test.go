package suzu

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestAudioSendEndReasonShouldCloseReader は、音声の送信を担当する goroutine の終了理由ごとに、
// 受信側のストリームを閉じるかを確認する
//
// 音声をすべて送り終えた場合は、Amazon Transcribe が返す確定結果を受け取る必要があるため、
// 受信側を閉じない。writer だけを閉じて end-of-stream を送る。
// それ以外の理由で終わった場合は、これ以上受け取る結果がないため、送受信の両方を閉じる。
func TestAudioSendEndReasonShouldCloseReader(t *testing.T) {
	testCases := []struct {
		Name        string
		Reason      audioSendEndReason
		CloseReader bool
	}{
		{
			// 音声の送信を終えた場合は、確定結果を受け取れるよう受信側を閉じない
			Name:        "音声の送信を終えた",
			Reason:      audioSendEndSentAll,
			CloseReader: false,
		},
		{
			// ctx が終了するとこれ以上受け取る結果がないため、両方を閉じる
			Name:        "ctx が終了した",
			Reason:      audioSendEndCanceled,
			CloseReader: true,
		},
		{
			// 読み込みや送信のエラーでも、受け取れる結果はないため両方を閉じる
			Name:        "読み込みまたは送信のエラーで終わった",
			Reason:      audioSendEndFailed,
			CloseReader: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Name, func(t *testing.T) {
			assert.Equal(t, tc.CloseReader, tc.Reason.shouldCloseReader(), "受信側を閉じるか")
		})
	}
}
