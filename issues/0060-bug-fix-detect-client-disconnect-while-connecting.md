# 外部サービスへの接続待ちの間、クライアントの切断を検出できない

- Created: 2026-11-30
- Completed: {YYYY-MM-DD}
- Branch: feature/fix-detect-client-disconnect-while-connecting
- Polished: 2026-11-30

## 目的

Amazon Transcribe や Speech-to-Text への接続処理を待っている間にクライアントが切断しても、Suzu がその切断を検出できず、ハンドラーと goroutine が残り続ける状態を解消する。外部サービスが応答しない状況では、切断済みのセッションが積み上がる。

## 現状

- 前提: 現在の `handler.go` の `createSpeechHandler` は、`newOpusChannel` を呼んだ直後に `getServiceHandler` でサービスハンドラーを取得し、そのあとループの中で `serviceHandler.Handle` を呼ぶ。
- `newOpusChannel` は `readPacket` を呼び、`readPacket` は `r.Body` を読む goroutine を `Handle` の呼び出し前から起動している。そのため、`Handle` の中で初めて起動されるわけではない。
- クライアントの切断は、次のどちらの経路でも `ctx` の cancel に頼って伝わる。
  - `readPacket` が `r.Body` の `Read` でエラーを受け取ると、`opusCh` に `opus{Err: ...}` を送る。`opus2ogg` はそれを受けて `oggWriter` を `CloseWithError` で閉じる。しかし `Handle` は `AmazonTranscribeV2.Start` / `SpeechToText.Start` の中で `packetReader` (= `oggReader`) を読んでいるため、読み込みのエラーは `Start` の戻り値として返るだけで、`Handle` と `createSpeechHandler` の呼び出し元の goroutine にはすぐには伝わらない。
  - `createSpeechHandler` の `defer cancel()` は `Handle` から return したときにしか実行されない。
- したがって、`Start` が返らない間は、`createSpeechHandler` の呼び出し元の goroutine は `Handle` の中で止まったままである。`opus2ogg` の goroutine も `ctx` が終わらない限り残り、`readPacket` の goroutine は `r.Body` の `Read` が戻らない限り残る。
- `net/http` は、ハンドラーが戻るまで `Request.Context` をキャンセルしない。そのため `r.Context()` は、この状況で切断を伝える手段にならない。
- issue 0058 の不具合 (AWS SDK がボディのダンプで停止し、`Start` が返らない) がまさにこの状態で、クライアントが切断してもハンドラーと goroutine がリークしていた。不具合自体は解消したが、外部サービスへの接続が応答しない場合には同じ状態が起こりうる。
- 接続待ちを打ち切る設定は現状ない。`aws_http_response_header_timeout_ms` (`config.go` の `AwsHTTPResponseHeaderTimeoutMs`) は `http.Transport.ResponseHeaderTimeout` に設定しており、既定値 0 のときは無制限で、ストリーミングの接続が確立した後には効かない。

## 設計方針

`Handle` の戻りを待たずにクライアントの切断を検出し、その時点で `ctx` を cancel して `Handle` を打ち切る。完了条件の「切断」は、リクエストの `r.Body` の `Read` がエラーを返すことと定義する。切断の検出は、`r.Body` を読む `readPacket` の仕組みを使う。`r.Body` の `Read` が 1 つの goroutine からしか呼ばれず、読み取りのデータも 1 箇所で受け取れるため、`Read` のデータを取りこぼさない。

- 前提: `readPacket` のエラーは `opus2ogg` の内側に閉じており、`createSpeechHandler` からは見えない。`opus2ogg` は `opusCh` から受け取った `opus.Err` で `oggWriter` を閉じ、`Start` の読み込みが終わるだけで、`createSpeechHandler` の呼び出し元の goroutine にエラーは届かない。
- `createSpeechHandler` は、`newOpusChannel` が返す `opusCh` を読む goroutine を 1 つ起動し、`opus.Err` を受け取ったらクライアントの切断とみなして `ctx` を cancel する。
  - `opus2ogg` の内側の `opusCh` からの読み取りと、この goroutine の読み取りが同じ `opusCh` を 2 つで読むと、`opus` の取り合いになる。`createSpeechHandler` から見える `opusCh` を `opus2ogg` とは別の読み取りの口にする必要があるため、`newOpusChannel` は `opusCh` と、`opusCh` のすべての要素を渡す通知用の channel (`chan error` など) を返す形にする。
  - 通知用の channel は、`opus` の `Err` だけを渡す。`Payload` は渡さない。
  - 通知用の channel を読む goroutine は、`opus2ogg` の内側の読み取りと並んで動く。`opusCh` を読む goroutine は `readPacket` の 1 つだけのままにし、`readPacket` が受け取った `opus` を読み取りの順に、`opus2ogg` 用と通知用の両方へ渡す形にする (`readPacket` に通知先の channel を追加する、または `readPacket` の後に通知用の channel へ分配する関数を挟む)。
  - 通知用の channel の読み手がいない状態で `readPacket` が送信で止まらないよう、通知用の channel の送信も `readPacket` と同じく `select` で行い、`ctx.Done()` のときは送信せずに抜ける。
  - 通知用の channel の読み手 (`createSpeechHandler` が起動する goroutine) は `r.Body` の `Close` を呼ばず、閉じるのは `closeOnDone` に任せる。`Close` が二重にならないようにする。
  - 通知用の channel の読み手はハンドラーが return するより前に終了させる。通知用の channel は `ctx` の終了で閉じ、読み手は `for range` で終了する。
- 切断の検出で `ctx` を cancel すると、`opus2ogg` の内側の読み取りは `ctx.Done()` で終了し、`oggWriter.CloseWithError` で `Start` の読み込みも終了する。`Handle` が戻り、`createSpeechHandler` の呼び出し元の goroutine も戻る。
- 切断を検出したときは、次のどれも戻るようにする。
  - `readPacket` の goroutine は `ctx` の終了で終了する (`closeOnDone` が `r.Body` を閉じる)。
  - `opus2ogg` の goroutine は `ctx.Done()` で終了する。
  - `AmazonTranscribeV2.Start` / `SpeechToText.Start` は `packetReader` (= `oggReader`) を読んでいる。`opus2ogg` は `ctx` が終了すると `oggWriter` を `CloseWithError` で閉じるため、`Start` の読み込みが終了して `Handle` が戻る。
  - `createSpeechHandler` の呼び出し元の goroutine も `Handle` の return で戻る。
- 切断の検出は、`Handle` の戻り値を待たずに行う。そのため、`Handle` が外部サービスに接続している途中でも cancel が伝わる。`Handle` を戻す経路 (戻り値のエラー) には、この issue では手を入れず、`createSpeechHandler` の既存のエラーの分岐に任せる。
  - 前提: クライアントの切断で `ctx` が cancel されると、`Handle` の戻り値は `context.Canceled` を含むエラーになる。現在の `createSpeechHandler` は `Handle` の戻り値に `errors.Is(err, context.Canceled)` が成り立つとき、`w.WriteHeader(http.StatusOK)` をして `nil` を返す経路を持っている。この経路は今回の切断でも通る。
  - ただし `amazon_transcribe_v2.go` の `Start` は、`StartStreamTranscription` のエラーを `SuzuConfError` に包む場合があり、`SuzuConfError` には `Unwrap` がないため `errors.Is(err, context.Canceled)` が成り立たない。この分類の修正は `issues/0019-bug-fix-aws-errors-classified-as-conf-error.md` の範囲とし、この issue では扱わない。
- 変更対象は `handler.go` の `readPacket`、`newOpusChannel`、`createSpeechHandler` が返すハンドラーとする。`opus2ogg` は `opusCh` の形が変わっても、受け取る `opus` は現状と同じため、変更しない。
- `newOpusChannel` の戻り値の変更に伴い、`newOpusChannel` を呼ぶ既存のテスト (`handler_test.go` の `TestOpusPacketReader` と `TestOggFileWriting` など) も更新する。`issues/0022-bug-fix-request-body-read-after-handler-return.md` も `newOpusChannel` と `readPacket` の戻り値を変えるため、先に実装する方はもう一方と戻り値の形を合わせる。

## 完了条件

- `Handle` が戻らない状態 (外部サービスへの接続が応答しない状態) で、`r.Body` の `Read` がエラーを返すようにすると、`createSpeechHandler` が返すハンドラーが return する。
- 同じ状況で、`opus2ogg` の goroutine と `readPacket` の goroutine が終了する。
- 同じ状況で、`newMainHandler` を通した場合にアクセスログが `POST` として出力される。ステータスコードは、`Handle` が `context.Canceled` を含むエラーを返す場合は 200 になる (`createSpeechHandler` の既存の `context.Canceled` の経路)。`Handle` が `context.Canceled` を含まないエラーを返す場合のステータスコードは、この issue では固定しない。
- 上記を確認するテストがある。テストは次の方針で作る。
  - モックやスタブを追加しない (`AGENTS.md`)。`-service test` の `TestHandler` を使い、外部サービスを使わない。
  - `newOpusChannel` は、`opusCh` と通知用の channel を返す関数として直接テストする。`r.Body` に、1 つ以上読み取った後で `Close` されるまで `Read` がブロックし、`Close` されたら `io.ErrClosedPipe` などのエラーを返す `io.ReadCloser` を渡す (`issues/0022-bug-fix-request-body-read-after-handler-return.md` の完了条件にあるものと同じ形にする)。返した `opusCh` は読まない状態にする。通知用の channel に `Err` が届き、`opusCh` を読まない状態でも `readPacket` の goroutine が止まらないことを確認する。
  - `createSpeechHandler` が返すハンドラーは、リクエストの `Body` に同じ形の `io.ReadCloser` を設定し、`-service test` で実行する。`TestHandler.Handle` は音声を受け取らず `reader.Read` で待つため、外部サービスへの接続と同じく「戻らない」状態になる。このため、このハンドラーのテストでは `opus2ogg` の goroutine は起動しない。`opus2ogg` の goroutine の終了は、次の項目で確認する。ハンドラーを別の goroutine で実行し、`r.Body` の `Read` が呼ばれたことを確認してから `Close` し、ハンドラーが return することを確認する。
  - アクセスログは、`newMainHandler` を通してハンドラーを実行し、`zlog` の出力先をテスト用の `bytes.Buffer` に切り替えて `Msg(r.Method)` の `POST` の行が出力されることを確認する。出力先の切り替えは、テストの後始末で元に戻す。
  - `readPacket` の goroutine の終了は、ハンドラーが return した後に `opusCh` と通知用の channel が閉じられていることで判定する。
  - `opus2ogg` の goroutine の終了は、`opus2ogg` を直接呼んで確認する。`opusCh` に 1 つ `opus` を送って `opus2ogg` が音声を書き込む状態にしてから `ctx` を cancel する。`opus2ogg` は `ctx` の終了で `oggWriter` を閉じ、その時点で goroutine が終了する。`opus2ogg` は返した `oggReader` を読み切っていなくてもよいため、`ctx` の終了後に `oggReader` の読み取りが終わることを確認すれば足りる。`opus2ogg` を直接呼ぶテストは `handler_test.go` に既にある (`TestOggFileWriting` など)。
- 上記のテストが `make test` で通る。
