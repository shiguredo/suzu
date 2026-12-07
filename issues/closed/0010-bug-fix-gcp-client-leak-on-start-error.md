# Speech-to-Text の開始に失敗した経路でクライアントを閉じていない

- Created: 2026-11-20
- Completed: 2026-12-07
- Branch: feature/fix-gcp-client-leak-on-start-error
- Polished: 2026-11-23

## 目的

Google Cloud Speech-to-Text の開始処理が失敗するたびに、gRPC の接続と goroutine が残り続けないようにする。

## 現状

- `speech_to_text.go` の `SpeechToText.Start` は、`speech.NewClient` でクライアントを作った後、次の 3 つの失敗の経路で `client.Close()` を呼ばずに return する。
  - `client.StreamingRecognize` の失敗
  - 設定 (`StreamingRequest`) の `stream.Send` の失敗
  - 最初の音声の `stream.Send` の失敗 (この経路は `stream.CloseSend()` だけを呼ぶ)
- クライアントを閉じるのは、成功時に起動する goroutine の defer だけである。
- gRPC の ClientConn は、リクエストの ctx が終了しても閉じられない。そのため GCP の障害時には、失敗したリクエストの数だけ接続と goroutine が残る。
- `max_retry` を設定していても、`handler.go` の `createSpeechHandler` は `SpeechToTextHandler.Handle` が返した `*SuzuError` の `IsRetry()` が真の場合だけリトライし、`Start` のエラーはこれに該当しない。そのため、リトライのたびに増えるのではなく、クライアントを作成した後にエラーを返す呼び出しごとに 1 つ残る。
- echo を使っていた頃から同じコードで、HTTP サーバーの実装とは関係ない。
- この 3 つの失敗経路をテストで再現できないことを確認した。
  - `GcpCredentialFile` が空、または壊れた認証情報の場合は、`speech.NewClient` で失敗するため対象の経路に入らない。
  - 正しい形式の鍵と、到達しない `token_uri` を用意しても、`speech.NewClient` と `Start` は成功する。
  - `StreamingRecognize` は接続を遅延して確立するため、`Start` の時点では失敗しない。エラーは `stream.Send` の後、実際の通信時に現れる。
  - そのため、この 3 つの経路はモックを作らない限りテストで再現できない。`AGENTS.md` の「モックやスタブは絶対に利用しないこと」に従い、モックは使わない。

## 設計方針

- `speech.NewClient` が成功した直後から、成功時にクライアントの所有権を引き渡すまでの間に、エラーで return する経路ではクライアントを閉じる。
- クライアントの所有権を引き渡した後は、これまでどおり引き渡し先の goroutine 側で閉じる。現在の実装では送信用の goroutine、0008 の変更後は `SpeechToTextHandler.Handle` の受信用の goroutine が引き渡し先になる。

## 完了条件

- `SpeechToText.Start` がエラーを返すすべての経路で、作成したクライアントが閉じられる。
  - 対象の経路は、`client.StreamingRecognize` の失敗、設定の `stream.Send` の失敗、最初の音声の `stream.Send` の失敗である。
  - この 3 つの経路をテストで再現できないため、コード上で次の 2 点を確認する。
    - `speech.NewClient` が成功した直後から、クライアントの所有権を goroutine に引き渡すまでのすべての return の経路で、クライアントが閉じられること。
    - 所有権を引き渡した後は、これまでどおり goroutine の defer でクライアントが閉じられ、二重に閉じないこと。
  - モックやスタブは使わない。

## 解決方法

- `speech_to_text.go` の `SpeechToText.Start` に、クライアントの所有権を表す `clientOwned` を追加した。
  - `speech.NewClient` が成功した直後に `defer` を登録し、`clientOwned` が false のまま return した場合に `client.Close()` を呼ぶ。
  - 設定と最初の音声の `stream.Send` が成功した後に `clientOwned = true` にして、クライアントの所有権を goroutine に引き渡す。
  - 引き渡した後は、goroutine の `defer client.Close()` が閉じるため、`defer` 側は何もしない。これにより、閉じる責任者が常に 1 人になり、成功時に goroutine が使っている接続を閉じてしまうことがない。
  - `defer` で一括して扱うため、将来 return の経路を追加しても、閉じ忘れが起きにくい。
  - `client.Close()` がエラーを返した場合は、`channel_id` と `connection_id` を付けて error レベルで記録する。
- 次の結果を確認した。
  - コード上で、`StreamingRecognize` の失敗、設定の `stream.Send` の失敗、最初の音声の `stream.Send` の失敗のいずれも、`clientOwned` が false のままで return し、`defer` がクライアントを閉じることを確認した。
  - 成功時は `clientOwned = true` になり、`defer` が何もせず、goroutine の `defer` が閉じることを確認した。
  - パッケージ全体の `go test -race` が通ることを確認した。
- 3 つの失敗経路はテストで再現できないため、完了条件をコード上の確認に改めた (前のコミット)。
  - `GcpCredentialFile` が空、または壊れた認証情報の場合は `speech.NewClient` で失敗する。
  - 正しい形式の鍵と到達しない `token_uri` でも、`speech.NewClient` と `Start` は成功する。
  - `StreamingRecognize` は接続を遅延して確立するため、`Start` の時点では失敗しない。
  - モックやスタブは `AGENTS.md` の方針に反するため使わない。
