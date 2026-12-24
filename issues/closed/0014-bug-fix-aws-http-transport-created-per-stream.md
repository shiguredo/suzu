# Amazon Transcribe のクライアントをストリームごとに作るため aws_http_* の接続数の設定が効かない

- Created: 2026-11-20
- Completed: 2026-12-24
- Branch: feature/fix-aws-http-transport-created-per-stream
- Polished: 2026-11-24

## 目的

`aws_http_max_idle_conns` などの接続の再利用と上限に関する設定が、プロセス全体に対して効くようにする。

## 現状

- `amazon_transcribe_v2.go` の `AmazonTranscribeV2.Start` は、ストリームを始めるたびに `NewAmazonTranscribeClientV2` を呼ぶ。 `NewAmazonTranscribeClientV2` は、そのたびに新しい `http.Transport` を作り、 `config.LoadDefaultConfig` で認証情報の読み込みもやり直す。リトライで `Handle` が呼ばれ直した場合も同じ。 2026.2.5 と、 0013 適用後の develop のどちらも同じ構造である。
- 1 つの Transport が 1 つのストリームしか運ばないため、次の設定は上限や再利用の設定として働かない。 `aws_http_*` は develop で追加された設定であり、 2026.2.5 にはない。
  - `aws_http_max_idle_conns`
  - `aws_http_max_idle_conns_per_host`
  - `aws_http_max_conns_per_host`（ Transport ごとの上限で、プロセス全体の上限にならない）
- ストリームが終わった後のアイドル接続は、使われなくなった Transport に残る。 0013 適用後の develop では、 `aws_http_idle_conn_timeout_sec` が未設定の場合は AWS SDK の既定値（ 90 秒）で期限切れになる。 `CloseIdleConnections` は呼んでいない。
- `NewAmazonTranscribeClientV2` の `config.LoadDefaultConfig` には、リクエストの ctx ではなく `context.TODO()` を渡している。
- net/http の `Transport` の説明は「Transports should be reused instead of created as needed.」としている。
- echo を使っていた頃から同じ構造で、 HTTP サーバーの実装とは関係ない。

## 設計方針

- Amazon Transcribe のクライアントは、 Suzu の起動時に 1 回だけ作り、すべてのストリームとリトライで共有する。 `AmazonTranscribeV2.Start` は `NewAmazonTranscribeClientV2` を呼ばない。
- クライアントの生成は `server.go` の `NewServer` の最後（エラーを返す処理が終わった後）で行い、 `Server` が保持する。 `server.go` は AWS と GCP の両方で使うため AWS SDK の型を直接使わず、 AWS 用のファイル（ `amazon_transcribe_v2_handler.go` ）で定義した `awsTranscribeClientHolder` を `Server` に埋め込み、その `awsTranscribeClient` フィールドで保持する。 `newServiceHandlerFunc` の引数を増やすと 4 つのハンドラーとテストに影響するため、この方法を採る。
- `-service` が `aws` または `awsv2` のときだけクライアントを生成し、 `gcp` / `test` / `dump` では生成しない。生成に失敗した場合は `NewServer` がエラーを返し、 `cmd/suzu/main.go` が Fatal で終了する。
- `handler.go` の `createSpeechHandler` は `getServiceHandler` でハンドラーを組み立てた後で `s.prepareTranscribeHandler(serviceHandler)` を呼び、 `Server` が保持するクライアントを AWS のハンドラー（ `AmazonTranscribeV2Handler` ）に渡す。 `AmazonTranscribeV2Handler.Handle` は `NewAmazonTranscribeV2` で組み立てた `AmazonTranscribeV2` にそのクライアントを設定し、 `AmazonTranscribeV2.Start` はそのフィールドを使う。
- `AmazonTranscribeV2.Start` でクライアントが nil の場合は、音声の読み込みや開始ログの前に I/O を行わずにエラーを返す。 `NewServer` を経由しないテストは、ハンドラーまたは `AmazonTranscribeV2` の `awsTranscribeClient` にクライアントを設定する。
- `NewAmazonTranscribeClientV2` はクライアントの組み立てを 1 箇所に保つため残す。 `aws_http_*` の既定値の扱いは `issues/closed/0013-bug-fix-aws-http-client-defaults-lost.md` で扱い、この issue では変更しない。
- `config.LoadDefaultConfig` に渡す ctx は、起動時の処理のためリクエストの ctx ではなく `context.Background()` にする。 `LoadDefaultConfig` は認証情報のプロバイダを組み立ててキャッシュで包むだけで、 `Retrieve` は呼ばない。環境変数や認証情報ファイルの静的なキーは起動時の `LoadDefaultConfig` で読み込まれて `StaticCredentialsProvider` に載り、起動後の更新は次のストリームでは反映されない。存在しないプロファイルは起動時に失敗する。
- keep-alive が有効な場合、共有した Transport のアイドル接続は次のストリームで再利用する。ストリーム終了時に `CloseIdleConnections` を呼ばない。 `aws_http_idle_conn_timeout_sec`（未設定時は AWS SDK の既定値）で期限切れになる。 Suzu のプロセス終了時は OS が閉じるため、明示的に `CloseIdleConnections` を呼ぶ必要はない。
- `transcribestreaming.Client` と `http.Transport` は複数の goroutine から同時に使えるため、複数のストリームが同時に走っても追加の排他制御は不要である。
- `NewServer` を `aws` で呼ぶテストは、 `t.Setenv` で `HOME` と `AWS_*` を固定し、開発者の `~/.aws` と環境変数に依存しないようにする。

## 完了条件

- `-service` が `aws` または `awsv2` のとき、 `NewServer` が `NewAmazonTranscribeClientV2` を 1 回だけ呼び、 `Server` がそのクライアントを保持する。 `AmazonTranscribeV2.Start` と `AmazonTranscribeV2Handler.Handle` のリトライで、同じクライアントと Transport が使われる。
- `-service` が `gcp` / `test` / `dump` のとき、 AWS のクライアントを作らない。
- `aws_http_max_conns_per_host`、 `aws_http_max_idle_conns`、 `aws_http_max_idle_conns_per_host` が、共有した 1 つの Transport の設定としてプロセス全体に効く。複数のストリームが同時に走っても、上限が Transport ごとに分かれない。
- keep-alive が有効な場合、ストリーム終了後に `CloseIdleConnections` を呼ばず、アイドル接続が次のストリームで再利用される。
- クライアントの生成に失敗した場合、 `NewServer` がエラーを返し、起動しない。
- `NewServer` が保持するクライアントと、 AWS ハンドラーに渡るクライアントが同じであることを確認するテストがある。
- `aws` と `awsv2` の両方で、クライアントが作られることと Transport の設定が反映されることを確認するテストがある。
- AWS のクライアントの生成に失敗した場合に `NewServer` がエラーを返し、 CA 証明書の読み込みに失敗した場合もエラーを返すことを確認するテストがある。

## 解決方法

- `Server` に AWS 用のファイル `amazon_transcribe_v2_handler.go` で定義した `awsTranscribeClientHolder` を埋め込み、 `Server` が Amazon Transcribe のクライアントを保持するようにした
  - `server.go` は AWS と GCP の両方で使うため、 AWS SDK の型は埋め込みのホルダーに置いた
- `server.go` の `NewServer` の最後（エラーを返す処理が終わった後）で `s.prepareTranscribeClient(service)` を呼び、 `aws` と `awsv2` のときだけ `NewAmazonTranscribeClientV2` でクライアントを作るようにした
  - 生成に失敗した場合は `NewServer` がエラーを返す。 `gcp` / `test` / `dump` では作らない
- `handler.go` の `createSpeechHandler` が `getServiceHandler` の後で `s.prepareTranscribeHandler(serviceHandler)` を呼び、 `Server` が保持するクライアントを `AmazonTranscribeV2Handler` に渡すようにした
  - `AmazonTranscribeV2Handler.Handle` は `NewAmazonTranscribeV2` で組み立てた `AmazonTranscribeV2` にハンドラーの `awsTranscribeClient` を設定し、 `AmazonTranscribeV2.Start` はそのクライアントを使う
- `AmazonTranscribeV2.Start` から `NewAmazonTranscribeClientV2` の呼び出しを削除した
  - クライアントが nil の場合は、音声の読み込みと開始ログの前に I/O を行わずにエラーを返す
- `NewAmazonTranscribeClientV2` の `config.LoadDefaultConfig` に渡す ctx を `context.TODO()` から `context.Background()` に変更した
- `server_test.go` に次のテストを追加した
  - `TestServerCreatesAWSClientForAWSServices`: `aws` / `awsv2` でクライアントが作られ、 `Server` が保持する
  - `TestServerDoesNotCreateAWSClientForOtherServices`: `gcp` / `test` / `dump` では作らない
  - `TestServerAWSHandlerReceivesSharedClient`: `Server` が保持するクライアントと AWS ハンドラーに渡るクライアントが同じポインタである
  - `TestServerSpeechRouteUsesServerTranscribeClient`: `/speech` 経由で `createSpeechHandler` が組み立てた AWS ハンドラーが `Server` のクライアントを使う
  - `TestServerAWSTransportSettings`: `aws_http_*` の接続の設定が `aws` / `awsv2` のクライアントの Transport に反映される
  - `TestServerAWSReusesIdleConnectionAcrossStreams`: keep-alive が有効な場合にアイドル接続が次のストリームで再利用され、無効な場合は再利用されない
  - `TestServerReturnsErrorWhenAWSClientCreationFails`: 存在しないプロファイルで `NewServer` がエラーを返し、サーバーを作らない（ `aws` / `awsv2` ）
  - `TestServerReturnsErrorWhenCACertLoadingFails`: CA 証明書の読み込みに失敗した場合に `NewServer` がエラーを返す
  - `TestServerEmptyRegionFailsAtFirstStream` と `TestServerNoCredentialsFailsAtFirstStream`: 空リージョンや認証情報なしでは `NewServer` は成功し、最初のストリームで失敗する
- `amazon_transcribe_v2_test.go` に `TestAmazonTranscribeV2StartReturnsErrorWithoutSharedClient` と `TestAmazonTranscribeV2StartCallsStartStreamTranscriptionOnSharedClient` を追加し、 `handler_handle_test.go` に `TestAmazonTranscribeV2HandlerHandleCallsStartStreamTranscriptionOnSharedClient` と `TestAmazonTranscribeV2HandlerHandleReturnsErrorWithoutSharedClient` を追加した
  - プローブを `APIOptions` に追加したクライアントを渡し、 `Start` と `Handle` がそのクライアントの `StartStreamTranscription` を呼ぶことを確認する。 `Handle` は同じハンドラーで 2 回呼び、リトライでも同じクライアントを使うことを確認する
- `CHANGES.md` の `## develop` の `[FIX]` にエントリを追加した
  - 2026.2.5 との差分（クライアントを起動時に 1 回だけ作り共有すること、 `aws_http_max_conns_per_host` などの設定がプロセス全体に効くようになること）
  - 設定の読み込み（ `LoadDefaultConfig` ）は起動時に 1 回だけ行い、存在しないプロファイルは起動時に失敗すること、リージョンが空の場合や静的キーも後続の認証情報源もない場合は最初のストリームで失敗すること
  - 静的なキー（環境変数や認証情報ファイルで指定したもの）は起動時の `LoadDefaultConfig` で読み込み、起動後に更新しても次のストリームでは反映されないこと
- 確認したこと: `gofmt -l`、 `go vet .`、 `staticcheck` の指摘なし、 `go test -race` がすべて通る
