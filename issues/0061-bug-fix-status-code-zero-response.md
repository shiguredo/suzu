# 外部サービスの接続の失敗でステータスコードに 0 が入り、応答が 500 になる

- Created: 2026-12-02
- Completed: {YYYY-MM-DD}
- Branch: feature/fix-status-code-zero-response

## 目的

外部サービスへの接続が `ctx` のキャンセルなどで失敗した場合に、クライアントへの応答が理由の分からない 500 になるのを防ぐ。

接続を待っている間にクライアントが切断された場合や、サーバーの終了で接続待ちが打ち切られた場合に、`INVALID-STATUS-CODE` と `status: 500` のアクセスログが残る状態を解消する。

## 現状

- `amazon_transcribe_v2.go` の `AmazonTranscribeV2.Start` は、`client.StartStreamTranscription` のエラーが `awshttp.ResponseError` の場合に、`respErr.HTTPStatusCode()` を `SuzuError` の `Code` に入れている。
- `ctx` のキャンセルなど、HTTP の応答を受け取る前に失敗した場合は、`awshttp.ResponseError` の `HTTPStatusCode()` が 0 になる。
  - 実際に、接続の応答待ちの間に切断された場合に、次のログが出た。
    ```
    operation error Transcribe Streaming: StartStreamTranscription,
      https response error StatusCode: 0, RequestID: , canceled, context canceled
    {"level":"error","status_code":0,...,"message":"INVALID-STATUS-CODE"}
    {"level":"info",...,"status":500,"uri":"/speech","message":"POST"}
    ```
- `handler.go` の `createSpeechHandler` は、`SuzuError` の `Code` が 100 未満または 999 を超える場合に `INVALID-STATUS-CODE` を記録し、500 に補正する。
- そのため、接続の失敗が 500 としてクライアントへ返り、アクセスログとメトリクスの 5xx 率にも 500 として数えられる。
- このエラーは `SuzuError` であり、`Retry` が false のため、リトライせずに 500 で終わる。
- `Status: 0` は AWS の応答が得られていないことを意味し、クライアントのリクエストの誤りでも、サーバーの内部エラーでもない。原因は接続の打ち切り (キャンセル、終了、タイムアウト) である。

## 設計方針

- `awshttp.ResponseError` の `HTTPStatusCode()` が 0 以上 99 以下など、HTTP のステータスコードとして扱えない値の場合は、`SuzuError` に 0 を入れない。
- 代わりに、接続の失敗の原因を表すエラーとして扱う。次を判断する。
  - キャンセルの場合は `context.Canceled` を含むエラーにして、`createSpeechHandler` の `context.Canceled` の経路で終わるようにする。
  - それ以外の場合は `SuzuError` の `Code` に 500 などを入れず、呼び出し元が分類できる形 (元のエラーを `Unwrap` で辿れる形) で返す。
  - この分類は `issues/0019-bug-fix-aws-errors-classified-as-conf-error.md` の `Unwrap` の追加と関係するため、そちらと合わせて方針を決める。
- `SuzuError` の `Code` に、HTTP のステータスコードとして不正な値を入れないことを型の不変条件とする。生成する側で不正な値を作らないようにし、`handler.go` の `INVALID-STATUS-CODE` の補正は、他の経路からの不正な値を検出するための保険として残す。
- クライアントがすでに切断している場合は、クライアントへの応答は意味を持たないため、ステータスコードよりもアクセスログに 500 を残さないことを優先する。

## 完了条件

- 接続の応答待ちの間に `ctx` が終了した場合に、`SuzuError` の `Code` に 0 が入らない。
  - 応答を返さないローカルの宛先に接続させ、`ctx` を cancel した場合に、`INVALID-STATUS-CODE` が記録されないことを確認する。
  - この場合のクライアントへの応答のステータスコードが、キャンセルとして決めた値になることを確認する。
- 接続の失敗を、`errors.Is` / `errors.As` で元のエラーまで辿れることを確認する。
- `make test` が通る。

## 解決方法

未対応。
