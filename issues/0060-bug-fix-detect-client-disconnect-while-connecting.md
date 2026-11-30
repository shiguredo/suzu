# 外部サービスへの接続待ちの間、クライアントの切断を検出できない

- Created: 2026-11-30
- Completed: {YYYY-MM-DD}
- Branch: feature/fix-detect-client-disconnect-while-connecting
- Polished: {YYYY-MM-DD}

## 目的

Amazon Transcribe や Speech-to-Text への接続処理を待っている間にクライアントが切断しても、Suzu がその切断を検出できず、ハンドラーと goroutine が残り続ける状態を解消する。外部サービスが応答しない状況では、切断済みのセッションが積み上がる。

## 現状

`createSpeechHandler` は `ServiceHandler.Handle` を同じ goroutine で同期的に呼び、戻り値を待つ。クライアントの切断を検出するのは `readPacket` が `r.Body` を読む処理だが、これは `Handle` の中で初めて起動される。

そのため `Handle` が戻らない間は、次のどれも進まない。

- `readPacket` が起動されないため、クライアントの切断を検出できない
- クライアントの切断は `ctx` の cancel で伝わり、cancel するのは `createSpeechHandler` の `defer cancel()` だが、それに到達しない
- `opus2ogg` の goroutine も `ctx` が終わらない限り残る

issue 0058 の不具合 (AWS SDK がボディのダンプで停止し、`Start` が返らない) がまさにこの状態で、クライアントが切断してもハンドラーと goroutine がリークしていた。不具合自体は解消したが、外部サービスへの接続が応答しない場合には同じ状態が起こりうる。

接続待ちを打ち切る設定は現状ない。`aws_http_response_header_timeout_ms` はレスポンスヘッダーの受信待ちに効くが、`0` が既定で無効になっており、ストリーミングの接続が確立した後には効かない。

## 設計方針

クライアントの切断を、外部サービスへの接続待ちから切り離して検出する。具体的な方法は実装時に決めるが、`Handle` の戻りを待たずに、次のいずれかで切断を認識できるようにする。

- `readPacket` を `Handle` より先に起動し、`r.Body` の読み取りで切断を検出できるようにする
- `r.Context().Done()` を監視する goroutine を `createSpeechHandler` に置き、切断されたら `cancel` して `Handle` を打ち切る

`net/http` は、ハンドラーが戻るまで `Request.Context` をキャンセルしないため、この監視は自前で行う必要がある。

## 完了条件

外部サービスへの接続が応答しない状態でクライアントが切断したときに、`/speech` のハンドラーが戻り、goroutine が残らないこと。アクセスログの `POST` が出力されること。

## 解決方法

- `createSpeechHandler` でクライアントの切断を検出する経路を追加し、切断されたら `ctx` を cancel して接続待ちを打ち切る
- `opus2ogg` と `readPacket` が cancel で終了することを確認する
- 外部サービスへの接続が応答しない状況を再現するテストを追加する
