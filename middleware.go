package suzu

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	zlog "github.com/rs/zerolog/log"
)

// responseWriter は、メトリクスとアクセスログに必要な送信の状態を記録する http.ResponseWriter のラッパー
// ラッパーが記録した送信済みの状態をメトリクスとアクセスログに、recover やアダプター (errorHandlerFunc) が記録したエラーを
// アクセスログに届けるため、newMainHandler がリクエストごとに 1 回だけ生成し、すべての層で同じものを使う
// 101 以外の 1xx は情報レスポンスとして送られ、最終レスポンスはその後の WriteHeader や Write で送られる
// そのため 101 以外の 1xx は送信済みとして記録せず、最終レスポンスのステータスコードだけを記録する
// 101 は最終レスポンスとして記録する
type responseWriter struct {
	http.ResponseWriter

	// 送信したステータスコード (headerSent が true のときだけ有効)
	status int
	// ResponseWriter に書き込んだボディのバイト数
	// HEAD リクエストやクライアントの切断で、実際には送信されなかった分も含む
	size int64
	// レスポンスヘッダーを送信済みかどうか
	// true になった後はステータスコードを変更できない
	headerSent bool
	// アダプターまたは recover が記録したエラー (アクセスログの error に出力する)
	err error
}

// newResponseWriter は w をラップした responseWriter を生成する
func newResponseWriter(w http.ResponseWriter) *responseWriter {
	return &responseWriter{ResponseWriter: w}
}

// WriteHeader はステータスコードを送信する
// 送信済みの場合はステータスコードを変更できないため、委譲も記録もせずに無視する
// 101 以外の 1xx は情報レスポンスで、最終レスポンスのステータスコードではないため、委譲だけをして記録しない
func (w *responseWriter) WriteHeader(code int) {
	if w.headerSent {
		return
	}
	// 委譲先は不正なステータスコードで panic するため、委譲が終わってから記録する
	// 先に記録すると、何も送信していないのに recover が送信済みと判断して 500 を返さなくなる
	w.ResponseWriter.WriteHeader(code)
	// 101 以外の 1xx は情報レスポンスで、その後の WriteHeader や Write で最終レスポンスが送られる
	// net/http は HTTP/1.1 では 101 以外の 1xx を情報レスポンスとして送り、101 は最終レスポンスとして送る
	// HTTP/2 では 101 も情報レスポンスとして扱うが、 HTTP/2 では 101 を使わない
	// そのため 101 以外の 1xx は送信済みのステータスコードとして記録しない
	if code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols {
		return
	}
	w.status = code
	w.headerSent = true
}

// Write はレスポンスボディを書き込む
// 書き込みに失敗しても net/http はヘッダーを送信済みとして扱うため、委譲の結果にかかわらず記録する
func (w *responseWriter) Write(b []byte) (int, error) {
	w.markHeaderSent()
	n, err := w.ResponseWriter.Write(b)
	w.size += int64(n)
	return n, err
}

// FlushError はバッファしているレスポンスをクライアントに送信する
// http.ResponseController の Flush は FlushError、http.Flusher、Unwrap の順に探すため、
// Unwrap だけを実装すると Flush がこのラッパーを素通りし、ヘッダーの送信を記録できない
// Write と同じく、送信に失敗しても net/http はヘッダーを送信済みとして扱うため、委譲の結果にかかわらず記録する
func (w *responseWriter) FlushError() error {
	w.markHeaderSent()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap は Flush 以外の http.ResponseController の操作を元の ResponseWriter に届けるために使う
func (w *responseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// markHeaderSent は WriteHeader を呼ばずに Write や Flush をした場合に、200 を送信済みとして記録する
// この場合 net/http は 200 でヘッダーを送信する
func (w *responseWriter) markHeaderSent() {
	if w.headerSent {
		return
	}
	w.status = http.StatusOK
	w.headerSent = true
}

// statusCode はクライアントに送信したステータスコードを返す
// 何も書き込まずにハンドラーが終了した場合も net/http は 200 を送信するため、200 を返す
func (w *responseWriter) statusCode() int {
	if !w.headerSent {
		return http.StatusOK
	}
	return w.status
}

// newMainHandler はメインサーバーのハンドラーを組み立てる
// trailingSlashRemoval が true の場合は、パスの末尾のスラッシュを取り除いてからルーティングする
// recover の後でメトリクスとアクセスログを記録するため、panic で 500 を返した場合も両方に反映される
func newMainHandler(mux *http.ServeMux, trailingSlashRemoval bool) http.Handler {
	router := newJSONErrorRouter(mux)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// ルーティング、メトリクス、アクセスログより前に末尾のスラッシュを取り除き、以降は取り除いた後のリクエストを使う
		if trailingSlashRemoval {
			r = removeTrailingSlash(r)
		}

		rw := newResponseWriter(w)
		start := time.Now()

		// メトリクスが参照する r.Pattern は mux が r に設定するため、r を差し替えずに渡す
		// 404 / 405 は mux の代わりに jsonErrorRouter が JSON で返す
		serveWithRecover(rw, r, router)

		latency := time.Since(start)
		observeHTTPMetrics(rw, r, latency)
		writeAccessLog(rw, r, latency)
	})
}

// jsonErrorRouter は http.ServeMux の 404 / 405 の応答を JSON に置き換える http.Handler
// ServeMux はエラー応答を書き換えられる形で返さないため、バッファせずに応答の形式だけを差し替える
// ハンドラーが書く正常系の応答には関与しないため、ストリーミングの逐次送信にも影響しない
//
// 404 / 405 を JSON にする理由は、echo を使用していた頃の応答形式にそろえるため
// ハンドラーが返したエラーは errorHandlerFunc が JSON にするが、404 / 405 は ServeMux が
// ハンドラーを通さずに自分で書くため、この層で差し替える必要がある
//
// バッファ方式を採らない理由は、ResponseWriter を差し替えると次が壊れるため
//   - errorHandlerFunc が w.(*responseWriter) に失敗し、アクセスログの error が失われる
//   - createSpeechHandler の flushResponse が結果を逐次送信できなくなる
//
// そのため、正常系は ServeMux にそのまま処理させ、404 / 405 のときだけ応答を横取りする
type jsonErrorRouter struct {
	mux *http.ServeMux
}

// newJSONErrorRouter は mux をラップした jsonErrorRouter を生成する
// メインサーバーと Exporter のどちらの ServeMux にも同じように使える
func newJSONErrorRouter(mux *http.ServeMux) *jsonErrorRouter {
	return &jsonErrorRouter{mux: mux}
}

// ServeHTTP は mux にルーティングし、404 / 405 の応答だけを JSON に置き換える
//
// 処理は次の 3 段階に分かれる
//  1. ServeMux にルーティングさせ、ルートに一致したかをパターンで判定する
//  2. 一致しなかった場合に限り、ServeMux が書く応答を受け取ってステータスコードを調べる
//  3. 404 / 405 なら本文を JSON に差し替え、それ以外 (307 など) は受け取った応答をそのまま送る
//
// 1 と 3 の両方で判定しているのは、パターンの有無だけでは 404 / 405 と 307 を区別できないため
func (rt *jsonErrorRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 【1】ルートに一致したかをパターンで判定する
	// Handler はリクエストを書き換えないため、r.Pattern を設定する必要がある場合は ServeMux の ServeHTTP を使う
	// ルートに一致した場合は、ハンドラーが書く応答にこの層は関与しない
	// 一致しない場合は、404 か 405 の応答を書くハンドラーと空のパターンが返る
	// ただし 307 のリダイレクトもパターンが空で返る場合があるため、この時点では 404 / 405 と断定できない
	h, pattern := rt.mux.Handler(r)
	if pattern != "" {
		rt.mux.ServeHTTP(w, r)
		return
	}

	// 【2】ServeMux が実際に書く応答を受け取り、ステータスコードを調べる
	// 404 / 405 と 307 は、ServeMux が内部で生成するハンドラーとリダイレクト用のハンドラーでしか区別できない
	// 型や関数の同一性では判定できないため、実際に書かせてステータスコードを読む
	// これらのハンドラーはリクエストを使わずに固定の応答を書くため、ここで呼んでも副作用はない
	// クライアントへの送信はまだ行わず、判定が終わってから書き出す
	rec := &errorResponseRecorder{header: make(http.Header)}
	h.ServeHTTP(rec, r)

	// 【3】ステータスコードで振り分ける
	switch rec.status {
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		// 307 のリダイレクトはここに来ないため、パターンが空でも誤って JSON にすることはない
		// ServeMux が書いたヘッダーを引き継いでから JSON を書く
		// 405 の Allow ヘッダーは ServeMux が組み立てたものなので、handleRoute の値を作り直す必要はない
		// text/plain の Content-Type と nosniff は writeJSONError が削除する
		for k, v := range rec.header {
			w.Header()[k] = v
		}
		writeJSONError(w, rec.status)
	default:
		// 404 / 405 以外の応答 (正規化されていないパスへの 307 リダイレクトなど) は、受け取った内容をそのまま送信する
		// 307 は Location ヘッダーと HTML の本文を持つリダイレクト応答として、クライアントに届く
		// 現在のルート構成でパターンが空になるのは 404 / 405 / 307 の 3 つだけのため、この経路に来るのは 307 のみ
		rec.writeTo(w)
	}
}

// errorResponseRecorder は、ServeMux が 404 / 405 のときに書く応答を受け取る http.ResponseWriter
// 応答のヘッダー、ステータスコード、本文を一時的に保持する
// 本文は JSON に差し替えるため使わないが、404 / 405 以外の応答が来た場合に備えて保持する
//
// クライアントへの送信は行わず、jsonErrorRouter が応答の内容を判定してから書き出す
// そのため、この型は「実際の送信を後回しにするための一時的な置き場」の役割を持つ
type errorResponseRecorder struct {
	header http.Header
	status int
	body   []byte
}

// Header はレスポンスヘッダーを返す
// 405 の Allow ヘッダーも、このヘッダーを通して保持される
func (r *errorResponseRecorder) Header() http.Header {
	return r.header
}

// WriteHeader は最初に書かれたステータスコードを記録する
// net/http と同じく、2 回目以降のステータスコードは無視する
func (r *errorResponseRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
}

// Write は本文を保持する
// ステータスコードを書かずに本文を書いた場合は 200 として記録する
// WriteHeader を呼ばずに Write を呼んだ場合に net/http が 200 を送信する挙動に合わせている
func (r *errorResponseRecorder) Write(b []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	r.body = append(r.body, b...)
	return len(b), nil
}

// writeTo は保持したヘッダー、ステータスコード、本文を w に書き出す
// 404 / 405 以外の応答を、受け取ったとおりにクライアントへ送るために使う
func (r *errorResponseRecorder) writeTo(w http.ResponseWriter) {
	for k, v := range r.header {
		w.Header()[k] = v
	}
	if r.status == 0 {
		w.WriteHeader(http.StatusOK)
	} else {
		w.WriteHeader(r.status)
	}
	_, _ = w.Write(r.body)
}

// removeTrailingSlash は、パスの末尾のスラッシュを 1 つ取り除いたリクエストを返す
// Sora の audio_streaming_url や LB のヘルスチェックのパスを末尾スラッシュ付きで設定していても、
// 末尾スラッシュなしのルートとして受け付けるため
// パスが "/" の場合と、末尾がスラッシュでない場合は r をそのまま返す
//
// 取り除くのは、エスケープされていないリテラルのスラッシュだけである。%2F (または %2f) で終わるパスは取り除かない
// デコード後の Path で判定すると、/speech%2F の Path は /speech/ になるため、末尾のスラッシュを誤って取り除いてしまう
func removeTrailingSlash(r *http.Request) *http.Request {
	path := r.URL.Path
	// 取り除くかどうかは、エスケープされたパス (EscapedPath) の末尾の 1 文字で判定する
	// EscapedPath が RawPath を返すのは RawPath が Path のエンコードとして正しい場合であり、その場合の末尾が / なら RawPath の末尾も / である
	if len(path) <= 1 || !strings.HasSuffix(r.URL.EscapedPath(), "/") {
		return r
	}

	// ハンドラーは受け取ったリクエストを書き換えてはいけないため、浅いコピーの URL と RequestURI を書き換える
	r2 := r.WithContext(r.Context())
	u := *r.URL
	u.Path = strings.TrimSuffix(path, "/")
	// RawPath が空でない場合は、Path と一緒に RawPath の末尾のスラッシュも取り除く
	// RawPath が Path のエンコードとして正しくなくなる場合、URL.EscapedPath は RawPath を使わずに Path から組み立てる
	u.RawPath = strings.TrimSuffix(u.RawPath, "/")
	r2.URL = &u
	// アクセスログの uri は取り除いた後のパスにする
	r2.RequestURI = u.RequestURI()
	return r2
}

// serveWithRecover は next で発生した panic を捕まえ、スタックトレース付きで zerolog に出力する
// panic の内容はエラーとしてラッパーに記録し、ヘッダー未送信なら 500 を返す
// recover しない場合、panic は zerolog を経由せずに net/http のログに出力される
// またヘッダー未送信の場合、クライアントはステータスコードを受け取れない (HTTP/2 ではストリームがリセットされ、HTTP/1.1 では接続が閉じられる)
// ヘッダー送信済みの場合はステータスコードを変更できないため、記録だけを行い、レスポンスはそのまま終了する
func serveWithRecover(rw *responseWriter, r *http.Request, next http.Handler) {
	defer func() {
		v := recover()
		if v == nil {
			return
		}
		// http.ErrAbortHandler はレスポンスを中断するための panic のため、net/http に処理を任せる
		// この場合、メトリクスとアクセスログは記録されない
		if v == http.ErrAbortHandler {
			panic(v)
		}

		// アクセスログで panic によるエラーだと分かるように接頭辞を付ける
		err := fmt.Errorf("panic: %v", v)

		zlog.Error().
			Err(err).
			Str("remote_ip", remoteIP(r.RemoteAddr)).
			Str("method", r.Method).
			Str("uri", r.RequestURI).
			Str("stack", string(debug.Stack())).
			Msg("PANIC-RECOVERED")

		rw.err = err

		if rw.headerSent {
			return
		}
		// アダプターと同じく、panic の内容はクライアントに返さず、ステータスコードの文言だけを返す
		writeJSONError(rw, http.StatusInternalServerError)
	}()

	next.ServeHTTP(rw, r)
}

// writeJSONError はステータスコードの文言だけを含むエラー応答を JSON で書き出す
// echo を使用していた頃と同じ形式で、原因のエラー文言はクライアントに返さない
// ステータスコードに既定型文が無い場合は message を空文字にする
func writeJSONError(w http.ResponseWriter, code int) {
	// 本文の長さが変わるため、既存の Content-Length を削除する
	// 残したまま長さの異なる本文を書くと、net/http が ErrContentLength を返す
	w.Header().Del("Content-Length")
	// http.Error で書いた応答を引き継いだ場合に備えて、nosniff も削除する
	// echo を使用していた頃は付けていなかったため、応答の形式をそろえる
	w.Header().Del("X-Content-Type-Options")
	w.Header().Set("Content-Type", "application/json")

	// echo の JSONSerializer と同じく末尾に改行を付ける
	body := fmt.Sprintf("{\"message\":%q}\n", http.StatusText(code))

	w.WriteHeader(code)
	// 書き込みのエラーは、Write の後続の処理で検出できないため、ここでは扱わない
	// クライアントとの切断は、その後の書き込みや読み込みで検出する
	_, _ = w.Write([]byte(body))
}

// writeAccessLog はアクセスログを zerolog の info で出力する
func writeAccessLog(rw *responseWriter, r *http.Request, latency time.Duration) {
	// LB からのヘルスチェックはログを出力しない
	if strings.HasPrefix(r.URL.Path, "/.ok") {
		return
	}

	zlog.Info().
		Str("remote_ip", remoteIP(r.RemoteAddr)).
		Str("host", r.Host).
		Str("user_agent", r.UserAgent()).
		Str("uri", r.RequestURI).
		Int("status", rw.statusCode()).
		// rw.err が nil の場合、zerolog は error キーを出力しない
		Err(rw.err).
		Str("latency", latency.String()).
		Str("bytes_in", r.Header.Get("Content-Length")).
		Int64("bytes_out", rw.size).
		Msg(r.Method)
}

// remoteIP は RemoteAddr のホスト部を返す
// X-Forwarded-For などのヘッダーはクライアントが自由に指定できるため参照しない
func remoteIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		// RemoteAddr はハンドラーやテストがポートを含まない形で設定する場合もあるため、
		// その場合は IP アドレスとして解釈できるときだけそのまま返す
		if net.ParseIP(remoteAddr) != nil {
			return remoteAddr
		}
		return ""
	}
	return host
}

// errorHandlerFunc はエラーを返す HTTP ハンドラー
// ServeHTTP で http.Handler として扱い、エラー応答の書き出しをハンドラーの各経路ではなく 1 箇所で行う
type errorHandlerFunc func(http.ResponseWriter, *http.Request) error

// ServeHTTP は errorHandlerFunc を http.Handler として扱うためのアダプター
// ハンドラーが返したエラーは、レスポンスヘッダーが未送信の場合に限りエラー応答に変換する
// ヘッダーを送信済みの場合はステータスコードを変更できないため、エラーの記録だけを行う
func (h errorHandlerFunc) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// newMainHandler と mux の間で ResponseWriter を別のものに差し替えると、ここで記録したエラーがアクセスログに届かなくなる
	// newMainHandler を通らずに *responseWriter 以外の ResponseWriter で呼ばれた場合も、
	// 送信済みを判定できるようにここでラッパーを生成する
	rw, ok := w.(*responseWriter)
	if !ok {
		rw = newResponseWriter(w)
	}

	err := h(rw, r)
	if err == nil {
		return
	}

	rw.err = err

	if rw.headerSent {
		return
	}

	code := http.StatusInternalServerError
	var httpErr *httpError
	if errors.As(err, &httpErr) {
		code = httpErr.code
	}
	// 内部エラーの文言はクライアントに返さず、ステータスコードの文言だけを返す
	writeJSONError(rw, code)
}

// httpError はクライアントに返すステータスコードを持つエラー
// ハンドラーが返すと、ヘッダー未送信の場合に限りアダプターがこのステータスコードで応答する
type httpError struct {
	code int
}

// newHTTPError は code で応答する httpError を生成する
func newHTTPError(code int) *httpError {
	return &httpError{code: code}
}

// Error は「400 Bad Request」の形式の文言を返す
// この文言はアクセスログの error に出力される
func (e *httpError) Error() string {
	return fmt.Sprintf("%d %s", e.code, http.StatusText(e.code))
}
