# 切断の検出の対象外サービスのテストが、全体の繰り返し実行でタイムアウトすることがある

- Created: 2026-12-04
- Completed: {YYYY-MM-DD}
- Branch: feature/fix-dump-body-error-test-timeout

## 目的

`handler_disconnect_test.go` の `TestCreateSpeechHandlerIgnoresBodyErrorForNonTargetService` の `dump` のサブテストが、テストの実行の組み合わせによってタイムアウトすることがある状態を解消する。

## 現状

- `issues/closed/0064-bug-fix-disconnect-test-handle-returned.md` の作業中に、次の実行で失敗を観測した。

  ```
  --- FAIL: TestCreateSpeechHandlerIgnoresBodyErrorForNonTargetService (10.00s)
      --- FAIL: TestCreateSpeechHandlerIgnoresBodyErrorForNonTargetService/dump (10.00s)
  ```

  - 実行: `go test -race -count=30 .` (パッケージ全体を 30 回繰り返し、2026-12-03 に開発機で実行)
  - 失敗のメッセージは `10 * time.Second` のタイムアウトで、テスト内の次の 2 箇所のいずれかである。

    ```go
    select {
    case <-body.readDone:
    case <-time.After(10 * time.Second):
        t.Fatal("リクエストのボディの音声が読まれなかった")
    }
    ```

    ```go
    select {
    case <-handlerDone:
    case <-time.After(10 * time.Second):
        t.Fatal("ボディの読み取りがエラーになったあとも、ハンドラーが戻らなかった")
    }
    ```

- どのタイムアウトで失敗したかは、実行時にメッセージを記録していなかったため特定できていない。
- 観測後の再現確認では、次のどれでも失敗しなかった。
  - `go test -race -count=30 -run TestCreateSpeechHandlerIgnoresBodyErrorForNonTargetService` を 3 回
  - `go test -race -count=10 .` (パッケージ全体) を 2 回
- `test` のサブテストでは、同じ観測で失敗していない。
- `dump` のハンドラーである `PacketDumpHandler.Handle` は、ダンプファイルを開き、`opusChannelToIOReadCloser` で作った読み取り元から音声を読んで、`io.MultiWriter` でダンプファイルとクライアントへのパイプへ書く。
  - `Config.DumpFile` が空だと `os.OpenFile` が失敗し、`w.CloseWithError(err)` を呼んで終わる。
  - テストの `Config` は `ListenAddr` と `DisableSilentPacket` だけを設定しているため、`DumpFile` は空になる。
- テストは `handlerDone` が閉じるまで 10 秒待つため、ハンドラーの goroutine が戻らないとタイムアウトする。

## 設計方針

- まず、どのタイムアウトで失敗しているかを特定する。
  - テストで両方の待ちに別々のメッセージを付け、失敗時にどちらで止まったかをログから分かるようにする。
  - `go test -race -count=50 .` など、失敗の起きる条件 (実行の繰り返し、並び順、CPU の数) を広げて再現を試す。
  - `issues/closed/0064-bug-fix-disconnect-test-handle-returned.md` の再現条件が `GOMAXPROCS=1` だったことから、`GOMAXPROCS` を絞った実行も試す。
- 特定できたら、テストの待ち方かハンドラーの後始末を修正する。
  - テストの前提 (ハンドラーが戻る) が環境で変わらないよう、固定時間の待ちに依存しない確認方法にする。
  - ハンドラーが戻らないことが正常な場合があるなら、その扱いを決める。
- テストの目的 (対象外のサービスでは切断として記録しないこと) は変えない。

## 完了条件

- 失敗したタイムアウトが特定され、issue に記録されている。
- 特定した原因が解消され、`go test -race -count=50 .` が通る。
- テストの目的 (対象外のサービスで `BODY-READ-FAILED` が記録されないこと) を引き続き確認している。
- `make test` が通る。

## 解決方法

未対応。
