package suzu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync"
)

func init() {
	NewServiceHandlerFuncs.register("test", NewTestHandler)
}

type TestHandler struct {
	Config Config

	ChannelID    string
	ConnectionID string
	SampleRate   uint32
	ChannelCount uint16
	LanguageCode string
	RetryCount   int
	mu           sync.Mutex

	OnResultFunc func(context.Context, io.WriteCloser, string, string, string, any) error
}

func NewTestHandler(config Config, channelID, connectionID string, sampleRate uint32, channelCount uint16, languageCode string, onResultFunc any) serviceHandlerInterface {
	return &TestHandler{
		Config:       config,
		ChannelID:    channelID,
		ConnectionID: connectionID,
		SampleRate:   sampleRate,
		ChannelCount: channelCount,
		LanguageCode: languageCode,
		OnResultFunc: onResultFunc.(func(context.Context, io.WriteCloser, string, string, string, any) error),
	}
}

type TestResult struct {
	ChannelID *string `json:"channel_id,omitempty"`
	TranscriptionResult
}

func NewTestResult(channelID, message string) TestResult {
	return TestResult{
		TranscriptionResult: TranscriptionResult{
			Type:    "test",
			Message: message,
		},
		ChannelID: &channelID,
	}
}

func (h *TestHandler) UpdateRetryCount() int {
	defer h.mu.Unlock()
	h.mu.Lock()
	h.RetryCount++
	return h.RetryCount
}

func (h *TestHandler) GetRetryCount() int {
	return h.RetryCount
}

func (h *TestHandler) ResetRetryCount() int {
	defer h.mu.Unlock()
	h.mu.Lock()
	h.RetryCount = 0
	return h.RetryCount
}

// IsRetryTarget は本ハンドラではリトライしないため、常に false を返す
func (h *TestHandler) IsRetryTarget(any) bool {
	return false
}

// Handle は受信した音声をそのまま結果として返す
//
// test は音声を Ogg に変換しないため、 Ogg ファイルの保存先は使わない。
func (h *TestHandler) Handle(ctx context.Context, opusCh chan opus, _ *os.File, _ soraHeader) (*io.PipeReader, func(), error) {
	r, w := io.Pipe()

	reader := opusChannelToIOReadCloser(ctx, opusCh)

	go func() {
		encoder := json.NewEncoder(w)

		for {
			buf := make([]byte, FrameSize)
			n, err := reader.Read(buf)
			if err != nil {
				// エラーは CloseWithError で伝える。 type: error の結果を書くかどうかは createSpeechHandler がエラーの種類で決める
				w.CloseWithError(err)
				return
			}

			if n > 0 {
				message := fmt.Sprintf("n: %d", n)
				channelID := &[]string{"ch_0"}[0]
				result := NewTestResult(*channelID, message)

				if h.OnResultFunc != nil {
					if err := h.OnResultFunc(ctx, w, h.ChannelID, h.ConnectionID, h.LanguageCode, result); err != nil {
						// エラーは CloseWithError で伝える。 type: error の結果を書くかどうかは createSpeechHandler がエラーの種類で決める
						w.CloseWithError(err)
						return
					}
				} else {
					if err := encoder.Encode(result); err != nil {
						w.CloseWithError(err)
						return
					}
				}
			}
		}
	}()

	return r, nil, nil
}
