package suzu

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readDumpFile(t *testing.T, filename string, d time.Duration) *io.PipeReader {
	t.Helper()

	f, err := os.Open(filename)
	if err != nil {
		t.Fatal(err)
	}

	scanner := bufio.NewScanner(f)

	r, w := io.Pipe()

	go func() {
		defer w.Close()
		defer f.Close()

		for scanner.Scan() {
			if d > 0 {
				time.Sleep(d)
			}

			b := scanner.Bytes()
			s := struct {
				Payload []byte `json:"payload"`
			}{}
			if err := json.Unmarshal(b, &s); err != nil {
				t.Error(err.Error())
				break
			}

			if _, err := w.Write(s.Payload); err != nil {
				// 停止条件を r.Close() にしているため、io: read/write on closed pipe エラーは出力される
				//t.Log(err.Error())
				fmt.Println(err.Error())
				break
			}
		}

		if err := scanner.Err(); err != nil {
			t.Error(err.Error())
			return
		}
	}()

	return r
}

func TestSpeechHandler(t *testing.T) {
	config := Config{
		Debug:                     true,
		ListenAddr:                "127.0.0.1",
		ListenPort:                48080,
		SkipBasicAuth:             true,
		LogStdout:                 true,
		DumpFile:                  "./test-dump.jsonl",
		TimeToWaitForOpusPacketMs: 500,
	}

	path := "/test"
	serviceType := "test"

	s, err := NewServer(&config, serviceType)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("success", func(t *testing.T) {
		r := readDumpFile(t, "testdata/dump.jsonl", 0)
		defer r.Close()

		req := httptest.NewRequest("POST", path, r)
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler(serviceType, nil)
		err := h(rec, req)
		if assert.NoError(t, err) {
			assert.Equal(t, http.StatusOK, rec.Code)

			delim := []byte("\n")[0]
			var lastMessage string
			for {
				line, err := rec.Body.ReadBytes(delim)
				if err != nil {
					if !assert.ErrorIs(t, err, io.EOF) {
						t.Logf("READ-ERROR: %v\n", err)
					}
					break
				}
				var result TranscriptionResult
				if err := json.Unmarshal(line, &result); err != nil {
					t.Error(err)
				}

				assert.Equal(t, "test", result.Type)
				assert.NotEmpty(t, result.Message)
				lastMessage = result.Message
			}
			// TODO: テストデータは固定のため、すべてのメッセージを確認する
			assert.Equal(t, "n: 3", lastMessage)
		}

	})

	t.Run("unexpected http proto version", func(t *testing.T) {
		logs := captureLog(t)

		r := readDumpFile(t, "testdata/dump.jsonl", 0)
		defer r.Close()

		req := httptest.NewRequest("POST", path, r)
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
		req.Proto = "HTTP/1.1"
		req.ProtoMajor = 1
		req.ProtoMinor = 1
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler(serviceType, nil)
		err := h(rec, req)
		var httpErr *httpError
		if assert.ErrorAs(t, err, &httpErr) {
			assert.Equal(t, http.StatusBadRequest, httpErr.code)
		}

		assert.Contains(t, logs.String(), "INVALID-HTTP-PROTOCOL")
	})

	t.Run("missing sora-audio-streaming-language-code header", func(t *testing.T) {
		logs := captureLog(t)

		r := readDumpFile(t, "testdata/dump.jsonl", 0)
		defer r.Close()

		req := httptest.NewRequest("POST", path, r)
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler(serviceType, nil)
		err := h(rec, req)
		var httpErr *httpError
		if assert.ErrorAs(t, err, &httpErr) {
			assert.Equal(t, http.StatusInternalServerError, httpErr.code)
		}

		assert.Contains(t, logs.String(), "MISSING-SORA-AUDIO-STREAMING-LANGUAGE-CODE")
	})

	t.Run("unsupported language code", func(t *testing.T) {
		r := readDumpFile(t, "testdata/dump.jsonl", 0)
		defer r.Close()

		req := httptest.NewRequest("POST", path, r)
		req.Header.Set("sora-audio-streaming-language-code", "en-JP")
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler(serviceType, nil)
		err := h(rec, req)
		if assert.NoError(t, err) {
			assert.Equal(t, http.StatusOK, rec.Code)
		}
	})

	t.Run("packet read error", func(t *testing.T) {
		r := iotest.ErrReader(errors.New("packet read error"))

		req := httptest.NewRequest("POST", path, r)
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler(serviceType, nil)
		err = h(rec, req)
		if assert.Error(t, err) {
			assert.Equal(t, "packet read error", err.Error())
		}

		// レスポンスのすべての行を確認し、 type: error の結果が 1 行だけで末尾が改行であることを確認する
		assertSingleErrorResultForTest(t, rec.Body.String(), "packet read error")
	})

	t.Run("silent packet", func(t *testing.T) {
		timeout := config.TimeToWaitForOpusPacketMs
		defer func() {
			config.TimeToWaitForOpusPacketMs = timeout
		}()

		config.TimeToWaitForOpusPacketMs = 100

		s, err := NewServer(&config, serviceType)
		if err != nil {
			t.Fatal(err)
		}

		r := readDumpFile(t, "testdata/dump.jsonl", 150*time.Millisecond)
		defer r.Close()

		req := httptest.NewRequest("POST", path, r)
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		ctx := context.Background()
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		req2 := req.WithContext(ctx)
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler(serviceType, nil)
		err = h(rec, req2)
		if assert.NoError(t, err) {
			assert.Equal(t, http.StatusOK, rec.Code)

			delim := []byte("\n")[0]
			for {
				line, err := rec.Body.ReadBytes(delim)
				if err != nil {
					if !assert.ErrorIs(t, err, io.EOF) {
						t.Logf("READ-ERROR: %v\n", err)
					}
					break
				}
				var result TranscriptionResult
				if err := json.Unmarshal(line, &result); err != nil {
					t.Error(err)
				}

				assert.Equal(t, "test", result.Type)
				assert.NotEmpty(t, result.Message)
			}
		}

	})

	t.Run("onresultfunc error", func(t *testing.T) {
		r := readDumpFile(t, "testdata/dump.jsonl", 0)
		defer r.Close()

		req := httptest.NewRequest("POST", path, r)
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler(serviceType, func(ctx context.Context, w io.WriteCloser, chnanelID, connectionID, languageCode string, results any) error {
			return fmt.Errorf("ON-RESULT-ERROR")
		})
		err := h(rec, req)
		if assert.Error(t, err) {
			assert.Equal(t, "ON-RESULT-ERROR", err.Error())
		}

		// レスポンスのすべての行を確認し、 type: error の結果が 1 行だけで末尾が改行であることを確認する
		assertSingleErrorResultForTest(t, rec.Body.String(), "ON-RESULT-ERROR")
	})

	t.Run("stream error", func(t *testing.T) {
		r := readDumpFile(t, "testdata/dump.jsonl", 0)
		defer r.Close()

		req := httptest.NewRequest("POST", path, r)
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler(serviceType, func(ctx context.Context, w io.WriteCloser, chnanelID, connectionID, languageCode string, results any) error {
			go func() {
				defer w.Close()

				encoder := json.NewEncoder(w)
				if err := encoder.Encode(NewSuzuErrorResponse(fmt.Errorf("STREAM-ERROR"))); err != nil {
					return
				}
			}()

			return nil
		})
		err := h(rec, req)
		if assert.NoError(t, err) {
			assert.Equal(t, http.StatusOK, rec.Code)

			delim := []byte("\n")[0]
			for {
				line, err := rec.Body.ReadBytes(delim)
				if err != nil {
					assert.ErrorIs(t, err, io.EOF)
					break
				}

				var result TranscriptionResult
				if err := json.Unmarshal(line, &result); err != nil {
					assert.ErrorIs(t, err, io.EOF)
				}

				assert.Equal(t, "error", result.Type)
				if assert.NotEmpty(t, result.Reason) {
					assert.Equal(t, "STREAM-ERROR", result.Reason)
					assert.Empty(t, result.Message)
				}
			}
		}

	})

	t.Run("connect error returns suzu error status code", func(t *testing.T) {
		// テストのみで使用するステータスコード
		expectedCode := 499
		NewServiceHandlerFuncs.register("test", NewConnectErrorTestHandlerFactory(expectedCode, "CONNECT-ERROR"))
		defer NewServiceHandlerFuncs.register("test", NewTestHandler)

		r := readDumpFile(t, "testdata/dump.jsonl", 0)
		defer r.Close()

		req := httptest.NewRequest("POST", path, r)
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler(serviceType, nil)
		err := h(rec, req)
		if assert.NoError(t, err) {
			assert.Equal(t, expectedCode, rec.Code)
			assert.Empty(t, rec.Body.String())
		}
	})

	t.Run("connect error with invalid suzu error status code returns 500", func(t *testing.T) {
		NewServiceHandlerFuncs.register("test", NewConnectErrorTestHandlerFactory(0, "CONNECT-ERROR-WITH-INVALID-STATUS"))
		defer NewServiceHandlerFuncs.register("test", NewTestHandler)

		r := readDumpFile(t, "testdata/dump.jsonl", 0)
		defer r.Close()

		req := httptest.NewRequest("POST", path, r)
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler(serviceType, nil)
		err := h(rec, req)
		if assert.NoError(t, err) {
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
			assert.Empty(t, rec.Body.String())
		}
	})

	// SuzuError.Code が 1xx の場合は、最終レスポンスのステータスコードにはならないため 500 にする
	// 既存の「connect error with invalid suzu error status code returns 500」は Code が 0 のケースだけを確認している
	t.Run("connect error with informational suzu error status code returns 500", func(t *testing.T) {
		NewServiceHandlerFuncs.register("test", NewConnectErrorTestHandlerFactory(http.StatusEarlyHints, "CONNECT-ERROR-WITH-INFORMATIONAL-STATUS"))
		defer NewServiceHandlerFuncs.register("test", NewTestHandler)

		r := readDumpFile(t, "testdata/dump.jsonl", 0)
		defer r.Close()

		req := httptest.NewRequest("POST", path, r)
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler(serviceType, nil)
		err := h(rec, req)
		if assert.NoError(t, err) {
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
			assert.Empty(t, rec.Body.String())
		}
	})

	// SuzuConfError は設定の不備などで復帰が難しいエラーで、type: error の結果をクライアントに送信してから終了する
	// 原因をアクセスログの error に残すため、ハンドラーは SuzuConfError をそのまま返す
	t.Run("SuzuConfError は type: error の結果を送信してからそのまま返す", func(t *testing.T) {
		gcpConfig := Config{
			ListenAddr: "127.0.0.1",
			// 存在しない認証ファイルを指定して、外部サービスに接続する前に SuzuConfError にする
			GcpCredentialFile: filepath.Join(t.TempDir(), "not-found.json"),
		}
		s, err := NewServer(&gcpConfig, "gcp")
		if err != nil {
			t.Fatalf("サーバーの生成に失敗した: %v", err)
		}

		r := readDumpFile(t, "testdata/dump.jsonl", 0)
		defer r.Close()

		req := httptest.NewRequest("POST", "/speech", r)
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
		req.Proto = "HTTP/2.0"
		req.ProtoMajor = 2
		req.ProtoMinor = 0
		rec := httptest.NewRecorder()

		h := s.createSpeechHandler("gcp", nil)
		err = h(rec, req)

		// type: error の結果を書き込んで送信済みのため、ステータスコードは 200 のまま
		assert.Equal(t, http.StatusOK, rec.Code)

		// 送信した結果と同じ SuzuConfError が返る
		var confErr *SuzuConfError
		if assert.ErrorAs(t, err, &confErr) {
			// レスポンスは type: error の結果 1 行だけで、末尾が改行である
			assertSingleErrorResultForTest(t, rec.Body.String(), confErr.Error())
		}
	})

	t.Run("IsRetryTarget", func(t *testing.T) {
		channelID := "test-channel-id"
		connectionID := "test-connection-id"
		sampleRate := uint32(48000)
		channelCount := uint16(2)
		languageCode := "ja-JP"
		onResultFunc := func(context.Context, io.WriteCloser, string, string, string, any) error { return nil }

		// このハンドラではリトライしないため、常に false を返す
		testCases := []struct {
			Name         string
			RetryTargets []string
			Error        error
			Expect       bool
		}{
			{
				Name:         "retry target is empty",
				RetryTargets: []string{},
				Error:        errors.New(""),
				Expect:       false,
			},
			{
				Name:         "match",
				RetryTargets: []string{"UNEXPECTED-ERROR", "BAD-REQUEST"},
				Error:        errors.New("UNEXPECTED-ERROR"),
				Expect:       false,
			},
			{
				Name:         "mismatched error",
				RetryTargets: []string{"UNEXPECTED-ERROR"},
				Error:        errors.New("ERROR"),
				Expect:       false,
			},
		}

		for _, tc := range testCases {
			t.Run(tc.Name, func(t *testing.T) {
				config := Config{
					RetryTargets: tc.RetryTargets,
				}

				serviceHandler, err := getServiceHandler(serviceType, config, channelID, connectionID, sampleRate, channelCount, languageCode, onResultFunc)
				assert.NoError(t, err)

				assert.Equal(t, tc.Expect, serviceHandler.IsRetryTarget(tc.Error))
			})
		}
	})
}

type ConnectErrorTestHandler struct {
	code    int
	message string
}

func NewConnectErrorTestHandlerFactory(code int, message string) newServiceHandlerFunc {
	return func(Config, string, string, uint32, uint16, string, any) serviceHandlerInterface {
		return &ConnectErrorTestHandler{
			code:    code,
			message: message,
		}
	}
}

func (h *ConnectErrorTestHandler) Handle(context.Context, chan opus, *os.File, soraHeader) (*io.PipeReader, func(), error) {
	return nil, nil, &SuzuError{
		Code:    h.code,
		Message: h.message,
	}
}

func (h *ConnectErrorTestHandler) UpdateRetryCount() int { return 0 }

func (h *ConnectErrorTestHandler) GetRetryCount() int { return 0 }

func (h *ConnectErrorTestHandler) ResetRetryCount() int { return 0 }

func (h *ConnectErrorTestHandler) IsRetryTarget(any) bool { return false }

// assertSingleErrorResultForTest は、レスポンスのボディが type: error の結果 1 行だけで、
// 末尾が改行で終わっていることを確認する
func assertSingleErrorResultForTest(t *testing.T, body string, reason string) {
	t.Helper()
	require.True(t, strings.HasSuffix(body, "\n"), "レスポンスのボディは改行で終わる")
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	require.Len(t, lines, 1, "レスポンスの行数")
	var result TranscriptionResult
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &result), "結果を JSON として解釈できなかった")
	assert.Equal(t, "error", result.Type, "結果の type")
	assert.Equal(t, reason, result.Reason, "結果の reason")
	assert.Empty(t, result.Message, "結果の message")
}

// retryTargetHandleForTest は、 failCalls 回目までの Handle で返す reader を
// リトライ対象のエラーで閉じ、それ以降の Handle で返す reader に結果を 1 つ書いて閉じる
// サービスハンドラー
type retryTargetHandleForTest struct {
	handleCalls int
	retryCount  int
	// failCalls は、 リトライ対象のエラーで reader を閉じる Handle の呼び出し回数
	failCalls int
}

// Handle は、 failCalls 回目までは外部サービスからの切断を表すエラーで reader を閉じ、
// それ以降は結果を 1 つ書いて reader を閉じる
func (h *retryTargetHandleForTest) Handle(context.Context, chan opus, *os.File, soraHeader) (*io.PipeReader, func(), error) {
	h.handleCalls++
	r, w := io.Pipe()
	if h.handleCalls <= h.failCalls {
		// リトライの対象となるエラーで reader を閉じる
		go func() {
			_ = w.CloseWithError(errors.Join(errors.New("stream recv error"), ErrServerDisconnected))
		}()
		return r, nil, nil
	}
	// failCalls 回目を超えた Handle は結果を 1 つ書いて正常に終わる
	go func() {
		if err := json.NewEncoder(w).Encode(NewTestResult("ch_0", "result")); err != nil {
			_ = w.CloseWithError(err)
			return
		}
		_ = w.Close()
	}()
	return r, nil, nil
}

func (h *retryTargetHandleForTest) UpdateRetryCount() int {
	h.retryCount++
	return h.retryCount
}

func (h *retryTargetHandleForTest) GetRetryCount() int     { return h.retryCount }
func (h *retryTargetHandleForTest) ResetRetryCount() int   { h.retryCount = 0; return 0 }
func (h *retryTargetHandleForTest) IsRetryTarget(any) bool { return false }

// TestCreateSpeechHandlerDoesNotSendTypeErrorOnRetry は、リトライの対象となるエラーで
// 再接続に成功した場合に、 type: error の結果をクライアントに送らないことを確認する
//
// リトライの判断をする前に type: error を送ると、再接続に成功してもクライアントに
// エラーが通知されてしまう。
func TestCreateSpeechHandlerDoesNotSendTypeErrorOnRetry(t *testing.T) {
	handler := &retryTargetHandleForTest{failCalls: 1}
	NewServiceHandlerFuncs.register("test", func(Config, string, string, uint32, uint16, string, any) serviceHandlerInterface {
		return handler
	})
	defer NewServiceHandlerFuncs.register("test", NewTestHandler)

	config := Config{
		ListenAddr: "127.0.0.1",
		MaxRetry:   1,
	}
	s, err := NewServer(&config, "test")
	require.NoError(t, err, "サーバーの生成に失敗した")

	req := httptest.NewRequest("POST", "/test", http.NoBody)
	req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
	req.Proto = "HTTP/2.0"
	req.ProtoMajor = 2
	req.ProtoMinor = 0
	rec := httptest.NewRecorder()

	h := s.createSpeechHandler("test", nil)
	err = h(rec, req)
	require.NoError(t, err, "createSpeechHandler のエラー")
	assert.Equal(t, http.StatusOK, rec.Code, "リトライで成功したリクエストのステータスコード")
	assert.Equal(t, 2, handler.handleCalls, "Handle が呼ばれた回数")

	// レスポンスのボディは、 2 回目の結果 1 行だけであり、 type: error の結果を含まない
	body := rec.Body.String()
	assert.NotContains(t, body, `"type":"error"`, "リトライで成功した場合は type: error を送らない")
	require.True(t, strings.HasSuffix(body, "\n"), "レスポンスのボディは改行で終わる")
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	require.Len(t, lines, 1, "レスポンスの行数")
	var result TranscriptionResult
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &result), "結果を JSON として解釈できなかった")
	assert.Equal(t, "test", result.Type, "結果の type")
	assert.Equal(t, "result", result.Message, "2 回目の結果の message")
}

// TestCreateSpeechHandlerSendsSingleTypeErrorWhenNotRetrying は、リトライしない設定のときと
// リトライの上限を超えたときに、 type: error の結果が 1 行だけで、末尾が改行であることを確認する
func TestCreateSpeechHandlerSendsSingleTypeErrorWhenNotRetrying(t *testing.T) {
	for _, tc := range []struct {
		name      string
		maxRetry  int
		failCalls int
		wantCalls int
		wantErr   bool
	}{
		// MaxRetry が 1 未満のときは、 ErrServerDisconnected を受け取ってもリトライしない
		{"max_retry が 1 未満でリトライしない", 0, 1, 1, true},
		// MaxRetry が 1 のときは 1 回リトライし、それでも失敗すると上限を超える
		{"リトライの上限を超える", 1, 2, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := &retryTargetHandleForTest{failCalls: tc.failCalls}
			NewServiceHandlerFuncs.register("test", func(Config, string, string, uint32, uint16, string, any) serviceHandlerInterface {
				return handler
			})
			defer NewServiceHandlerFuncs.register("test", NewTestHandler)

			config := Config{
				ListenAddr: "127.0.0.1",
				MaxRetry:   tc.maxRetry,
			}
			s, err := NewServer(&config, "test")
			require.NoError(t, err, "サーバーの生成に失敗した")

			req := httptest.NewRequest("POST", "/test", http.NoBody)
			req.Header.Set("sora-audio-streaming-language-code", "ja-JP")
			req.Proto = "HTTP/2.0"
			req.ProtoMajor = 2
			req.ProtoMinor = 0
			rec := httptest.NewRecorder()

			h := s.createSpeechHandler("test", nil)
			err = h(rec, req)
			if tc.wantErr {
				assert.ErrorIs(t, err, ErrServerDisconnected, "createSpeechHandler のエラー")
			} else {
				assert.NoError(t, err, "createSpeechHandler のエラー")
			}
			assert.Equal(t, tc.wantCalls, handler.handleCalls, "Handle が呼ばれた回数")

			// レスポンスのボディは type: error の結果 1 行だけで、末尾が改行である
			assertSingleErrorResultForTest(t, rec.Body.String(), "stream recv error")
		})
	}
}
