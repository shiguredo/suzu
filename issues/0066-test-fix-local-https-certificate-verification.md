# ローカル HTTPS のテストが、先行するテストの後に証明書の検証に失敗する

- Created: 2026-12-25
- Completed: {YYYY-MM-DD}
- Branch: feature/fix-local-https-test-certificate-verification
- Polished: 2026-12-25
- Reporter: @hexa

## 目的

ローカルに立てた HTTPS のテストサーバーをクライアントが正しく検証して接続できるようにし、接続の再利用や HTTP/2 のキャンセルを確認する既存テストを、通常の `make test` で通るようにする。

対象は、サーバーの証明書を検証できるクライアントが実際の接続で失敗する経路である。サーバーに保持したクライアントの呼出しを確認する `TestServerSpeechRouteUsesServerTranscribeClient` は、別の経路で失敗している。このテストではローカルの接続先を指定せず、プローブが操作を止めずに通ると既定の AWS の宛先へ接続する。この issue では両者を分け、ローカル接続で実際に発生している検証失敗を調査対象にする。

この失敗は、接続失敗を `SuzuError` にしない issue 0061 の変更とは別に切り分ける。0061 の変更を含まない `develop` を一時ディレクトリに取り出したときは、通常の `make test` が通過した。ローカル接続の検証失敗の原因は未確定である。

## 現状

- 環境は macOS arm64、 Go 1.27.5。2026-12-25 に、変更中の作業ブランチで追加の引数や環境変数なしに `make test` を実行すると、終了コードが 2 で次の 3 テストが失敗した。

  ```
  --- FAIL: TestAmazonTranscribeV2StartClosesInputStreamWriterOnHTTP2Cancel (10.01s)
  --- FAIL: TestServerSpeechRouteUsesServerTranscribeClient (1.20s)
  --- FAIL: TestServerAWSReusesIdleConnectionAcrossStreams (0.25s)
  ```

- 最初のテストでは、サーバーにリクエストが届かなかった。サーバー側には `http: TLS handshake error ...: remote error: tls: bad certificate` が出た。接続再利用のテストでは HTTP/2 の keep-alive 有効時に期待値 1 に対して 6 接続、無効時に期待値 2 に対して 6 接続だった。3 テストをまとめて単独で実行すると、通過した。
- 同じ環境で `develop` のコミット `1ff3c71eee757cf5fce62cc43cfd0c19341bc855` を一時ディレクトリへ取り出し、通ったのは全テスト（終了コード 0）だった。製品コードを `develop` のまま、テストを変更版にすると、対象の接続テストで失敗した。製品コードだけ変更し、`develop` のテストのまま、対象のサーバーテスト 3 件の並びを実行すると通過した。
- `server_test.go` の `TestServer` の後に `TestServerSpeechRouteUsesServerTranscribeClient` と `TestServerAWSReusesIdleConnectionAcrossStreams` のみを実行すると、失敗した実行があった。テスト中のプローブの戻り値と、実際の接続の成否で結果が変わった。`TestServer` のない実行でも再接続テストは失敗したため、先に実行されるテストだけが条件ではない。
  - `develop` のテストは、 `sharedClientForProbeTest` が固定エラーを返し、 StartStreamTranscription が実際の接続を行わない。この場合は通った。
  - `TestServerSpeechRouteUsesServerTranscribeClient` の変更版は接続先を空のまま、プローブが `nil` を返す。実際のストリーム開始に進むと、 AWS SDK は既定の AWS の宛先で接続を試みた。観測した実行では、証明書の検証エラーで 500 を返すことがあり、テストの期待値を満たして通過した。この実行はローカルサーバーへの接続を確認していない。
  - `TestServerAWSReusesIdleConnectionAcrossStreams` の前に実ストリーム開始の失敗を経由したプローブの実行がある。実接続がエラーになった後で、固定エラーを返す別のプローブへ切り替えると、その実行では再接続テストが通過した。`TestServerSpeechRouteUsesServerTranscribeClient` の nil プローブの実行は、実接続エラー後の固定エラーの実行とは別に扱う。プローブ用クライアントに追加した HTTP 設定が再接続テストの失敗を起こすかを、接続の種類と順序をそろえて確かめるところまでは至っていない。
- 接続再利用のテストでは、 `SSL_CERT_FILE` にローカルサーバーの証明書を書き出して指定している。Go 1.27 のプラットフォーム証明書の設定を一時的に変えた実行では TLS 警告が消えたが、再接続テストで警告が残った実行もあり、クライアントの証明書検証を変える設定との因果関係は確定していない。HTTP クライアントと証明書の検証を無効にする変更は入れていない。

## 設計方針

- まずローカル HTTPS のテストで使うサーバーの証明書と、その接続に使うクライアントのルート証明書の取得・適用を、一つの接続の途中で状態が変わらないように切り分ける。再接続やテストの先後で結果が変わらないことを確かめる。ルートテストの既定の AWS 宛先への通信を、再接続テストの原因として扱わない。
- `startSilentHTTPSServerForTest` は HTTP/2 でテストサーバーへ到達することを確認する。`TestServerAWSReusesIdleConnectionAcrossStreams` はテストサーバーが実際に 403 を返し、 keep-alive 有効時に 1 接続、無効時に 2 接続で終わることを確認する。ローカル宛先へ接続できない状態を期待値の達成として扱わない。
- クライアントの証明書検証を無効にせず、テスト用 CA を証明書検証に使う。テストのために製品コードを変更する必要がある場合は、変更方針が確認できてから行う。テストの実行順を変えるだけでは、再接続時に同じクライアントが同じ証明書を検証できることを確認できないので解決方法としない。
- 失敗の要因を 1 つに決めるまでは、製品コードとテストの両方を候補に残す。ローカル接続の検証失敗の原因を確定したら、テストの前提を直すか製品コードを直すかを決める。プローブ設定の変更を、検証失敗の解消の根拠にしない。

## 完了条件

- 再接続のテストと対象テストの反復で、テストサーバーへの到達と、ルート証明書の適用がどのように変わるかを特定する。再接続時に失敗した接続がクライアントの証明書検証の失敗であることを確認し、原因がクライアントとテストのどちらにあるかを示す。
- ローカル HTTPS の証明書検証を無効にせず、通常の `make test` と対象テストの反復が通る。`TestServerAWSReusesIdleConnectionAcrossStreams` は keep-alive 有効時に 1 接続、無効時に 2 接続で、ローカルサーバーからの応答を受けて終わる。`TestAmazonTranscribeV2StartClosesInputStreamWriterOnHTTP2Cancel` は HTTP/2 でテストサーバーへ到達してからキャンセルし、入力ストリームの書き手が閉じられることを確認する。
- 0061 の修正による検証を維持する。`TestCreateSpeechHandlerConnectCancellation` は実サーバーを切断したときのハンドラー終了を確認する。`TestSpeechHandlerConnectCancellation` は実サーバーへの接続待ちでコンテキストだけを終了した場合に、 200 を返し、`INVALID-STATUS-CODE` を記録しないことを確認する。`TestAmazonTranscribeV2StartResponseErrors` と `TestAmazonTranscribeV2StartResponseStatus` は、未応答の失敗の元エラーを保持して `SuzuError` に変換しないことと、 400 の応答を `SuzuError` に保持することを確認する。`TestServerSpeechRouteUsesServerTranscribeClient` は、`aws` と `awsv2` の両方でサーバーの `/speech` 経路のハンドラーが共有クライアントを呼び出すことを確認する。`TestAmazonTranscribeV2HandlerHandleCallsStartStreamTranscriptionOnSharedClient` は 2 回の試行で同じ共有クライアントが使われることを確認する。ルートテストの成功を、ローカルサーバーへの接続の確認とは扱わず、別のテストの成功をもって完了扱いにしない。

## 解決方法

未対応。製品コードとテストの両方を調査対象とし、修正方法は原因を確認してから決める。
