# Amazon Transcribe の接続の応答待ちで ctx を終了しても Handle が戻らなくなる

- Created: 2026-12-02
- Completed: {YYYY-MM-DD}
- Branch: feature/fix-transcribe-body-pipe-blocks-handle

## 目的

Amazon Transcribe への接続の応答待ちで、`ctx` を終了しても `AmazonTranscribeV2.Start` (`Handle`) が戻らない状態を解消する。

`issues/0060-bug-fix-detect-client-disconnect-while-connecting.md` では、クライアントの切断を検出して `cancel()` するところまでを実装した。しかし、AWS の接続の応答待ちで止まっている場合は、`cancel()` しても `Handle` が戻らず、ハンドラーと goroutine が残る。

## 現状

`aws-sdk-go-v2` v1.48.0 / `smithy-go` v1.28.9 と Go 1.27 の `net/http` で、次の順に止まることをスタックで確認した。

- `client.StartStreamTranscription` は、リクエストボディを `io.Pipe` にしてから HTTP を送る。イベントの `SerializeEventMessage` は応答のあとに始まるため、応答前はパイプへ書く側がいない。
- `net/http` の `persistConn.writeLoop` は、リクエストボディのコピーの中で `io.PipeReader.Read` に止まる。この `Read` は、接続を閉じても解けない。ボディは `io.NopCloser` で包まれたパイプであり、`Close` を呼んでもパイプは閉じない。
- `persistConn.roundTrip` は、`ctx` の終了で `cancelRequest` を呼び、接続と `closech` を閉じる。次の周回で閉じた `closech` を取り、`mapRoundTripError` に入る。
- `mapRoundTripError` は無条件に `<-pc.writeLoopDone` を待つ。`writeLoop` はパイプの `Read` から戻らないため、ここで止まる。
- `smithy-go` の `InitializeStreamWriter.HandleFinalize` は、`next.HandleFinalize` が戻って `err != nil` のときだけパイプの両端を閉じる。その `next` が `roundTrip` であるため、`roundTrip` の戻りを待つ側と、パイプが閉じるのを待つ側で循環する。
- `ResponseHeaderTimeout` は、`writeErrCh` を受信したときにタイマーを動かす。`writeLoop` が止まっている場合はタイマー自体が動かないため、この設定でも解けない。

この状態で、`cancel()` から 60 秒待っても `StartStreamTranscription` は戻らなかった。

## 設計方針

止まっている `writeLoop` を解く手段を用意する。Go 標準の `http.Transport` ではリクエストボディの読み取りを中断できないため、次のいずれかを選ぶ。

- `StartStreamTranscription` に渡す `HTTPClient` を自前の実装にし、`ctx` の終了時にリクエストボディのパイプを閉じる。これで `writeLoop` の `Read` が終わり、`writeLoopDone` が閉じ、`roundTrip` が戻る。
  - SDK の HTTP 用のミドルウェア (署名、リトライ、エンドポイント解決) を迂回しないことを確認する。
  - 変更できる範囲を SDK の公開 API に限る。
- または、SDK のアップデートでこの構造が変わっていないかを確認し、変わっている場合は方針を見直す。

`issues/0060-bug-fix-detect-client-disconnect-while-connecting.md` の切断の検出と `cancel()` は残したまま、`Handle` を戻す部分だけを追加する。

`issues/0062-add-aws-response-header-timeout-default.md` のタイムアウトの既定値の見直しは、この issue とは別に扱う。タイムアウトは最終的な解放の契機であり、`cancel()` による即時の打ち切りとは目的が異なる。

## 完了条件

- 接続の応答待ちで止まっている `AmazonTranscribeV2.Start` に `ctx` の終了を伝えると、タイムアウトの設定に関わらず一定時間内に戻る。
  - 応答を返さないローカルの宛先に接続させ、`Start` を別の goroutine で実行し、`ctx` を cancel してから戻ることをタイムアウト付きで確認する。
- `createSpeechHandler` が返すハンドラーも、切断の検出後に戻ることを確認する。
- 正常に接続できる場合に、署名とリクエストの内容が変わらないことを確認する。
- `make test` が通る。

## 解決方法

未対応。
