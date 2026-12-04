# 切断の検出のテストが Handle の戻らない前提に依存しており、CI で失敗する

- Created: 2026-12-03
- Completed: 2026-12-04
- Branch: feature/fix-disconnect-test-handle-returned
- Polished: 2026-12-03

## 目的

`handler_disconnect_test.go` の `TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting` が、「AWS の接続の応答待ちでは `Handle` が戻らない」という前提に依存しており、実行のたびに結果が変わりうる状態を解消する。

CI (`ci` ワークフローの `make test`) で次の失敗が出た。

```
handler_disconnect_test.go:134: 接続の応答待ちで止まっている Handle が戻った (想定外)
--- FAIL: TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting (0.01s)
```

- 実行: [actions/runs/47010002518](https://github.com/shiguredo/suzu/actions/runs/47010002518) の attempt 1 (2026-12-03 01:15 UTC、ブランチ `feature/fix-aws-result-nil-pointer-dereference`、`conclusion: failure`)。
- 同じ run は attempt 2 で成功しており、同じコミットで結果が変わる。ローカルでも、`-count` を付けて繰り返すと同一マシン内で成功と失敗が入れ替わる。
- したがって、原因は実行環境の違いではなく、実行のたびに結果が変わるレースコンディションである。

## 現状

- `issues/closed/0060-bug-fix-detect-client-disconnect-while-connecting.md` で、切断の検出を実装した。
- そのテストは、応答を返さないローカルの宛先に `AWS_ENDPOINT_URL_TRANSCRIBE_STREAMING` を向け、`BODY-READ-FAILED` が記録されることを確認する。
- テストの末尾で、次の確認をしている。

  ```go
  // AWS の接続の応答待ちでは Handle が戻らないため、ハンドラーがまだ戻っていないことを確認する
  select {
  case <-handlerDone:
      t.Fatal("接続の応答待ちで止まっている Handle が戻った (想定外)")
  case <-time.After(500 * time.Millisecond):
  }
  ```

- この前提は成り立たない。`Handle` が戻る場合と戻らない場合があり、同じコミットでも実行のたびに結果が変わる。
  - 再現条件は、論理プロセッサが 1 つの環境 (`GOMAXPROCS=1`) である。開発機 (既定の `GOMAXPROCS`) では 150 回実行しても失敗しなかったが、`GOMAXPROCS=1` では 20 回中 3 〜 6 回失敗した。`GOMAXPROCS=2` では 30 回とも失敗しなかった。
  - CI のランナーは CPU が少ないため、`GOMAXPROCS=1` に近い状態になり、同じ失敗が起きたと考えられる。
  - `Handle` が戻るのは、`AmazonTranscribeV2.Start` の `client.StartStreamTranscription` が `ctx` の終了後に戻る場合である。
  - 戻らないのは、`StartStreamTranscription` がリクエストボディのパイプの待ち合わせで止まる場合である (`issues/0063-bug-fix-transcribe-body-pipe-blocks-handle.md` を参照)。
  - `GOMAXPROCS=1` では、`cancel()` を呼ぶ側の goroutine が動く前に、テストの goroutine が `handlerDone` を観測できる。これが、戻る場合と戻らない場合の差を生む要因と考えられるが、SDK と `net/http` の内部のどこで差が付くかは特定していない。
- `StartStreamTranscription` が `cancel()` で戻らない問題自体はこの issue で扱わない (0063 で扱う)。
- このテストの主目的は、切断を検出して `BODY-READ-FAILED` が記録されることの確認であり、`Handle` が戻ることの確認は目的に含まれない。

## 設計方針

- テストから「`Handle` が戻らない」という確認 (テスト末尾の `select` で `handlerDone` を監視する箇所) を削除する。
  - 削除するのは「戻ったら失敗する」という分岐だけとする。`handlerDone` は `ServeHTTP` を起動する goroutine の終了を受け取るために残すか、不要なら変数ごと削除する。未使用の変数を残さない。
- 主目的の確認 (`BODY-READ-FAILED` が 1 件記録されること) は維持する。この確認がこのテストの検証内容であり、退行の検出に必要な部分である。
  - 確認は、ボディの読み取りをエラーにした後、`BODY-READ-FAILED` が `captureLog` のバッファに現れるまで、タイムアウト付きで待ってから行う (既存の `waitForLogEntryFrom` と同じ形)。
  - `Handle` が戻るかどうかに関わらず、このログは `cancel()` を呼ぶ側の goroutine が記録するため、待てば必ず現れる。`Handle` の戻りを待ってから確認する必要はない。
  - タイムアウトした場合は、`logs.String()` を含めて失敗させる。記録が現れないことは検出の退行なので、失敗として扱う。
  - 確認するのは `BODY-READ-FAILED` が 1 件あることだけとする。`Handle` が戻った後のアクセスログやステータスコードは、実行のたびに変わりうるため、このテストでは検証しない。
- 「`Handle` が戻ること」の確認は、この issue で削除したうえで、`issues/0063-bug-fix-transcribe-body-pipe-blocks-handle.md` の完了条件に移す。
  - 0063 の完了条件に「`createSpeechHandler` が返すハンドラーも、切断の検出後に戻ることを確認する」があるため、そこで行う。
- ハンドラーの goroutine の後始末のために、固定時間の待ちを追加しない。
  - `t.Cleanup` は後から登録したものが先に実行されるため、テスト末尾で追加した待ちは `captureLog` の出力先の交換を戻した後に実行される。待っても、後続のテストのログへの影響は減らない。
  - `StartStreamTranscription` が戻らない間は、待ちはタイムアウトを消費するだけであり、何も確認しない待ちになる (`shiguredo-test` の「無駄なテストを追加しないこと」)。
  - テストの後始末は、既存の `t.Cleanup(body.CloseBody)` でリクエストのボディを閉じるところまでとする。

## 完了条件

- `TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting` が、`Handle` が戻っても戻らなくても通る。
- `BODY-READ-FAILED` が 1 件記録されることを、引き続き確認する。
- 修正の前後で、`GOMAXPROCS=1 go test -race -count=20 -run TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting` の結果が変わることを確認する。
  - 修正前: 失敗が再現すること (20 回中 1 回以上)。
  - 修正後: 20 回とも失敗しないこと。
- `make test` が通る。
- push 後の CI (`ci` ワークフロー) が通る。

## 解決方法

- `handler_disconnect_test.go` の `TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting` から、「`Handle` が戻らない」ことを確認する `select` を削除した。
  - 削除したのは、`handlerDone` を監視して `t.Fatal("接続の応答待ちで止まっている Handle が戻った (想定外)")` を出す分岐である。
  - `handlerDone` の channel と、それを閉じる `defer` も削除し、`ServeHTTP` をそのまま goroutine で起動するようにした。
- テストの関数コメントを、接続の応答待ちでは `Handle` が戻る場合と戻らない場合があり、戻るかどうかは実行のたびに変わるため確認しない、という内容に書き換えた。
  - `Handle` が戻ることの確認は `issues/0063-bug-fix-transcribe-body-pipe-blocks-handle.md` の完了条件で行うことを明記した。
- 主目的の確認 (`BODY-READ-FAILED` が 1 件記録されること) は変更していない。
  - 切断を検出した側が `logBodyReadError` で記録してから `cancel()` するため、`Handle` が戻るかどうかに依らず、待てば記録される。
  - タイムアウトした場合は `logs.String()` を含めて失敗させるため、検出の退行は引き続き検出できる。
- issue に再現手順を追記した。
  - 既定の `GOMAXPROCS` では 150 回実行しても失敗せず、`GOMAXPROCS=1` では 20 回中 3 〜 6 回失敗することを確認した。
  - `GOMAXPROCS=2` では 30 回とも失敗しなかった。
- 修正の前後で、`GOMAXPROCS=1 go test -race -count=20 -run TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting` を実行して比較した。
  - 修正前: 20 回中 4 回失敗した。
  - 修正後: 20 回とも失敗しなかった。
- パッケージ全体の `go test -race` は通過した。
- push 後の CI (`ci` ワークフロー) は通過した。修正前のコミット (`4adf9f5`) の CI では、このテストが同じ 0.01s で失敗していた。
