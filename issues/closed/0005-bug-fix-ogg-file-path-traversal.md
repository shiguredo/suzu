# Ogg ファイルの出力で、リクエストヘッダーの値によって ogg_dir の外にファイルを作成できる

- Created: 2026-11-17
- Completed: 2026-12-01
- Branch: feature/fix-ogg-file-path-traversal
- Polished: 2026-11-30

## 目的

`enable_ogg_file_output` が有効なとき、Ogg ファイルを `ogg_dir` の中にだけ作成するようにする。現状はリクエストヘッダーの値をそのままファイル名に使うため、値に `../` などを含めると、`ogg_dir` の外に末尾が `.ogg` のファイルを作成・上書きできる。

## 現状

- `handler.go` の `opus2ogg` は、`EnableOggFileOutput` が有効なとき、`fmt.Sprintf("%s-%s.ogg", header.SoraSessionID, header.SoraConnectionID)` でファイル名を組み立て、`path.Join(c.OggDir, fileName)` のパスを `os.Create` で開く。
- `header.SoraSessionID` と `header.SoraConnectionID` は、`newSoraHeader` がリクエストヘッダーの `sora-session-id` と `sora-connection-id` から取り出した値で、どこでも検証していない。
- `path.Join` はパスを正規化するため、値に `../` を含めると `ogg_dir` より上のディレクトリを指す。`/` を含めるとサブディレクトリを指す。
- `os.Create` は既存のファイルを切り詰めて開くため、末尾が `-<sora-connection-id>.ogg` になる既存のファイルを上書きできる。
- Suzu は、`https = true` かつ `tls_verify_cacert_path` を設定している場合を除き、待ち受けに到達できる誰からでもリクエストを受け付ける。
- `opus2ogg` を呼ぶのは `AmazonTranscribeV2Handler.Handle` と `SpeechToTextHandler.Handle` で、`-service aws`、`awsv2`、`gcp` が該当する。`awsv2` は `aws` と同じハンドラーに登録されている。
- `opus2ogg` は音声を受信する前に Ogg ファイルを作成するため、外部サービスに接続しなくてもファイルは作成される。
- `enable_ogg_file_output` の既定値は false。

### 再現手順

1. `enable_ogg_file_output = true` と、`ogg_dir` に任意のディレクトリを設定し、`-service aws` で起動する。
2. HTTP/2 で `POST /speech` に、`sora-session-id: ../escaped`、`sora-connection-id: x`、`sora-audio-streaming-language-code: ja-JP` のヘッダーを付けて、空のボディで送る。
3. `ogg_dir` の親ディレクトリに `escaped-x.ogg` が作成される。

## 設計方針

- `handler.go` の `opus2ogg` で、`EnableOggFileOutput` が有効な場合に限り、Ogg ファイル名に使う `sora-session-id` と `sora-connection-id` の値が、パスの区切り文字 (`/` と `\`) と `..` を含まないことを検証する。
  - `path.Join` は `..` を 1 つだけ含む値でもパスを正規化するため、区切り文字だけを禁止しても `ogg_dir` の外に出られる。`..` も禁止する。
  - 区切り文字と `..` を禁止すれば、`path.Join` の結果は常に `ogg_dir` の直下になる (`path.Join(c.OggDir, "<session>-<connection>.ogg")` の結果のディレクトリは `c.OggDir` と一致する)。
  - 代償として `..` を含むが `ogg_dir` の外に出ない値 (`..-x` など) も拒否する。Sora が発行するセッション ID とコネクション ID (英数字の識別子) は `..` や区切り文字を含まないため、この制約は受け入れる。
- 検証は、ファイル名を組み立てて `os.Create` に渡す直前の 1 箇所で行う。`opus2ogg` の外に検証用の関数を切り出す場合も、`opus2ogg` から呼ぶ形にして、ファイルパスを組み立てる処理と検証を離さない。
- 検証に失敗した場合は、`os.Create` が失敗した場合と同じく `nil, err` を返す。エラーは `os.Create` の失敗と同じく `errors.New` などで作った固定の文言のエラーとし、`errors.Is` で判定できる package 非公開のエラー値にする。
- 検証の失敗は `*SuzuError` でも `*SuzuConfError` でもないため、`createSpeechHandler` は応答を書かずにエラーを返し、アダプター (`middleware.go` の `errorHandlerFunc.ServeHTTP`) がステータスコード 500 と `{"message":"Internal Server Error"}` を返す。アクセスログの error にも検証用のエラーの文言が出る。リトライの対象にもならない。
  - 応答ヘッダーを送る `flushResponse` は `serviceHandler.Handle` が成功した後にしか呼ばれず、`opus2ogg` の失敗はその前なので、アダプターの時点でヘッダーは未送信になる。
  - クライアントが送ったヘッダーの値の誤りを 400 として返す対応は、既存の `os.Create` の失敗 (権限がないなど) と同じ経路にそろえるため、この issue では行わず、別 issue とする。
- 修正前の挙動は、h2c のクライアント、`-service aws` と `gcp`、`DisableSilentPacket: true`、空のボディ、`sora-session-id: ../escaped`、`sora-connection-id: x` の条件で実測した。ステータスコード 200 と空のボディで終了し、`ogg_dir` の親ディレクトリに `escaped-x.ogg` (0 バイト) が作られた。このとき `opus2ogg` は成功し、外部サービスへの接続待ちの間に `ctx` が終わって `io.EOF` を返す経路 (`createSpeechHandler` の `io.EOF` の分岐) を通っている。
- ヘッダーが空の場合 (`sora-session-id` や `sora-connection-id` が空) は、区切り文字も `..` も含まないため検証を通る。空のヘッダーはサーバー側の状態を壊さない (`-<connection>.ogg` や `.ogg` が作られるだけで、`ogg_dir` の外には出ない)。この挙動は現状のまま変えない。
- `sora-session-id` と `sora-connection-id` のそれぞれに不正な値を含むリクエストを送り、Ogg ファイルが作成されず、エラーが返ることを確認するテストを追加する。テストは次の 2 つとする。
  - `opus2ogg` を直接呼ぶテスト (`handler_test.go` の `TestOggFileWriting` と同じ形) で、`sora-session-id` と `sora-connection-id` のそれぞれに `../escaped`、`a/b`、`a\b`、`..` を入れた値を渡す。返りのエラーが検証用のエラー値 (`errors.Is`) であり、`ogg_dir` にファイルが作成されていないことを確認する。
    - 検証に失敗すると、`opus2ogg` は `io.Pipe` を開いたままエラーを返す。`opus2ogg` は `closeOnDone` で `ctx` の終了時にも `io.Pipe` を閉じるため、テストでは `defer cancel()` などで `ctx` を確実に終了させ、テスト終了後に goroutine が残らないようにする (既存の `os.Create` 失敗の経路と同じ扱い)。
  - `server_test.go` の `TestServerOggFileOutput` と同じ形 (本物の HTTP/2 クライアントと h2c サーバー、`-service aws`、空のボディ、`DisableSilentPacket: true`) で、`sora-session-id` を `../escaped`、`sora-connection-id` を `x` にしたリクエストを送る。次を確認する。
    - ステータスコードが 500 で、ボディが `{"message":"Internal Server Error"}` であること。`writeJSONError` は末尾に改行を付けるため、期待する文字列は改行込みの `{"message":"Internal Server Error"}\n` になる (`assert.JSONEq` か改行込みの `assert.Equal` で比較する)
    - `os.ReadDir(config.OggDir)` が空であること
    - `ogg_dir` の親ディレクトリに `escaped-x.ogg` が存在しないこと (`os.Stat` で確認する)。`ogg_dir` は `t.TempDir()` を直接使うと親ディレクトリがテスト用の一時領域になるため、`t.TempDir()` の下に `ogg` サブディレクトリを作って `ogg_dir` に指定し、その親で確認する。

## 完了条件

- `enable_ogg_file_output = true` のとき、`sora-session-id` または `sora-connection-id` にパスの区切り文字 (`/` と `\`) または `..` を含むリクエストで、Ogg ファイルが作成されない。
- 上記のリクエストで、`opus2ogg` が package 非公開の検証用のエラー値を返す。
- サーバー経由では、`opus2ogg` の失敗をアダプターが受け取り、ステータスコード 500 と `{"message":"Internal Server Error"}` を返す。
- 上記を確認するテストが 2 つ (直接呼ぶテストとサーバー経由のテスト) ある。サーバー経由のテストは、`ogg_dir` にファイルが作られず、`ogg_dir` の親にも `escaped-x.ogg` が作られないことを確認する。
- 既存のテスト (`handler_test.go` の `TestOggFileWriting` の `success` と、`server_test.go` の `TestServerOggFileOutput`) が、これまでどおり Ogg ファイルを作成することを確認する。これらのテストが使うヘッダー値 (`C2TFB1QBDS4WD5SX317SWMJ6FM` など) は、区切り文字も `..` も含まないため、検証で弾かれない。
- `make test` が通る。

## 解決方法

- `handler.go` に `oggFilePath` と `containsPathSeparatorOrParentDir` を追加し、`opus2ogg` はファイル名を組み立てて `os.Create` に渡す直前に `oggFilePath` を呼ぶようにした
  - `sora-session-id` と `sora-connection-id` のどちらかがパスの区切り文字 (`/` と `\`) または `..` を含む場合は、`errInvalidOggFileName` を返してファイルを作成しない
  - 検証の失敗は `os.Create` の失敗と同じく `nil, err` を返す。アダプター (`errorHandlerFunc.ServeHTTP`) がステータスコード 500 と `{"message":"Internal Server Error"}` を返し、アクセスログの error に検証用のエラーの文言が出る
  - 空のヘッダーは、区切り文字も `..` も含まないため、従来どおり検証を通る
- `handler_test.go` の `TestOggFileWriting` に `invalid file name` サブテストを追加した
  - `../escaped`、`a/b`、`a\b`、`..` を `sora-session-id` と `sora-connection-id` のそれぞれに入れた 8 ケースで、`errors.Is(err, errInvalidOggFileName)` が成り立つこと、読み手を返さないこと、`ogg_dir` とその親ディレクトリにファイルが作成されないことを確認する
- `server_test.go` に `TestServerOggFileOutputWithInvalidFileName` を追加した
  - `TestServerOggFileOutput` と同じ構成 (h2c のクライアント、`-service aws`、空のボディ、`DisableSilentPacket: true`) で `sora-session-id: ../escaped` を送り、ステータスコード 500、本文 `{"message":"Internal Server Error"}\n`、`ogg_dir` が空、`ogg_dir` の親に `escaped-x.ogg` が作成されないことを確認する
- `make test` (`go test -v --race`)、`go vet`、`gofmt`、`staticcheck` は問題なし
- 実環境で curl (`--http2-prior-knowledge`) で確認した
  - `sora-session-id: ../escaped` のリクエストはステータスコード 500 と `{"message":"Internal Server Error"}` になり、`ogg_dir` の外にファイルは作成されない
  - `sora-session-id: abcdefghijk`、`sora-connection-id: x` のリクエストはステータスコード 200 になり、`ogg_dir` の直下に `abcdefghijk-x.ogg` が作成される
- クライアントに返るステータスコードは変えない。検証の失敗は既存の `os.Create` の失敗と同じ経路で 500 になる。ヘッダーの値の誤りを 400 として返す対応は、クライアントの誤りに対する応答の設計を伴うため、この issue の範囲外とする
