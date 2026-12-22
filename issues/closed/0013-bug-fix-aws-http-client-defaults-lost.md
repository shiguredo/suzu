# aws_profile を設定していない場合に AWS SDK の既定の HTTP クライアントの設定が失われる

- Created: 2026-11-20
- Completed: 2026-12-22
- Branch: feature/fix-aws-http-client-defaults-lost
- Polished: 2026-12-17

## 目的

`aws_profile` を設定していない利用者が、リリース済みの 2026.2.4 と同じく、プロキシの環境変数と AWS SDK の既定のタイムアウトを使えるようにする。あわせて、`config_example.ini` の `aws_http_*` の既定値の説明を実装と一致させる。

## 現状

- 2026.2.4 の `amazon_transcribe_v2.go` の `NewAmazonTranscribeClientV2` は、`aws_profile` を設定していない場合に `config.WithHTTPClient` を渡していなかった。そのため AWS SDK の既定の HTTP クライアントが使われていた。既定の Transport (aws-sdk-go-v2 の `aws/transport/http` の `BuildableClient`) は次の値を持つ。
  - `Proxy: http.ProxyFromEnvironment`
  - 接続のタイムアウト 30 秒、TLS ハンドシェイクのタイムアウト 10 秒、アイドル接続のタイムアウト 90 秒
  - `MaxIdleConns` 100、`MaxIdleConnsPerHost` 10、`MaxConnsPerHost` 2048、`ExpectContinueTimeout` 1 秒
  - `ForceAttemptHTTP2: true`、TLS 1.2 以上
- develop の `NewAmazonTranscribeClientV2` は、`aws_profile` の有無にかかわらず、`aws_http_*` の設定値だけで組み立てた `http.Transport` を `config.WithHTTPClient` で常に渡す。
  - `Proxy` を設定していないため、`HTTPS_PROXY` / `NO_PROXY` の環境変数を無視する。
  - `aws_http_*` を設定しない項目は 0 になる。たとえば TLS ハンドシェイクのタイムアウトとアイドル接続のタイムアウトは無制限になる。
- この変化は `CHANGES.md` の `## develop` の `[FIX] config.ini で aws_profile が設定されていない場合でも、config.ini に設定した HTTPClient 関連の設定を反映する` に書かれておらず、後方互換のない変更として扱われていない。
- `config_example.ini` の `aws_http_*` の説明は「コメントアウトしてある設定値は、net/http パッケージの DefaultTransport の設定を参考に指定」としているが、実際の `Config` の値は 0 (bool は false) である。`aws_http_*` のコメントは値を示す形式で、他の設定項目にも同じ形式があるため、読み手はコメントの値を既定値だと誤解する。

## 設計方針

- `amazon_transcribe_v2.go` の `NewAmazonTranscribeClientV2` で、`aws_http_*` を設定していない項目は AWS SDK の既定値を使う。`awshttp.NewBuildableClient().WithTransportOptions` で既定の Transport を基に、設定された項目だけを上書きする方式を第一候補とする。
  - `WithTransportOptions` の option 関数 (`func(*http.Transport)`) の中で、`aws_http_*` が `nil` でない項目だけを代入する。`nil` は未設定として AWS SDK の既定値を残す。
  - `config.WithHTTPClient` には `*http.Client` ではなく `*awshttp.BuildableClient` を渡す。`*http.Client` を渡すと、`transcribestreaming` の `resolveHTTPClient` が `*awshttp.BuildableClient` でないと判断して早期に戻り、既定モードの上書きの経路が変わる。
- `Config` の `aws_http_*` はポインタ型 (`*int` / `*bool`) にして、未設定 (`nil`) と 0 / false を区別する。`nil` は未設定として AWS SDK の既定値を残し、 0 / false を指定した場合はその値を Transport にそのまま設定する。 net/http の Transport では 0 がタイムアウトなしや接続数の上限なしになる項目があり、 0 を指定して無制限にできる。`aws_http_disable_keep_alives` の `false` は AWS SDK の既定値と同じであり、`true` を指定した場合だけ keep-alive が無効になる。この扱いを `config_example.ini` に書く。
- `Proxy` は常に `http.ProxyFromEnvironment` を使う。
- `AWS_DEFAULTS_MODE` を `standard` などに設定した場合、`transcribestreaming` の `resolveHTTPClient` が `TLSHandshakeTimeout` と接続のタイムアウト (Dialer の `Timeout`) を既定モードの値で上書きする (standard は 3100 ミリ秒)。この場合 `aws_http_tls_handshake_timeout_ms` は効かない。接続のタイムアウトに対応する設定項目はないため、接続のタイムアウトは既定モードの値になる。2026.2.4 の `aws_profile` 未設定時も同じ経路だったためこの挙動は許容し、テストは既定 (legacy) で行う。この挙動を `config_example.ini` に書く。
- `config_example.ini` の `aws_http_*` のコメントの値を、 AWS SDK の既定値と一致させる。「net/http パッケージの DefaultTransport の設定を参考に指定」という説明も、コメントアウトした値が AWS SDK の既定の Transport の値である旨に直す。`aws_http_*` のコメントの値のうち、 AWS SDK の既定値と一致していないもの (現状では `aws_http_max_idle_conns_per_host` と `aws_http_max_conns_per_host` の 0 は、 SDK の既定値 10 と 2048 と一致しない) も直す。
- `amazon_transcribe_v2_test.go` の `TestNewAmazonTranscribeClientV2_WithoutProfile_AppliesHTTPClientAndLogMode` は、`client.Options().HTTPClient` を `*http.Client` と断言している。`*awshttp.BuildableClient` と `GetTransport()` に合わせて書き換える。
- `amazon_transcribe_v2_test.go` に、`aws_http_*` をすべて未設定にした `Config` で `NewAmazonTranscribeClientV2` を呼び、`GetTransport()` の `Proxy` が `http.ProxyFromEnvironment` と同一であることと、未設定項目が AWS SDK の既定値 (`IdleConnTimeout` 90 秒、`MaxIdleConns` 100、`MaxIdleConnsPerHost` 10、`MaxConnsPerHost` 2048、`ExpectContinueTimeout` 1 秒、`TLSHandshakeTimeout` 10 秒) になることを確認するテストを追加する。既存の `TestNewAmazonTranscribeClientV2_WithoutProfile_AppliesHTTPClientAndLogMode` は 8 項目すべてを設定した `Config` のため、未設定項目の既定値はこのテストでは確認できない。
- `amazon_transcribe_v2_test.go` に、 `aws_http_*` に 0 / false を指定した場合は 0 / false が Transport に設定されることと、 1 項目だけ設定した場合はその項目だけが上書きされ他の項目は AWS SDK の既定値のままであることを確認するテストを追加する。あわせて、 `config_test.go` で `aws_http_*` を指定しない場合は未設定 (nil) になること、 0 / false や正の値を指定した場合はその値がポインタに入ることを確認する。
- `CHANGES.md` の `## develop` の `[FIX] config.ini で aws_profile が設定されていない場合でも、config.ini に設定した HTTPClient 関連の設定を反映する` を `[CHANGE]` に変更し、`## develop` の CHANGE の位置に移す。`aws_profile` の有無にかかわらず未設定の `aws_http_*` が AWS SDK の既定値になること、プロキシの環境変数が反映されること、 0 / false を指定した場合はその値が使われることを書く。変更前は 2026.2.5 を基準にし、`aws_profile` 未設定では既定値が変わらないこと、`aws_profile` 設定時は空の `http.Transport` から AWS SDK の既定値に変わることを分けて書く。

## 完了条件

- `aws_profile` の有無にかかわらず、`aws_http_*` を設定していない項目が AWS SDK の既定値になり、プロキシの環境変数が反映される。
- `config_example.ini` の `aws_http_*` のコメントの値と説明が、AWS SDK の既定値と一致し、0 / false を指定した場合の扱いと `AWS_DEFAULTS_MODE` による上書きが書かれている。
- `amazon_transcribe_v2_test.go` の `TestNewAmazonTranscribeClientV2_WithoutProfile_AppliesHTTPClientAndLogMode` が新しい HTTP クライアントの型 (`*awshttp.BuildableClient` と `GetTransport()`) に合わせて書き換えられ、設定した項目が `GetTransport()` に反映されていることを確認している。
- `aws_http_*` をすべて未設定にした `Config` で `NewAmazonTranscribeClientV2` を呼んだとき、`GetTransport()` の `Proxy` が `http.ProxyFromEnvironment` と同一であり、未設定項目が AWS SDK の既定値 (IdleConnTimeout 90 秒、 MaxIdleConns 100、 MaxIdleConnsPerHost 10、 MaxConnsPerHost 2048、 ExpectContinueTimeout 1 秒、 TLSHandshakeTimeout 10 秒) になることを確認している。
- `aws_http_*` に 0 / false を指定した場合は 0 / false が Transport に設定され、 1 項目だけ設定した場合はその項目だけが上書きされ他の項目は AWS SDK の既定値のままであることを確認している。
- `CHANGES.md` の `## develop` の該当するエントリが `[CHANGE]` になり、実際の挙動と一致している。

## 解決方法

- `amazon_transcribe_v2.go` の `NewAmazonTranscribeClientV2` で、`awshttp.NewBuildableClient().WithTransportOptions` の option 関数の中で `aws_http_*` が `nil` でない項目だけを `*c.AwsHTTP...` として `http.Transport` に設定するようにした
  - 既定の Transport (AWS SDK の `BuildableClient` の既定値) を基に、設定された項目だけを上書きする
  - `Proxy` は既定の Transport の `http.ProxyFromEnvironment` のまま使う
  - `config.WithHTTPClient` には `*awshttp.BuildableClient` を渡す (`*http.Client` を渡すと `transcribestreaming` の `resolveHTTPClient` が早期に戻り、既定モードの上書きの経路が変わるため)
- `config.go` の `Config` の `aws_http_*` の 8 項目をポインタ型 (`*int` 7 項目と `*bool` 1 項目) に変更した
  - `nil` は未設定として AWS SDK の既定値を残し、`0` / `false` を指定した場合はその値をそのまま Transport に設定する (net/http の Transport では `0` がタイムアウトなしや接続数の上限なしになる項目がある)
  - `ShowConfig` のログを `Interface` で出力するようにした (未設定は `null`、値がある場合は数値 / 真偽値)
- `config_example.ini` の `aws_http_*` の説明を「コメントアウトしてある設定値は、 AWS SDK の既定の Transport の値です」「未設定の項目には AWS SDK の既定値が使われます」に変更した。さらに 0 (真偽値は false) を指定した場合はその値が使われること、 `AWS_DEFAULTS_MODE` を指定している場合は TLS ハンドシェイクと接続のタイムアウトが AWS SDK の既定モードの値で上書きされることと、`aws_http_tls_handshake_timeout_ms` の値が使われないことを追記した
  - コメントアウト値の `aws_http_max_idle_conns_per_host` を `0` → `10`、`aws_http_max_conns_per_host` を `0` → `2048` に修正した
  - `aws_http_max_idle_conns_per_host` に `0` を指定した場合は net/http の既定値 (2) になることを追記した
- `amazon_transcribe_v2_test.go` に次のテストを追加 / 書き換えした
  - `TestNewAmazonTranscribeClientV2_WithoutProfile_AppliesHTTPClientAndLogMode`: `*awshttp.BuildableClient` と `GetTransport()`、ポインタの値に合わせて書き換えた
  - `TestNewAmazonTranscribeClientV2_UnsetHTTPOptionsUseDefaults`: `aws_http_*` をすべて未設定 (nil) にした場合に、`aws_profile` なし / ありの両方で `Proxy` が `http.ProxyFromEnvironment` と同一であり、未設定項目が AWS SDK の既定値になることを確認する
  - `TestNewAmazonTranscribeClientV2_ZeroHTTPOptionsAreApplied`: すべての `aws_http_*` に 0 / false を指定すると 0 が Transport に設定されることを確認する
  - `TestNewAmazonTranscribeClientV2_PartialHTTPOptionsOverrideOnlySetItem`: 1 項目だけを設定した場合に、その項目だけが上書きされ他の項目は AWS SDK の既定値のままであることを 8 項目 × `aws_profile` なし / ありで確認する
  - 環境の `AWS_DEFAULTS_MODE` に依存しないように `t.Setenv("AWS_DEFAULTS_MODE", "")` を追加した
- `config_test.go` に `TestNewConfig_AwsHTTPOptions` と `TestShowConfig_AwsHTTPOptions` を追加した
  - `NewConfig` で `aws_http_*` に 0 / false や正の値 / true を指定した場合はその値がポインタに入り、未設定の場合は nil になることを確認する
  - `ShowConfig` が設定した項目を値で出力し、未設定の項目を `null` で出力することを確認する
- `handler_disconnect_test.go` の `TestAmazonTranscribeV2StartReturnsOnContextCancel` をポインタの `AwsHTTPResponseHeaderTimeoutMs` に合わせて更新した
- `CHANGES.md` の `## develop` にあった `aws_profile` が設定されていない場合でも config.ini に設定した HTTPClient 関連の設定を反映する旨の `[FIX]` エントリを削除し、 CHANGE の位置に `[CHANGE]` エントリを追加した (変更前は 2026.2.5 を基準にし、`aws_profile` 未設定では既定値が変わらないこと、`aws_profile` 設定時は空の `http.Transport` から AWS SDK の既定値に変わること、変わった項目の一覧を記載)
- issue の設計方針と完了条件をポインタ型の設計に合わせて更新した
- 確認したこと: `gofmt -l`、`go vet .`、`staticcheck` の指摘なし、`go build ./cmd/...` が通る、`go test -race` がすべて通る。`AWS_DEFAULTS_MODE=standard` を指定した環境でもテストが通る
