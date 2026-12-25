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

[suzu.service](../script/suzu.service) は、Ubuntu 20.04 LTS 以降の systemd に対応しています。

### 初回導入

ユニットは `User=sora` と `Group=sora` のユーザーとグループで実行されます。
このユーザーとグループを事前に用意してください。
次のコマンドは、サービス専用の `sora` ユーザーとグループを新しく作る例です。
すでに `sora` ユーザーがある場合は、作成し直さずに使えます。

```console
$ sudo groupadd --system sora
$ sudo useradd --system --gid sora --no-create-home --shell /usr/sbin/nologin sora
```

ユニットの `User=sora` と `Group=sora` に合わせて、サービス用のファイルと、その配置先のディレクトリの所有者を `sora:sora` にします。
リポジトリで[バイナリをビルド](#ビルド) し、[設定ファイルを作成](#設定ファイル)してください。
`/home/sora/suzu` と `/home/sora/suzu/bin` を `sora:sora` 所有のディレクトリとして作成します。
次のコマンドは、リポジトリルートで実行します。

```console
$ sudo install -o sora -g sora -m 0755 -d /home/sora/suzu
$ sudo install -o sora -g sora -m 0755 -d /home/sora/suzu/bin
$ sudo install -o sora -g sora -m 0755 bin/suzu /home/sora/suzu/bin/suzu
$ sudo install -o sora -g sora -m 0644 config.ini /home/sora/suzu/config.ini
$ sudo install -D -m 0644 script/suzu.conf /etc/tmpfiles.d/suzu.conf
$ sudo systemd-tmpfiles --create /etc/tmpfiles.d/suzu.conf
$ sudo install -D -m 0644 script/suzu.service /etc/systemd/system/suzu.service
$ sudo install -D -m 0755 script/suzu-start.sh /home/sora/suzu/suzu-start.sh
$ sudo chown sora:sora /home/sora/suzu/suzu-start.sh
$ sudo systemctl daemon-reload
```

`bin/suzu` と `config.ini` を所定パスへ配置しないと、サービスは起動できません。
起動スクリプトは `-C` だけを指定するので、`-service` の既定値 `aws` が使われます。
GCP を使う場合は、起動スクリプトの Suzu の実行行に `-service gcp` を追加してください。
ユニットの `ExecStart` は起動スクリプトを実行する設定のままにします。

### ディレクトリと所有者

`/home/sora/suzu` は、既定のログ出力先でもあります。
`install -d` で `/home/sora/suzu` と `/home/sora/suzu/bin` をサービス用のディレクトリとして作成し、所有者を `sora:sora` に揃えます。
コピー先のファイルに所有者を指定しても、`install -D` が自動作成した親ディレクトリの所有者は `sora:sora` になりません。そのため、親ディレクトリは `-d` で先に作成します。
`/var/log/suzu` は、存在しない場合は作成され、存在する場合も `sora:sora` の所有者と
`0755` の権限に調整されます。

`/etc/systemd/system/suzu.service` は root 所有のままにします。
起動スクリプトは `/bin/bash` が読み取るだけなので、root 所有の `0755` でも起動できます。
この手順では、サービス用のファイルの配置方針に合わせて、所有者を `sora:sora` に揃えます。

### 起動と更新

初回起動と自動起動の設定をする場合は、次を実行してください。

```console
$ sudo systemctl enable --now suzu.service
```

サービスを更新する場合は、更新するファイルだけを用意してください。
リポジトリルートで、次のコマンドを実行します。

```console
$ sudo install -o sora -g sora -m 0755 -d /home/sora/suzu
$ sudo install -o sora -g sora -m 0755 -d /home/sora/suzu/bin
$ sudo install -D -m 0644 script/suzu.conf /etc/tmpfiles.d/suzu.conf
$ sudo systemd-tmpfiles --create /etc/tmpfiles.d/suzu.conf
$ sudo install -D -m 0644 script/suzu.service /etc/systemd/system/suzu.service
$ sudo install -D -m 0755 script/suzu-start.sh /home/sora/suzu/suzu-start.sh
$ sudo chown sora:sora /home/sora/suzu/suzu-start.sh
$ sudo systemctl daemon-reload
```

バイナリを更新する場合は、次のコマンドで置き換えます。

```console
$ sudo install -o sora -g sora -m 0755 bin/suzu /home/sora/suzu/bin/suzu
```

新しい `config.ini` に置き換える場合だけ、次の手順で反映してください。
すでに `/home/sora/suzu/config.ini` の設定を使っている場合は、置き換えずに残します。
稼働中の設定ファイルは、停止中のサービスから退避します。

```console
$ sudo systemctl stop suzu.service
$ sudo mv -n /home/sora/suzu/config.ini /home/sora/suzu/config.ini.bak
$ sudo test ! -e /home/sora/suzu/config.ini
$ sudo install -o sora -g sora -m 0644 config.ini /home/sora/suzu/config.ini
```

`mv -n` は既存の退避ファイルを上書きしません。
退避先がすでにある場合は、上の `test` が失敗して配置を中止します。
その場合は、退避先の名前を変えてから配置してください。
`config.ini` を置き換えず、バイナリだけを更新したい場合は、停止せずに次のコマンドで再起動できます。

```console
$ sudo systemctl restart suzu.service
```

ユニットファイルを置き換えた場合は、適用前に `systemctl daemon-reload` を実行してください。
稼働中のサービスに新しい設定とバイナリを反映する場合は、次を実行してください。

```console
$ sudo systemctl restart suzu.service
$ sudo systemctl enable suzu.service
```

### ログと終了コード

起動スクリプトが `/var/log/suzu/stdout.log` と `/var/log/suzu/stderr.log` を開き、
標準出力と標準エラー出力を追記します。`sora` の権限でファイルを作成し、
`exec` で Suzu に置き換わると、Suzu の終了コードとシグナルによる終了がそのまま systemd に伝わります。
いったん作成したログファイルには、再起動後も同じ末尾から追記します。
これにより、再起動しても前回のクラッシュの記録を残します。

ログファイルは自動では切り詰められず、ローテーションも行われません。容量を抑える設定もありません。
ログをローテーションする場合は、Suzu が起動時に開いたファイル記述子を使い続けることに注意してください。
rename 方式では古いファイルに書き続けます。`logrotate` を使う場合は、例えば `copytruncate` を指定するか、ローテーション時に Suzu を再起動して、ファイルを開き直してください。
この二つのログは、zerolog のログのローテーション設定とは別に扱います。

ユニットの `LogsDirectory=suzu` は、システムのログディレクトリの所有者を
`User=sora` のサービスのユーザーに保つために残しています。
tmpfiles.d の設定は、起動前にディレクトリを用意し、既存のディレクトリの所有者と権限を調整するために使います。
ユニットに `StandardOutput=append:` がないので、`LogsDirectory=suzu` は `ExecStart` より前に `/var/log/suzu` を作成し、所有権を調整します。

ログディレクトリの所有者や権限の不足、`sora` に書き込み権限のないファイルなどで
標準出力と標準エラー出力のどちらかを開けない場合、起動スクリプトは Suzu を起動せず、
終了コード 1 で終わります。`Restart=on-failure` かつ `RestartPreventExitStatus=1` なので、
自動再試行は行われません。ログの出力先を直して手動で起動し直します。

終了コード 1 の場合は自動再試行されません。それ以外の失敗は、`Restart=on-failure` により 60 秒後に再試行されます。
例えば、ログファイルを開けた後にバイナリが見つからない場合は終了コード 127 になり、再試行の対象です。
起動に失敗した場合は、標準出力の既定の出力先である journal を `journalctl -u suzu.service` で確認し、
ファイルを開いた後の起動失敗と Suzu のエラーは `/var/log/suzu/stderr.log` も確認してください。

ユニットは標準出力と標準エラー出力の出力先を指定していないため、起動直後は journal に出力します。
起動スクリプトがファイルを開くと、Suzu の標準出力と標準エラー出力はログファイルに出力されます。
起動できたことを確認するだけなら `systemctl status suzu.service` を使えますが、
Suzu の出力は `journalctl` だけでは見られません。

### zerolog のログ

zerolog のログの出力先は、設定ファイルのデフォルトセクションの
`log_dir`、`log_name`、`log_stdout` で決めます。セクション名は付けません。
既定の `log_dir = .` では、`log_name = suzu.jsonl` のログファイルが、
`WorkingDirectory=/home/sora/suzu` の下の `/home/sora/suzu/suzu.jsonl` に置かれます。

`config_example.ini` から作った `config.ini` で zerolog のログを同じディレクトリに置く場合は、
次の 3 行を既存のデフォルトセクション内で書き換えてください。

```ini
log_dir = /var/log/suzu
log_name = suzu.jsonl
log_stdout = false
```

`log_dir` へファイルでログを出力する場合は、起動時にそのディレクトリが存在している必要があります。
`log_stdout = true` の場合は、zerolog のログをファイルには書かず、標準出力に書きます。
`log_dir` のディレクトリは検査せず、zerolog のログを起動スクリプトの `/var/log/suzu/stdout.log` に混ぜます。
`debug = true` かつ `debug_console_log = true` の場合も、`log_dir` を検査せず、
コンソールログを標準出力へ出すため、`stdout.log` に混ざります。
デバッグコンソールの出力形式を選ぶ `debug_console_log_json` は、この場合の出力先を変えません。
