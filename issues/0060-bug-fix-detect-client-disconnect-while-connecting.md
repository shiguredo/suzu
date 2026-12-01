# 外部サービスへの接続待ちの間、クライアントの切断を検出できない

- Created: 2026-11-30
- Completed: {YYYY-MM-DD}
- Branch: feature/fix-detect-client-disconnect-while-connecting
- Polished: 2026-12-01

## 目的

外部サービスへの接続の応答待ちで `Handle` が止まっている間に、クライアントの接続は切れずにリクエストのボディだけが終わる (読み取りがエラーになる) と、Suzu はそのエラーを `Handle` に伝えられず、ハンドラーと goroutine が残り続ける。この状態を解消する。

接続断や `RST_STREAM` の場合は `r.Context()` がキャンセルされ、`Handle` は既に終わる。この issue が扱うのは、コンテキストが生きたまま `r.Body` の `Read` が失敗する場合である。

## 現状

- 前提: 現在の `handler.go` の `createSpeechHandler` は、`newOpusChannel` を呼んだ直後に `getServiceHandler` でサービスハンドラーを取得し、そのあとループの中で `serviceHandler.Handle` を同期的に呼ぶ。
- `newOpusChannel` は `readPacket` を呼び、`readPacket` は `r.Body` を読む goroutine を `Handle` の呼び出し前から起動している。
- `readPacket` の `Err` は `opus2ogg` の内側に閉じている。
  - `readPacket` が `r.Body` の `Read` でエラーを受け取ると、`opusCh` に `opus{Err: ...}` を送る。`opus2ogg` はそれを受けて `oggWriter` を `CloseWithError` で閉じ、自分の goroutine を終える。
  - `Handle` は `AmazonTranscribeV2.Start` / `SpeechToText.Start` の中で `packetReader` (= `oggReader`) を読んでいるため、読み込みのエラーは `Start` の戻り値として返るだけで、`createSpeechHandler` の呼び出し元の goroutine にはすぐには伝わらない。
- `createSpeechHandler` の `defer cancel()` は、呼び出し元の goroutine が `Handle` から return したときにしか実行されない。
- したがって、`Handle` が戻らない間は、`createSpeechHandler` の呼び出し元の goroutine は `Handle` の中で止まったままである。
  - `readPacket` の goroutine は、`r.Body` の `Read` が戻らない限り残る。
  - `opus2ogg` の goroutine は、`ctx` が終わらなくても、`opus{Err: ...}` の受信、`opusCh` の close、`Unmarshal` の失敗、`o.Write` の失敗で終わることがある。逆に、最初の `opus` を待っている間や `io.PipeWriter.Write` で止まっている間は `ctx` が終わるまで残る。
- `net/http` の `Request.Context` (`r.Context()`) は、クライアントの接続が切れると、ハンドラーが戻る前にキャンセルされる。`createSpeechHandler` の `ctx` は `r.Context()` から派生した子なので、親がキャンセルされれば `Handle` の戻りを待たずに終わる。
  - 実測: h2c で接続し、ハンドラーが呼ばれたことを確認してから接続を切ると、ハンドラーの `r.Context().Err()` は `context canceled` になり、ハンドラーは戻っていない。
  - したがって、接続断や `RST_STREAM` の場合は `r.Context()` のキャンセルだけで `Handle` が終わる。`r.Context()` を監視するだけでは、この issue を直したことにならない。
- この issue が扱うのは、次の穴である。コンテキストが生きたまま `r.Body` の `Read` が失敗し、`Handle` が `client.StartStreamTranscription` の応答待ちで止まる場合、`Handle` はそのエラーを自発的には観測しない。そのため、`readPacket` が検出した `r.Body` の読み取りのエラーを、`opus2ogg` の内側とは別に `createSpeechHandler` に伝え、`cancel()` する経路が要る。
  - `AmazonTranscribeV2.Start` は `client.StartStreamTranscription` の応答を受け取ってから、`stream.Send` で最初の音声を送る。応答待ちで止まっている間は `stream.Send` には到達しない。
  - この状態のパイプは読まれておらず、`oggWriter` を閉じても `StartStreamTranscription` は戻らない。`Handle` を戻すのは、`cancel()` された `ctx` である。
- issue 0058 の不具合 (AWS SDK がボディのダンプで停止し、`Start` が返らない) がまさにこの状態で、クライアントが切断してもハンドラーと goroutine がリークしていた。0058 はログの設定 (`aws.LogRequestWithBody` と `aws.LogResponseWithBody`) を外す修正で、接続が応答しない場合に `Start` が返らない構造は残っている。
- 接続待ちを打ち切る設定は現状ない。`aws_http_response_header_timeout_ms` (`config.go` の `AwsHTTPResponseHeaderTimeoutMs`) は `http.Transport.ResponseHeaderTimeout` に設定しており、既定値 0 のときは無制限で、ストリーミングの接続が確立した後には効かない。
- 0004・0005・0006 の修正後も、`Handle` を同期的に呼ぶ構造と `defer cancel()` の位置は変わっていない。この issue の前提は保たれている。

## 設計方針

`Handle` の戻りを待たずにクライアントの切断を検出し、その時点で `ctx` を cancel して `Handle` を打ち切る。

完了条件の「切断」は、リクエストの `r.Body` の `Read` がエラーを返すことと定義する。`r.Body` の `Read` は `readPacket` の goroutine だけが呼び、読み取りのデータも 1 箇所で受け取るため、データを取りこぼさない。

### 切断の通知

- `newOpusChannel` は、`opusCh` に加えて、`opus{Err: ...}` の `Err` だけを伝える通知用の channel を返す。`Payload` は伝えない。
- 通知するのは、`readPacket` が `r.Body` の `Read` で受け取ったエラーだけとする。
  - `optionReadPacketWithHeader` が返す `PAYLOAD-TOO-LARGE` など、`r.Body` の読み取り以外で生じた `Err` は通知しない。これらは切断ではないため、通知すると `Handle` を切断以外の理由で打ち切ってしまう。
  - 通知用の channel は、`readPacket` が `r.Body` の `Read` のエラーを受け取ったときにだけ送る。そのため、通知用の channel はオプション関数の連鎖の外側で `readPacket` から返し、`packetReaderOption` のシグネチャは変えない。
- `readPacket` が受け取った `opus` を、`opus2ogg` 用の `opusCh` と通知用の channel の両方に、読み取った順に渡す。`opusCh` を読む goroutine は `readPacket` の 1 つだけに保ち、`opus` を取り合わない。
  - 通知用の channel への送信は、`opusCh` (`optionSilentPacket` などが挟まる場合はその下流) の受信を待たない位置で行う。`opusCh` に読み手がいない時点で先に `opusCh` へ送ると、通知が届かずに `readPacket` が止まる。そのため、通知の送信を `opusCh` への送信より先に行う。
  - 通知用の channel への送信も、`readPacket` の既存の送信と同じく `select` で行い、`ctx.Done()` のときは送信せずに抜ける。読み手がいない状態でも `readPacket` の goroutine が送信で止まらないようにする。
  - 通知用の channel を閉じるのは送信側 (`readPacket`) とする。`readPacket` の goroutine が終わるときに `defer` で閉じ、読み手は `for range` で終了する。
  - テスト用の `io.ReadCloser` の `Close` による `Read` のエラーが通知用の channel に届くのは、`Read` がエラーを返してから `ctx` が終わるまでの間である。そのため、通知用の channel の読み手は、`Err` を受け取った時点ですぐに `cancel()` を呼ぶ。`Close` と `ctx` の終了の競合は前提にしない。
- `createSpeechHandler` は、通知用の channel の読み手を 1 つの goroutine として起動し、`Err` を受け取ったら `cancel()` を呼ぶ。読み手は `r.Body` の `Close` を呼ばず、閉じるのは `readPacket` が起動した `closeOnDone` に任せる。`Close` を二重にしない。
- 通知用の channel の読み手は、ハンドラーが return するより前に終了させる。`readPacket` が終わると channel が閉じるため、読み手は `for range` を抜けて終了する。

### 切断の検出後に戻るもの

- `readPacket` の goroutine は、`ctx` の終了 (`closeOnDone` が `r.Body` を閉じる) で終了する。
- `opus2ogg` の goroutine は、`select` の `ctx.Done()` の分岐、または `opus{Err: ...}` の受信や `opusCh` の close で `oggWriter` を閉じて終了する。
- `Handle` を戻すのは `cancel()` された `ctx` である。`ctx` の cancel を受けて、止まっている箇所が次のように終わる。
  - `receiveFirstAudioData` の `oggReader.Read` で止まっている場合は、`opus2ogg` が `oggWriter` を閉じることで `Read` が終わり、`Start` が戻る。
  - `client.StartStreamTranscription` の応答待ちで止まっている場合は、SDK が `ctx` の cancel を受けて `Start` がエラーを返す。
  - `stream.Send` で止まっている場合は、`ctx` の cancel を受けて `Send` が終わり、`Start` がエラーを返す。
- `createSpeechHandler` の呼び出し元の goroutine も `Handle` の return で戻る。
- `opus2ogg` が `io.PipeWriter.Write` で止まっている場合も、`closeOnDone` が `ctx` の終了で `oggWriter` を閉じるため、`Write` はエラーで戻る。したがって、`ctx` の cancel だけで、`opus2ogg` の goroutine も `readPacket` の goroutine も終わる。

### `Handle` の戻り値

- 切断の検出は、`Handle` の戻り値を待たずに行う。`Handle` を戻す経路 (戻り値のエラー) には、この issue では手を入れない。
- 切断後に `Handle` が返すエラーは、`Start` のエラーの分類に依存し、`context.Canceled` を含むとは限らない。
  - `opus2ogg` の `ctx.Done()` の分岐で閉じた場合は、`Start` の `receiveFirstAudioData` が `context.Canceled` をそのまま返す。
  - `StartStreamTranscription` の失敗の場合は、`amazon_transcribe_v2.go` が `SuzuError` または `SuzuConfError` に包み、どちらも `Unwrap` を持たないため、`errors.Is(err, context.Canceled)` が成り立たない。
- この分類の修正は `issues/0019-bug-fix-aws-errors-classified-as-conf-error.md` の範囲とする。この issue では、`Handle` が `context.Canceled` を含まないエラーを返した場合のステータスコードを固定しない。

### 変更対象

- `handler.go` の `readPacket`、`newOpusChannel`、`createSpeechHandler` が返すハンドラー。
- `newOpusChannel` の戻り値の変更に伴う呼び出し側。
  - `newOpusChannel` は `opusCh chan opus` の型を変えず、戻り値を増やすだけとする。そのため `serviceHandlerInterface` の `Handle` のシグネチャと 4 つの実装は変えない。`opus2ogg` も、受け取る `opusCh` と `opus` は現状と同じため変えない。
  - `handler_test.go` で `newOpusChannel` を呼ぶ箇所 (`TestOpusPacketReader` と `TestOggFileWriting` など) は、新しい戻り値に合わせて更新する。
  - `options.go` の `packetReaderOption` のシグネチャは変えない。通知用の channel はオプション関数に渡さず、`readPacket` が直接送る。
- `createSpeechHandler` のリトライ待ち (`case _, ok := <-opusCh:`) は `opusCh` を読んでいる。この経路は、リトライ待ちの間にクライアントの音声が来たかを判定するためのものであり、`opus2ogg` と同じ `opusCh` を読む。この issue では変更しない。通知用の channel を追加しても、この経路の意味は変わらない。
- `issues/0022-bug-fix-request-body-read-after-handler-return.md` も `newOpusChannel` と `readPacket` の戻り値を変える。0022 は「読み取り goroutine の終了を待つ channel」を返す。この issue は「通知用の channel」を返す。
  - この issue を先に実装する。この issue では通知用の channel を `newOpusChannel` の戻り値に追加し、0022 はその戻り値に終了待ちの channel を追加する形にする。先に実装する方が、もう一方の戻り値の形と互換になるようにする。
- `issues/0012-bug-fix-ogg-file-truncated-on-reconnect.md` は、この issue の変更後の `createSpeechHandler` に対して実装する。0012 は、この issue を先に完了させる前提にしている。
- `issues/0019-bug-fix-aws-errors-classified-as-conf-error.md` の `SuzuConfError` の `Unwrap` の追加は、この issue では扱わない。

## 完了条件

- `Handle` が `client.StartStreamTranscription` の応答待ちで止まっている状態で、クライアントが切断されると、`createSpeechHandler` が返すハンドラーが return する。
  - 「応答待ちで止まっている」状態は、応答を返さないローカルの TCP の宛先に `AWS_ENDPOINT_URL_TRANSCRIBE_STREAMING` を向けて作る。
  - `Start` は `receiveFirstAudioData` で最初の音声を待つため、先に音声を 1 パケット流して `StartStreamTranscription` まで進める。1 パケットを `StartStreamTranscription` まで進める読み手は、本番の `receiveFirstAudioData` である。
  - `oggReader` は `Handle` の中の `io.PipeReader` であり、`createSpeechHandler` のテストからは触れない。このテストでは `oggReader` を読まず、ハンドラーが `StartStreamTranscription` の応答待ちで止まっていることを確認する。`oggReader` を読むのは、`opus2ogg` の戻り値を持っている別のテスト (`opus2ogg` を直接呼ぶテスト) だけである。
  - 応答を受け取っていないため `stream.Send` には到達しない。確認するのは `StartStreamTranscription` で止まっていることである。
  - この状態で `r.Body` の `Read` をエラーにしてから、ハンドラーが return することをタイムアウト付きで確認する。
- 次の 3 つのテストがある。
  - `newOpusChannel` に、1 つ以上読み取った後で `Close` されるまで `Read` がブロックし、`Close` されたら `errors.Is(err, io.ErrClosedPipe)` が成り立つエラーを返す `io.ReadCloser` を `r.Body` として渡す。
    - この `io.ReadCloser` は、サービスハンドラーを置き換えるものではなく、`r.Body` のブロックを再現するための最小の部品である。`AGENTS.md` の「モックやスタブは絶対に利用しないこと」と、`issues/0036-test-remove-connect-error-stub.md` が削除するサービスハンドラーのスタブには当たらない。
    - 返した `opusCh` を読まない状態にしても、通知用の channel に `Err` が届き、`readPacket` の goroutine が送信で止まらないことを確認する。
  - `createSpeechHandler` が返すハンドラーを `http.NewServeMux` に `POST /speech` として登録し、`newMainHandler(mux, true)` を通して実行する。
    - 応答を返さないローカルの TCP の宛先を用意し、`AWS_ENDPOINT_URL_TRANSCRIBE_STREAMING` をその宛先に設定する。この宛先は接続を受け付けて HTTP/2 の前文だけを受け取り、応答を返さない。テストの後始末で元に戻す。
    - リクエストには、音声を 1 パケット返した後で `Read` がブロックする `io.ReadCloser` を `Body` に設定する。
    - ハンドラーを別の goroutine で実行する。ハンドラーが `StartStreamTranscription` の応答待ちで止まっていることを確認してから、`Body` の `Read` をエラーにする (この `io.ReadCloser` の `Close` で行う)。
    - ハンドラーが return することを、タイムアウト付きで確認する。
    - アクセスログは、`main_test.go` の `captureLog` と `logEntries` と `findLogs` で `POST` の行を確認する。`zlog` の出力先を直接差し替えない (`main_test.go` の `TestMain` のコメントにあるとおり、データ競合になる)。
  - `opus2ogg` を直接呼び、`ctx` の終了で goroutine が終了することを確認する。このテストは `opus2ogg` の戻り値の `oggReader` を持っているため、それを読み続ける goroutine を置ける (既存の `TestOggFileWriting` の `success` と同じ形)。ハンドラーのテストとは別のテストである。`opusCh` に 1 つ `opus` を送ってから `ctx` を cancel し、`oggReader` の読み取りが終わることを確認する。
- `readPacket` の goroutine の終了は、`readPacket` が通知用の channel を閉じたことを、`newOpusChannel` を呼ぶテストで確認する (`opusCh` の close は `optionSilentPacket` などが先に閉じる場合があるため、終了の判定には使わない)。
- `receiveFirstAudioData` で止まっている段階は、この issue の対象外とする。この段階で `Handle` が戻るのは、`opus2ogg` が `opus{Err: ...}` を受けて `oggWriter` を閉じる経路と、`ctx` の cancel による経路の両方があるため、通知の経路が効いたかを区別できない。
- `make test` が通る。
