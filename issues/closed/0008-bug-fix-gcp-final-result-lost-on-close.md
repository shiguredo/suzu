# 音声の終了時に Speech-to-Text のクライアントを閉じてしまい最終結果を受け取れない

- Created: 2026-11-20
- Completed: 2026-12-08
- Branch: feature/fix-gcp-final-result-lost-on-close
- Polished: 2026-11-23

## 目的

クライアントが音声の送信を終えた後に Google Cloud Speech-to-Text が返す最終結果を、取りこぼさずにクライアントへ送れるようにする。あわせて、ストリームの正常な終了をエラーとして扱わないようにする。

## 現状

- `speech_to_text.go` の `SpeechToText.Start` が起動する送信用の goroutine は、音声の読み込みが EOF になると終了し、defer で `stream.CloseSend()`、`client.Close()`、`r.Close()` の順に実行する。
- `CloseSend` は送信側だけを閉じる半クローズだが、直後の `client.Close()` が gRPC の接続そのものを閉じる。そのため、半クローズの後に GCP が返す確定結果を、`speech_to_text_handler.go` の `SpeechToTextHandler.Handle` の goroutine が `stream.Recv()` で受け取れない。
  - ローカルの gRPC サーバーで同じ順序を再現すると、`Recv` は `rpc error: code = Canceled desc = grpc: the client connection is closing` を返し、半クローズの 100ms 後に返した最終結果を受け取れなかった。`client.Close()` を呼ばない場合は受け取れた。
- `Handle` の goroutine は `Recv` のエラーを error レベルで出力し、type: error の結果をクライアントに送る。gRPC が正常な終了として返す `io.EOF` も同じ扱いになる。
- Sora がリクエストボディを送り終えた後もレスポンスを読み続けるかどうかで、実際の影響が変わる。これは確認できていない。
- echo を使っていた頃から同じコードで、HTTP サーバーの実装とは関係ない。

## 設計方針

- 送信用の goroutine は、音声の送信を終えたら `stream.CloseSend()` を呼ぶ。`client.Close()` は呼ばない。`r.Close()` はこれまでどおり送信用の goroutine で呼ぶ。
- `SpeechToText.Start` は `stream` と `client` を返し、`client` の所有権を `Handle` の goroutine に移す。0010 の設計方針にある「送信用の goroutine」は、この変更後は「受信用の goroutine」と読み替える。
- `Handle` の goroutine は、`client.Close()` を defer で呼ぶ。これにより、`Recv` の終了を確認した場合だけでなく、ctx がキャンセルされた場合や `Recv` がエラーを返した場合も、`client.Close()` が呼ばれる。
- `Recv` が返す `io.EOF` は正常な終了として扱い、error レベルのログも type: error の結果も出さずに pipe を閉じる。
- ctx がキャンセルされた場合は、これまでどおりすぐに終了する。
- テストから接続先を差し替えられるようにする。`SpeechToTextHandler` から `SpeechToText.Start` に `option.ClientOption` を渡せるようにし、テストでは `option.WithEndpoint`、`option.WithoutAuthentication`、`option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))` でローカルの gRPC サーバーを指定する。

## 完了条件

- 音声の送信を終えた後に GCP が返す結果を、クライアントに送信できる。
- `Recv` が `io.EOF` を返した場合に、error レベルのログと type: error の結果を出さない。
- 上記を確認する、ローカルで起動した gRPC サーバーを接続先にしたテストがある。

## 解決方法

- `speech_to_text.go` の送信用の goroutine から `client.Close()` を削除し、半クローズの `stream.CloseSend()` だけを呼ぶようにした。
  - クライアントを閉じると受信側のストリームも切られ、音声の終了後に GCP が返す最終結果を受け取れなくなる。
- `speech_to_text.go` に `speechToTextStream` を追加し、`Start` がストリームとクライアントを返すようにした。クライアントの後始末は、受け取った側 (受信用の goroutine) が行う。
- `speech_to_text_handler.go` の受信用の goroutine で、`client.Close()` を `defer` で呼ぶようにした。
  - `Recv` の終了、ctx のキャンセル、`Recv` のエラーのいずれでも閉じられる。
- `Recv` が `io.EOF` を返した場合は、正常な終了として扱うようにした。error レベルのログも `type: error` の結果も出さずに、パイプを閉じて終わる。
- `Start` が `clientOptions ...option.ClientOption` を受け取れるようにした。
  - 呼び出し元が接続先や接続の設定を差し替えるための入口である。設定ファイルから項目を追加する場合も、OSS をフォークして利用する場合も、ここに指定できる。テストからローカルの gRPC サーバーを接続先にする場合も同じ。
- テストを追加した (`speech_to_text_stream_test.go`)。
  - `speechpb.UnimplementedSpeechServer` を埋め込んだ実際の gRPC サーバーを、ローカルの TCP で起動する。モックやスタブは使わない。
  - `TestSpeechToTextStartKeepsReceivingAfterHalfClose`: サーバーは半クローズを受けてから 100ms 後に最終結果を返す。クライアントがそれを `Recv` で受け取れることを確認する。送信用の goroutine に `client.Close()` を戻すと失敗するため、退行を検出できることを確認した。
  - `TestSpeechToTextStartReturnsEOFAfterStreamEnd`: サーバーがストリームを正常終了したときに、`Recv` が `io.EOF` を返すことを確認する。
- パッケージ全体の `go test -race` が通ることを確認した。
- 2026.2.4 と修正後のバイナリで、同じ操作をして実際のログを比較した。
  - 2026.2.4: 停止時に `error: rpc error: code = Canceled desc = grpc: the client connection is closing` が 2 回出力された。
  - 修正後: `DISCONNECTED` とアクセスログのみで、error レベルのログが出なかった。アクセスログは `status: 200`、`bytes_out: 93` で、結果をクライアントへ送信できていた。
