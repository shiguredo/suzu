#!/bin/bash

# systemd に標準出力と標準エラー出力を管理させず、ログファイルへ追記する。
# どちらかのファイルを開けない場合は suzu を起動せず、ユニットから自動再起動されない終了コード 1 で終わる。
# exec で置き換え、suzu の終了コードとシグナルによる終了をそのまま systemd に渡す。
exec 1>>/var/log/suzu/stdout.log 2>>/var/log/suzu/stderr.log || exit 1
exec /home/sora/suzu/bin/suzu -C /home/sora/suzu/config.ini
