# 外部サービスへの接続待ちの間、クライアントの切断を検出できない

- Created: 2026-11-30
- Completed: 2026-12-02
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

`Handle` の戻りを待たずにクライアントの切断を検出し、検出した原因を確定させたうえで `ctx` を cancel して `Handle` を打ち切る。

完了条件の「切断」は、リクエストの `r.Body` の `Read` がエラーを返すことと定義する。`r.Body` の `Read` は `readPacket` の goroutine だけが呼び、読み取りのデータも 1 箇所で受け取るため、データを取りこぼさない。

### 検出の対象

- 切断の検出は、外部サービスへ音声を送る `aws` と `gcp` のサービスだけを対象とする。
- `dump` は受信した音声をダンプして同じ内容を結果として返すサービスであり、クライアントが音声の送信を終えてボディが終わるのが正常な終わり方である。切断として打ち切ると、結果を返せなくなるため対象外とする。
- `test` も、音声を結果として返すだけで、ボディの終わりが正常な終わり方であるため対象外とする。
- 対象外のサービスでは、読み取りのエラーはこれまでどおり `opus{Err: ...}` として `Handle` に伝わり、`Handle` の戻り値として扱われる。

### 切断の通知

- `newOpusChannel` は、`opusCh` に加えて、リクエストのボディの `Read` のエラーを通知する `*bodyReadEvent` を返す。`Payload` は伝えない。
- 通知するのは、`readPacket` が `r.Body` の `Read` で受け取ったエラーだけとする。
  - `optionReadPacketWithHeader` が返す `PAYLOAD-TOO-LARGE` など、`r.Body` の読み取り以外で生じた `Err` は通知しない。これらは切断ではないため、通知すると `Handle` を切断以外の理由で打ち切ってしまう。
  - 通知先はオプション関数の連鎖の外側で `readPacket` から返し、`packetReaderOption` のシグネチャは変えない。
- 通知は channel ではなく、1 回だけ書き込める `*bodyReadEvent` とする。
  - `opusCh` の読み手は、オプション関数の連鎖や `Handle` の都合で止まることがある。送信型の channel では、読み手がいないまま送信側が止まるか、`ctx` の終了を待って送信を諦めることになり、どちらも切断を検出できない状態を生む。
  - `*bodyReadEvent` は 1 回だけ書き込めるため、読み手がいなくても `readPacket` の goroutine は止まらない。通知は読み手が受け取るまで保持される。
  - 通知を記録した後も、これまでどおり `opus{Err: ...}` を `opusCh` に送る。`Handle` が読む `oggReader` までにエラーが伝わる既存の挙動は変えない。
- `readPacket` の goroutine は、`ctx` の終了で終了する。通知は値として保持するため、読み手がいないまま終了しても `readPacket` は止まらない。

### 検出結果の確定と `Handle` の打ち切り

- `createSpeechHandler` は、通知の読み手を 1 つの goroutine として起動する。
- 読み手は、通知を受け取ったら次の順に処理する。
  1. 検出した原因を切断の状態として確定させる。
  2. 確定したことを記録する (info レベルのログ `BODY-READ-FAILED`)。
  3. `cancel()` を呼ぶ。
- 原因の確定を `cancel()` より先に行うことで、`Handle` が `context.Canceled` を返した時点では、必ず切断の原因が確定している状態にする。これにより、実行順による結果のぶれをなくす。
- 読み手は `r.Body` の `Close` を呼ばず、閉じるのは `readPacket` が起動した `closeOnDone` に任せる。`Close` を二重にしない。
- 読み手は、`ctx` の終了時にも終了する。通知が来ていないまま `ctx` が終わった場合は、切断ではないため原因を確定させない。
- 通知と `ctx` の終了が同時に起きうる。その場合は、通知が来ていれば切断として確定させる。通知が来ていなければ `ctx` の終了として扱う。
- `io.EOF` は切断として確定させない。`io.EOF` はクライアントが音声の送信を終えたこと (ボディの終わり) であり、切断ではない。
  - この場合、通知の読み手は確定も `cancel()` も行わずに終了する。`Handle` の戻り値はこれまでどおり `createSpeechHandler` で分類し、`errors.Is(err, io.EOF)` の分岐で 200 で終わる。
  - リリース版 (`2026.2.4`) でも、`Handle` が `io.EOF` を返した場合は 200 で終わる。切断として打ち切ると、音声を送らずにボディを終えた接続の結果が実行順でぶれるため、リリース版の挙動に合わせる。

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

- 切断の原因が確定している場合、`createSpeechHandler` は `Handle` が返したエラーではなく、確定した原因でエラーを分類する。
- 理由は 2 つある。
  - 切断で `cancel()` すると、`Handle` が返すエラーはキャンセル由来 (`context.Canceled`、またはキャンセルを含む `StartStreamTranscription` のエラー) に変わり、クライアントへの応答のステータスが実行順でぶれる。
  - 切断が原因なのに 500 を返すと、監視の 5xx 率が上がるため、切断を失敗として数えない扱いを 1 か所で決める必要がある。
- 分類の扱いは次のとおりとする。
  - 切断による終了は、クライアントがすでに接続を切っているため、応答を返す先がない。`Handle` の戻り値のエラー (キャンセル、`SuzuError`) は使わず、切断として終了する。
  - 既存の `errors.Is(err, context.Canceled)` の分岐と同じく `http.StatusOK` で終了し、エラーを返さない (アクセスログに 5xx を残さない)。
  - 確定した原因は `BODY-READ-FAILED` のログで残す。アクセスログの error にも切断の原因を残す。
- リトライや `SuzuError` のステータスの扱いは、切断の原因が確定している場合には適用しない。切断後は外部サービスへ再び接続しても送るクライアントがいないためである。
- `context.Canceled` を含まないエラーの分類 (`SuzuError` / `SuzuConfError` の `Unwrap`) は `issues/0019-bug-fix-aws-errors-classified-as-conf-error.md` の範囲とする。この issue では、切断が確定していない場合の分類を変えない。

### 変更対象

- `handler.go` の `readPacket`、`newOpusChannel`、`createSpeechHandler` が返すハンドラー。
- `newOpusChannel` の戻り値の変更に伴う呼び出し側。
  - `newOpusChannel` は `opusCh chan opus` の型を変えず、戻り値を増やすだけとする。そのため `serviceHandlerInterface` の `Handle` のシグネチャと 4 つの実装は変えない。`opus2ogg` も、受け取る `opusCh` と `opus` は現状と同じため変えない。
  - `handler_test.go` で `newOpusChannel` を呼ぶ箇所 (`TestOpusPacketReader` と `TestOggFileWriting` など) は、新しい戻り値に合わせて更新する。
  - `options.go` の `packetReaderOption` のシグネチャは変えない。通知先はオプション関数に渡さず、`readPacket` が直接記録する。
- `createSpeechHandler` のリトライ待ち (`case _, ok := <-opusCh:`) は `opusCh` を読んでいる。この経路は、リトライ待ちの間にクライアントの音声が来たかを判定するためのものであり、`opus2ogg` と同じ `opusCh` を読む。この issue では変更しない。通知を追加しても、この経路の意味は変わらない。
- `amazon_transcribe_v2.go` は変更しない。`StartStreamTranscription` の待ち合わせの循環は SDK と `net/http` の構造に由来し、`handler.go` の通知と `cancel()` では解けないためである。詳細は「AWS の接続の応答待ちについて」に書く。
- `issues/0022-bug-fix-request-body-read-after-handler-return.md` は同じ関数の戻り値を変える。この issue を先に実装し、0022 はその戻り値に終了待ちを追加する形にする。
- `issues/0012-bug-fix-ogg-file-truncated-on-reconnect.md` は、この issue の変更後の `createSpeechHandler` に対して実装する。0012 は、この issue を先に完了させる前提にしている。
- `issues/0019-bug-fix-aws-errors-classified-as-conf-error.md` の `SuzuError` / `SuzuConfError` の `Unwrap` の追加は、この issue では扱わない。

## 完了条件

- 切断を検出すると、切断の原因が確定し、`ctx` が cancel され、`Handle` を打ち切る。
  - 切断は、リクエストのボディの読み取りのエラーとして検出する。
  - 検出の対象は `aws` と `gcp` だけとする。`dump` と `test` は対象外とする。
  - 原因の確定を `cancel()` より先に行うことで、`Handle` がキャンセル由来のエラーを返しても、ハンドラーの応答とアクセスログが実行順に依存しないことを確認する。
  - `Handle` が `cancel()` で戻るサービスでは、ハンドラーが return することも確認する。AWS の接続の応答待ちでは `Handle` が戻らないため、戻ることは完了条件にしない。
- 次のテストがある。
  - `newOpusChannel` に、1 つ以上読み取った後で `Close` されるまで `Read` がブロックし、`Close` されたら `errors.Is(err, io.ErrClosedPipe)` が成り立つエラーを返す `io.ReadCloser` を `r.Body` として渡す。
    - この `io.ReadCloser` は、サービスハンドラーを置き換えるものではなく、`r.Body` のブロックを再現するための最小の部品である。`AGENTS.md` の「モックやスタブは絶対に利用しないこと」と、`issues/0036-test-remove-connect-error-stub.md` が削除するサービスハンドラーのスタブには当たらない。
    - 返した `opusCh` を読まない状態にしても、通知が記録され、`readPacket` の goroutine が送信で止まらないことを確認する。
  - `createSpeechHandler` が返すハンドラーを `http.NewServeMux` に `POST /speech` として登録し、`newMainHandler(mux, true)` を通して実行する。
    - 検出の対象になるサービス (`aws` / `gcp`) を使う。応答を返さないローカルの宛先に `AWS_ENDPOINT_URL_TRANSCRIBE_STREAMING` を向け、`Handle` が接続の応答待ちで戻らない状態を作る。
    - リクエストには、音声を返した後で `Read` がブロックする `io.Reader` を `Body` に設定する。`io.ReadCloser` の `Close` を実装すると、`net/http` がボディを閉じたときに `Read` がエラーにならないため、切断はテストから専用のメソッドで起こす。
    - ハンドラーを別の goroutine で実行し、応答待ちに入ったことをログ (`Starting Amazon Transcribe stream`) で確認してから `Body` の `Read` をエラーにする。
    - 検出から一定時間内に `BODY-READ-FAILED` が記録されることを確認する。
    - アクセスログは、`main_test.go` の `captureLog` と `logEntries` と `findLogs` で確認する。`zlog` の出力先を直接差し替えない (`main_test.go` の `TestMain` のコメントにあるとおり、データ競合になる)。
    - AWS の接続の応答待ちでは、`cancel()` しても `Handle` が戻らない (「AWS の接続の応答待ちについて」)。このテストは `Handle` が戻ることを待たない。
  - 検出の対象外のサービス (`dump` / `test`) では、リクエストのボディの終わりが正常な終わり方として扱われ、切断として打ち切られないことを確認する。`POST /dump` が結果を返すことを、既存の `TestServer` で確認できている状態を保つ。
  - `opus2ogg` を直接呼び、`ctx` の終了で goroutine が終了することを確認する。このテストは `opus2ogg` の戻り値の `oggReader` を持っているため、それを読み続ける goroutine を置ける (既存の `TestOggFileWriting` の `success` と同じ形)。ハンドラーのテストとは別のテストである。`opusCh` に 1 つ `opus` を送ってから `ctx` を cancel し、`oggReader` の読み取りが終わることを確認する。
- `receiveFirstAudioData` で止まっている段階は、この issue の対象外とする。この段階で `Handle` が戻るのは、`opus2ogg` が `opus{Err: ...}` を受けて `oggWriter` を閉じる経路と、`ctx` の cancel による経路の両方があるため、通知の経路が効いたかを区別できない。
- `make test` が通る。

## AWS の接続の応答待ちについて

`client.StartStreamTranscription` が応答を待っている間に `ctx` を cancel しても、この呼び出しは戻らない。以下は aws-sdk-go-v2 v1.48.0 / smithy-go v1.28.9 と Go 1.27 の `net/http` で確認した挙動である。

- `StartStreamTranscription` はリクエストボディを `io.Pipe` にしてから HTTP を送る。イベントの `SerializeEventMessage` は応答の後に始まるため、応答前はパイプへ書く側がいない。
- `net/http` の `persistConn.writeLoop` は、リクエストボディのコピーの中で `PipeReader.Read` に止まる。この `Read` は接続を閉じても解けない。
- `persistConn.roundTrip` は `ctx` の終了で `cancelRequest` を呼び、接続と `closech` を閉じる。次の周回で閉じた `closech` を取り、`mapRoundTripError` に入る。
- `mapRoundTripError` は無条件に `<-pc.writeLoopDone` を待つ。`writeLoop` は `Read` から戻らないため、ここで止まる。
- smithy-go の `InitializeStreamWriter.HandleFinalize` は、`next.HandleFinalize` が戻って `err != nil` のときだけパイプの両端を閉じる。その `next` が `roundTrip` であるため、`roundTrip` の戻りを待つ側とパイプが閉じるのを待つ側で循環する。

したがって、この状態でハンドラーを return させるには、Go 標準の `http.Transport` では止められない `writeLoop` を解く手段が要る。この issue の範囲外とし、次のどちらかを別途判断する。

- 応答ヘッダーの読み込みのタイムアウト (`aws_http_response_header_timeout_ms`) の既定値を見直し、接続の応答待ちに上限を設ける。
- `StartStreamTranscription` に渡す HTTP クライアントを自前のものにして、`ctx` の終了時にリクエストボディのパイプを閉じる。
- 次の 3 つのテストがある。
  - `newOpusChannel` に、1 つ以上読み取った後で `Close` されるまで `Read` がブロックし、`Close` されたら `errors.Is(err, io.ErrClosedPipe)` が成り立つエラーを返す `io.ReadCloser` を `r.Body` として渡す。
    - この `io.ReadCloser` は、サービスハンドラーを置き換えるものではなく、`r.Body` のブロックを再現するための最小の部品である。`AGENTS.md` の「モックやスタブは絶対に利用しないこと」と、`issues/0036-test-remove-connect-error-stub.md` が削除するサービスハンドラーのスタブには当たらない。
    - 返した `opusCh` を読まない状態にしても、通知用の channel に `Err` が届き、`readPacket` の goroutine が送信で止まらないことを確認する。
  - `createSpeechHandler` が返すハンドラーを `http.NewServeMux` に `POST /speech` として登録し、`newMainHandler(mux, true)` を通して実行する。
    - `test` サービスで作ったサーバー (`NewServer(&config, "test")`) を使う。
    - リクエストには、音声を 1 つ返した後で `Read` がブロックする `io.Reader` を `Body` に設定する。`io.ReadCloser` の `Close` を実装すると、`net/http` がボディを閉じたときに `Read` がエラーにならないため、切断はテストから専用のメソッドで起こす。
    - ハンドラーを別の goroutine で実行する。`TestHandler.Handle` が音声の到着を待って戻らないことを確認してから、`Body` の `Read` をエラーにする。
    - ハンドラーが return することを、タイムアウト付きで確認する。
    - アクセスログは、`main_test.go` の `captureLog` と `logEntries` と `findLogs` で `POST` の行を確認する。`zlog` の出力先を直接差し替えない (`main_test.go` の `TestMain` のコメントにあるとおり、データ競合になる)。
  - `opus2ogg` を直接呼び、`ctx` の終了で goroutine が終了することを確認する。このテストは `opus2ogg` の戻り値の `oggReader` を持っているため、それを読み続ける goroutine を置ける (既存の `TestOggFileWriting` の `success` と同じ形)。ハンドラーのテストとは別のテストである。`opusCh` に 1 つ `opus` を送ってから `ctx` を cancel し、`oggReader` の読み取りが終わることを確認する。
- `receiveFirstAudioData` で止まっている段階は、この issue の対象外とする。この段階で `Handle` が戻るのは、`opus2ogg` が `opus{Err: ...}` を受けて `oggWriter` を閉じる経路と、`ctx` の cancel による経路の両方があるため、通知の経路が効いたかを区別できない。
- `make test` が通る。

## 解決方法

- `handler.go` の `readPacket` は、リクエストのボディの `Read` のエラーを 1 回だけ書き込める `*bodyReadEvent` に通知する。読み手がいなくても送信で止まらないため、`opusCh` の読み手の有無に影響されない。
  - 通知した後も、これまでどおり `opus{Err: ...}` を `opusCh` に送る。`Handle` が読む `oggReader` までにエラーが伝わる既存の挙動は変えない。
- `handler.go` の `newOpusChannel` は、`opusCh` に加えて `*bodyReadEvent` を返す。`packetReaderOption` のシグネチャは変えない。
- `handler.go` の `createSpeechHandler` は、`isDisconnectDetectTarget` が真のサービス (`aws` / `gcp`) で通知の読み手を起動する。
  - 通知を受け取ったら、`disconnect` に原因を確定し、`BODY-READ-FAILED` を記録してから `cancel()` を呼ぶ。確定を `cancel()` より先に行うことで、`Handle` がキャンセル由来のエラーを返しても結果がぶれない。
  - `io.EOF` は切断ではないため確定せず、`cancel()` も呼ばない。この場合は `Handle` の戻り値をこれまでどおり分類する。
  - `Handle` の戻り値を見る前に `disconnect` の確定を確認し、確定していれば切断として `http.StatusOK` で終了する。`Handle` のリトライと `SuzuError` のステータスは適用しない。
- `dump` と `test` は、受信した音声を結果として返すサービスであり、ボディの終わりが正常な終わり方であるため対象外とする。
- テストは次のとおり追加した (`handler_disconnect_test.go`、`handler_test.go`)。
  - `TestNewOpusChannelReadErrorNotifies`: `opusCh` を読まなくても通知が届くことを確認する。
  - `TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting`: `aws` の接続の応答待ちの間にボディをエラーにすると `BODY-READ-FAILED` が記録されることを確認する。
  - `TestCreateSpeechHandlerIgnoresBodyErrorForNonTargetService`: `dump` と `test` では打ち切らないことを確認する。
  - `TestCreateSpeechHandlerTreatsEOFAsNormalEnd`: 音声を送らずにボディを終えた場合に 200 で終わることを確認する。
  - `TestOpus2OggContextCancelEndsGoroutine`: `opus2ogg` の ctx の終了で goroutine が終了することを確認する。
- AWS の接続の応答待ちで `cancel()` しても `Handle` が戻らない問題は、この issue の範囲外とし、`issues/0063-bug-fix-transcribe-body-pipe-blocks-handle.md` で扱う。
- 接続の応答ヘッダーの待ちに上限がない問題は、`issues/0062-add-aws-response-header-timeout-default.md` で扱う。
- ステータスコードに 0 が入る問題は、`issues/0061-bug-fix-status-code-zero-response.md` で扱う。
