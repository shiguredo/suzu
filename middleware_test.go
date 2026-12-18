package suzu

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/assert"
)

// panicHandlerForTest は panic するハンドラー
// スタックトレースにこの関数名が含まれることを確認するため、無名関数ではなく名前付きの関数にする
func panicHandlerForTest(w http.ResponseWriter, r *http.Request) {
	panic("test panic")
}

// scrapeMetricsForTest は既定のレジストリのメトリクスをテキスト形式で取得する
func scrapeMetricsForTest() string {
	rec := httptest.NewRecorder()
	promhttp.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

// responseWriter が送信済みのステータスコードを net/http と同じ規則で記録することを確認する
func TestResponseWriter(t *testing.T) {
	// createSpeechHandler は外部サービス接続成功後に Flush でヘッダーを送信し、
	// その後 WriteHeader で 200 以外を指定することがある
	// 送信済みのステータスコードは変更できないため、記録も 200 のままでなければならない
	t.Run("Flush の後に WriteHeader を呼んでも記録したステータスコードは変わらない", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := newResponseWriter(rec)

		// ハンドラーと同じく http.ResponseController 経由で Flush する
		if err := http.NewResponseController(rw).Flush(); err != nil {
			t.Fatalf("Flush に失敗した: %v", err)
		}

		// Flush でヘッダーを送信済みと判定される
		assert.True(t, rw.headerSent)
		assert.Equal(t, http.StatusOK, rw.statusCode())
		// Flush が元の ResponseWriter まで届いている
		assert.True(t, rec.Flushed)

		// 送信済みの後に別のステータスコードを指定しても無視される
		rw.WriteHeader(http.StatusInternalServerError)

		assert.Equal(t, http.StatusOK, rw.statusCode())
	})

	// SuzuConfError の経路などでは、WriteHeader を呼ばずに結果を Write する
	// net/http はこのとき 200 でヘッダーを送信するため、その後のエラー応答で 500 を記録してはいけない
	t.Run("WriteHeader を呼ばずに Write すると 200 を送信済みとして記録する", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := newResponseWriter(rec)

		n, err := rw.Write([]byte("result\n"))
		if err != nil {
			t.Fatalf("書き込みに失敗した: %v", err)
		}

		assert.True(t, rw.headerSent)
		assert.Equal(t, http.StatusOK, rw.statusCode())
		assert.Equal(t, int64(n), rw.size)

		// 送信済みの後に別のステータスコードを指定しても無視される
		rw.WriteHeader(http.StatusInternalServerError)

		assert.Equal(t, http.StatusOK, rw.statusCode())
	})

	// 委譲先が panic した場合は何も送信されていないため、送信済みとして記録してはいけない
	// 記録してしまうと、recover がヘッダー送信済みと判断して 500 を返さなくなる
	t.Run("委譲先が panic した WriteHeader は送信済みとして記録しない", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := newResponseWriter(rec)

		// httptest.ResponseRecorder も net/http の ResponseWriter と同じく、3 桁でないステータスコードで panic する
		assert.Panics(t, func() {
			rw.WriteHeader(42)
		})

		assert.False(t, rw.headerSent)
	})

	// 101 以外の 1xx は情報レスポンスで、最終レスポンスのステータスコードではない
	// そのため送信済みとして記録せず、その後の WriteHeader で書いた最終ステータスコードを記録する
	//
	// httptest.ResponseRecorder は 1xx を最終レスポンスとして扱い、その後の WriteHeader を反映しない
	// クライアントが受け取るステータスコードは TestMainHandlerInformationalResponse で実際の HTTP サーバーを使い確認する
	t.Run("1xx の WriteHeader の後に別のステータスコードを WriteHeader すると、後のステータスコードを記録する", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := newResponseWriter(rec)

		rw.WriteHeader(http.StatusEarlyHints)
		// 1xx は送信済みのステータスコードとして記録しない
		assert.False(t, rw.headerSent)
		// 何も書き込まずに終了した場合は 200 を返す
		assert.Equal(t, http.StatusOK, rw.statusCode())

		rw.WriteHeader(http.StatusTeapot)
		assert.True(t, rw.headerSent)
		assert.Equal(t, http.StatusTeapot, rw.statusCode())
	})

	// 1xx の後に Flush をした場合は、 net/http が 200 を送る
	// そのため markHeaderSent が 200 を記録する
	// httptest.ResponseRecorder は 1xx の後の Write でエラーを返すため、 Write の場合は
	// TestMainHandlerInformationalResponse で実際の HTTP サーバーを使い確認する
	t.Run("1xx の WriteHeader の後に Flush すると 200 を記録する", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := newResponseWriter(rec)

		rw.WriteHeader(http.StatusEarlyHints)
		if err := http.NewResponseController(rw).Flush(); err != nil {
			t.Fatalf("Flush に失敗した: %v", err)
		}

		assert.True(t, rw.headerSent)
		assert.Equal(t, http.StatusOK, rw.statusCode())
	})

	// 1xx を書き込んだ後に何も書き込まずにハンドラーが終了した場合も、 net/http は 200 を送る
	t.Run("1xx の WriteHeader の後に何も書き込まずに終了しても 200 を返す", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := newResponseWriter(rec)

		rw.WriteHeader(http.StatusEarlyHints)

		assert.False(t, rw.headerSent)
		assert.Equal(t, http.StatusOK, rw.statusCode())
	})

	// 101 は最終レスポンスとして扱い、送信済みとして記録する
	t.Run("101 の WriteHeader は送信済みとして記録する", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := newResponseWriter(rec)

		rw.WriteHeader(http.StatusSwitchingProtocols)

		assert.True(t, rw.headerSent)
		assert.Equal(t, http.StatusSwitchingProtocols, rw.statusCode())
	})
}

// Sora の audio_streaming_url や LB のヘルスチェックのパスに付いた末尾のスラッシュを取り除くことを確認する
func TestRemoveTrailingSlash(t *testing.T) {
	// パーセントエンコードされたスラッシュ (%2F) で終わるパスは、リテラルの末尾のスラッシュではないため取り除かない
	// RawPath が設定されるパスでは、Path と RawPath の両方の末尾のスラッシュを取り除く
	testCases := []struct {
		name       string
		target     string
		path       string
		rawPath    string
		requestURI string
	}{
		{"ルートのパスはそのまま", "/", "/", "", "/"},
		{"末尾がスラッシュでないパスはそのまま", "/speech?q=1", "/speech", "", "/speech?q=1"},
		{"末尾のスラッシュを取り除き、クエリは残す", "/speech/?q=1", "/speech", "", "/speech?q=1"},
		// 取り除くのは 1 つだけ
		{"末尾のスラッシュが 2 つある場合は 1 つだけ取り除く", "/speech//", "/speech/", "", "/speech/"},
		// エンコードされたスラッシュ (%2F) は、リテラルの末尾のスラッシュではないため取り除かない
		{"末尾が %2F のパスは取り除かない", "/speech%2F", "/speech/", "/speech%2F", "/speech%2F"},
		{"末尾が %2F で、その後にリテラルのスラッシュがある場合はそのスラッシュだけを取り除く", "/speech%2F/", "/speech/", "/speech%2F", "/speech%2F"},
		{"エンコードを含むパスの末尾のリテラルのスラッシュは取り除く", "/sp%65ech/", "/speech", "/sp%65ech", "/sp%65ech"},
		{"パスの中に %2F があり、末尾が %2F の場合は取り除かない", "/speech/%2F", "/speech//", "/speech/%2F", "/speech/%2F"},
		// ForceQuery を維持する
		{"クエリが空の ? で終わる場合は、ForceQuery を維持する", "/speech/?", "/speech", "", "/speech?"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.target, nil)
			originalPath := req.URL.Path
			originalRawPath := req.URL.RawPath
			originalRequestURI := req.RequestURI

			got := removeTrailingSlash(req)

			assert.Equal(t, tc.path, got.URL.Path)
			assert.Equal(t, tc.rawPath, got.URL.RawPath)
			assert.Equal(t, tc.requestURI, got.RequestURI)
			// 受け取ったリクエストは書き換えない
			assert.Equal(t, originalPath, req.URL.Path)
			assert.Equal(t, originalRawPath, req.URL.RawPath)
			assert.Equal(t, originalRequestURI, req.RequestURI)
		})
	}
}

// アダプター (errorHandlerFunc) がハンドラーの返したエラーをヘッダーの送信状況に応じて扱うことを確認する
func TestErrorHandlerFunc(t *testing.T) {
	// ヘッダーが未送信の場合、アダプターは httpError 以外のエラーを 500 に変換する
	// 内部エラーの文言はクライアントに返さず、ステータスコードの文言だけを JSON で返す
	// ラッパーを通さずに httptest.ResponseRecorder を直接渡し、アダプターがラッパーを生成する経路も確認する
	t.Run("ヘッダー未送信で httpError 以外のエラーを返すと内部エラーの文言を含めずに JSON で 500 を返す", func(t *testing.T) {
		rec := httptest.NewRecorder()

		h := errorHandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			return errors.New("internal error detail")
		})
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/test", nil))

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		// echo を使用していた頃と同じく、ステータスコードの文言だけを JSON で返す
		assert.Equal(t, "{\"message\":\"Internal Server Error\"}\n", rec.Body.String())
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		// http.Error が付けていた nosniff は付けない
		assert.Empty(t, rec.Header().Get("X-Content-Type-Options"))
	})

	// createSpeechHandler は外部サービス接続成功後に Flush でヘッダーを送信し、その後エラーを返すことがある
	// ヘッダーを送信済みの場合、アダプターはエラー応答を書かずにエラーの記録だけを行う
	t.Run("Flush の後にハンドラーがエラーを返してもエラー応答を書かない", func(t *testing.T) {
		rec := httptest.NewRecorder()
		rw := newResponseWriter(rec)
		handlerErr := errors.New("handler error")

		h := errorHandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
			if err := http.NewResponseController(w).Flush(); err != nil {
				return err
			}
			return handlerErr
		})
		h.ServeHTTP(rw, httptest.NewRequest(http.MethodPost, "/test", nil))

		// Flush で送信した 200 のまま、エラー応答のボディも書かれない
		assert.Empty(t, rec.Body.String())
		// アクセスログに出力するためのエラーは記録されている
		assert.ErrorIs(t, rw.err, handlerErr)
	})
}

// newMainHandler に mux を渡し、recover とアクセスログとメトリクスを確認する
// サーバーを起動せずに呼ぶため、ハンドラーはテストの goroutine で実行される
// そのため再度の panic を assert.PanicsWithValue で捕まえられ、ログもハンドラーの終了時点で出力済みになる
func TestMainHandler(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("GET /panic", http.HandlerFunc(panicHandlerForTest))
	mux.Handle("GET /panic-after-flush", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 書き込みや Flush に失敗した場合は、別の内容で panic させて検証で検出できるようにする
		if _, err := w.Write([]byte("result\n")); err != nil {
			panic(err)
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			panic(err)
		}
		panic("test panic after flush")
	}))
	mux.Handle("GET /abort", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	mux.Handle("POST /bad-request", errorHandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		return newHTTPError(http.StatusBadRequest)
	}))
	mux.Handle("GET /.ok", errorHandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		return nil
	}))
	// 末尾スラッシュの除去と %2F の扱いを確認するためのルート
	mux.Handle("POST /speech", errorHandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		return nil
	}))
	h := newMainHandler(mux, true)

	t.Run("ヘッダー未送信で panic すると 500 を返し、PANIC-RECOVERED とアクセスログの error とメトリクスに記録する", func(t *testing.T) {
		logs := captureLog(t)

		// メトリクスはパッケージで共有するコレクターに記録されるため、前後の差分で確認する
		series := `suzu_http_requests_total{code="500",method="GET",url="/panic"}`
		before, _ := metricValueForTest(t, scrapeMetricsForTest(), series)

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/panic", nil))

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Equal(t, "{\"message\":\"Internal Server Error\"}\n", rec.Body.String())
		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

		entries := logEntries(t, logs)

		// panic の内容とスタックトレースを zerolog に出力する
		panicLogs := findLogs(entries, "PANIC-RECOVERED")
		if assert.Len(t, panicLogs, 1) {
			assert.Equal(t, "error", panicLogs[0]["level"])
			assert.Equal(t, "panic: test panic", panicLogs[0]["error"])
			assert.Equal(t, http.MethodGet, panicLogs[0]["method"])
			assert.Equal(t, "/panic", panicLogs[0]["uri"])
			assert.Equal(t, "192.0.2.1", panicLogs[0]["remote_ip"])

			stack, _ := panicLogs[0]["stack"].(string)
			// スタックトレースには panic したハンドラーのフレームが含まれる
			assert.Contains(t, stack, "panicHandlerForTest")
			// すべての goroutine ではなく、panic した goroutine の分だけを出力する
			// 行末の「created by ... in goroutine N」と区別するため、行頭の見出しだけを数える
			assert.Len(t, regexp.MustCompile(`(?m)^goroutine \d+ \[`).FindAllString(stack, -1), 1)
		}

		// recover の後に記録するアクセスログに、500 と panic の内容が出力される
		accessLogs := findLogs(entries, http.MethodGet)
		if assert.Len(t, accessLogs, 1) {
			assert.Equal(t, float64(http.StatusInternalServerError), accessLogs[0]["status"])
			assert.Equal(t, "panic: test panic", accessLogs[0]["error"])
		}

		// recover の後に記録するメトリクスにも、500 として記録される
		after, ok := metricValueForTest(t, scrapeMetricsForTest(), series)
		if assert.True(t, ok, "系列が出力されていない: %s", series) {
			assert.Equal(t, before+1, after)
		}
	})

	t.Run("ヘッダー送信後に panic してもボディを追記せず、送信済みの 200 を記録する", func(t *testing.T) {
		logs := captureLog(t)

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/panic-after-flush", nil))

		assert.Equal(t, "result\n", rec.Body.String())

		accessLogs := findLogs(logEntries(t, logs), http.MethodGet)
		if assert.Len(t, accessLogs, 1) {
			assert.Equal(t, float64(http.StatusOK), accessLogs[0]["status"])
			assert.Equal(t, "panic: test panic after flush", accessLogs[0]["error"])
		}
	})

	// http.ErrAbortHandler はレスポンスを中断するための panic で、net/http がストリームのリセットや切断を行う
	t.Run("http.ErrAbortHandler は recover した後に再度 panic し、応答もログも書かない", func(t *testing.T) {
		logs := captureLog(t)

		rec := httptest.NewRecorder()
		assert.PanicsWithValue(t, http.ErrAbortHandler, func() {
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/abort", nil))
		})

		assert.Empty(t, rec.Body.String())

		entries := logEntries(t, logs)
		assert.Empty(t, findLogs(entries, "PANIC-RECOVERED"))
		assert.Empty(t, findLogs(entries, http.MethodGet))
	})

	t.Run("アクセスログを remote_ip などのキーで出力し、error と bytes_out にエラー応答を反映する", func(t *testing.T) {
		logs := captureLog(t)

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/bad-request?q=1", strings.NewReader("abc"))
		req.Header.Set("User-Agent", "suzu-test")
		// bytes_in は Content-Length ヘッダーの値で、httptest.NewRequest はヘッダーを設定しないため明示する
		req.Header.Set("Content-Length", "3")
		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		// アクセスログの message は HTTP メソッド
		accessLogs := findLogs(logEntries(t, logs), http.MethodPost)
		if assert.Len(t, accessLogs, 1) {
			accessLog := accessLogs[0]

			keys := make([]string, 0, len(accessLog))
			for key := range accessLog {
				keys = append(keys, key)
			}
			// time はアクセスログではなく、テスト用のロガーの設定 (Timestamp) で付くキー
			assert.ElementsMatch(t, []string{
				"level", "time", "remote_ip", "host", "user_agent", "uri", "status", "error", "latency", "bytes_in", "bytes_out", "message",
			}, keys)

			assert.Equal(t, "info", accessLog["level"])
			// httptest.NewRequest の RemoteAddr は 192.0.2.1:1234 で、ポートを除いたものになる
			assert.Equal(t, "192.0.2.1", accessLog["remote_ip"])
			assert.Equal(t, "example.com", accessLog["host"])
			assert.Equal(t, "suzu-test", accessLog["user_agent"])
			// uri はクエリを含むリクエスト URI
			assert.Equal(t, "/bad-request?q=1", accessLog["uri"])
			assert.Equal(t, float64(http.StatusBadRequest), accessLog["status"])
			assert.Equal(t, "3", accessLog["bytes_in"])
			// latency は time.Duration の文字列表現で、0 より大きい
			latencyText, _ := accessLog["latency"].(string)
			latency, err := time.ParseDuration(latencyText)
			if assert.NoError(t, err) {
				assert.Positive(t, latency)
			}
			// ステータスコードだけのエラーは「400 Bad Request」形式になる
			assert.Equal(t, "400 Bad Request", accessLog["error"])
			// bytes_out は書き込んだエラー応答のボディ ({"message":"Bad Request"} と改行) のバイト数
			assert.Equal(t, float64(len("{\"message\":\"Bad Request\"}\n")), accessLog["bytes_out"])
		}
	})

	// 末尾のスラッシュはルーティングとアクセスログより前に取り除く
	t.Run("末尾スラッシュ付きのパスは取り除いた後のパスでルーティングし、アクセスログの uri にも反映する", func(t *testing.T) {
		logs := captureLog(t)

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/bad-request/?q=1", nil))

		assert.Equal(t, http.StatusBadRequest, rec.Code)

		accessLogs := findLogs(logEntries(t, logs), http.MethodPost)
		if assert.Len(t, accessLogs, 1) {
			assert.Equal(t, "/bad-request?q=1", accessLogs[0]["uri"])
		}
	})

	// ServeMux が直接応答する 404 はアダプターを通らないため、エラーは記録されない
	t.Run("ServeMux が直接応答する 404 ではアクセスログに error を出力しない", func(t *testing.T) {
		logs := captureLog(t)

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/not-found", nil))

		assert.Equal(t, http.StatusNotFound, rec.Code)

		accessLogs := findLogs(logEntries(t, logs), http.MethodGet)
		if assert.Len(t, accessLogs, 1) {
			assert.Equal(t, float64(http.StatusNotFound), accessLogs[0]["status"])
			assert.NotContains(t, accessLogs[0], "error")
		}
	})

	t.Run("/.ok へのリクエストはアクセスログを出力しない", func(t *testing.T) {
		logs := captureLog(t)

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.ok", nil))

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Empty(t, findLogs(logEntries(t, logs), http.MethodGet))
	})

	// パーセントエンコードされたスラッシュ (%2F) は、末尾スラッシュの除去の対象外とする
	// /speech%2F の Path は /speech/ になるが、RawPath は /speech%2F のままであり、
	// EscapedPath も /speech%2F のままなので、/speech のルートに一致させない
	t.Run("末尾の %2F は取り除かず、/speech のルートに一致させない", func(t *testing.T) {
		testCases := []struct {
			name   string
			target string
			code   int
		}{
			{"POST /speech は 200", "/speech", http.StatusOK},
			{"POST /speech/ は末尾のスラッシュを取り除いて 200", "/speech/", http.StatusOK},
			{"POST /speech%2F は 404", "/speech%2F", http.StatusNotFound},
			{"POST /speech%2F/ は末尾のリテラルのスラッシュを取り除いても 404", "/speech%2F/", http.StatusNotFound},
			{"POST /sp%65ech/ は 200", "/sp%65ech/", http.StatusOK},
			{"POST /speech/%2F は 404", "/speech/%2F", http.StatusNotFound},
			{"POST /speech/? はクエリを維持して 200", "/speech/?", http.StatusOK},
		}
		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.target, nil))
				assert.Equal(t, tc.code, rec.Code)
			})
		}
	})
}

// FuzzRemoveTrailingSlash は、removeTrailingSlash が Path と RawPath の整合を保ったまま
// 末尾のスラッシュを 1 つだけ取り除くことを fuzz で確認する
//
// 入力は / で始まるエスケープ済みのパス (クエリを含んでよい) とし、url.ParseRequestURI で解析したものを使う
// 解析に失敗する入力は、テストの対象からのみスキップする
func FuzzRemoveTrailingSlash(f *testing.F) {
	// 末尾スラッシュの除去と %2F の扱いの代表例をシードにする
	for _, target := range []string{
		"/",
		"/speech/",
		"/speech//",
		"/speech%2F",
		"/speech%2F/",
		"/sp%65ech/",
		"/speech/%2F",
		"/speech/?",
	} {
		f.Add(target)
	}

	f.Fuzz(func(t *testing.T, target string) {
		u, err := url.ParseRequestURI(target)
		if err != nil {
			// / で始まる request-target として解析できない入力は、対象外としてスキップする
			t.Skip()
		}

		req := &http.Request{URL: u, RequestURI: target}

		// 元のリクエストの値は、fuzz 関数の中で使い続けられるよう記録しておく
		originalPath := req.URL.Path
		originalRawPath := req.URL.RawPath
		originalRequestURI := req.RequestURI
		// RawPath が Path のエンコードとして正しく、EscapedPath が RawPath を返しているかどうか
		escapedPathWasRawPath := req.URL.RawPath != "" && req.URL.EscapedPath() == req.URL.RawPath

		got := removeTrailingSlash(req)

		// 除去後の EscapedPath をデコードすると Path に一致する
		unescaped, err := url.PathUnescape(got.URL.EscapedPath())
		if err != nil {
			t.Fatalf("EscapedPath をデコードできない: %v (EscapedPath: %q)", err, got.URL.EscapedPath())
		}
		assert.Equal(t, got.URL.Path, unescaped, "EscapedPath をデコードした結果")

		// 除去後の RequestURI を解析し直すと、Path が一致する
		parsedURI, err := url.ParseRequestURI(got.RequestURI)
		if err != nil {
			t.Fatalf("RequestURI を解析できない: %v (RequestURI: %q)", err, got.RequestURI)
		}
		assert.Equal(t, got.URL.Path, parsedURI.Path, "RequestURI から解析した Path")

		// 元の RawPath が EscapedPath として使われていた場合は、除去後も RawPath が EscapedPath として使われる
		if escapedPathWasRawPath && got.URL.RawPath != "" {
			assert.Equal(t, got.URL.RawPath, got.URL.EscapedPath(), "除去後の EscapedPath と RawPath")
		}

		// 受け取ったリクエストは書き換えない
		assert.Equal(t, originalPath, req.URL.Path, "元のリクエストの Path")
		assert.Equal(t, originalRawPath, req.URL.RawPath, "元のリクエストの RawPath")
		assert.Equal(t, originalRequestURI, req.RequestURI, "元のリクエストの RequestURI")
	})
}

// TestMainHandlerInformationalResponse は、1xx を書き込んだ場合に、クライアントが実際に受け取る
// 最終レスポンスのステータスコードが、アクセスログとメトリクスにも記録されることを確認する
//
// httptest.ResponseRecorder は 1xx を最終レスポンスとして扱い、その後の WriteHeader を反映しないため、
// 実際の HTTP サーバーを待ち受けて HTTP/1.1 の http.Client で確認する
// newMainHandler を http.Server の Handler にし、 server_test.go の serveForTest と同じ形で待ち受ける
func TestMainHandlerInformationalResponse(t *testing.T) {
	mux := http.NewServeMux()
	// 1xx の後に別のステータスコードを WriteHeader する
	mux.Handle("GET /info-writeheader", errorHandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusTeapot)
		return nil
	}))
	// 1xx の後に Write する (net/http は 200 を送る)
	mux.Handle("GET /info-write", errorHandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusEarlyHints)
		_, err := w.Write([]byte("result\n"))
		return err
	}))
	// 1xx の後に Flush する (net/http は 200 を送る)
	mux.Handle("GET /info-flush", errorHandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusEarlyHints)
		return http.NewResponseController(w).Flush()
	}))
	// 1xx の後、何も書き込まずに終了する (net/http は 200 を送る)
	mux.Handle("GET /info-only", errorHandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusEarlyHints)
		return nil
	}))
	// 1xx の後にハンドラーがエラーを返す (アダプターがエラー応答を書く)
	mux.Handle("GET /info-error", errorHandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusEarlyHints)
		return newHTTPError(http.StatusBadRequest)
	}))
	// 1xx の後、最終レスポンスの前に panic する (recover が 500 を返す)
	mux.Handle("GET /info-panic", errorHandlerFunc(func(w http.ResponseWriter, r *http.Request) error {
		w.WriteHeader(http.StatusEarlyHints)
		panic("test panic after informational response")
	}))

	server := &http.Server{Handler: newMainHandler(mux, true)}
	baseURL := serveForTest(t, server)
	client := &http.Client{}

	testCases := []struct {
		name       string
		path       string
		wantStatus int
	}{
		{"1xx の後に WriteHeader すると、その最終ステータスコードを受け取る", "/info-writeheader", http.StatusTeapot},
		{"1xx の後に Write すると 200 を受け取る", "/info-write", http.StatusOK},
		{"1xx の後に Flush すると 200 を受け取る", "/info-flush", http.StatusOK},
		{"1xx の後に何も書き込まずに終了すると 200 を受け取る", "/info-only", http.StatusOK},
		{"1xx の後にハンドラーがエラーを返すと、エラー応答のステータスコードを受け取る", "/info-error", http.StatusBadRequest},
		{"1xx の後に panic すると 500 を受け取る", "/info-panic", http.StatusInternalServerError},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)

			series := `suzu_http_requests_total{code="` + strconv.Itoa(tc.wantStatus) + `",method="GET",url="` + tc.path + `"}`
			before, _ := metricValueForTest(t, scrapeMetricsForTest(), series)

			resp, err := client.Get(baseURL + tc.path)
			if err != nil {
				t.Fatalf("リクエストに失敗した: %v", err)
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, resp.Body)

			// クライアントが受け取った最終レスポンスのステータスコード
			assert.Equal(t, tc.wantStatus, resp.StatusCode)

			// アクセスログの status にも、クライアントが受け取ったステータスコードが記録される
			accessLogs := findLogs(logEntries(t, logs), http.MethodGet)
			if assert.Len(t, accessLogs, 1) {
				assert.Equal(t, float64(tc.wantStatus), accessLogs[0]["status"])
			}

			// メトリクスの code ラベルにも記録される
			after, ok := metricValueForTest(t, scrapeMetricsForTest(), series)
			if assert.True(t, ok, "系列が出力されていない: %s", series) {
				assert.Equal(t, before+1, after)
			}
		})
	}
}
