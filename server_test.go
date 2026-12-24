package suzu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serveForTest は server を 127.0.0.1 の空いているポートで待ち受け、そのベース URL を返す
// テストの終了時にサーバーを閉じ、Serve の終了まで待つ
func serveForTest(t *testing.T, server *http.Server) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("待ち受けに失敗した: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := server.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("サーバーが予期せず終了した: %v", err)
		}
	}()

	t.Cleanup(func() {
		server.Close()
		<-done
	})

	return "http://" + ln.Addr().String()
}

// newH2CClientForTest は HTTP/2 over TCP (h2c) で接続するクライアントを返す
// テストの終了時にアイドル接続を閉じる
func newH2CClientForTest(t *testing.T) *http.Client {
	t.Helper()

	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	transport := &http.Transport{Protocols: protocols}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

// fetchMetricsForTest は Exporter の /metrics をテキスト形式で取得する
func fetchMetricsForTest(t *testing.T, client *http.Client, exporterURL string) string {
	t.Helper()

	resp, err := client.Get(exporterURL + "/metrics")
	if err != nil {
		t.Fatalf("メトリクスの取得に失敗した: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("メトリクスの取得で 200 以外が返った: %d", resp.StatusCode)
	}

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("メトリクスの読み込みに失敗した: %v", err)
	}
	return string(b)
}

// metricValueForTest はテキスト形式のメトリクスから series の値を返す
// series は名前とラベルを含む系列 (suzu_http_requests_total{code="200",method="GET",url="/.ok"} など)
// ラベルは Prometheus の出力と同じ順に書くこと (通常のラベルは名前の昇順 (code、method、url) で、ヒストグラムの le は最後)
// 系列が出力されていない場合は 2 つ目の戻り値に false を返す
func metricValueForTest(t *testing.T, metrics, series string) (float64, bool) {
	t.Helper()

	for line := range strings.SplitSeq(metrics, "\n") {
		v, found := strings.CutPrefix(line, series+" ")
		if !found {
			continue
		}
		// 値は 2.7541e-05 のような指数表記になることがあるため、浮動小数点数として解釈する
		value, err := strconv.ParseFloat(v, 64)
		if err != nil {
			t.Fatalf("メトリクスの値を解釈できなかった: %s: %v", line, err)
		}
		return value, true
	}
	return 0, false
}

// TestSpeechHandler と TestHealthcheckHandler はハンドラーを直接呼ぶため、ルーティングとミドルウェアを通らない
// ここでは NewServer が組み立てた http.Server を実際に待ち受け、標準ライブラリの HTTP クライアントで確認する
func TestServer(t *testing.T) {
	config := Config{
		ListenAddr: "127.0.0.1",
		// 無音パケットを挿入しないようにして、送信したパケットの分だけ結果が返るようにする
		// Config をリテラルで作ると無音パケットの間隔が 0 になり、無音パケットが絶えず挿入される
		DisableSilentPacket: true,
		// /dump のダンプファイルは追記されるため、テストごとに新しいファイルにする
		DumpFile: filepath.Join(t.TempDir(), "dump.jsonl"),
	}

	s, err := NewServer(&config, "test")
	if err != nil {
		t.Fatalf("サーバーの生成に失敗した: %v", err)
	}

	mainURL := serveForTest(t, s.mainServer)
	exporterURL := serveForTest(t, s.exporterServer)

	// HTTP/2 over TCP (h2c) で接続するクライアント
	h2cClient := newH2CClientForTest(t)

	// HTTP/1.1 で接続するクライアント
	// Exporter は Protocols を設定していないため HTTP/2 over TCP (h2c) を受け付けず、Exporter への接続にもこれを使う
	http1Protocols := new(http.Protocols)
	http1Protocols.SetHTTP1(true)
	http1Transport := &http.Transport{Protocols: http1Protocols}
	t.Cleanup(http1Transport.CloseIdleConnections)
	http1Client := &http.Client{Transport: http1Transport}

	t.Run("POST /test の結果を HTTP/2 over TCP で逐次受信できる", func(t *testing.T) {
		// リクエストボディを閉じない限りハンドラーは終了しないため、
		// ボディを送信している途中で結果を受信できれば、レスポンスは逐次送信されている
		pr, pw := io.Pipe()
		defer pw.Close()

		// レスポンスがまとめて送信される場合、ヘッダーや結果を受信できずに待ち続けるため、期限を設けて失敗させる
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		// HTTP/2 の Transport は、レスポンスヘッダーを受信した後はリクエストボディを送り終えるまで ctx を見ない
		// 期限を過ぎたらリクエストボディを閉じて、待ち続けているボディの読み込みをエラーで終わらせる
		stop := context.AfterFunc(ctx, func() {
			pw.CloseWithError(ctx.Err())
		})
		defer stop()

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, mainURL+"/test", pr)
		if err != nil {
			t.Fatalf("リクエストの生成に失敗した: %v", err)
		}
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")

		// ヘッダーは外部サービスへの接続成功後に送信される
		// test サービスは外部サービスに接続せず、音声を待たずに接続に成功するため、ボディを送信する前にレスポンスを受け取れる
		resp, err := h2cClient.Do(req)
		if err != nil {
			t.Fatalf("リクエストに失敗した: %v", err)
		}
		defer resp.Body.Close()

		assert.Equal(t, 2, resp.ProtoMajor)
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

		body := bufio.NewReader(resp.Body)

		// パケットを 1 つ送信するたびに、その結果を 1 行受信できることを確認する
		for range 3 {
			if _, err := pw.Write(silentPacket()); err != nil {
				t.Fatalf("パケットの送信に失敗した: %v", err)
			}

			line, err := body.ReadBytes('\n')
			if err != nil {
				t.Fatalf("リクエストボディの送信中に結果を受信できなかった: %v", err)
			}

			var result TranscriptionResult
			if err := json.Unmarshal(line, &result); err != nil {
				t.Fatalf("結果を JSON として解釈できなかった: %v", err)
			}
			assert.Equal(t, "test", result.Type)
			// 無音パケットは 3 バイト
			assert.Equal(t, "n: 3", result.Message)
		}

		// リクエストボディを閉じるとハンドラーが終了し、レスポンスも終了する
		if err := pw.Close(); err != nil {
			t.Fatalf("リクエストボディを閉じられなかった: %v", err)
		}
		rest, err := io.ReadAll(body)
		if err != nil {
			t.Fatalf("レスポンスボディの読み込みに失敗した: %v", err)
		}
		assert.Empty(t, rest)
	})

	// /dump は受信した音声をダンプファイルに書き込み、同じ内容を結果として返す
	// 結果の channel_id と connection_id は、Sora が付与するリクエストヘッダーから取り出した値になる
	t.Run("POST /dump は Sora のヘッダーの値を含むダンプを返し、ダンプファイルに書き込む", func(t *testing.T) {
		// 1 回の読み込みで受信できるように、パケットは 1 つだけ送る
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, mainURL+"/dump", bytes.NewReader(silentPacket()))
		if err != nil {
			t.Fatalf("リクエストの生成に失敗した: %v", err)
		}
		req.Header.Set("sora-channel-id", "test-channel-id")
		req.Header.Set("sora-connection-id", "test-connection-id")
		req.Header.Set("sora-audio-streaming-language-code", "ja-JP")

		resp, err := h2cClient.Do(req)
		if err != nil {
			t.Fatalf("リクエストに失敗した: %v", err)
		}
		defer resp.Body.Close()

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("レスポンスボディの読み込みに失敗した: %v", err)
		}

		var result PacketDumpResult
		if err := json.Unmarshal(body, &result); err != nil {
			t.Fatalf("結果を JSON として解釈できなかった: %v", err)
		}
		assert.Equal(t, "test-channel-id", result.ChannelID)
		assert.Equal(t, "test-connection-id", result.ConnectionID)
		assert.Equal(t, "ja-JP", result.LanguageCode)
		assert.Equal(t, silentPacket(), result.Payload)

		// ダンプファイルには結果と同じ内容が書き込まれる
		// ダンプファイルに書き込んでから結果を送信するため、結果を受信した時点で書き込みは終わっている
		dump, err := os.ReadFile(config.DumpFile)
		if err != nil {
			t.Fatalf("ダンプファイルの読み込みに失敗した: %v", err)
		}
		assert.Equal(t, string(body), string(dump))
	})

	// /speech は HTTP/2 必須のため、HTTP/1.1 のリクエストはアダプターが 400 に変換する
	t.Run("HTTP/1.1 での POST /speech は 400 になる", func(t *testing.T) {
		resp, err := http1Client.Post(mainURL+"/speech", "application/octet-stream", nil)
		if err != nil {
			t.Fatalf("リクエストに失敗した: %v", err)
		}
		defer resp.Body.Close()

		assert.Equal(t, 1, resp.ProtoMajor)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

		// ボディは echo を使用していた頃と同じく、http.StatusText の文言だけを含む JSON になる
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("レスポンスボディの読み込みに失敗した: %v", err)
		}
		assert.Equal(t, "{\"message\":\"Bad Request\"}\n", string(body))
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
		// http.Error が付けていた nosniff は付けない
		assert.Empty(t, resp.Header.Get("X-Content-Type-Options"))
	})

	// echo を使用していた頃と同じく、メインサーバーと Exporter の 404 / 405 も JSON で返す
	// ServeMux の応答を差し替えるため、ハンドラーを通る 400 などのエラー応答と同じ形式になることを確認する
	t.Run("メインサーバーと Exporter の 404 / 405 を JSON で返す", func(t *testing.T) {
		testCases := []struct {
			baseURL    string
			method     string
			path       string
			statusCode int
			message    string
		}{
			{mainURL, http.MethodGet, "/not-found", http.StatusNotFound, "Not Found"},
			{mainURL, http.MethodGet, "/speech", http.StatusMethodNotAllowed, "Method Not Allowed"},
			{exporterURL, http.MethodGet, "/not-found", http.StatusNotFound, "Not Found"},
			{exporterURL, http.MethodGet, "/metrics/not-found", http.StatusNotFound, "Not Found"},
			// 登録したパスへのメソッド違いは 405 になる
			{exporterURL, http.MethodPost, "/metrics", http.StatusMethodNotAllowed, "Method Not Allowed"},
		}
		for _, tc := range testCases {
			req, err := http.NewRequestWithContext(t.Context(), tc.method, tc.baseURL+tc.path, nil)
			if err != nil {
				t.Fatalf("リクエストの生成に失敗した: %v", err)
			}
			resp, err := http1Client.Do(req)
			if err != nil {
				t.Fatalf("リクエストに失敗した: %v", err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("レスポンスボディの読み込みに失敗した: %v", err)
			}

			assert.Equal(t, tc.statusCode, resp.StatusCode, "%s %s のステータスコード", tc.method, tc.path)
			assert.Equal(t, "application/json", resp.Header.Get("Content-Type"), "%s %s の Content-Type", tc.method, tc.path)
			assert.Empty(t, resp.Header.Get("X-Content-Type-Options"), "%s %s の nosniff", tc.method, tc.path)
			// ボディはステータスコードの文言だけを含む JSON で、末尾に改行が付く
			assert.Equal(t, fmt.Sprintf("{\"message\":%q}\n", tc.message), string(body), "%s %s のボディ", tc.method, tc.path)
			// 405 の場合は Allow ヘッダーが残る
			if tc.statusCode == http.StatusMethodNotAllowed {
				assert.NotEmpty(t, resp.Header.Get("Allow"), "%s %s の Allow ヘッダー", tc.method, tc.path)
			}
		}
	})

	// Sora の audio_streaming_url や LB のヘルスチェックのパスを末尾スラッシュ付きで設定していても受け付ける
	t.Run("末尾スラッシュ付きのパスを末尾スラッシュなしのルートとして受け付ける", func(t *testing.T) {
		// /speech/ は /speech のハンドラーに届き、HTTP/1.1 のため 400 になる
		resp, err := http1Client.Post(mainURL+"/speech/", "application/octet-stream", nil)
		if err != nil {
			t.Fatalf("リクエストに失敗した: %v", err)
		}
		resp.Body.Close()
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

		// /.ok/ は /.ok のハンドラーに届く
		resp, err = http1Client.Get(mainURL + "/.ok/")
		if err != nil {
			t.Fatalf("リクエストに失敗した: %v", err)
		}
		resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	})

	// 登録したパスへの OPTIONS には、受け付けるメソッドを Allow ヘッダーに入れて 204 を返す
	// メソッドが合わない 405 の Allow ヘッダーにも OPTIONS が入る
	t.Run("OPTIONS に 204 と Allow ヘッダーを返し、405 の Allow ヘッダーにも OPTIONS を含める", func(t *testing.T) {
		testCases := []struct {
			baseURL    string
			method     string
			path       string
			statusCode int
			allow      string
		}{
			{mainURL, http.MethodOptions, "/speech", http.StatusNoContent, "OPTIONS, POST"},
			// ServeMux は GET のルートを HEAD にも一致させるため、HEAD も含める
			{mainURL, http.MethodOptions, "/.ok", http.StatusNoContent, "GET, HEAD, OPTIONS"},
			{mainURL, http.MethodGet, "/speech", http.StatusMethodNotAllowed, "OPTIONS, POST"},
			// 登録していないパスは 404 のまま
			{mainURL, http.MethodOptions, "/not-found", http.StatusNotFound, ""},
			{exporterURL, http.MethodOptions, "/metrics", http.StatusNoContent, "GET, HEAD, OPTIONS"},
		}
		for _, tc := range testCases {
			req, err := http.NewRequestWithContext(t.Context(), tc.method, tc.baseURL+tc.path, nil)
			if err != nil {
				t.Fatalf("リクエストの生成に失敗した: %v", err)
			}
			resp, err := http1Client.Do(req)
			if err != nil {
				t.Fatalf("リクエストに失敗した: %v", err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("レスポンスボディの読み込みに失敗した: %v", err)
			}

			assert.Equal(t, tc.statusCode, resp.StatusCode, "%s %s のステータスコード", tc.method, tc.path)
			assert.Equal(t, tc.allow, resp.Header.Get("Allow"), "%s %s の Allow ヘッダー", tc.method, tc.path)
			if tc.statusCode == http.StatusNoContent {
				assert.Empty(t, body, "%s %s のボディ", tc.method, tc.path)
			}
		}
	})

	// メトリクスはパッケージで共有するコレクターに記録され、他のテストのリクエストも含まれる
	// そのため、このサブテストのリクエストの前後で値を取得し、差分で確認する
	t.Run("Exporter の /metrics から suzu_http_* を取得でき、ラベルの値が制限されている", func(t *testing.T) {
		before := fetchMetricsForTest(t, http1Client, exporterURL)

		// url ラベルと method ラベルを確認するためのリクエストを送り、ステータスコードもあわせて確認する
		// 404 と 405 は ServeMux が直接応答し、アダプターを通らない
		testCases := []struct {
			client     *http.Client
			method     string
			path       string
			body       []byte
			statusCode int
		}{
			// ルートにマッチする
			{h2cClient, http.MethodGet, "/.ok", nil, http.StatusOK},
			// どのルートにもマッチしない
			{h2cClient, http.MethodGet, "/not-found", nil, http.StatusNotFound},
			// パスはルートに一致するが、メソッドが合わずに 405 になる
			{h2cClient, http.MethodGet, "/speech", nil, http.StatusMethodNotAllowed},
			// net/http が定数として定義していないメソッド
			{h2cClient, "FOO", "/speech", nil, http.StatusMethodNotAllowed},
			// ルートにマッチし、アダプターが 400 を返す
			// リクエストサイズを確認するため、ヘッダーを含めて 2 KB を超え 5 KB 以下になるボディを付ける
			{http1Client, http.MethodPost, "/speech", bytes.Repeat([]byte("a"), 3000), http.StatusBadRequest},
		}
		// GET /.ok のレスポンスボディのバイト数 (response_size_bytes の確認に使う)
		var okBodySize int
		// GET /.ok の、クライアントがリクエストを送信してからレスポンスボディを読み終えるまでの往復時間
		// (request_duration_seconds の確認に使う)
		var okRoundTrip time.Duration
		for _, tc := range testCases {
			req, err := http.NewRequestWithContext(t.Context(), tc.method, mainURL+tc.path, bytes.NewReader(tc.body))
			if err != nil {
				t.Fatalf("リクエストの生成に失敗した: %v", err)
			}
			start := time.Now()
			resp, err := tc.client.Do(req)
			if err != nil {
				t.Fatalf("リクエストに失敗した: %v", err)
			}
			body, err := io.ReadAll(resp.Body)
			roundTrip := time.Since(start)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("レスポンスボディの読み込みに失敗した: %v", err)
			}

			assert.Equal(t, tc.statusCode, resp.StatusCode, "%s %s のステータスコード", tc.method, tc.path)
			if tc.path == "/.ok" {
				okBodySize = len(body)
				okRoundTrip = roundTrip
			}
		}

		after := fetchMetricsForTest(t, http1Client, exporterURL)

		// series の値が前後で delta だけ増えていることを確認する
		assertIncreased := func(series string, delta float64) {
			t.Helper()
			beforeValue, _ := metricValueForTest(t, before, series)
			afterValue, ok := metricValueForTest(t, after, series)
			if assert.True(t, ok, "系列が出力されていない: %s", series) {
				assert.Equal(t, beforeValue+delta, afterValue, "系列の値の増分: %s", series)
			}
		}

		// ルートにマッチした場合はルートのパスが入る
		assertIncreased(`suzu_http_requests_total{code="200",method="GET",url="/.ok"}`, 1)
		// ルートにマッチしなかった場合は、リクエストパスではなく unknown が入る
		assertIncreased(`suzu_http_requests_total{code="404",method="GET",url="unknown"}`, 1)
		// メソッドだけが合わない 405 も、ルートにはマッチしていないため unknown が入る
		assertIncreased(`suzu_http_requests_total{code="405",method="GET",url="unknown"}`, 1)
		// net/http が定数として定義していないメソッドは unknown にまとめられる
		assertIncreased(`suzu_http_requests_total{code="405",method="unknown",url="unknown"}`, 1)

		// POST のパターンからメソッドを除いたパスが url に入り、アダプターが返した 400 が code に入る
		assertIncreased(`suzu_http_requests_total{code="400",method="POST",url="/speech"}`, 1)

		// レスポンスサイズはボディのバイト数
		assertIncreased(`suzu_http_response_size_bytes_sum{code="200",method="GET",url="/.ok"}`, float64(okBodySize))
		// リクエストサイズにはボディのサイズが含まれ、2 KB を超え 5 KB 以下のバケットに入る
		// le="2048" は増えていないこと (増分が 0) を確認する
		assertIncreased(`suzu_http_request_size_bytes_bucket{code="400",method="POST",url="/speech",le="2048"}`, 0)
		assertIncreased(`suzu_http_request_size_bytes_bucket{code="400",method="POST",url="/speech",le="5120"}`, 1)

		// リクエストの処理時間は秒で記録される
		// 計測の開始はリクエストの受信後で、計測はハンドラーが終了してレスポンスの終わりを送る前に確定するため、
		// サーバーが計測する処理時間はクライアントの往復時間に収まる
		// ミリ秒で記録すると値が 1000 倍になり、往復時間を大きく超える
		beforeDuration, _ := metricValueForTest(t, before, `suzu_http_request_duration_seconds_sum{code="200",method="GET",url="/.ok"}`)
		afterDuration, ok := metricValueForTest(t, after, `suzu_http_request_duration_seconds_sum{code="200",method="GET",url="/.ok"}`)
		if assert.True(t, ok, "処理時間の系列が出力されていない") {
			assert.Greater(t, afterDuration-beforeDuration, 0.0)
			assert.LessOrEqual(t, afterDuration-beforeDuration, okRoundTrip.Seconds(), "処理時間がクライアントの往復時間を超えている")
		}

		// 処理時間のバケットは prometheus.DefBuckets (5 ms から 10 秒)
		assertIncreased(`suzu_http_request_duration_seconds_count{code="200",method="GET",url="/.ok"}`, 1)
		for _, le := range []string{"0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2.5", "5", "10", "+Inf"} {
			_, ok := metricValueForTest(t, after, `suzu_http_request_duration_seconds_bucket{code="200",method="GET",url="/.ok",le="`+le+`"}`)
			assert.True(t, ok, "処理時間のバケットの境界が出力されていない: %s", le)
		}

		// サイズのバケットの境界は 1 KB (1024 バイト) から 10 MB
		for _, le := range []string{"1024", "2048", "5120", "10240", "102400", "512000", "1.048576e+06", "2.62144e+06", "5.24288e+06", "1.048576e+07", "+Inf"} {
			_, ok := metricValueForTest(t, after, `suzu_http_response_size_bytes_bucket{code="200",method="GET",url="/.ok",le="`+le+`"}`)
			assert.True(t, ok, "バケットの境界が出力されていない: %s", le)
		}

		// リクエストパスやメソッドがそのままラベルに入ることはない
		assert.NotContains(t, after, `url="/not-found"`)
		assert.NotContains(t, after, `method="FOO"`)
		// Exporter へのリクエストはメトリクスの計測対象にしない
		assert.NotContains(t, after, `url="/metrics"`)
	})
}

// sora-session-id は Ogg ファイルの出力時のファイル名にだけ使われるため、Ogg ファイルの出力を有効にして確認する
// あわせて /speech に NewServer で指定したサービスが割り当てられることも確認する
func TestServerOggFileOutput(t *testing.T) {
	setAwsEnvForTest(t, "")

	config := Config{
		ListenAddr: "127.0.0.1",
		// Config をリテラルで作ると無音パケットの間隔が 0 になり、空のボディでも無音パケットを受信して外部サービスへの接続に進む場合がある
		// そのため無音パケットを挿入しないようにする
		DisableSilentPacket: true,
		EnableOggFileOutput: true,
		OggDir:              t.TempDir(),
	}

	// aws サービスは Ogg ファイルを作ってから最初の音声を待ち、音声を受信してから外部サービスに接続する
	// ボディを空にすると、Ogg ファイルを作った後、外部サービスに接続する前に EOF で終了する
	s, err := NewServer(&config, "aws")
	if err != nil {
		t.Fatalf("サーバーの生成に失敗した: %v", err)
	}
	mainURL := serveForTest(t, s.mainServer)

	h2cClient := newH2CClientForTest(t)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, mainURL+"/speech", http.NoBody)
	if err != nil {
		t.Fatalf("リクエストの生成に失敗した: %v", err)
	}
	req.Header.Set("sora-channel-id", "test-channel-id")
	req.Header.Set("sora-session-id", "test-session-id")
	req.Header.Set("sora-connection-id", "test-connection-id")
	// aws サービスが対応している言語コードを指定する
	req.Header.Set("sora-audio-streaming-language-code", "ja-JP")

	resp, err := h2cClient.Do(req)
	if err != nil {
		t.Fatalf("リクエストに失敗した: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("レスポンスボディの読み込みに失敗した: %v", err)
	}

	// 音声を受信する前に EOF になったため、結果を送らずに 200 で終了する
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, body)

	// Ogg ファイルの名前は <sora-session-id>-<sora-connection-id>.ogg になる
	entries, err := os.ReadDir(config.OggDir)
	if err != nil {
		t.Fatalf("Ogg ファイルの出力先の読み込みに失敗した: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.Equal(t, []string{"test-session-id-test-connection-id.ogg"}, names)
}

// TestServerOggFileOutputForServices は、 Ogg ファイルを開くのが音声を Ogg に変換する
// サービスだけであることを確認する
//
// createSpeechHandler はサービス種別によらず 1 つの関数であるため、 test と dump でも
// ファイルを開くと、何も書かれていない空のファイルが ogg_dir に残る。
// 外部サービスには接続しないよう、音声を送らずにボディを終える経路で確認する。
func TestServerOggFileOutputForServices(t *testing.T) {
	testCases := []struct {
		// service は、テストするサービス種別
		service string
		// createsFile は、 ogg_dir に Ogg ファイルが作られるか
		createsFile bool
	}{
		{service: "test", createsFile: false},
		{service: "dump", createsFile: false},
		{service: "aws", createsFile: true},
		{service: "awsv2", createsFile: true},
		{service: "gcp", createsFile: true},
	}

	for _, tc := range testCases {
		t.Run(tc.service, func(t *testing.T) {
			// 音声を送らずにボディを終えると、最初の音声の受信で io.EOF になり、
			// 外部サービスへの接続の前に終わる。そのため外部サービスには接続しない。
			// それでも AWS の SDK が実在の環境を読まないよう、 AWS の環境変数だけはテスト用の値にする
			setAwsEnvForTest(t, startSilentServerForTest(t))

			config := Config{
				ListenAddr: "127.0.0.1",
				AwsRegion:  "us-east-1",
				// 無音パケットを挿入すると音声が流れ、外部サービスへの接続に進むため無効にする
				DisableSilentPacket: true,
				EnableOggFileOutput: true,
				OggDir:              t.TempDir(),
			}

			s, err := NewServer(&config, tc.service)
			if err != nil {
				t.Fatalf("サーバーの生成に失敗した: %v", err)
			}

			mux := http.NewServeMux()
			handleRoute(mux, http.MethodPost, "/speech", s.createSpeechHandler(tc.service, nil), false)
			handler := newMainHandler(mux, true)

			// 音声を送らずにボディを終える
			handler.ServeHTTP(httptest.NewRecorder(), newSpeechRequest(http.NoBody))

			entries, err := os.ReadDir(config.OggDir)
			if err != nil {
				t.Fatalf("Ogg ファイルの出力先の読み込みに失敗した: %v", err)
			}

			if !tc.createsFile {
				assert.Empty(t, entries, "Ogg ファイルの出力先のファイル")
				return
			}

			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			assert.Equal(t, []string{"test-session-id-test-connection-id.ogg"}, names)
		})
	}
}

// sora-session-id にパスの区切り文字や ".." を含む値が指定された場合は、ogg_dir の外にファイルを作成しない
// 修正前は ogg_dir の親ディレクトリに escaped-x.ogg が作成されていた
func TestServerOggFileOutputWithInvalidFileName(t *testing.T) {
	setAwsEnvForTest(t, "")

	// ogg_dir の親ディレクトリにファイルが作成されないことを確認するため、t.TempDir() の下に ogg サブディレクトリを作る
	baseDir := t.TempDir()
	oggDir := filepath.Join(baseDir, "ogg")
	if err := os.Mkdir(oggDir, 0o755); err != nil {
		t.Fatalf("ogg_dir の作成に失敗した: %v", err)
	}

	config := Config{
		ListenAddr: "127.0.0.1",
		// Config をリテラルで作ると無音パケットの間隔が 0 になり、空のボディでも無音パケットを受信して外部サービスへの接続に進む場合がある
		// そのため無音パケットを挿入しないようにする
		DisableSilentPacket: true,
		EnableOggFileOutput: true,
		OggDir:              oggDir,
	}

	s, err := NewServer(&config, "aws")
	if err != nil {
		t.Fatalf("サーバーの生成に失敗した: %v", err)
	}
	mainURL := serveForTest(t, s.mainServer)

	h2cClient := newH2CClientForTest(t)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, mainURL+"/speech", http.NoBody)
	if err != nil {
		t.Fatalf("リクエストの生成に失敗した: %v", err)
	}
	req.Header.Set("sora-channel-id", "test-channel-id")
	// ogg_dir の親ディレクトリを指す値を指定する
	req.Header.Set("sora-session-id", "../escaped")
	req.Header.Set("sora-connection-id", "x")
	// aws サービスが対応している言語コードを指定する
	req.Header.Set("sora-audio-streaming-language-code", "ja-JP")

	resp, err := h2cClient.Do(req)
	if err != nil {
		t.Fatalf("リクエストに失敗した: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("レスポンスボディの読み込みに失敗した: %v", err)
	}

	// createSpeechHandler が呼ぶ oggFilePath のファイル名の検証で失敗するため、レスポンスヘッダーを
	// 送信する前のエラーとして扱われ、アダプターが 500 と message だけの JSON を返す
	// (writeJSONError は末尾に改行を付ける)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, "{\"message\":\"Internal Server Error\"}\n", string(body))

	// ogg_dir にファイルが作成されていないこと
	entries, err := os.ReadDir(oggDir)
	if err != nil {
		t.Fatalf("Ogg ファイルの出力先の読み込みに失敗した: %v", err)
	}
	assert.Empty(t, entries)

	// ogg_dir の親ディレクトリにファイルが作成されていないこと
	if _, err := os.Stat(filepath.Join(baseDir, "escaped-x.ogg")); !os.IsNotExist(err) {
		t.Fatalf("ogg_dir の外にファイルが作成された: %v", filepath.Join(baseDir, "escaped-x.ogg"))
	}
}

// disable_trailing_slash_removal と disable_options_response を有効にした場合は、末尾のスラッシュを取り除かず、OPTIONS にも応答しない
// 既定 (どちらも無効) の挙動は TestServer で確認する
func TestServerWithTrailingSlashRemovalAndOptionsResponseDisabled(t *testing.T) {
	config := Config{
		ListenAddr:                  "127.0.0.1",
		DisableTrailingSlashRemoval: true,
		DisableOptionsResponse:      true,
	}

	s, err := NewServer(&config, "test")
	if err != nil {
		t.Fatalf("サーバーの生成に失敗した: %v", err)
	}

	mainURL := serveForTest(t, s.mainServer)
	exporterURL := serveForTest(t, s.exporterServer)

	http1Protocols := new(http.Protocols)
	http1Protocols.SetHTTP1(true)
	http1Transport := &http.Transport{Protocols: http1Protocols}
	t.Cleanup(http1Transport.CloseIdleConnections)
	http1Client := &http.Client{Transport: http1Transport}

	testCases := []struct {
		baseURL    string
		method     string
		path       string
		statusCode int
		allow      string
	}{
		// 末尾スラッシュ付きのパスはどのルートにも一致しない
		{mainURL, http.MethodPost, "/speech/", http.StatusNotFound, ""},
		{mainURL, http.MethodGet, "/.ok/", http.StatusNotFound, ""},
		// OPTIONS のルートがないため、メソッドが合わない 405 になり、Allow ヘッダーに OPTIONS を含めない
		{mainURL, http.MethodOptions, "/speech", http.StatusMethodNotAllowed, "POST"},
		{mainURL, http.MethodGet, "/speech", http.StatusMethodNotAllowed, "POST"},
		{exporterURL, http.MethodOptions, "/metrics", http.StatusMethodNotAllowed, "GET, HEAD"},
	}
	for _, tc := range testCases {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, tc.baseURL+tc.path, nil)
		if err != nil {
			t.Fatalf("リクエストの生成に失敗した: %v", err)
		}
		resp, err := http1Client.Do(req)
		if err != nil {
			t.Fatalf("リクエストに失敗した: %v", err)
		}
		resp.Body.Close()

		assert.Equal(t, tc.statusCode, resp.StatusCode, "%s %s のステータスコード", tc.method, tc.path)
		assert.Equal(t, tc.allow, resp.Header.Get("Allow"), "%s %s の Allow ヘッダー", tc.method, tc.path)
	}
}

// TestServerOggFileOutputDisabledWithInvalidFileName は、 Ogg ファイルの出力が無効でも、
// sora-session-id や sora-connection-id にパスの区切り文字を含むリクエストは 500 になることを確認する
//
// ファイル名の検証は、ファイルを開くかどうかによらず createSpeechHandler が呼ぶ oggFilePath で行う
func TestServerOggFileOutputDisabledWithInvalidFileName(t *testing.T) {
	setAwsEnvForTest(t, "")

	// ogg_dir は使わないが、存在しないディレクトリを指定しても検証で失敗することを確かめるため、
	// 出力を無効にした状態でも ogg_dir を指定する
	oggDir := t.TempDir()

	config := Config{
		ListenAddr: "127.0.0.1",
		// Config をリテラルで作ると無音パケットの間隔が 0 になり、空のボディでも無音パケットを受信して外部サービスへの接続に進む場合がある
		// そのため無音パケットを挿入しないようにする
		DisableSilentPacket: true,
		EnableOggFileOutput: false,
		OggDir:              oggDir,
	}

	s, err := NewServer(&config, "aws")
	if err != nil {
		t.Fatalf("サーバーの生成に失敗した: %v", err)
	}
	mainURL := serveForTest(t, s.mainServer)

	h2cClient := newH2CClientForTest(t)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, mainURL+"/speech", http.NoBody)
	if err != nil {
		t.Fatalf("リクエストの生成に失敗した: %v", err)
	}
	req.Header.Set("sora-channel-id", "test-channel-id")
	// ogg_dir の親ディレクトリを指す値を指定する
	req.Header.Set("sora-session-id", "../escaped")
	req.Header.Set("sora-connection-id", "x")
	// aws サービスが対応している言語コードを指定する
	req.Header.Set("sora-audio-streaming-language-code", "ja-JP")

	resp, err := h2cClient.Do(req)
	if err != nil {
		t.Fatalf("リクエストに失敗した: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("レスポンスボディの読み込みに失敗した: %v", err)
	}

	// ファイル名の検証は出力の有効無効によらず行うため、500 と message だけの JSON を返す
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, "{\"message\":\"Internal Server Error\"}\n", string(body))

	// ogg_dir にファイルが作成されていないこと
	entries, err := os.ReadDir(oggDir)
	if err != nil {
		t.Fatalf("Ogg ファイルの出力先の読み込みに失敗した: %v", err)
	}
	assert.Empty(t, entries)
}

// TestServerCreatesAWSClientForAWSServices は、 aws と awsv2 のときだけ NewServer が
// AWS のクライアントを作り、 Server が保持することを確認する
func TestServerCreatesAWSClientForAWSServices(t *testing.T) {
	for _, service := range []string{"aws", "awsv2"} {
		t.Run(service, func(t *testing.T) {
			setAwsEnvForTest(t, "")

			config := Config{
				ListenAddr: "127.0.0.1",
				AwsRegion:  "us-east-1",
			}
			s, err := NewServer(&config, service)
			require.NoError(t, err, "サーバーの生成に失敗した")

			assert.NotNil(t, s.awsTranscribeClient, "Server が保持する AWS のクライアント")
		})
	}
}

// TestServerDoesNotCreateAWSClientForOtherServices は、 gcp / test / dump のときは
// NewServer が AWS のクライアントを作らないことを確認する
func TestServerDoesNotCreateAWSClientForOtherServices(t *testing.T) {
	for _, service := range []string{"gcp", "test", "dump"} {
		t.Run(service, func(t *testing.T) {
			config := Config{
				ListenAddr: "127.0.0.1",
			}
			s, err := NewServer(&config, service)
			require.NoError(t, err, "サーバーの生成に失敗した")

			assert.Nil(t, s.awsTranscribeClient, "Server が保持する AWS のクライアント")
		})
	}
}

// TestServerAWSHandlerReceivesSharedClient は、 AWS ハンドラーに渡るクライアントが、
// NewServer が保持するクライアントと同じものであることを確認する
//
// createSpeechHandler は getServiceHandler(serviceType, *s.config, ...) でハンドラーを組み立て、
// s.prepareTranscribeHandler でクライアントを渡す。このテストは /speech と createSpeechHandler を経由せず、
// createSpeechHandler と同じ順（ getServiceHandler → s.prepareTranscribeHandler ）で組み立てて比較する。
// /speech 経由で同じクライアントが使われることは TestServerSpeechRouteUsesServerTranscribeClient で確認する。
func TestServerAWSHandlerReceivesSharedClient(t *testing.T) {
	for _, service := range []string{"aws", "awsv2"} {
		t.Run(service, func(t *testing.T) {
			setAwsEnvForTest(t, "")

			config := Config{
				ListenAddr: "127.0.0.1",
				AwsRegion:  "us-east-1",
			}
			s, err := NewServer(&config, service)
			require.NoError(t, err, "サーバーの生成に失敗した")
			require.NotNil(t, s.awsTranscribeClient, "Server が保持する AWS のクライアント")

			serviceHandler, err := getServiceHandler(service, *s.config, "channel-id", "connection-id", 48000, 1, "ja-JP", onResultFuncForTest)
			require.NoError(t, err, "サービスハンドラーの取得に失敗した")
			s.prepareTranscribeHandler(serviceHandler)

			h, ok := serviceHandler.(*AmazonTranscribeV2Handler)
			require.True(t, ok, "AWS のサービスハンドラー")
			assert.Same(t, s.awsTranscribeClient, h.awsTranscribeClient, "ハンドラーに渡るクライアント")
		})
	}
}

// TestServerSpeechRouteUsesServerTranscribeClient は、 /speech のリクエストで
// createSpeechHandler が組み立てた AWS ハンドラーが、 Server が保持するクライアントを使って
// StartStreamTranscription を呼ぶことを確認する
//
// Server が保持するクライアントをプローブ付きのものに置き換え、 /speech と同じ経路
// (handleRoute と newMainHandler と createSpeechHandler) にリクエストを流す。
// 配線 (getServiceHandler の後の prepareTranscribeHandler) が抜けると、
// Start はクライアント未設定のエラーで止まり、プローブが呼ばれなくなる。
func TestServerSpeechRouteUsesServerTranscribeClient(t *testing.T) {
	for _, service := range []string{"aws", "awsv2"} {
		t.Run(service, func(t *testing.T) {
			setAwsEnvForTest(t, "")

			probeErr := errors.New("probe")
			calls := 0
			client := sharedClientForProbeTest(&calls, probeErr)

			config := Config{
				ListenAddr:          "127.0.0.1",
				AwsRegion:           "us-east-1",
				DisableSilentPacket: true,
			}
			s, err := NewServer(&config, service)
			require.NoError(t, err, "サーバーの生成に失敗した")
			// NewServer が作ったクライアントをプローブ付きのものに置き換える
			s.awsTranscribeClient = client

			mux := http.NewServeMux()
			handleRoute(mux, http.MethodPost, "/speech", s.createSpeechHandler(service, nil), false)
			handler := newMainHandler(mux, true)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, newSpeechRequest(bytes.NewReader([]byte{0xFC, 0xFF, 0x01})))

			assert.Equal(t, 1, calls, "Server が保持するクライアントの StartStreamTranscription が 1 回呼ばれる")
			assert.Equal(t, http.StatusInternalServerError, recorder.Code, "Start が失敗したリクエストのステータスコード")
		})
	}
}

// TestServerAWSTransportSettings は、 NewServer が作ったクライアントの Transport に、
// aws_http_* の接続の設定が使われることを確認する
func TestServerAWSTransportSettings(t *testing.T) {
	for _, service := range []string{"aws", "awsv2"} {
		t.Run(service, func(t *testing.T) {
			setAwsEnvForTest(t, "")

			maxConnsPerHost := 40
			maxIdleConns := 20
			maxIdleConnsPerHost := 5
			config := Config{
				ListenAddr:                 "127.0.0.1",
				AwsRegion:                  "us-east-1",
				AwsHTTPMaxConnsPerHost:     &maxConnsPerHost,
				AwsHTTPMaxIdleConns:        &maxIdleConns,
				AwsHTTPMaxIdleConnsPerHost: &maxIdleConnsPerHost,
			}
			s, err := NewServer(&config, service)
			require.NoError(t, err, "サーバーの生成に失敗した")

			// NewServer が保持するクライアントの Transport の設定を確認する
			client := s.awsTranscribeClient
			require.NotNil(t, client, "Server が保持する AWS のクライアント")

			httpClient, ok := client.Options().HTTPClient.(*awshttp.BuildableClient)
			require.True(t, ok, "HTTP クライアント")
			tr := httpClient.GetTransport()
			assert.Equal(t, 40, tr.MaxConnsPerHost, "MaxConnsPerHost は 40 になる")
			assert.Equal(t, 20, tr.MaxIdleConns, "MaxIdleConns は 20 になる")
			assert.Equal(t, 5, tr.MaxIdleConnsPerHost, "MaxIdleConnsPerHost は 5 になる")
			assert.False(t, tr.DisableKeepAlives, "DisableKeepAlives は false（ keep-alive 有効 ）になる")
		})
	}
}

// TestServerReturnsErrorWhenAWSClientCreationFails は、 AWS のクライアントの生成に失敗した場合に
// NewServer がエラーを返し、サーバーを作らないことを確認する
func TestServerReturnsErrorWhenAWSClientCreationFails(t *testing.T) {
	for _, service := range []string{"aws", "awsv2"} {
		t.Run(service, func(t *testing.T) {
			setAwsEnvForTest(t, "")

			config := Config{
				ListenAddr: "127.0.0.1",
				AwsRegion:  "us-east-1",
				AwsProfile: "nonexistent-profile",
			}
			s, err := NewServer(&config, service)
			assert.EqualError(t, err, "failed to get shared config profile, nonexistent-profile", "AWS のクライアントの生成に失敗した場合はエラーを返す")
			assert.Nil(t, s, "サーバーは作られない")
		})
	}
}

// TestServerReturnsErrorWhenCACertLoadingFails は、 TLS のクライアント認証用の CA 証明書の
// 読み込みに失敗した場合に、 NewServer がエラーを返し、サーバーを作らないことを確認する
func TestServerReturnsErrorWhenCACertLoadingFails(t *testing.T) {
	setAwsEnvForTest(t, "")

	config := Config{
		ListenAddr: "127.0.0.1",
		// 存在しないファイルを指定し、クライアント認証用の CA 証明書の読み込みを失敗させる
		TLSVerifyCacertPath: filepath.Join(t.TempDir(), "no-such-ca.pem"),
	}
	s, err := NewServer(&config, "aws")
	assert.Error(t, err, "CA 証明書の読み込みに失敗した場合はエラーを返す")
	assert.Nil(t, s, "サーバーは作られない")
}

// TestServerEmptyRegionFailsAtFirstStream は、 リージョンが空の場合に NewServer は
// エラーを返さずにクライアントを作り、 最初のストリームの開始で失敗することを確認する
//
// LoadDefaultConfig は認証情報の取得 (Retrieve) を呼ばず、 リージョンの検証も操作の実行時に行う。
func TestServerEmptyRegionFailsAtFirstStream(t *testing.T) {
	setAwsEnvForTest(t, "")
	// リージョンの環境変数も空にして、 リージョンを未設定にする
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")

	config := Config{
		ListenAddr:          "127.0.0.1",
		DisableSilentPacket: true,
	}
	s, err := NewServer(&config, "aws")
	require.NoError(t, err, "リージョンが空でも NewServer はエラーを返さない")
	require.NotNil(t, s.awsTranscribeClient, "Server が保持する AWS のクライアント")

	at := NewAmazonTranscribeV2(*s.config, "ja-JP", 48000, 1)
	at.awsTranscribeClient = s.awsTranscribeClient
	_, err = at.Start(t.Context(), io.NopCloser(strings.NewReader("\xfc\xff\xfe")), soraHeader{})
	require.Error(t, err, "最初のストリームの開始でエラーになる")
	assert.Contains(t, err.Error(), "Missing Region", "リージョンが未設定のエラー")
}

// TestServerNoCredentialsFailsAtFirstStream は、 静的キーも後続の認証情報源もない場合に
// NewServer はエラーを返さずにクライアントを作り、 最初のストリームの開始で失敗することを確認する
//
// IMDS への問い合わせで待たないよう、 AWS_EC2_METADATA_DISABLED を設定して無効にする。
func TestServerNoCredentialsFailsAtFirstStream(t *testing.T) {
	setAwsEnvForTest(t, "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	config := Config{
		ListenAddr:          "127.0.0.1",
		AwsRegion:           "us-east-1",
		DisableSilentPacket: true,
	}
	s, err := NewServer(&config, "aws")
	require.NoError(t, err, "認証情報がなくても NewServer はエラーを返さない")
	require.NotNil(t, s.awsTranscribeClient, "Server が保持する AWS のクライアント")

	at := NewAmazonTranscribeV2(*s.config, "ja-JP", 48000, 1)
	at.awsTranscribeClient = s.awsTranscribeClient
	_, err = at.Start(t.Context(), io.NopCloser(strings.NewReader("\xfc\xff\xfe")), soraHeader{})
	require.Error(t, err, "最初のストリームの開始でエラーになる")
	assert.Contains(t, err.Error(), "failed to refresh cached credentials", "認証情報を取得できないエラー")
}

// TestServerAWSReusesIdleConnectionAcrossStreams は、 keep-alive が有効な場合に、
// 共有したクライアントの Transport のアイドル接続が次のストリームで再利用されることを確認する
//
// HTTPS (HTTP/2) で 403 を返すテスト用のサーバーを立て、 同じクライアントで Start を 2 回呼び、
// サーバーが受け付けた TCP 接続の数で確認する。 keep-alive が無効な場合は、 接続が再利用されない
// (接続の数が 2 になると) こともあわせて確認する。
func TestServerAWSReusesIdleConnectionAcrossStreams(t *testing.T) {
	for _, tc := range []struct {
		name             string
		disableKeepAlive bool
		wantConns        int32
	}{
		{"keep-alive 有効", false, 1},
		{"keep-alive 無効", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var conns atomic.Int32
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// StartStreamTranscription のリクエストに 403 を返して、 ストリームを終わらせる
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"forbidden"}`))
			}))
			srv.EnableHTTP2 = true
			// 接続が作られるたびに数える
			srv.Config.ConnState = func(c net.Conn, state http.ConnState) {
				if state == http.StateNew {
					conns.Add(1)
				}
			}
			srv.StartTLS()
			t.Cleanup(srv.Close)

			// テスト用のサーバーの証明書を CA として SSL_CERT_FILE に設定する
			caFile := filepath.Join(t.TempDir(), "ca.pem")
			caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
			require.NoError(t, os.WriteFile(caFile, caPEM, 0o600), "証明書の書き出しに失敗した")
			t.Setenv("SSL_CERT_FILE", caFile)
			setAwsEnvForTest(t, srv.URL)

			disableKeepAlives := tc.disableKeepAlive
			config := Config{
				ListenAddr:               "127.0.0.1",
				AwsRegion:                "us-east-1",
				DisableSilentPacket:      true,
				AwsHTTPDisableKeepAlives: &disableKeepAlives,
			}
			s, err := NewServer(&config, "aws")
			require.NoError(t, err, "サーバーの生成に失敗した")

			// 同じクライアントで 2 回ストリームを始める
			at := NewAmazonTranscribeV2(*s.config, "ja-JP", 48000, 1)
			at.awsTranscribeClient = s.awsTranscribeClient
			for i := 0; i < 2; i++ {
				_, err := at.Start(t.Context(), io.NopCloser(strings.NewReader("\xfc\xff\xfe")), soraHeader{})
				require.Error(t, err, "StartStreamTranscription が 403 を返す (%d 回目)", i+1)
			}
			assert.Equal(t, tc.wantConns, conns.Load(), "サーバーが受け付けた接続の数")
		})
	}
}
