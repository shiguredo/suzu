# 変更履歴

- CHANGE
  - 下位互換のない変更
- UPDATE
  - 下位互換がある変更
- ADD
  - 下位互換がある追加
- FIX
  - バグ修正

## develop

- [CHANGE] HTTP サーバーを echo から標準ライブラリの net/http に切り替える
  - Prometheus の HTTP メトリクスの名前を変更する
    - echo_requests_total を suzu_http_requests_total に変更する
    - echo_request_duration_seconds を suzu_http_request_duration_seconds に変更する
    - echo_request_size_bytes を suzu_http_request_size_bytes に変更する
    - echo_response_size_bytes を suzu_http_response_size_bytes に変更する
    - echo_* を参照しているダッシュボードやアラートは、suzu_http_* に変更する必要がある
  - Prometheus の HTTP メトリクスのラベルを変更する
    - host ラベルを削除する
      - インスタンスを識別する場合は、Prometheus が付ける instance ラベルを使う
    - url ラベルを、登録していないパスで 404 になった場合と、メソッドが合わずに 405 になった場合に unknown にする
      - 以前は、404 ではリクエストパス、405 ではルートのパス (/speech など) が入っていた
      - 以前は、パスが不正な UTF-8 の場合にメトリクスの記録で panic して 500 を返していたが、404 (正規化されていないパスでは 307 リダイレクト) を返すようになる
    - method ラベルを、GET / HEAD / POST / PUT / PATCH / DELETE / CONNECT / OPTIONS / TRACE 以外で unknown にする
  - メトリクスの code ラベルとアクセスログの status を、クライアントに実際に送信したステータスコードにする
    - 以前の code ラベルは、外部サービスへの接続に成功した後や、type: error の結果を送信した後にエラーで終了した場合に、ほとんどの場合で送信済みの 200 ではなく 500 などのエラーのステータスコードを記録していた
    - 以前のアクセスログの status は、このうち設定の不備などで type: error の結果を送信した場合と、外部サービスから切断されて再接続に失敗した場合に、500 などのエラーのステータスコードを記録することがあった
    - code ラベルやアクセスログの status の 4xx / 5xx でエラーを監視している場合、これらのエラーはエラーとして数えられなくなる
      - 多くはアクセスログの error で確認できる
      - 外部サービスから切断されて再接続に失敗した場合は、原因 (外部サービスがエラーのステータスコードを返した場合や、外部サービスに到達できなかった場合など) によってはアクセスログの error も出力されないため、channel_id と connection_id を含む error レベルのログで確認する
    - 以前のアクセスログの status は、外部サービスへの接続のリトライを待つ間にクライアントからの音声の受信が終了して 500 を返した場合 (error は retry interrupted) に、200 を記録していた
  - メトリクスの suzu_http_response_size_bytes とアクセスログの bytes_out に、エラー応答のボディのサイズを含める
  - panic したリクエストも HTTP メトリクスに記録する
  - アクセスログの error を変更する
    - code=400, message=Bad Request 形式を、400 Bad Request 形式にする
    - code=500, message= に原因のエラーが続く形式を、原因のエラーの文言だけにする
    - 登録していないパスの 404、メソッドが合わない 405、正規化されていないパスの 307 リダイレクトでは、error を出力しない
    - panic した場合に、panic: に続けて panic の内容を出力する
      - 以前は、panic した場合に error を出力していなかった
  - panic 時のログを、log_dir などのログの設定に従って PANIC-RECOVERED として error レベルで出力する
    - 以前は、echo のロガーが [PANIC RECOVER] で始まるメッセージを標準出力に出力しており、ログの設定に従わなかった
    - スタックトレースは stack に、すべての goroutine の分ではなく panic した goroutine の分だけを、4 KB で切り詰めずに出力する
  - Exporter の内部エラー (TLS ハンドシェイクの失敗など) のログを、標準出力ではなく標準エラー出力に出力する
  - エラー応答を変更する
    - 対象は、/speech などがエラーになった場合と panic した場合、メインサーバーと Exporter で 404 / 405 になった場合
    - ボディは {"message":"..."} 形式の JSON のまま変更しない
      - 400 / 500 のボディは Bad Request / Internal Server Error になり、原因のエラーの文言を含めない
      - 404 / 405 のボディは Not Found / Method Not Allowed になる
        - 以前の 404 は 404 page not found だった
      - Content-Type は application/json になり、X-Content-Type-Options: nosniff ヘッダーは付けない
      - アクセスログの bytes_out とメトリクスの suzu_http_response_size_bytes は、ボディのサイズの変化に応じて変わる
        - 404 / 405 のボディが JSON になるため、以前と値が異なる
    - 外部サービスへの接続に成功した後、結果を 1 つも送信しないままエラーで終了した場合に、送信済みの 200 のレスポンスのボディに {"message":"..."} 形式の JSON を追記しない
      - 以前は、外部サービスから切断されて再接続に失敗した場合などに追記することがあり、原因のエラーの文言を含むこともあった
  - メインサーバーと Exporter のルーティングの細部を変更する
    - GET を受け付けるパス (/.ok と Exporter の /metrics) で、HEAD にも応答する
    - GET を受け付けるパスの OPTIONS と 405 の Allow ヘッダーを、OPTIONS, GET から GET, HEAD, OPTIONS にする
    - //speech のような正規化されていないパスに、404 ではなく正規化したパスへの 307 リダイレクトを返す
      - このときの url ラベルは、正規化したパスとメソッドに一致するルートがあればそのルートのパス、なければ unknown になる
    - パーセントエンコードされたパス (/%73peech など) を、デコードしたパスとしてルートと照合する
  - GET /.ok の pretty クエリによる JSON の整形をやめる
  - @voluntas
- [CHANGE] config.ini の aws_http_* を設定していない項目は AWS SDK の既定の HTTP クライアントの設定を使うようにする
  - aws_http_* を設定していない項目には、 aws_profile の有無にかかわらず AWS SDK の既定値が使われ、プロキシの環境変数 (HTTPS_PROXY, NO_PROXY など) が反映される
  - aws_profile を設定していない場合は、 2026.2.5 でも AWS SDK の既定の HTTP クライアントを使っていたため、未設定項目の既定値は変わらない
  - aws_http_* に 0 (真偽値は false) を指定した場合はその値が使われ、 0 を指定するとタイムアウトなし・接続数の上限なしになる項目がある
  - aws_profile を設定している場合は、従来の空の http.Transport に設定していた値が AWS SDK の既定値に変わる項目がある
    - 未設定の場合に次の項目の値が変わる (括弧内は変更前から変更後)
      - aws_http_idle_conn_timeout_sec (無制限から 90 秒に変更)
      - aws_http_max_idle_conns (無制限から 100 に変更)
      - aws_http_max_idle_conns_per_host (2 から 10 に変更)
      - aws_http_max_conns_per_host (無制限から 2048 に変更)
      - aws_http_expect_continue_timeout_ms (待ち時間なしから 1000 ミリ秒に変更)
      - aws_http_tls_handshake_timeout_ms (タイムアウトなしから 10000 ミリ秒に変更)
  - aws_http_disable_keep_alives は false を指定した場合はその値が使われ、 AWS SDK の既定と同じく keep-alive は有効のままになる (true を指定した場合だけ keep-alive が無効になる)
  - AWS_DEFAULTS_MODE を指定した場合は、 AWS SDK が TLS ハンドシェイクと接続のタイムアウトを既定モードの値で上書きする
  - @Hexa
- [ADD] パスの末尾のスラッシュの除去と、登録したパスへの OPTIONS への応答を、config.ini で無効にできるようにする
  - 既定ではどちらも有効で、以前と同じく末尾スラッシュ付きのパス (/speech/ など) を末尾スラッシュなしのルートとして受け付け、登録したパスへの OPTIONS に 204 と Allow ヘッダーを返す
  - 設定項目は次の通り
    - 末尾スラッシュ付きのパスを末尾スラッシュなしのルートとして受け付けないようにする (末尾スラッシュ付きのパスは 404 になる)
      - disable_trailing_slash_removal
    - 登録したパスへの OPTIONS に応答しないようにする (OPTIONS は 405 になり、405 の Allow ヘッダーに OPTIONS を含めない。Exporter にも適用する)
      - disable_options_response
  - @voluntas
- [UPDATE] AWS SDK の HTTP クライアントの http.Transport を config.ini で設定可能にする
  - 設定項目は次の通り
    - keep-alive 無効化の有無
      - aws_http_disable_keep_alives
    - idle 接続のタイムアウト（秒）
      - aws_http_idle_conn_timeout_sec
    - 最大 idle 接続数
      - aws_http_max_idle_conns
    - ホストごとの最大 idle 接続数
      - aws_http_max_idle_conns_per_host
    - ホストごとの最大接続数
      - aws_http_max_conns_per_host
    - 応答ヘッダ待ちタイムアウト（ミリ秒）
      - aws_http_response_header_timeout_ms
    - 100-continue の待ちタイムアウト（ミリ秒）
      - aws_http_expect_continue_timeout_ms
    - TLS ハンドシェイクのタイムアウト（ミリ秒）
      - aws_http_tls_handshake_timeout_ms
  - @Hexa
- [CHANGE] クライアントから取得した音声データの想定サイズが、最大サイズを超えていた場合にエラーにする
  - 最大サイズは 16777215 バイト
  - @Hexa
- [FIX] エラー時のステータスコードを正しく返すために、クライアントにレスポンスヘッダを返すタイミングを外部サービス接続成功後に修正する
  - @Hexa
- [CHANGE] 外部サービス接続処理時のエラーなどにより HTTP ステータスコードが 200 未満または 1000 以上の場合、クライアントに InternalServerError を返す
  - @Hexa
- [FIX] aws_profile が設定されていない場合でも debug 設定が反映されるように変更する
  - @Hexa
- [FIX] debug を true にしていると Amazon Transcribe との接続が停止するのを修正する
  - AWS SDK のログでリクエストとレスポンスのボディを出力しないようにする
  - ストリーミングのボディは音声の終了まで EOF にならず、SDK がボディを読み切ろうとすると送信できなくなるため
  - @Hexa
- [FIX] バージョンの末尾に改行が含まれていたのを修正する
  - ヘルスチェックのレスポンスと -V の出力に改行が混ざっていた
  - @voluntas
- [FIX] Ogg ファイルの出力で、ファイルを必ず閉じるようにする
  - セッションの終了時に Ogg ファイルを閉じず、ファイルディスクリプタが残っていた
  - ペイロードが 255 バイト以上のページでも、最後のページを EOS として正しい位置に書く
  - @Hexa
- [FIX] Ogg ファイルの出力で、外部サービスに再接続すると保存中の音声が切り詰められるのを修正する
  - リトライや同じ sora-session-id と sora-connection-id での接続し直しで、それまでの音声が消えていた
  - Ogg ファイルはリクエストの中で 1 回だけ開き、既存のファイルには末尾へ追記する
  - 試行をまたいで同じファイルに書き続けるため、試行ごとの書き込みでファイルを閉じない
  - 1 つのファイルに、試行ごとの Ogg ストリーム (OpusHead と OpusTags) が続けて入る
  - test と dump では、 enable_ogg_file_output を有効にしても Ogg ファイルを作らない
  - enable_ogg_file_output が無効のときや test、 dump でも、 sora-session-id と sora-connection-id にパスの区切り文字や ".." を含むリクエストは 500 を返す
  - 同じファイル名のリクエストが重なった場合は、先のリクエストの処理が終わるまで待つ
  - ファイルへの書き込みの後に pipe への書き込みが失敗した場合でも、最後のページを EOS として書き直す
  - @Hexa
- [FIX] `/speech%2F` のようなパーセントエンコードされたスラッシュで終わるパスを、末尾スラッシュの除去の対象外にする
  - @Hexa
- [FIX] Amazon Transcribe への接続の応答待ちで ctx を終了しても Handle が戻らないのを修正する
  - @Hexa
- [FIX] Amazon Transcribe のクライアントをストリームごとに作らず、起動時に 1 回だけ作り共有するようにする
  - 2026.2.5 はストリームごとにクライアントを作っていた。 aws_http_* は 2026.2.5 にはない設定
  - aws_http_max_conns_per_host, aws_http_max_idle_conns, aws_http_max_idle_conns_per_host がプロセス全体に効くようになる
  - 設定の読み込み（ LoadDefaultConfig ）は起動時に 1 回だけ行う。存在しないプロファイルは起動時に失敗する。リージョンが空の場合は最初のストリームで失敗する。静的キーも後続の認証情報源もない場合は最初のストリームで失敗する
  - 静的なキー（環境変数や認証情報ファイルで指定したもの）は起動時の LoadDefaultConfig で読み込み、起動後に環境変数や認証情報ファイルを更新しても次のストリームでは反映されない
  - @Hexa
- [FIX] 同じ type: error の結果をクライアントに 2 回送信するのを修正する
  - サービスハンドラーは type: error の結果を書かず、エラーを返すだけにする
  - type: error の結果は createSpeechHandler が書き、末尾に改行を付ける
  - リトライの対象となるエラーでは、リトライするかどうかを判断する前に type: error の結果を送らない
  - GCP の stream.Recv() が返したリトライの対象となるエラーの reason は、元のエラーの文字列だけになる
    - 以前は 1 行目に元のエラーと SERVER-DISCONNECTED が改行で連結された文字列、 2 行目に元のエラーを送っていた
  - @Hexa
- [FIX] systemd のユニットの再起動で、標準出力と標準エラー出力のログが切り詰められるのを修正する
  - 起動スクリプトで標準出力と標準エラー出力のログファイルを作成し、再起動時は既存のファイルへ追記する
  - 初回起動前に tmpfiles.d の設定でログのディレクトリを用意し、既存のディレクトリの所有者と権限も調整する
  - @Hexa

### misc

- [CHANGE] 音声データ読み込み時の処理を、処理の入出力の channel での共通化して、それによる拡張性を向上させる
  - 対象の処理は下記の 2 点
    - 受信パケットのヘッダー処理
    - silent packet 作成処理
  - @Hexa
- [CHANGE] 音声データ読み込み時の処理をオプション化して、他の処理が必要になった場合に対応しやすくする
  - オプション化した処理は下記の 2 点
    - 受信パケットのヘッダー処理
    - silent packet 作成処理
  - @Hexa
- [UPDATE] context 終了時に goroutine 内のブロッキング I/O をより確実に閉じるための closeOnDone 関数を追加する
  - @Hexa
- [UPDATE] opus 関連の struct を一つにまとめる
  - @Hexa

## 2026.2.5

**リリース日**: 2026-12-09

### misc

- [UPDATE] go.mod の Go のバージョンを 1.27.4 から 1.27.5 に上げる
  - @Hexa

## 2026.2.4

**リリース日**: 2026-11-11

### misc

- [UPDATE] go.mod の Go のバージョンを 1.27.3 から 1.27.4 に上げる
  - @Hexa
- [UPDATE] cloud.google.com/go/speech を v1.36.0 から v1.38.1 に上げる
  - @Hexa
- [UPDATE] github.com/aws/aws-sdk-go-v2 を v1.45.1 から v1.48.0 に上げる
  - @Hexa
- [UPDATE] github.com/aws/aws-sdk-go-v2/config を v1.33.2 から v1.33.18 に上げる
  - @Hexa
- [UPDATE] github.com/aws/aws-sdk-go-v2/service/transcribestreaming を v1.42.0 から v1.44.14 に上げる
  - @Hexa
- [UPDATE] github.com/aws/smithy-go を v1.28.1 から v1.28.9 に上げる
  - @Hexa
- [UPDATE] github.com/labstack/echo/v4 を v4.15.4 から v4.16.3 に上げる
  - @Hexa
- [UPDATE] github.com/pion/rtp を v1.10.5 から v1.10.6 に上げる
  - @Hexa
- [UPDATE] golang.org/x/exp を v0.0.0-20260824195058-e88cd73687aa から v0.0.0-20261109185158-a52e3aef5920 に上げる
  - @Hexa
- [UPDATE] golang.org/x/sync を v0.22.0 から v0.25.0 に上げる
  - @Hexa
- [UPDATE] google.golang.org/api を v0.297.0 から v0.312.0 に上げる
  - @Hexa
- [UPDATE] google.golang.org/grpc を v1.83.2 から v1.85.0 に上げる
  - @Hexa

## 2026.2.3

**リリース日: 2026-10-20

### misc

- [UPDATE] go.mod の Go のバージョンを 1.27.3 に上げる
  - @Hexa

## 2026.2.2

**リリース日: 2026-10-15

### misc

- [UPDATE] go.mod の Go のバージョンを 1.27.2 に上げる
  - @Hexa
- [UPDATE] GitHub Actions の staticcheck のバージョンを 2026.2.1 から 2026.2.2 に上げる
  - @Hexa

## 2026.2.1

**リリース日: 2026-09-02

### misc

- [UPDATE] go.mod の Go のバージョンを 1.27.1 に上げる
  - @Hexa
- [UPDATE] github.com/aws/aws-sdk-go-v2 を v1.43.6 から v1.45.1 に上げる
  - @Hexa
- [UPDATE] github.com/aws/aws-sdk-go-v2/config を v1.32.37 から v1.33.2 に上げる
  - @Hexa
- [UPDATE] github.com/aws/aws-sdk-go-v2/service/transcribestreaming を v1.38.3 から v1.42.0 に上げる
  - @Hexa
- [UPDATE] github.com/aws/smithy-go を v1.27.8 から v1.28.1 に上げる
  - @Hexa
- [UPDATE] golang.org/x/exp を v0.0.0-20260813180055-c1d0aacb2297 から v0.0.0-20260824195058-e88cd73687aa に上げる
  - @Hexa
- [UPDATE] google.golang.org/api を v0.293.0 から v0.297.0 に上げる
  - @Hexa
- [UPDATE] google.golang.org/grpc を v1.83.1 から v1.83.2 に上げる
  - @Hexa
- [UPDATE] GitHub Actions の staticcheck のバージョンを 2026.2rc1 から 2026.2.1 に上げる
  - @Hexa

## 2026.2.0

**リリース日: 2026-08-21

- [UPDATE] WithCredentialsFile は deprecated のため、credentials JSON の type を読み取り WithAuthCredentialsJSON で認証するよう変更する
  - @Hexa
- [UPDATE] deprecated な golang.org/x/net/http2/h2c をやめ、http.Server.Protocols で HTTP/2 over TCP を有効にする
  - @Hexa

### misc

- [UPDATE] go.mod の Go のバージョンを 1.27.0 に上げる
  - @Hexa
- [UPDATE] cloud.google.com/go/speech を v1.27.1 から v1.36.0 に上げる
  - @Hexa
- [UPDATE] github.com/aws/aws-sdk-go-v2 を v1.36.3 から v1.43.6 に上げる
  - @Hexa
- [UPDATE] github.com/aws/aws-sdk-go-v2/config を v1.29.14 から v1.32.37 に上げる
  - @Hexa
- [UPDATE] github.com/aws/aws-sdk-go-v2/service/transcribestreaming を v1.25.3 から v1.38.3 に上げる
  - @Hexa
- [UPDATE] github.com/aws/smithy-go を v1.22.3 から v1.27.8 に上げる
  - @Hexa
- [UPDATE] github.com/labstack/echo-contrib を v0.17.3 から v0.50.1 に上げる
  - @Hexa
- [UPDATE] github.com/labstack/echo/v4 を v4.13.3 から v4.15.4 に上げる
  - @Hexa
- [UPDATE] github.com/pion/rtp を v1.8.13 から v1.10.5 に上げる
  - @Hexa
- [UPDATE] github.com/rs/zerolog を v1.34.0 から v1.35.1 に上げる
  - @Hexa
- [UPDATE] github.com/stretchr/testify を v1.10.0 から v1.12.1 に上げる
  - @Hexa
- [UPDATE] golang.org/x/exp を v0.0.0-20250408133849-7e4ce0ab07d0 から v0.0.0-20260813180055-c1d0aacb2297 に上げる
  - @Hexa
- [UPDATE] golang.org/x/net を v0.39.0 から v0.58.0 に上げる
  - @Hexa
- [UPDATE] golang.org/x/sync を v0.13.0 から v0.22.0 に上げる
  - @Hexa
- [UPDATE] google.golang.org/api を v0.229.0 から v0.293.0 に上げる
  - @Hexa
- [UPDATE] google.golang.org/grpc を v1.71.1 から v1.83.1 に上げる
  - @Hexa
- [UPDATE] google.golang.org/protobuf を v1.36.6 から v1.36.12 に上げる
  - @Hexa
- [UPDATE] gopkg.in/ini.v1 を v1.67.0 から v1.67.3 に上げる
  - @Hexa
- [UPDATE] GitHub Actions の staticcheck のバージョンを 2026.1 から 2026.2rc1 に上げる
  - @Hexa

## 2026.1.7

**リリース日: 2026-07-10

### misc

- [UPDATE] go.mod の Go のバージョンを 1.26.5 にあげる
  - @Hexa

## 2026.1.6

**リリース日: 2026-06-03

### misc

- [UPDATE] go.mod の Go のバージョンを 1.26.4 にあげる
  - @Hexa

## 2026.1.5

**リリース日: 2026-05-11

### misc

- [UPDATE] go.mod の Go のバージョンを 1.26.3 にあげる
  - @Hexa

## 2026.1.4

**リリース日: 2026-04-09

### misc

- [UPDATE] go.mod の Go のバージョンを 1.26.2 にあげる
  - @Hexa

## 2026.1.3

**リリース日: 2026-03-11

### misc

- [UPDATE] go.mod の Go のバージョンを 1.26.1 にあげる
  - @Hexa

## 2026.1.2

**リリース日: 2026-02-17

- [UPDATE] VERSION を修正する
  - @Hexa

## 2026.1.1

**リリース日: 2026-02-17

### misc

- [UPDATE] go.mod の Go のバージョンを 1.26.0 にあげる
  - @Hexa
- [UPDATE] GitHub Actions の actions/checkout のバージョンを v6 に上げる
  - @Hexa
- [UPDATE] GitHub Actions の actions/setup-go のバージョンを v6 に上げる
  - @Hexa
- [UPDATE] GitHub Actions の staticcheck のバージョンを 2026.1 に上げる
  - @Hexa

## 2026.1.0

**リリース日: 2026-01-15

- [CHANGE] AWS SDK for Go v1 がサポート終了したため、このバージョンの SDK を使用していた awsv1 を削除する
  - @Hexa
- [CHANGE] 意図的な停止のため、context canceled による停止時は、ログを出さないように変更する
  - @Hexa
- [FIX] GOAWAY なしでクライアントとの接続が切断された場合に、goroutine が停止しない場合がある処理を修正する
  - @Hexa
- [FIX] gcp 指定時の切断時の client.Close 抜けを修正する
  - @Hexa

### misc

- [UPDATE] actions/checkout を v5 に上げる
  - @miosakuma

## 2025.5.0

**リリース日: 2025-07-09

- [UPDATE] サービスへの接続処理の前後で、クライアントの接続を識別可能な情報を付加したログを出力する
  - 識別情報として、クライアントから受信した sora-channel-id ヘッダーおよび sora-connection_id ヘッダー、また、AWS から受信した x-amzn-transcribe-session-id ヘッダーを出力
  - @Hexa

## 2025.4.1

**リリース日: 2025-06-23

- [FIX] 音声データ送信時に毎回ヘッダを送信していた不具合を修正する
  - @Hexa


## 2025.4.0

**リリース日: 2025-05-22

- [ADD] silent packet を無効にする `disable_silent_packet` の設定を追加する
  - デフォルトは `false`
  - true にした場合は、クライアントから音声データが送られてこない場合に、suzu から silent packet をサーバに送らない
    - そのため、クライアントから音声データが送られてこない場合には、一定時間でサーバから切断されることを想定している
  - @Hexa
- [ADD] クライアントから音声データが送られてこない場合に、suzu からサーバに silent packet を送信する際の送信間隔を指定する `time_to_wait_for_opus_packet_ms` の設定を追加する
  - デフォルトは `10000` （10 秒）
  - この設定値は `disable_silent_packet` が `false` に設定されている場合にのみ有効
  - @Hexa
- [CHANGE] リトライ時にクライアントから音声データが送られてきてからサーバに接続するように変更する
  - これまでは、suzu でのリトライ時にクライアントから音声データが送られてくる前にサーバに接続していたが、クライアントから音声データを受信してからサーバにリクエストを送信するように変更する
  - @Hexa

## 2025.3.0

**リリース日: 2025-05-09

- [UPDATE] aws, awsv1, awsv2 指定時に、接続時にサーバから送られてきた Session-Id をログ出力に追加する
  - @Hexa
- [ADD] リリースに linux arm64 を追加する
  - @voluntas

## 2025.2.0

**リリース日: 2025-05-08

- [ADD] リトライ対象の固定のエラー以外に、config.ini に設定したメッセージに該当するエラーメッセージ受信時にもリトライ対象とする `retry_targets` の設定を追加する
  - デフォルトは "" （未指定）
  - 対象のエラーメッセージを複数指定する場合はカンマ（,）区切りで指定する
    - 例: retry_targets = ERROR1,ERROR2,ERROR3
  - @Hexa

## 2025.1.0

**リリース日: 2025-05-07

- [ADD] ログのメッセージキー名を指定する `log_message_key_name` を追加する
  - デフォルトは `message`
  - @voluntas
- [ADD] ログのタイムスタンプキー名を指定する `log_timestamp_key_name` を追加する
  - デフォルトは `time`
  - @voluntas

### misc

- [CHANGE] GitHub Actions の ubuntu-latest を ubuntu-24.04 に変更する
  - @voluntas
- [UPDATE] go.mod の Go のバージョンを 1.24.2 にあげる
  - @Hexa @voluntas
- [UPDATE] GitHub Actions の staticcheck のバージョンを 2025.1.1 に上げる
  - @Hexa @voluntas

## 2024.11.0

- [CHANGE] suzu 実行時に指定する -service オプションのデフォルト値の **aws** で使用する AWS SDK for Go を、AWS SDK for Go v1 から AWS SDK for Go v2 に変更する
  - 以前のバージョンと同様に AWS SDK for Go v1 を使用する場合は、-service オプションで **awsv1** を指定する
  - awsv1 は、AWS SDK for Go v1 のサポート終了の 2025-07-31 を目処に廃止します
  - @Hexa
- [CHANGE] awsv1 指定時に、Region または Endpoint が見つからかなった場合は再接続は困難とみなし、クライアントへ {"type": "error", "reason": string} を送信して処理を終了するように変更する
  - @Hexa
- [CHANGE] aws, awsv2 指定時に、Region または Endpoint が見つからない等の OperationError が発生した場合は再接続は困難とみなし、クライアントへ {"type": "error", "reason": string} を送信して処理を終了するように変更する
  - @Hexa
- [CHANGE] gcp 指定時に、speech client 作成時にエラーが発生した場合は再接続は困難とみなし、クライアントへ {"type": "error", "reason": string} を送信して処理を終了するように変更する
  - @Hexa
- [ADD] `"domain": "suzu"` をログに含めるようにする
  - 複数のログを標準出力する際に判別できるようにする
  - @voluntas
- [ADD] デバッグコンソールログを出力する `debug_console_log` を追加する
  - デフォルト false
  - `debug` が `true` かつ `debug_console_log` が `true` の場合は、コンソールログにデバッグログを出力する
  - @voluntas
- [ADD] デバッグコンソールログを JSON 形式で出力する `debug_console_log_json` を追加する
  - デフォルトは false
  - @voluntas
- [ADD] ログローテーション時に圧縮するかをどうかを指定する `log_rotate_compress` を追加する
  - デフォルトは false
  - @voluntas
- [ADD] 受信した音声データを Ogg ファイルで保存するかを指定する `enable_ogg_file_output` を追加する
  - 保存するファイル名は、sora-session-id ヘッダーと sora-connection-id ヘッダーの値を使用して作成する
    - ${sora-session-id}-${sora-connection-id}.ogg
  - デフォルト値: false
  - @Hexa
- [ADD] 受信した音声データを Ogg ファイルで保存する場合の保存先ディレクトリを指定する ogg_dir を追加する
  - デフォルト値: .
  - @Hexa
- [ADD] AWS SDK for Go v2 対応を追加する
  - suzu 実行時に -service オプションを未指定にするか、-service オプションで awsv2、または、aws を指定すると AWS SDK for Go v2 を使用する
    - 実行例: ./bin/suzu -service awsv2
    - 実行例: ./bin/suzu -service aws
  - @Hexa
- [FIX] aws, awsv2 指定時に、config.ini に aws_profile が指定されていない場合でも、config.ini に指定された aws_region を使用するように修正する
  - @Hexa

## 2024.10.0

- [CHANGE] Amazon Transcribe 向けの minimum_confidence_score と minimum_transcribed_time が両方ともに無効（0）に設定されていた場合は、フィルタリングしない結果を返すように変更する
  - @Hexa

## 2024.9.0

- [CHANGE] Amazon Transcribe 向けの minimum_confidence_score と minimum_transcribed_time を独立させて、minimum_confidence_score が無効でも minimum_transcribed_time が有効な場合は minimum_transcribed_time でのフィルタリングが有効になるように変更する
  - @Hexa
- [CHANGE] フィルタリングの結果が句読点のみになった場合はクライアントに結果を返さないように変更する
  - @Hexa
- [CHANGE] サーバから切断された場合はリトライするように変更する
  - Amazon Transcribe のみ対象
  - @Hexa

## 2024.8.0

- [ADD] 採用する結果の信頼スコアの最小値を指定する minimum_confidence_score を追加する
  - Amazon Transcribe のみ有効
  - デフォルト値: 0（信頼スコアを無視する）
  - @Hexa
- [ADD] 採用する結果の最小発話期間（秒）を指定する minimum_transcribed_time を追加する
  - Amazon Transcribe のみ有効
  - デフォルト値: 0（最小発話期間を無視する）
  - @Hexa

## 2024.7.0

- [FIX] サービスへの接続が成功してもリトライカウントがリセットされない不具合を修正する
  - @Hexa
- [FIX] 解析結果だけでなくエラーメッセージの送信時にもリトライカウントをリセットしていたため、リトライ処理によってカウントがリセットされていた不具合を修正する
  - @Hexa
- [FIX] リトライ待ち時にクライアントから切断しようとすると、リトライ待ちで処理がブロックされているため切断までに時間がかかる不具合を修正する
  - @Hexa

## 2024.6.0

- [CHANGE] aws の再接続条件の exception に InternalFailureException を追加する
  - @Hexa

## 2024.5.1

- [FIX] リリース時の build 前に patch をあてるように修正する
  - @Hexa
- [ADD] リリース時の build を Makefile にまとめる
  - @Hexa

## 2024.5.0

- [FIX] 高ビットレートの音声データの場合に、解析結果が送られてこない不具合を修正する
  - @Hexa

## 2024.4.0

- [ADD] audio streaming header に対応する
  - @Hexa
- [ADD] クライアントから送られてくるデータにヘッダーが付与されている場合に対応する audio_streaming_header 設定を追加する
  - デフォルト値: false
  - @Hexa
- [CHANGE] silent packet の送信までのデフォルトの時間を 10 秒に変更する
  - @Hexa

## 2024.3.0

- [ADD] Amazon Transcribe からの結果の Results[].ResultId をクライアントに返す aws_result_id 設定を追加する
  - デフォルト値: false
  - @Hexa

## 2024.2.0

- [CHANGE] retry 設定を削除し、リトライ回数を指定する max_retry 設定を追加する
  - リトライしない場合は、max_retry を設定ファイルから削除するか、または、max_retry = 0 を設定する
  - デフォルト値: 0 （リトライ無し）
  - @Hexa
- [ADD] サービス接続時のエラーによるリトライまでの時間間隔を指定する retry_interval_ms 設定（ミリ秒間隔）を追加する
  - デフォルト値: 100 （100 ms）
  - @Hexa
- [ADD] サービス接続時の特定のエラー発生時に、リトライする仕組みを追加する
  - @Hexa
- [ADD] ハンドラーにリトライ回数を管理するメソッドを追加する
  - @Hexa
- [CHANGE] aws への接続時に、時間をおいて再接続できる可能性がある HTTP ステータスコードが 429 の応答の場合は、指定されたリトライ設定に応じて、再接続を試みるように変更する
  - @Hexa
- [CHANGE] aws、または、gcp への接続後にリトライ回数が max_retry を超えた場合は、{"type": "error", "reason": string} をクライアントへ送信する
  - @Hexa

## 2024.1.0

- [UPDATE] go.mod の Go のバージョンを 1.22.0 にあげる
  - @voluntas
- [CHANGE] サービス接続時にエラーになった場合は、Body が空のレスポンスを返すように変更する
  - @Hexa
- [CHANGE] サービス接続後にエラーになった場合は、{"type": "error", "reason": string} をクライアントへ送信するように変更する
  - @Hexa
- [CHANGE] aws の再接続条件の exception から InternalFailureException を削除する
  - @Hexa

## 2023.5.3

- [FIX] VERSION ファイルを tag のバージョンに修正する
  - @Hexa

## 2023.5.2

- [UPDATE] go.mod の Go のバージョンを 1.21.5 にあげる
  - @voluntas
- [FIX] stream 処理開始後のエラー時に、ログに出力される status code が実際にクライアントに送信した値になるように修正する
  - @Hexa

## 2023.5.1

- [FIX] HTTP/2 Rapid Reset 対策として Go 1.21.3 以上でリリースバイナリを作成するよう修正する
  - <https://groups.google.com/g/golang-announce/c/iNNxDTCjZvo>
  - @voluntas

## 2023.5.0

- [ADD] -V で VERSION ファイルを表示する
  - @voluntas
- [ADD] VERSION ファイルを追加する
  - @voluntas
- [ADD] `h2c` を有効にするため `https` を追加する
  - @voluntas
- [ADD] exporter で HTTPS を有効にする `exporter_https` を追加する
  - @voluntas
- [CHANGE] コンソールログの日付フォーマットを修正する
  - @voluntas
- [CHANGE] lumberjack を公式に戻す
  - @voluntas
- [UPDATE] go.mod, Github Actions で使用する Go のバージョンを 1.21.0 にあげる
  - @Hexa

## 2023.4.0

- [CHANGE] サンプル設定ファイル名を変更する
  - @voluntas
- [CHANGE] 起動時のポート番号の表示を削除する
  - @Hexa
- [FIX] 標準出力へのログ出力の書式を修正する
  - @Hexa
- [FIX] サポート外の Language Code が送られてきた場合のエラーを修正する
  - @Hexa
- [FIX] HTTP リクエストの待ち受けアドレスの指定に、listen_addr の値を使用するように修正する
  - @Hexa

## 2023.3.0

- [ADD] 受信した解析結果を操作できる OnResultFunc を追加する
  - @Hexa
- [CHANGE] サービス毎に OnResultFunc 処理を指定できるようにするために Handler を struct に変更する
  - @Hexa
- [ADD] 受信した最終的な解析結果のみをクライアントに返す処理と、この処理を有効にする設定を追加する
  - final_result_only = true を設定した場合は、解析結果が下記の場合の結果を返さない
    - AWS の場合: is_partial = true の場合はクライアントに結果を返さない
    - GCP の場合: is_final = false の場合はクライアントに結果を返さない
  - @Hexa
- [FIX] パケット読み込みの停止時に goroutine が停止しない場合がある処理を修正する
  - @Hexa
- [CHANGE] 設定ファイルを toml から ini に変更する
  - @Hexa
- [CHANGE] ログの key を snake case で統一する
  - @Hexa
- [UPDATE] 使用していない log_debug を削除する
  - @Hexa
- [CHANGE] http2_fullchain_file, http2_privkey_file, http2_verify_cacert_path の設定を tls_fullchain_file, tls_privkey_file, tls_verify_cacert_path に変更する
  - @Hexa
- [ADD] log_rotate 関連の設定を追加する
  - @Hexa
- [ADD] Pion の oggwriter.go を追加する
  - @Hexa
- [CHANGE] HTTP リクエストのログを zerolog の書式で出力するように変更する
  - @Hexa
- [CHANGE] debug=false で log_stdout=true の場合は標準出力に JSON でログ出力させる
  - @Hexa
- [FIX] ログ出力時のタイムスタンプを UTC に修正する
  - @Hexa
- [CHANGE] リリースバイナリの作成時には CGO_ENABLED=0 を指定する
  - @Hexa

## 2023.2.0

- [CHANGE] log_stdout = true の場合はログをファイルに出力しないように変更する
  - @Hexa
- [UPDATE] パッチで変更していた使用していないメソッド内の変更を削除する
  - @Hexa
- [CHANGE] GCP を使用する場合のクライアントに送信される結果から channel_id の項目を削除する
  - @Hexa
- [CHANGE] 設定ファイルで指定されている音声解析サービスからの結果項目をクライアントへ送信する結果に含める
  - 現在設定ファイルで指定可能な項目は下記の通り
    - AWS: channel_id, is_partial
    - GCP: is_final, stability
  - @Hexa
- [UPDATE] go.mod, Github Actions で使用する Go のバージョンを 1.20 にあげる
  - @Hexa
- [UPDATE] Github Actions で使用する staticcheck のバージョンを 2023.1.2 にあげる
  - @Hexa
- [CHANGE] 特定のエラーでサーバから切断された際に再度接続する処理を追加する
  - 再接続対象のエラーは下記の通り
    - AWS: LimitExceededException, InternalFailureException
    - GCP: OutOfRange, InvalidArgument, ResourceExhausted
  - @Hexa
- [ADD] サーバから切断された際に再度接続する処理の有無を指定する設定を追加する
  - @Hexa

## 2023.1.0

**祝リリース**
