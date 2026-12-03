# 切断の検出のテストが Handle の戻らない前提に依存しており、CI で失敗する

- Created: 2026-12-03
- Completed: {YYYY-MM-DD}
- Branch: feature/fix-disconnect-test-handle-returned

## 目的

`handler_disconnect_test.go` の `TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting` が、「AWS の接続の応答待ちでは `Handle` が戻らない」という前提に依存しており、実行環境によっては失敗する状態を解消する。

CI (`ci` ワークフローの `make test`) で次の失敗が出た。

```
handler_disconnect_test.go:134: 接続の応答待ちで止まっている Handle が戻った (想定外)
--- FAIL: TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting (0.01s)
```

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

- この前提は、実行環境によっては成り立たない。
  - ローカルで実行したときは `Handle` が戻らなかったが、CI では戻った。
  - 止まっている段階が環境で変わると考えられるが、どの条件で戻るかは特定していない。
- `Handle` が `cancel()` で戻ることは、0060 の範囲外である ([0063-bug-fix-transcribe-body-pipe-blocks-handle.md](../0063-bug-fix-transcribe-body-pipe-blocks-handle.md) で扱う)。
- このテストの主目的は、切断を検出して `BODY-READ-FAILED` が記録されることの確認であり、`Handle` が戻ることの確認は目的に含まれない。

## 設計方針

- テストから「`Handle` が戻らない」という確認を削除する。`Handle` が戻っても戻らなくても通るようにする。
- 主目的の確認 (`BODY-READ-FAILED` が 1 件記録されること) は維持する。
- ハンドラーの goroutine が戻らないままテストが終わると、後続のテストのログに影響するため、後始末で戻りを一定時間だけ待ち、戻らなくてもテストを失敗させない。
  - 待ちは結果を使わず、`Handle` が戻ることの有無でテストを失敗させない。

## 完了条件

- `TestCreateSpeechHandlerDetectsBodyReadErrorWhileConnecting` が、`Handle` が戻っても戻らなくても通る。
- `BODY-READ-FAILED` が 1 件記録されることを確認する。
- `make test` が通る。
- CI (`ci` ワークフロー) が通る。

## 解決方法

未対応。
