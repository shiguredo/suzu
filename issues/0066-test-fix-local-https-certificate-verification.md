# ローカル HTTPS のテストが、先行するテストの後に証明書の検証に失敗する

- Created: 2026-12-25
- Completed: {YYYY-MM-DD}
- Branch: feature/fix-local-https-test-certificate-verification
- Reporter: @voluntas

## 目的

既存の HTTPS テストが先行するテストの影響で失敗し、通常の `make test` を完走できない状態を解消する。

この失敗は、接続失敗を `SuzuError` にしない issue 0061 の変更とは別に切り分ける。0061 の変更を含まない `develop` を一時ディレクトリに取り出したときは、通常の `make test` が通過した。原因は未確定であり、解決方法も未記載である。

## 現状

- 環境は macOS arm64、 Go 1.27.5。2026-12-25 に、変更中の作業ブランチで追加の引数や環境変数なしに `make test` を実行すると、終了コードが 2 で次の 3 テストが失敗した。

  ```
  --- FAIL: TestAmazonTranscribeV2StartClosesInputStreamWriterOnHTTP2Cancel (10.01s)
  --- FAIL: TestServerSpeechRouteUsesServerTranscribeClient (1.20s)
  --- FAIL: TestServerAWSReusesIdleConnectionAcrossStreams (0.25s)
  ```

- 最初のテストでは、サーバーにリクエストが届かなかった。サーバー側には `http: TLS handshake error ...: remote error: tls: bad certificate` が出た。接続再利用のテストでは HTTP/2 の keep-alive 有効時に期待値 1 に対して 6 接続、無効時に期待値 2 に対して 6 接続だった。3 テストをまとめて単独で実行すると、通過した。
- 同じ環境で `develop` のコミット `1ff3c71eee757cf5fce62cc43cfd0c19341bc855` を一時ディレクトリへ取り出し、通ったのは全テスト（終了コード 0）だった。製品コードを `develop` のまま、テストを変更版にすると失敗する。製品コードだけ変更し、テストを `develop` のままにすると通過する。
- `server_test.go` の `TestServer` の後に `TestServerSpeechRouteUsesServerTranscribeClient` と `TestServerAWSReusesIdleConnectionAcrossStreams` のみを実行すると、失敗したバリアントがあった。テスト中のプローブの戻り値と、実際の接続の成否で結果が変わった。
  - `develop` のテストは、 `sharedClientForProbeTest` が固定エラーを返し、 StartStreamTranscription が実際の接続を行わない。この場合は通った。
  - プローブが `nil` を返し、実際のストリーム開始へ進むと、 127.0.0.1 のテストサーバーへの接続に失敗した。変更版にも同じプローブの変更を適用した。プローブが固定エラーを返す変更だけでは失敗が続いた。したがって、プローブ用クライアントに HTTP 設定を追加したことを失敗の原因とはできていない。
  - 実際の接続に到達するテストでは、 AWS SDK が `StartStreamTranscription` の接続先を環境変数から解決できず、既定の AWS の宛先に接続していた箇所があった。ただし、この通信が TLS 検証を変えるという因果関係はまだ確認していない。
- Go 1.27 のプラットフォーム証明書の設定を一時的に変えると、特定のバリアントの TLS 警告は消えたが、それだけでは検証の設定の因果関係を確定できない。HTTP クライアントと証明書の検証を無効にする変更は入れていない。

## 完了条件

- 失敗するテストと検証状態の因果関係を確定し、テスト実行の前提が環境や実行順に依存しないようにする。
- ローカル HTTPS の証明書検証を無効にせず、通常の `make test` と対象テストの反復が通る。
- 0061 の修正でテストを追加した目的を維持する。

## 解決方法

未対応。調査中に作った一時コピーで、製品コードの修正やテストの恒久的な変更は行っていない。
