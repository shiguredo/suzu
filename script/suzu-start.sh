#!/bin/bash

# systemd に標準出力と標準エラー出力を管理させず、ログファイルへ追記する。手順は doc/SYSTEMD.md にある。
# どちらかのファイルを開けない場合は Suzu を起動せず、終了コード 1 で終わる。
# exec で置き換え、 Suzu の終了コードとシグナルによる終了をそのまま systemd に渡す。
exec 1>>/var/log/suzu/stdout.log 2>>/var/log/suzu/stderr.log || exit 1
exec /home/sora/suzu/bin/suzu -C /home/sora/suzu/config.ini
