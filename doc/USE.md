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

[suzu.service](<../script/suzu.service>) は、Ubuntu 20.04 LTS 以降の systemd に対応しています。

リポジトリルートで次のコマンドを実行し、tmpfiles.d の設定を配置して
ログのディレクトリを準備し、ユニットと起動スクリプトを配置してください。

```console
$ sudo install -D -m 0644 script/suzu.conf /etc/tmpfiles.d/suzu.conf
$ sudo systemd-tmpfiles --create /etc/tmpfiles.d/suzu.conf
$ sudo install -D -m 0644 script/suzu.service /etc/systemd/system/suzu.service
$ sudo install -D -m 0755 script/suzu-start.sh /home/sora/suzu/suzu-start.sh
$ sudo systemctl daemon-reload
```

`/var/log/suzu` が存在しない場合は作成され、存在する場合も `sora:sora` の所有者と
`0755` の権限に調整されます。

`/etc/systemd/system/suzu.service` は root 所有のままにします。
起動スクリプトはサービスから読み込むため、所有者を `sora:sora` にします。
`install` を root で実行した場合は、所有者を次のコマンドでそろえてください。

```console
$ sudo chown sora:sora /home/sora/suzu/suzu-start.sh
```

既存のユニットファイルを置き換えた場合も、必ず `daemon-reload` を実行してください。
`daemon-reload` しないままでは、読み込まれている旧いユニットが使われます。

初回起動と自動起動の設定を行う場合は、次を実行します。

```console
$ sudo systemctl enable --now suzu.service
```

すでにサービスが動作している場合は、次の順で新しいユニットを反映します。

```console
$ sudo systemctl restart suzu.service
$ sudo systemctl enable suzu.service
```

`enable` だけでは、読み込み済みのユニットや稼働中のプロセスは変わりません。
起動スクリプトが `/var/log/suzu/stdout.log` と `/var/log/suzu/stderr.log` を開き、
標準出力と標準エラー出力を書き込みます。`sora` の権限でファイルを作成し、
`exec` で Suzu に置き換わるため、終了コードとシグナルは Suzu から継承されます。
初回起動時にログファイルがなければ作成され、以後の起動では既存のファイルに追記されます。
これにより、再起動しても前回のクラッシュの記録を残します。

ユニットの `LogsDirectory=suzu` は、システムのログディレクトリの所有者を
`User=sora` のサービスのユーザーに保つために残しています。
ログファイルは起動スクリプトが開くので、初回起動前に tmpfiles.d の設定でディレクトリを用意します。

ログディレクトリの所有者や権限の不足、`sora` に書き込み権限のないファイルなどで
標準出力と標準エラー出力のどちらかを開けない場合、起動スクリプトは Suzu を起動せず、
終了コード 1 で終わります。`Restart=on-failure` かつ `RestartPreventExitStatus=1` なので、
自動再試行は行われません。ログの出力先を直して手動で起動し直してください。

zerolog のログの出力先は、設定ファイルのデフォルトセクションの
`log_dir`、`log_name`、`log_stdout` で決めます。セクション名は付けません。
既定の `log_dir = .` では、`log_name = suzu.jsonl` のログファイルが、
`WorkingDirectory=/home/sora/suzu` の下の `/home/sora/suzu/suzu.jsonl` に置かれます。
標準出力と標準エラー出力のログとは別のファイルになります。

`config_example.ini` から作った `config.ini` で zerolog のログを同じディレクトリに置く場合は、
次の 3 行を既存のデフォルトセクション内で書き換えてください。

```ini
log_dir = /var/log/suzu
log_name = suzu.jsonl
log_stdout = false
```

`log_dir` へファイルでログを出力する場合は、起動時にそのディレクトリが存在している必要があります。
上の設定例では、`/var/log/suzu` に `suzu.jsonl` ができます。
`log_stdout = true` の場合は、zerolog のログをファイルには書かず、標準出力に書きます。
そのため、起動スクリプトの `/var/log/suzu/stdout.log` に zerolog のログが混ざります。
`debug = true` かつ `debug_console_log = true` の場合は、コンソールログを標準出力へ出すため、
`stdout.log` に混ざります。デバッグコンソールの出力形式を選ぶ `debug_console_log_json` は、
この場合の出力先を変えません。
