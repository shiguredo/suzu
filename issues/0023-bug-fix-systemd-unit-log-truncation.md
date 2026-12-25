# systemd のユニットが再起動のたびに標準出力と標準エラー出力のログを切り詰める

- Created: 2026-11-20
- Completed: {YYYY-MM-DD}
- Branch: feature/fix-systemd-unit-log-truncation
- Polished: 2026-11-24

## 目的

Suzu がクラッシュして systemd が再起動しても、クラッシュの原因 (panic のスタックトレースなど) を残せるようにする。

## 現状

- `script/suzu.service` の `ExecStart` は、`/bin/bash -c '... 2>/var/log/suzu/stderr.log 1>/var/log/suzu/stdout.log'` でリダイレクトしている。`>` は起動のたびにファイルを空にする。
- `Restart=on-failure` と `RestartSec=60s` を設定しているため、panic で終了 (終了コード 2) すると 60 秒後に再起動し、そのときに panic のスタックトレースを含む stderr.log が消える。
  - goroutine の中の panic (recover されない) は Go のランタイムが標準エラー出力に出すため、zerolog のログには残らない。
- `LogsDirectory=suzu` で `/var/log/suzu` を作っているが、zerolog のログは `log_dir` に従って出力され、`log_dir` の既定の `.` では `WorkingDirectory` の `/home/sora/suzu` に出力される。ユニットとログの設定の意図が合っていない。
- `KillMode=control-group` は既定値と同じである。

## 設計方針

- 古い systemd でも動くよう、`append:` を指定した `StandardOutput=` と `StandardError=` は使わない。systemd のバージョンによって起動方法を変えない。
- `script/suzu-start.sh` が標準出力と標準エラー出力を `/var/log/suzu/stdout.log` と `/var/log/suzu/stderr.log` に追記するため、ログファイルを開く。開く前にシェルやコマンドで出力しない。`exec` で Suzu に置き換え、サービスから見えるプロセスをシェルに置き換えない。Suzu の終了コードとシグナルによる終了はそのまま systemd に伝える。
- `ExecStart` は `/bin/bash /home/sora/suzu/suzu-start.sh` とし、ログファイルを開けない場合は Suzu を起動せず、終了コード 1 で終わる。Suzu の起動自体に失敗した場合は、標準出力と標準エラー出力のログファイルが開けるようになった後の失敗を、ディレクトリの準備に失敗した場合と区別できないため、起動失敗の再試行が発生し得る。この変更が防ぐのは、ログファイルを開けないための失敗が再試行されることである。
- `LogsDirectory=suzu` は `/var/log/suzu` の所有を sora に保つために残す。
  - `systemd-tmpfiles` の `d` で `/var/log/suzu` を事前に用意し、所有者と権限をサービスから書き込める設定にそろえる。既存のディレクトリにも権限を適用できる。
- `script/suzu.conf` に tmpfiles.d の設定 (`d /var/log/suzu 0755 sora sora -`) を加え、`/etc/tmpfiles.d/suzu.conf` に配置して `systemd-tmpfiles --create` を実行する手順を `doc/USE.md` と `script/suzu.service` のコメントに書く。systemd の版に依存しない。
- zerolog のログの出力先を `/var/log/suzu` にする場合の設定例を、`script/suzu.service` のコメントと `doc/USE.md` に書く。
  - `log_dir = /var/log/suzu` と `log_stdout = false` を例にし、既定の `log_name = suzu.jsonl` と組み合わせると `/var/log/suzu/suzu.jsonl` になることを書く。
  - `log_stdout = true` やデバッグコンソールは zerolog のログを標準出力に出力するため、起動スクリプトが追記する `stdout.log` に混ざることも書く。`log_dir` の存在確認は、ファイルへのログ出力をする場合にだけ必要。
- 既定値と同じ `KillMode=control-group` は削除する。

## 完了条件

- `script/suzu.service` は systemd 240 専用の `StandardOutput=` と `StandardError=` の `append:` を使わず、起動スクリプトを使う。
- `script/suzu.conf` に `/var/log/suzu` を作る tmpfiles.d の設定 (`d /var/log/suzu 0755 sora sora -`) がある。
- `doc/USE.md` に、tmpfiles.d の設定、ユニット、起動スクリプトの配置、`daemon-reload`、初回起動、既存サービスの更新手順と、Ubuntu 20.04 LTS 以降への対応を書く。ユニットのコメントに、スクリプト、ログファイル、および `script/suzu.conf` を初回起動前に配置して `systemd-tmpfiles --create` を実行する手順を書く。
- 初回起動時から、標準出力と標準エラー出力が `/var/log/suzu/stdout.log` と `/var/log/suzu/stderr.log` に追記される。
- 再起動しても、前回の起動までの標準出力と標準エラー出力のログが残る。
- ログファイルを開けない場合は Suzu を起動せず、終了コード 1 で終わる。
- ユニットのログの出力先と、zerolog のログの出力先の関係が `doc/USE.md` とユニットのコメントから分かる。
- `script/suzu.service` から既定値と同じ `KillMode=control-group` が削除されている。
