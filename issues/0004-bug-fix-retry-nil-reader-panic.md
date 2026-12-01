# リトライ対象のエラーで外部サービスへの接続をリトライすると panic する

- Created: 2026-11-17
- Completed: 2026-12-01
- Branch: feature/fix-retry-nil-reader-panic
- Polished: 2026-12-01

## 目的

外部サービスへの接続がリトライ対象のエラー (現状では Amazon Transcribe の 429 だけ) で失敗し、`retry_interval_ms` の待機中に音声が届かずにタイマーが発火したときに、nil の `reader` への `Close` で panic しないようにする。panic すると、リトライが実行される前に 500 で終了する。

## 現状

- `handler.go` の `createSpeechHandler` は、`serviceHandler.Handle` がエラーを返したとき、そのエラーが `*SuzuError` で `IsRetry()` が真、かつ `s.config.MaxRetry > serviceHandler.GetRetryCount()` なら、`retry_interval_ms` だけ待ってからリトライする。
- リトライのタイマーが発火した `case <-retryTimer.C:` の分岐で `reader.Close()` を呼んでいる。この `reader` は `Handle` がエラーと一緒に返した値で、エラーのときは nil の `*io.PipeReader` になる。
  - たとえば `AmazonTranscribeV2Handler.Handle` は、`at.Start` が失敗すると `return nil, err` を返す。
- `(*io.PipeReader).Close` は内部で `r.pipe` を参照するため、nil に対して呼ぶと nil ポインタ参照で panic する。
- リトライ対象の `SuzuError` (`Retry: true`) を返すのは、現状のコードでは `AmazonTranscribeV2.Start` が `StartStreamTranscription` で HTTP ステータスコード 429 を受け取った場合だけ (`amazon_transcribe_v2.go` の `Retry: retry`)。`retry_targets` と `IsRetryTarget` は `reader.Read` の後の再接続判定にだけ使われ、`SuzuError.Retry` には影響しない。`SpeechToText.Start` の `SuzuError` は `Retry` を立てない。
- panic に到達する条件は、タイマーの発火だけではない。待機中に `opusCh` に音声が届くと、そのパケットを捨てて `goto retry` で待機をやり直す (`case _, ok := <-opusCh:` の `if ok { goto retry }`)。`opusCh` が閉じていた場合は `retry interrupted` を返して終了し、`reader.Close()` には到達しない。
  - したがって panic するのは、`retry_interval_ms` の間に音声が 1 パケットも届かず、タイマーだけが発火した場合に限られる。音声が届き続けて `opusCh` が閉じた場合は、リトライが 1 度も実行されずに `retry interrupted` で終了する。
- 現行のコードで実際に確認した結果は次のとおり。
  - `retry_interval_ms` を 0 にすると、タイマーが即時に発火し、`reader.Close()` で `runtime error: invalid memory address or nil pointer dereference` が起きる。
  - `retry_interval_ms` を 2〜20 ミリ秒にして最初の音声を 50 ミリ秒遅らせた場合も、同様に panic する。
  - `testdata/dump.jsonl` (3 バイトのパケット 9 個) をそのまま流し、`RetryIntervalMs` を 5〜300 ミリ秒にした場合は、待機中に音声が届いて `opusCh` が閉じるため、panic せずに `retry interrupted` で終了する。
- panic したあと、レスポンスヘッダーをまだ送っていなければ、`middleware.go` の `serveWithRecover` が recover して 500 を返す。前の試行でレスポンスヘッダーを送った後であれば、現状はステータスコード 200 のまま終了する (`0024-change-abort-response-on-panic-after-header-sent.md` が実装されると、レスポンスを中断する挙動に変わる)。
  - アクセスログの error と `PANIC-RECOVERED` のログに `runtime error: invalid memory address or nil pointer dereference` が出る。
- `max_retry` の既定値は 0 のため、既定の設定では発生しない。
- echo を使っていた頃から同じコードで、HTTP サーバーの実装とは関係なく発生する。ただし echo から net/http への移行 (`CHANGES.md` の `## develop`) で、panic したときのアクセスログの status と error の形式は変わっている。この issue に書いたログとステータスコードは、移行後の net/http の実装で確認した結果である。
- `test_handler_test.go` の `ConnectErrorTestHandler` は `Retry` を立てないため、この経路を通るテストはない。

### 再現手順

1. `max_retry = 1` と `retry_interval_ms = 0` を設定し、`-service aws` で起動する。
2. Amazon Transcribe が `StartStreamTranscription` に 429 を返す状況で、音声ストリーミングを開始する。
3. タイマーが発火し、panic する。

`retry_interval_ms` が 0 以外の場合も、タイマーが発火するまでに音声が 1 パケットも届かなければ同じように panic する。429 を発生させる手段は決まっておらず、実際の Amazon Transcribe のレート制限を使う必要がある。この issue では 429 を返すテスト用のサーバーを追加しないため、再現と確認は手動で行う。

## 設計方針

- 変更対象は `handler.go` の `createSpeechHandler` が返すハンドラーの、リトライのタイマーが発火した `case <-retryTimer.C:` の分岐にある `reader.Close()` 1 行だけとする。
- `reader.Close()` を削除する。`Handle` がエラーを返した場合、戻り値の `reader` は nil であり、`createSpeechHandler` はその reader に対して `defer reader.Close()` にも到達していない。閉じるリソースはない。
- 外部サービスとの接続に成功した後に切断されて再接続する分岐 (`ErrServerDisconnected` の分岐) の `reader.Close()` は、接続に成功した `reader` を閉じているため変えない。
- 修正後の挙動は次のとおりである。
  - タイマーが発火すると、`cancelServiceHandler()` を呼んで外側のループの先頭に戻り、`Handle` を再度呼ぶ。
  - この `serviceHandlerCtx` は既に cancel されているが、`AmazonTranscribeV2.Start` は `StartStreamTranscription` を呼ぶ前に `receiveFirstAudioData` で最初の音声を待つため、ctx がキャンセルされているかは `Start` の戻り値に直接は現れない。2 回目の試行がどう終わるかは、その時点の音声の有無と `StartStreamTranscription` の結果に依存し、この issue では変えない。
  - この修正で直るのは、panic せずに処理を終えられることまでである。「リトライした試行で結果をクライアントに送信できる」状態にするかどうかは、この issue では扱わない。
- 次の問題は、この issue では扱わない。いずれも別 issue とする。
  - 試行間で `serviceHandlerCtx` を共有して cancel しているため、1 回目の `Handle` が失敗したあとも 2 回目の試行の ctx が cancel されたままになる問題。`cancelServiceHandler` の呼び出しと `serviceHandlerCtx` の生成位置の見直しが必要になる。
  - `Handle` がエラーを返したときに、`opus2ogg` が開いた `io.Pipe` と Ogg ファイルを閉じない問題 (`issues/0012-bug-fix-ogg-file-truncated-on-reconnect.md` の扱う Ogg ファイルの開き直しと近い)。
- この修正の確認に、決めたエラーを返すテスト専用のサービスハンドラーは追加しない。`Handle` が固定の `SuzuError` を返すだけの実装はスタブであり、`AGENTS.md` の「モックやスタブは絶対に利用しないこと」に反する。既存の `ConnectErrorTestHandler` の `Retry` を立てて、この経路のテストに流用もしない。429 を返すテスト用のサーバーも追加しない。
  - このため、リトライ分岐で panic しないことをテストで機械的に確認する手段は、この issue では作らない。確認は再現手順の手動の実行と、削除した行がリトライの分岐の `reader.Close()` の 1 行だけであることのレビューで行う。
- `issues/0012-bug-fix-ogg-file-truncated-on-reconnect.md` は「現状は `SuzuError` の経路で `reader.Close()` により panic する (0004 で修正予定)」を前提にしている。この issue を先に完了させる。
- `issues/0036-test-remove-connect-error-stub.md` が `ConnectErrorTestHandler` を削除したあとは、この issue 本文の `ConnectErrorTestHandler` への参照を同期する必要がある。

## 完了条件

- `handler.go` のリトライのタイマーが発火した分岐から `reader.Close()` が削除されている。その他の `reader.Close()` は残っている。
- `make test` が通る。
- 再現手順 (`max_retry = 1`、`retry_interval_ms = 0`、Amazon Transcribe が 429) で、panic せずに処理が終わることを手動で確認する。この確認はテストでは行わない。
- 決めたエラーを返すテスト専用のサービスハンドラーと、429 を返すテスト用のサーバーを追加していない。

## 解決方法

- `handler.go` のリトライのタイマーが発火した `case <-retryTimer.C:` の分岐から `reader.Close()` を削除した。削除した理由と、もう一方の `reader.Close()` を残す理由をコメントに残した。
- `Handle` がエラーを返す場合、戻り値の `reader` は nil のため、閉じるリソースはない。
  - `AmazonTranscribeV2Handler.Handle` と `SpeechToTextHandler.Handle` は、`opus2ogg` の失敗も `Start` の失敗もすべて `return nil, err` を返す。
  - `TestHandler.Handle` と `PacketDumpHandler.Handle` は、成功した場合だけ `reader` を返す。
  - そのため、リトライ分岐に到達する時点で `reader` が実体を持つことはない。
- 次の `reader.Close()` は変えていない。
  - `defer reader.Close()` は、接続に成功した reader を閉じる。
  - `ErrServerDisconnected` の分岐は、接続に成功した reader を閉じて再接続する。
- テストは追加していない。issue の設計方針どおり、テスト専用のサービスハンドラーと 429 を返すテスト用のサーバーは追加していない。確認は次の手動の再現と、削除した行がリトライの分岐の 1 行だけであることのレビューで行った。
- 一時的なテストで、修正前後の挙動を確認した。テストは確認後に削除し、リポジトリには残していない。
  - 修正前は、429 を 1 回返すハンドラーと `retry_interval_ms = 0` で、`runtime error: invalid memory address or nil pointer dereference` の panic が起きた。
  - 修正後は同じ条件で panic せず、ステータスコード 200 で終わった。
- `make test` (`go test -v --race`)、`go vet`、`gofmt`、`staticcheck` は問題なし。
- リトライした試行で結果をクライアントに送信できない問題 (試行間で `serviceHandlerCtx` を共有して cancel している) は、この issue では扱わない。
