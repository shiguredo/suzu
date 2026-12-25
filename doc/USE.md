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

systemd のユニットで常駐させる場合は、インストール、サービスからの起動、更新、ログの確認方法を [systemd で起動する](SYSTEMD.md) にまとめています。
