# Amazon Transcribe の接続の応答待ちで ctx を終了しても Handle が戻らなくなる

- Created: 2026-12-02
- Completed: 2026-12-21
- Branch: feature/fix-transcribe-body-pipe-blocks-handle
- Polished: 2026-12-17

## 目的

Amazon Transcribe への接続の応答待ちで、`ctx` を終了しても `AmazonTranscribeV2.Start` (`Handle`) が戻らない状態を解消する。

`issues/closed/0060-bug-fix-detect-client-disconnect-while-connecting.md` では、クライアントの切断を検出して `cancel()` するところまでを実装した。しかし、 AWS の接続の応答待ちで止まっている場合は、`cancel()` しても `Handle` が戻らず、ハンドラーと goroutine が残る。

## 現状

`aws-sdk-go-v2` v1.48.0 / `smithy-go` v1.28.9 と Go 1.27.5 の `net/http` で、次の順に止まる。

- `client.StartStreamTranscription` は、リクエストボディを `io.Pipe` にしてから HTTP を送る。イベントの `SerializeEventMessage` は応答のあとに始まるため、応答前はパイプへ書く側がいない。
- `net/http` の `persistConn.writeLoop` は、リクエストボディのコピーの中で `io.PipeReader.Read` に止まる。この `Read` は、接続を閉じても解けない。
  - ボディは `io.NopCloser` で包まれた `*io.PipeReader` であり、`io.NopCloser` の `Close` は何もしない。そのため `http.Request.Body.Close()` では `io.PipeReader` の `Close` も呼ばれず、ブロック中の `Read` は解除されない。
  - `io.PipeReader.Read` は、書き手 (`io.PipeWriter`) が閉じられるか書き込みが来るまで戻らない。
- `persistConn.roundTrip` は、`ctx` の終了で `cancelRequest` を呼び、接続と `closech` を閉じる。次の周回で閉じた `closech` を取り、`mapRoundTripError` に入る。
- `mapRoundTripError` は無条件に `<-pc.writeLoopDone` を待つ。`writeLoop` はパイプの `Read` から戻らないため、ここで止まる。
- `smithy-go` の `InitializeStreamWriter.HandleFinalize` は、`next.HandleFinalize` が戻って `err != nil` のときだけ `inputReader` と `inputWriter` を閉じる。その `next` が `roundTrip` であるため、`roundTrip` の戻りを待つ側と、パイプが閉じるのを待つ側で循環する。
- `ResponseHeaderTimeout` は、`writeErrCh` を受信したときにタイマーを動かす。`writeLoop` が止まっている場合はタイマー自体が動かないため、この設定でも解けない。

この状態で、`cancel()` から 60 秒待っても `StartStreamTranscription` は戻らなかった。

### 再現手順

1. `handler_disconnect_test.go` の `startSilentServerForTest` と同じ方法で、接続を保持したまま応答を返さないローカルの宛先を立て、`setAwsEnvForTest` で `AWS_ENDPOINT_URL_TRANSCRIBE_STREAMING` をその宛先に向ける。
2. `opus2ogg` で作った `io.ReadCloser` を `AmazonTranscribeV2.Start` に渡し、音声を 1 つ送らせる。`Start` は `Starting Amazon Transcribe stream` を記録した後に、応答の待ちで止まる。
3. `ctx` を cancel してから 60 秒待っても、`Start` は戻らない。

## 設計方針

止まっている `writeLoop` を解く手段を用意する。止まっている `Read` を解除するには、パイプの書き手 (`io.PipeWriter`) を閉じる必要がある。

`HTTPClient` を自前の実装にすることでは解けない。`HTTPClient` の `Do` に渡る `*http.Request` の `Body` は `io.NopCloser` で包まれた `*io.PipeReader` であり、`req.Body.Close()` を呼んでもパイプは閉じず、`*io.PipeWriter` にも触れられない。`http.Transport` 側にも、ブロック中の `Read` を解除する公開の手段がない。

`StartStreamTranscription` を呼ぶクライアントの `APIOptions` に Finalize ミドルウェアを追加し、`ctx` の終了時にパイプの書き手を閉じる。

- `smithy-go` の `smithyhttp.GetInputStreamWriter(ctx)` は、`InitializeStreamWriter` が `ctx` に設定したパイプの書き手 (`io.WriteCloser`) を返す公開の関数である。
- Finalize のミドルウェア (`stack.Finalize.Add(..., middleware.After)`) を `config.WithAPIOptions` で追加すると、 SDK の Finalize の並びの末尾、`InitializeStreamWriter` の直後に実行される。追加したミドルウェアは、`ctx` から書き手を取得できる。
- 追加したミドルウェアは、`ctx` の終了を待つ goroutine を起動してから `next.HandleFinalize` を呼び、`next.HandleFinalize` が戻ったら goroutine を止める。`ctx` が終了すると、 goroutine が書き手を閉じる。これで `writeLoop` の `Read` が終わり、`writeLoopDone` が閉じ、`roundTrip` が戻る。
- HTTP を送る経路と、署名・リトライ・エンドポイント解決などの既存のミドルウェアは迂回しない。追加するミドルウェアは `in.Request` も `ctx` も変えず、`ctx` の終了を監視して書き手を閉じるだけにする。
- `HTTPClient` は現在の `*http.Client` (`Transport` は `*http.Transport`) のまま変更しない。`amazon_transcribe_v2_test.go` の `opts.HTTPClient.(*http.Client)` と `Transport.(*http.Transport)` の型の断言もそのまま通る。
- SDK の公開 API (`config.WithAPIOptions`、`github.com/aws/smithy-go/middleware`、`smithyhttp.GetInputStreamWriter`) だけを使い、 SDK の非公開の型や関数には依存しない。
- SDK のアップデートで、`InitializeStreamWriter` がパイプを作る構造や、`GetInputStreamWriter` が返すものが変わっていないかを、実装時に確認する。

`issues/closed/0060-bug-fix-detect-client-disconnect-while-connecting.md` の切断の検出と `cancel()` は残したまま、`Handle` を戻す部分だけを追加する。

`issues/0062-add-aws-response-header-timeout-default.md` のタイムアウトの既定値の見直しは、この issue とは別に扱う。タイムアウトは最終的な解放の契機であり、`cancel()` による即時の打ち切りとは目的が異なる。

## 変更対象

- `amazon_transcribe_v2.go` の `NewAmazonTranscribeClientV2`: `config.WithAPIOptions` で Finalize ミドルウェアを追加する。ミドルウェアは同じファイルに定義する。
- `amazon_transcribe_v2_test.go`: 追加したミドルウェアの単体テストと、`NewAmazonTranscribeClientV2` が返すクライアントの `Options().APIOptions` を適用した `middleware.Stack` の `Finalize` の並びを確認するテストを追加する。既存の `TestNewAmazonTranscribeClientV2_WithoutProfile_AppliesHTTPClientAndLogMode` の `opts.HTTPClient.(*http.Client)` と `Transport.(*http.Transport)` の断言はそのままとする。
- `handler_disconnect_test.go`: `TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting` に、切断の検出後に `Handle` が戻ることの確認を追加する。0064 で削除した確認を戻す。
- `amazon_transcribe_v2.go` の `Start` と、署名・リトライなど SDK のミドルウェアは変更しない。

## 完了条件

- 接続の応答待ちで止まっている `AmazonTranscribeV2.Start` に `ctx` の終了を伝えると、`aws_http_response_header_timeout_ms` の設定に関わらず (0 で無制限のときも)、10 秒以内に戻る。
  - `handler_disconnect_test.go` の `startSilentServerForTest` で応答を返さないローカルの宛先を立て、`setAwsEnvForTest` で `AWS_ENDPOINT_URL_TRANSCRIBE_STREAMING` をその宛先に向ける。
  - `opus2ogg` で作った `io.ReadCloser` を `Start` に渡し、音声を 1 つ送らせる。`Starting Amazon Transcribe stream` のログを待ってから `ctx` を cancel し、`Start` が 10 秒以内にエラーを返して戻ることを確認する。
- `createSpeechHandler` が返すハンドラーも、切断の検出後に 10 秒以内に戻ることを確認する。
  - `handler_disconnect_test.go` の `TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting` に、`handlerDone` を監視して `Handle` が戻ったことを確認する `select` を追加する (0064 で削除した確認を戻す)。
- 正常に接続できる場合に、署名とリクエストの内容が変わらないことを確認する。
  - 追加する Finalize ミドルウェアは、`ctx` の終了を待って書き手を閉じるだけで、`in.Request` と `next.HandleFinalize` に渡す `ctx` を変えない。単体テストで、`HandleFinalize` が `in.Request` をそのまま `next` に渡すことと、`ctx` の終了で書き手が閉じられることを確認する。
  - `amazon_transcribe_v2_test.go` で、`NewAmazonTranscribeClientV2` が返すクライアントの `Options().APIOptions` を適用した `middleware.Stack` の `Finalize` の並びに `Signing` と `InitializeStreamWriter` が残り、追加したミドルウェアが `InitializeStreamWriter` より後に実行されることを確認する。
- `make test` が通る。

## 解決方法

- `amazon_transcribe_v2.go` に `closeInputStreamWriterMiddleware` を追加した (`Finalize` ミドルウェア)
  - `smithyhttp.GetInputStreamWriter(ctx)` で `InitializeStreamWriter` が `ctx` に設定したパイプの書き手を取得し、`context.AfterFunc` で `ctx` の終了時に書き手を閉じる
  - `next.HandleFinalize` が戻った時点で `ctx.Err() != nil` なら `writer.Close()` してから `stop()` を呼ぶ (`ctx` の終了と `stop` の競合で `AfterFunc` の `Close` が走らない場合があるため)。`ctx` が生きている成功時は書き手を閉じず `stop` だけを呼ぶ
  - `in.Request` と `ctx` は変えず、署名・リトライ・エンドポイント解決などの既存のミドルウェアには影響しない
- `addCloseInputStreamWriterMiddleware` を追加し、`NewAmazonTranscribeClientV2` の `loadOptions` に `config.WithAPIOptions` で追加した
  - `stack.Finalize.Add(..., middleware.After)` で Finalize の並びの末尾 (`InitializeStreamWriter` の直後) に追加される
- `amazon_transcribe_v2.go` の `Start` と SDK のミドルウェア、`HTTPClient` (`*http.Client`) は変更していない
- `amazon_transcribe_v2_test.go` に次のテストを追加した
  - `TestCloseInputStreamWriterMiddleware_HandleFinalize`: `in.Request` と `ctx` をそのまま `next` に渡すこと、`ctx` の終了まではパイプの読み取りが戻らないこと、`ctx` の終了で書き手が閉じられて読み取りが `io.EOF` で戻ることを確認する
  - `TestCloseInputStreamWriterMiddleware_KeepsWriterOpenAfterNextReturns`: `next` が戻った後に `ctx` を終了しても書き手が閉じられず、書き手に書いたデータが読み手に届くことを確認する
  - `TestNewAmazonTranscribeClientV2_AddsCloseInputStreamWriterMiddleware`: `NewAmazonTranscribeClientV2` が返すクライアントの `Options().APIOptions` を適用した `StartStreamTranscription` の `middleware.Stack` の `Finalize` の並びに `Signing` と `InitializeStreamWriter` が残り、追加したミドルウェア (`SuzuCloseInputStreamWriter`) が `InitializeStreamWriter` より後に実行されることを確認する
- `handler_disconnect_test.go` に次のテストを追加した
  - `TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting` に、`handlerDone` を監視して切断の検出後に 10 秒以内にハンドラーが戻ることを確認する `select` を追加した (0064 で削除した確認を戻す)
  - `TestAmazonTranscribeV2StartReturnsOnContextCancel`: `startSilentServerForTest` と `setAwsEnvForTest` で応答を返さない宛先に向け、`opus2ogg` で作った `io.ReadCloser` を `Start` に渡し、`ctx` を cancel すると 10 秒以内にエラーを返して戻ることを確認する (`aws_http_response_header_timeout_ms` が `0` と `60000` の 2 ケース)
  - `TestAmazonTranscribeV2StartClosesInputStreamWriterOnHTTP2Cancel`: HTTPS (HTTP/2) の応答を返さない宛先 (`httptest` の TLS + `EnableHTTP2`) に接続し、`ctx` の終了で `StartStreamTranscription` が戻ることと、書き手が閉じられて `Write` が `io.ErrClosedPipe` を返すこと (つまり `writeRequestBody` の `body.Read` が戻ること) を確認する
- `CHANGES.md` の `## develop` の `[FIX]` に、 Amazon Transcribe への接続の応答待ちで ctx を終了しても Handle が戻らないのを修正する旨を追加した
- 確認したこと: `go vet .`、`staticcheck` の指摘なし、`go test -race` がすべて通る。`config.WithAPIOptions` の追加を外すと `TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting` が 10 秒でタイムアウトして失敗する。入口で無条件に `writer.Close()` すると単体テストが失敗する。`next.HandleFinalize` に渡す `ctx` を変えると単体テストが失敗する
