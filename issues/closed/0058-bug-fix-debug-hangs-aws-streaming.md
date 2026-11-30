# debug = true で Amazon Transcribe に接続するとハンドラーが戻らない

- Created: 2026-11-25
- Completed: 2026-11-30
- Branch: feature/fix-debug-hangs-aws-streaming
- Polished: 2026-11-30

## 目的

`debug = true` で Amazon Transcribe を使うと、`/speech` のハンドラーが一切戻らず、解析結果も返らない状態を解消する。現在は `debug = true` の間、Amazon Transcribe を使うセッションが停止する。

## 現状

### 症状

`debug = true` で `/speech` に音声を送ると、次のログまでしか出ず `Started Amazon Transcribe stream` に進まない。

```
{"level":"info","message":"Starting Amazon Transcribe stream"}
SDK 2026/11/25 15:28:05 DEBUG Request Signature: ...
```

その後、クライアントが切断してもハンドラーは戻らず、アクセスログの `POST` も出力されない。`debug = false` では発生しない。

goroutine ダンプでは、ハンドラーの goroutine が `(*AmazonTranscribeV2).Start` → `StartStreamTranscription` → `smithyhttp.RequestResponseLogger.HandleDeserialize` → `httputil.DumpRequestOut` → `drainBody` → `bytes.Buffer.ReadFrom` → `io.PipeReader.Read` の経路で停止し、`opus2ogg` の goroutine は `(*OggWriter).writeHeaders` → `(*OggWriter).writeToStream` → `io.PipeWriter.Write` で止まっている。

### 原因

`NewAmazonTranscribeClientV2` は `debug` が有効なとき、`ClientLogMode` に `aws.LogRequestWithBody` と `aws.LogResponseWithBody` を立てている。この 2 つは AWS SDK の `RequestResponseLogger` ミドルウェアから `httputil.DumpRequestOut` / `httputil.DumpResponse` に `body = true` で渡され、ボディを `drainBody` で EOF までメモリに読み切る動きになる。

`RequestResponseLogger.HandleDeserialize` は `next.HandleDeserialize` (実際の送信) を呼ぶ前に `DumpRequestOut` を実行する。そのため、ストリーミングのボディのダンプが終わるまでリクエストは送信されない。

ストリーミング操作のリクエストボディは、`smithy-go` の `InitializeStreamWriter` が作る `io.Pipe` で、`opus2ogg` の goroutine が音声の受信のたびに書き込む。このパイプは音声が終わるまで EOF に到達しない。また `opus2ogg` は、最初の音声パケットを受信した時点で `(*OggWriter).WriteHeaders` を呼び、Ogg のヘッダー 2 ページをパイプへ書き込む。

その結果、先に書き込まれた Ogg ヘッダーがダンプに吸い込まれ、その後は音声が流れないので EOF が来ず、`Start` が永久に返らない。

`handler.go` の `readPacket` は `ServiceHandler.Handle` の戻り値を待つ構造のため、`Start` が返らない間はクライアントの切断も検出できず、`createSpeechHandler` の `defer cancel()` にも到達しない。その結果、ハンドラーと `opus2ogg` などの goroutine がリークする。

### `LogRequest` と `LogRequestWithBody` の違い

`aws.LogRequestWithBody` を外して `aws.LogRequest` を残した場合、この不具合は再現しない。`DumpRequestOut` の `body` の違いによる挙動は次のとおり。

- `RequestResponseLogger` は `LogRequest` が真なら `DumpRequestOut(rc, false)` を、`LogRequestWithBody` が真なら `DumpRequestOut(rc, true)` を呼ぶ
- `DumpRequestOut` は `body = false` のとき、`outgoingLength(req)` が 0 以外なら `neverEnding` のダミーボディに差し替える。`ContentLength` が -1 の場合はこの条件を満たすため、ダミーに差し替えられる
- `smithy-go` の `(*Request).Build` は、ボディが `*io.PipeReader` の場合に `ContentLength = -1` を設定する
- `body = true` のときだけ `drainBody` が実際のパイプを EOF まで読む

Go 1.27.4 の `httputil.DumpRequestOut` で、`ContentLength = -1` の `io.Pipe` ボディに対して実測した結果は次のとおり。`readBody` は元のボディの `Read` が呼ばれたかどうか。

| body | 結果 | readBody |
| --- | --- | --- |
| `false` | 127 バイトで即座に返る | false |
| `true` | 1.5 秒経過しても返らない | true |

そのため、`LogRequest` は残してよく、外す必要があるのは `LogRequestWithBody` だけである。

### 以前動いていた理由

`ClientLogMode` の指定は `fb2cc7f` (2025-01-16) で追加された。当時も `opus2ogg` は Ogg ヘッダーをパイプへ書き込んでおり、`764538d` (2025-05-19) でヘッダーの書き込みが `NewWithoutHeader` と `(*OggWriter).WriteHeaders` に移った後も同じ構造だった。つまり、ダンプがヘッダーを吸い込んで EOF を待つ構造は、`fb2cc7f` の時点で既に成立していた。

当時の `transcribestreaming` v1.42.0 に、イベントストリーミングの操作ではボディ付きのログを落とす安全装置があるかも確認したが、v1.42.0 の `api_client.go` の `addRequestResponseLogging` も `IsRequestWithBody()` をそのまま `RequestResponseLogger` に渡しており、そのような処理は無かった。

そのため、以前に `debug = true` で動いていた理由はこの issue では特定できていない。`62e7a2b` (2026-11-11) で `transcribestreaming` が v1.42.0 から v1.44.14 に上がっている点は候補だが、断定しない。原因の特定より、`debug = true` で止まる状態を解消することを優先する。

## 設計方針

ストリーミング操作のリクエストボディをダンプする処理は、終わらないボディと両立しないため使わない。

- `ClientLogMode` から `aws.LogRequestWithBody` と `aws.LogResponseWithBody` を外す。ボディ付きのダンプは `drainBody` で EOF まで読むため、終わらないボディと両立しない
- `aws.LogRequest` と `aws.LogResponse` は残す。`LogRequest` は `DumpRequestOut(rc, false)` を、`LogResponse` は `DumpResponse(resp, false)` をそれぞれ呼ぶ。どちらも `body = false` のときはボディをダミーや `failureToReadBody` に差し替え、パイプを読み切る経路を通らない
- `aws.LogSigning`、`aws.LogRetries`、`aws.LogDeprecatedUsage` も残す
- `aws.LogRequestEventMessage` と `aws.LogResponseEventMessage` は、現在の `transcribestreaming` に参照する箇所が無く、ログとしては出力されない。将来の SDK で使われる可能性があるため、外さずに残す
- ボディの内容を確認したい場合は、`/dump` で受信した Opus パケットを `dump_file` に記録して確認する。これは AWS へ送る Ogg コンテナのボディそのものではない点に注意する

## 完了条件

`debug = true` で Amazon Transcribe に接続して音声を送ったとき、`Started Amazon Transcribe stream` が出力され、解析結果がクライアントに届くこと。`debug = false` のときと比べて、結果が届くまでの挙動が変わらないこと。

クライアントの切断後にハンドラーと goroutine が戻ることは、本 issue の完了条件にしない。切断の検出は `opus2ogg` と `readPacket` の構造に依存しており、本 issue では扱わない (解決方法の最後の項目を参照)。

## 解決方法

- `amazon_transcribe_v2.go` の `NewAmazonTranscribeClientV2` の `clientLogMode` から `aws.LogRequestWithBody` と `aws.LogResponseWithBody` を外す
- `amazon_transcribe_v2_test.go` の `TestNewAmazonTranscribeClientV2_WithoutProfile_AppliesHTTPClientAndLogMode` を、`ClientLogMode` が 0 でないことだけでなく、`aws.LogRequestWithBody` と `aws.LogResponseWithBody` が含まれないことと、`aws.LogRequest` と `aws.LogSigning` など残す項目が含まれることを確認する内容に変える。`Debug` が false の場合は `ClientLogMode` が 0 になることも確認する
- `CHANGES.md` の `develop` に `[FIX]` として、`debug = true` のとき Amazon Transcribe との接続が止まる不具合を修正したことを追記する。原因が未特定のため、依存ライブラリの更新が原因だという断定は書かない
- `config_example.ini` の `debug` は現在説明コメントが無いため、Amazon Transcribe のログにリクエストとレスポンスのボディを含めない旨を補足する
- `opus2ogg` のヘッダー書き込みのタイミング見直しは本 issue では扱わない。ログ設定に依存しない構造にする余地はあるが、別目的のため別 issue とする

## 解決方法 (実装)

- `amazon_transcribe_v2.go` の `NewAmazonTranscribeClientV2` で、`debug` が有効なときの `clientLogMode` から `aws.LogRequestWithBody` と `aws.LogResponseWithBody` を外した。ボディ付きのダンプを使わない理由はコメントで補足している
- `aws.LogSigning`、`aws.LogRetries`、`aws.LogRequest`、`aws.LogResponse`、`aws.LogDeprecatedUsage`、`aws.LogRequestEventMessage`、`aws.LogResponseEventMessage` は残した
- `amazon_transcribe_v2_test.go` の `TestNewAmazonTranscribeClientV2_WithoutProfile_AppliesHTTPClientAndLogMode` に、ボディ付きのフラグが立っていないことと、残すフラグが立っていることの検証を追加した
- `Debug` が false のときに `ClientLogMode` が 0 になることを確認する `TestNewAmazonTranscribeClientV2_WithoutDebug_DisablesLogMode` を追加した。`0` であることが「すべての種別のログが無効」を意味する理由を、アサーションのコメントに記載した
- `CHANGES.md` の `develop` の `[FIX]` に、`debug` を true にしていると Amazon Transcribe との接続が停止する不具合を修正したことを追記した。原因が未特定のため、依存ライブラリの更新が原因だという断定は書いていない
- `config_example.ini` に `debug` の説明を追加した。サービスに関係なくデバッグログを切り替える設定であることと、AWS を使用するときに AWS SDK のログも出力されることを記載した
- 修正前の挙動は、`ContentLength` が -1 の `io.Pipe` をボディにした `httputil.DumpRequestOut` で `body = true` にすると返らず、`body = false` では即座に返ることで確認した
- `go test .`、`go vet .`、`staticcheck .`、`gofmt -l` はいずれも問題なし。AWS への実接続での確認は実施していない
