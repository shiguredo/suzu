# 外部サービスへの接続の応答ヘッダーの待ちに上限がなく、応答が返らないとセッションが残り続ける

- Created: 2026-12-02
- Completed: {YYYY-MM-DD}
- Branch: feature/add-aws-response-header-timeout-default

## 目的

外部サービスへの接続の応答ヘッダーを待ち続けるセッションが、いつまでも解放されない状態を防ぐ。

`aws_http_response_header_timeout_ms` の既定値が 0 (無制限) のため、接続が確立したあと相手が応答を返さない場合、Suzu は無期限に待つ。その間、ハンドラーと、クライアントのボディを読む goroutine (`readPacket`)、Ogg を組み立てる goroutine (`opus2ogg`)、アイドル接続が残る。

## 現状

- `amazon_transcribe_v2.go` の `NewAmazonTranscribeClientV2` は、`AwsHTTPResponseHeaderTimeoutMs` を `http.Transport.ResponseHeaderTimeout` に設定している。
- `config_example.ini` の `aws_http_response_header_timeout_ms` は既定値 0 で、0 の場合は `ResponseHeaderTimeout` が無効になる。
- `net/http` の `persistConn.roundTrip` は、`writeErrCh` を受信したときに `ResponseHeaderTimeout > 0` ならタイマーを動かす。そのため、この設定を入れると、リクエストの送信が終わったあとの応答ヘッダーの待ちには上限が付く。
- 上限があると、タイムアウトで接続が閉じられ、`StartStreamTranscription` がエラーを返して `Handle` が戻る。これにより、残っていた goroutine が解放される。
- ただし、クライアントが切断した場合は `ctx` のキャンセルで `Handle` を打ち切ろうとするが、下記の別の要因で `Handle` が戻らないことがある。その場合も、この上限が最終的な解放の契機になる。
- 既定値が無制限のため、外部サービスの障害、経路の遅延、プロキシや LB の応答遅れ、ファイアウォールによるパケットの破棄などで、セッションが上限なく積み上がりうる。接続の枠とファイルディスクリプタを消費し、上限に達すると新しいセッションも接続できなくなる。

## 設計方針

- `aws_http_response_header_timeout_ms` に 0 以外の既定値を設け、無制限で待たないようにする。
  - 0 を指定した場合の意味 (無制限) は変えず、明示的に無制限を選べるようにする。
  - 既定値は、正常な接続の応答ヘッダーが返る時間より十分に長く、障害時にセッションが積み上がり続けない値にする。値の根拠を issue とドキュメントに書く。
- `config_example.ini` と `doc/` の説明を、既定値と変更後の挙動に合わせる。
- 変更は既存の利用者の挙動を変える (応答が遅い場合は打ち切られる) ため、`CHANGES.md` の `## develop` に `[CHANGE]` として記載する。
- この issue では、`ctx` の終了で `Handle` を即座に戻す仕組み (`issues/0063-bug-fix-transcribe-body-pipe-blocks-handle.md`) は扱わない。この 2 つは目的が異なる。

## 完了条件

- `aws_http_response_header_timeout_ms` の既定値が 0 以外になり、`config_example.ini` と `doc/` の記載が一致する。
- 応答を返さないローカルの宛先に接続させ、`aws_http_response_header_timeout_ms` を小さく設定した場合に、その時間の経過で `StartStreamTranscription` が失敗し、残っていた goroutine が解放されることを確認する。
- 0 を明示した場合は従来どおり無制限で待つことを確認する。
- `make test` が通る。

## 解決方法

未対応。
