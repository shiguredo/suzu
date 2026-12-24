# 同じ type: error の結果をクライアントに 2 回送信する

- Created: 2026-11-20
- Completed: 2026-12-24
- Branch: feature/fix-duplicate-type-error-result
- Polished: 2026-12-17

## 目的

外部サービスや音声の読み込みでエラーが起きたときに、クライアントへ送る type: error の結果を 1 回だけにする。

## 現状

- type: error の結果を書き込む処理が、サービスハンドラーと `handler.go` の `createSpeechHandler` の両方にある。
  - `test_handler.go` の `TestHandler.Handle` は、音声の読み込みが EOF 以外のエラーになると、`encoder.Encode(NewSuzuErrorResponse(err))` で type: error を pipe に書き込んでから `w.CloseWithError(err)` で閉じる。`OnResultFunc` がエラーを返した場合も同じ。
  - `speech_to_text_handler.go` の `SpeechToTextHandler.Handle` は、`stream.Recv()` がエラーを返すと、同じく type: error を書き込んでから `CloseWithError` で閉じる。`OnResultFunc` がエラーを返した場合も同じ。
  - `amazon_transcribe_v2_handler.go` の `AmazonTranscribeV2Handler.Handle` も、`OnResultFunc` がエラーを返した場合は同じ。
- `createSpeechHandler` は、pipe から読んだ type: error をそのままクライアントに転送する。続く `reader.Read` でエラーを受け取ると、`ErrServerDisconnected` の分岐 (`max_retry` が 1 未満の場合、リトライの上限を超えた場合) とそれ以外の分岐で、`json.Marshal(NewSuzuErrorResponse(err))` で同じ type: error をもう一度書き込む。
- `createSpeechHandler` の `SuzuConfError` の経路も `json.Marshal(NewSuzuErrorResponse(suzuConfErr))` で type: error を書き込んでおり、改行がない。
- 実測では、ボディの読み込みがエラーになる `/test` のリクエストで、レスポンスに `{"reason":"packet read error","type":"error"}` が 2 行入った。
  - 1 行目は `json.Encoder` で書くため末尾に改行があるが、2 行目は `json.Marshal` で書くため改行がない。
- GCP では、`stream.Recv()` が返したリトライの対象となるエラーでは先に type: error を送るため、再接続に成功するセッションでもクライアントにエラーが通知される。`resp.Error` の経路は type: error を送らないため、この問題はない。
- 既存のテスト `test_handler_test.go` の `TestSpeechHandler` の「packet read error」は 1 行目しか確認していないため、二重の送信を検出できない。同じファイルの「onresultfunc error」もレスポンスのボディを確認していない。
- echo を使っていた頃から同じコードで、HTTP サーバーの実装とは関係ない。

## 設計方針

- type: error の結果をクライアントに書き込むのは `createSpeechHandler` だけにする。サービスハンドラーは `CloseWithError` でエラーを返すだけにする。
- `createSpeechHandler` が書き込む type: error も、結果と同じく末尾に改行を付ける。
- リトライの対象となるエラーでは、リトライするかどうかを判断する前に type: error を送らない。

## 完了条件

- type: error を送る経路では、クライアントが受け取る type: error が 1 行だけで、末尾に改行がある。
- リトライの対象となるエラーで再接続に成功した場合、type: error を送らない。
- レスポンスのすべての行を確認して、type: error が 1 行だけであることと、その行が改行で終わっていることを検証するテストがある。少なくとも「packet read error」と「onresultfunc error」の経路を確認する。

## 解決方法

- type: error の結果をクライアントに書き込むのは `handler.go` の `createSpeechHandler` だけにした
  - 4 か所の `json.Marshal(NewSuzuErrorResponse(err))` と `w.Write(errMessage)` を `writeSuzuErrorResult` にまとめ、 `json.NewEncoder(w).Encode` で末尾に改行を付けて書くようにした
  - 対象は `SuzuError` 以外の `Handle` のエラー (`SuzuConfError` の場合も含む)、 `ErrServerDisconnected` で `max_retry` が 1 未満の場合とリトライの上限を超えた場合、 `ErrServerDisconnected` 以外の `reader.Read` のエラー
- サービスハンドラーから type: error の結果を書く処理を削除し、 `w.CloseWithError(err)` だけにした (`encoder.Encode(NewSuzuErrorResponse(err))` を削除)
  - `test_handler.go` の `TestHandler.Handle`: 音声の読み込みのエラーと `OnResultFunc` のエラー
  - `speech_to_text_handler.go` の `SpeechToTextHandler.Handle`: `stream.Recv()` のエラーと `OnResultFunc` のエラー
  - `amazon_transcribe_v2_handler.go` の `AmazonTranscribeV2Handler.Handle`: `OnResultFunc` のエラー
  - `test_handler.go` で使わなくなった `zlog` の import を削除した
- リトライの対象となるエラーで `ErrServerDisconnected` を付けるときは type: error を書かずに `CloseWithError` だけを行い、 `createSpeechHandler` がリトライするかどうかを判断してから type: error を書くようにした (リトライで再接続に成功した場合は書かない)
  - `ErrServerDisconnected` を含むエラーでは `createSpeechHandler` が `Unwrap` した最初の要素 (`errs[0]`) を reason に使う。 GCP の `stream.Recv()` が返したリトライの対象となるエラーでは、 1 行に減った結果の reason が元のエラーの文字列だけになる (以前は 1 行目に元のエラーと `ErrServerDisconnected` が連結された文字列、 2 行目に元のエラーを送っていた)
- `test_handler_test.go` のテストを追加 / 変更した
  - `assertSingleErrorResultForTest` を追加し、レスポンスのボディが type: error の結果 1 行だけで末尾が改行であることをヘルパーで確認するようにした
  - 「packet read error」のサブテスト: レスポンスのすべての行を確認する (1 行・末尾改行・type・reason・message)
  - 「onresultfunc error」のサブテスト: レスポンスのすべての行を確認する
  - 「SuzuConfError は type: error の結果を送信してからそのまま返す」のサブテスト: `assertSingleErrorResultForTest` で確認する
  - `TestCreateSpeechHandlerDoesNotSendTypeErrorOnRetry` と `retryTargetHandleForTest` を追加し、リトライの対象となるエラーで再接続に成功した場合に type: error の結果を送らず、2 回目の結果だけを送ることを確認する
- `CHANGES.md` の `## develop` の `[FIX]` にエントリを追加した
- 確認したこと: `gofmt -l`、 `go vet .`、 `staticcheck` の指摘なし、 `go test -race` がすべて通る。 `review-diff-code` を 3 周し致命的・重要の指摘なし
