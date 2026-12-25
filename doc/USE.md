# Suzu の使い方

## バイナリ

### パッケージ

https://github.com/shiguredo/suzu/releases から最新バイナリをダウンロードしてください。

### ビルド

**Go 1.21 以降が必要です**

```console
$ make
```

`bin/suzu` が生成されます。

## 設定ファイル

config_example.ini をコピーして、AWS や GCP の設定をしてください

```console
$ cp config_example.ini config.ini
```

### audio_streaming_header について

config.ini の `audio_streaming_header` は、`true` を推奨します。
クライアントがヘッダーを付与する場合は、必ず `true` を指定してください。

## 開発環境での利用

HTTPS 設定無効にすることで HTTP/2 over TCP (h2c) での通信が利用できます。
この場合は証明書の設定は不要です。

### Suzu 側の設定

```ini
https = false
```

### Sora 側の設定

HTTP にすることで HTTP/2 over TCP (h2c) を利用して接続しに行きます。

```ini
audio_streaming_url = http://192.0.2.10:5890/speech
```

## Amazon Transcribe を利用する

-service で `aws` を指定することで AWS Transcribe が利用されます。

```
$ ./bin/suzu -C config.ini -service aws
```

AWS Transcribe を利用するに当たっての注意事項は [AWS.md](AWS.md) をご確認ください。

## Google Speech To Text を利用する

-service で `gcp` を指定することで GCP Speech-to-Text が利用されます。

```
$ ./suzu -C config.ini -service gcp
```

GCP Speech-to-Text を利用するに当たっての注意事項は [GCP.md](GCP.md) をご確認ください。

## デバッグ機能

### /test

実際に音声解析サーバーにパケットを流しません。送られてきた音声のバイナリサイズをプッシュ通知で送り返します。

### /dump

この URL を Sora の audio_streaming_url を指定すると、
音声ストリーミングに流れてくる音声データを JSON 形式でダンプします。

## systemd で起動する

`script/suzu.service` を使用するには、systemd 240 以降が必要です。
初回起動の前に、tmpfiles.d の設定で `/var/log/suzu` を作成してください。
標準出力と標準エラー出力のファイルを開く処理は、`LogsDirectory=` によるディレクトリの
作成や `ExecStartPre` より先に行われるため、事前にディレクトリを用意する必要があります。

```console
$ sudo install -D -m 0644 script/suzu.conf /etc/tmpfiles.d/suzu.conf
$ sudo systemd-tmpfiles --create /etc/tmpfiles.d/suzu.conf
```

これで `sora:sora` の所有者と `0755` の権限でディレクトリが作られます。
その後、ユニットを配置して初回起動を行います。
以後、systemd は起動のたびに既存の `/var/log/suzu/stdout.log` と
`/var/log/suzu/stderr.log` に標準出力と標準エラー出力を追記し、
再起動しても前回のクラッシュの記録を残します。

zerolog のログの出力先は、サービスを起動する前に設定ファイルのデフォルトセクションの
`log_dir`、`log_name`、`log_stdout` で決めます。セクション名は付けません。
既定の `log_dir = .` では、`WorkingDirectory=/home/sora/suzu` に置かれるため、
標準出力と標準エラー出力のログとは別のファイルになります。
`config_example.ini` から作った設定ファイルで zerolog のログを同じディレクトリに置く場合は、
次の 3 行を既存のデフォルトセクション内で書き換えてください。

```ini
log_dir = /var/log/suzu
log_name = suzu.jsonl
log_stdout = false
```

`log_dir` は起動時に存在している必要があります。
`log_stdout = true` では zerolog のログをファイルに書かず標準出力に出すため、
`StandardOutput=append:` の `/var/log/suzu/stdout.log` に zerolog のログが混ざります。
