# 外部サービスに再接続すると保存中の Ogg ファイルが切り詰められる

- Created: 2026-11-20
- Completed: {YYYY-MM-DD}
- Branch: feature/fix-ogg-file-truncated-on-reconnect
- Polished: 2026-12-01

## 目的

`enable_ogg_file_output` で音声を保存しているセッションで外部サービスに再接続しても、それまでに保存した音声が失われないようにする。

## 現状

- `handler.go` の `opus2ogg` は、呼ばれるたびに `<sora-session-id>-<sora-connection-id>.ogg` を `os.Create` で開く。`os.Create` は既存のファイルを長さ 0 に切り詰める。
- `opus2ogg` は `AmazonTranscribeV2Handler.Handle` / `SpeechToTextHandler.Handle` から呼ばれ、`Handle` は外部サービスに接続し直すたびに呼ばれる。
  - `createSpeechHandler` は、`ErrServerDisconnected` で切断された場合とリトライの対象となる `SuzuError` の場合に、外側のループに戻って `Handle` を再び呼ぶ。
  - `SuzuError` の経路は、`Handle` がエラーとともに nil の `reader` を返すため、現状は `reader.Close()` で panic する (`0004-bug-fix-retry-nil-reader-panic.md` で修正予定)。
- そのため、`enable_ogg_file_output = true`、`max_retry` が 1 以上、`-service aws`、`awsv2`、または `gcp` のときに再接続すると、それまでに保存した音声が消える。`awsv2` は `aws` と同じハンドラーに登録されている。
  - `ErrServerDisconnected` の経路は現状のコードでも `opus2ogg` が再度呼ばれる。`SuzuError` の経路は、`reader.Close()` の panic が `0004-bug-fix-retry-nil-reader-panic.md` で直るまで `opus2ogg` の再呼び出しに到達しない。0004 の完了後は両方の経路で再呼び出しが起きる。
- 前の試行の `opus2ogg` の goroutine は、ctx のキャンセル後に `defer o.Close()` で `OggWriter.Close` を実行する。`Close` は後ろにシークして最後のページを EOS として書き直したあと、`fd.Close()` でファイルを閉じる。
  - ただし現行の `Close` は、`oggWriter` (`io.Pipe`) を先に閉じてから実行されるため、`io.MultiWriter` への書き込みが失敗して `fd.Close()` に到達しないことがある。これは `0021-bug-fix-ogg-file-descriptor-leak.md` で扱う。`Close` がファイルを閉じるかどうかは、この issue の修正の前提にしない。
- echo を使っていた頃から同じコードで、HTTP サーバーの実装とは関係ない。

### 再現手順

1. `enable_ogg_file_output = true`、`ogg_dir` に任意のディレクトリ、`max_retry` を 1 以上に設定し、`-service aws`、`awsv2`、または `gcp` で起動する。
2. 音声を送信し、外部サービスに接続して Ogg ファイルに音声が書き込まれることを確認する。
3. 外部サービスから切断されて再接続する (`ErrServerDisconnected` が発生する) と、`opus2ogg` が同じファイルを `os.Create` で開き直し、それまでの音声が消える。

`SuzuError` の経路で再現する場合は、`0004-bug-fix-retry-nil-reader-panic.md` を先に完了させる必要がある。0004 の完了前は、`reader.Close()` の panic により `opus2ogg` の再呼び出しに到達しない。

## 設計方針

### 方針の要約

再接続 (試行のやり直し) を、Ogg ファイルの開き直しから切り離す。Ogg ファイルはリクエストごとに 1 回だけ開き、試行をまたいで書き続ける。試行ごとに開き直さないため、`os.Create` による切り詰めが起きない。

### 前提の補正

- `OggWriter.Close` は、`i.fd` が設定されている場合だけ `fd.Close()` でファイルを閉じる。`opus2ogg` は `EnableOggFileOutput` が有効なときに `o.fd = f` を設定しているため、`Close` はファイルを閉じる。
- ただし現行では、`Close` の EOS のページの書き直しの前に `io.MultiWriter` の書き込みが失敗し、`fd.Close()` に到達しないことがある。この不具合は `issues/0021-bug-fix-ogg-file-descriptor-leak.md` で扱う。この issue は、`Close` がファイルに到達する場合もそうでない場合も、再接続でファイルが切り詰められないようにする。
- `OggWriter.Close` の `Seek` は、末尾へではなく後ろへシークする (`i.fd.Seek(-1*int64(i.lastPayloadSize+pageHeaderSize+1), 2)`)。`O_APPEND` を使わないのは、`Seek` の挙動が不定だからではなく、`O_APPEND` で開いたファイルの書き込みが常に末尾へ行き、EOS のページの書き直しが追記になるためである。

### 変更内容

- 変更対象は `handler.go` の `createSpeechHandler`、`opus2ogg`、`service_handler.go` の `serviceHandlerInterface` とする。
- `createSpeechHandler` は、`EnableOggFileOutput` が有効なときに、`newOpusChannel` の直後に Ogg ファイルを `os.Create` で 1 回だけ開く。
  - リクエストの最初のオープンでは、既存の動作と同じく切り詰めてよい。試行をまたいで開き直さないため、再接続で切り詰められることはない。
  - ファイル名の組み立てと検証は、既存の `oggFilePath` をそのまま呼ぶ。検証の失敗は、現行と同じくアダプターが 500 と `{"message":"Internal Server Error"}` を返す。`0005-bug-fix-ogg-file-path-traversal.md` は closed で、この検証が入っている。
  - 開いたファイルは、`createSpeechHandler` の defer でリクエストの終了時に 1 回だけ閉じる。
- `serviceHandlerInterface` の `Handle` に、開いたファイル (`*os.File` または `nil`) を受け取る引数を追加する。`newServiceHandlerFunc` のシグネチャは変えず、`Config` にもファイルを入れない。
  - `AmazonTranscribeV2Handler.Handle` と `SpeechToTextHandler.Handle` は、受け取ったファイルを `opus2ogg` に渡す。`nil` の場合は、`EnableOggFileOutput` が無効な場合と同じくファイルを作らない。
  - `TestHandler.Handle` と `PacketDumpHandler.Handle` は、受け取ったファイルを使わず、`opus2ogg` を呼ばない (現状と同じ)。`test` / `dump` では Ogg ファイルを作成しない。
  - `service_handler.go` のインターフェースと、4 つの実装のシグネチャを合わせる。
- `opus2ogg` は、Ogg ファイルを開かず、受け取ったファイルがあれば `o.fd = f` と `io.MultiWriter` に加える。ファイルを閉じない。ファイルを閉じるのは `createSpeechHandler` だけとする。
- 試行ごとの `OggWriter` は、現状どおり試行ごとに作り直す。ファイルには試行ごとの Ogg ストリーム (`OpusHead` / `OpusTags`) が並ぶ chained Ogg になるが、音声が失われなければよい。
  - ファイルを開くのは `O_APPEND` を付けずに行い、`OggWriter` の `Seek` と `Write` がファイルの正しい位置を扱えるようにする。

## 完了条件

- 再接続の前後の音声が、同じ Ogg ファイルに失われずに保存される。1 つのファイルに chained Ogg (試行ごとの `OpusHead` / `OpusTags` を持つ Ogg ストリームが並ぶ) として両方の試行の音声のページが残る。
- `createSpeechHandler` は、リクエストの中で Ogg ファイルを 1 回だけ `os.Create` する。試行がやり直されても `os.Create` を呼ばない。
- `createSpeechHandler` が作ったファイルは、リクエストの終了時に 1 回だけ閉じられる。
- 上記を確認するテストがある。テストは次を含む。
  - `opus2ogg` に同じ `*os.File` を渡して 2 回続けて呼び、書き込んだ後にファイルを読み直すと、前の呼び出しの音声のページと後の呼び出しの音声のページがどちらも残っている。`TestOggFileWriting` と同じ形で `opus2ogg` を直接呼ぶ。
  - `handler_test.go` の `TestOggFileWriting` の `success` にある「`OpusHead` と `OpusTags` が 1 つだけ」の確認は、`opus2ogg` を 1 回だけ呼ぶテストなので従来どおり通る。2 回呼ぶテストでは、`OpusHead` が 2 つになることを許す。
  - `createSpeechHandler` を通すテストで、`-service test` では `ogg_dir` にファイルが作られないことと、`-service aws` ではファイルが作られることを確認する (`server_test.go` の `TestServerOggFileOutput` と同型)。
  - `createSpeechHandler` の 2 回目の試行でも Ogg ファイルを開き直さないことを、試行ループの構造 (ファイルを開くのはループの外) と、`opus2ogg` に同じ `*os.File` を渡す上のテストで確認する。外部サービスを経由して `ErrServerDisconnected` を起こすテストは書かない (決まった方法がないため)。
- モックやスタブは使わない。
- `service_handler.go` のインターフェースと 4 つの実装、`opus2ogg` を直接呼ぶ既存のテスト (`handler_test.go`) の呼び出しを、新しいシグネチャに合わせて更新する。
- `issues/0021-bug-fix-ogg-file-descriptor-leak.md` の `OggWriter.Close` の変更は、この issue では行わない。
- この issue を `issues/0021-bug-fix-ogg-file-descriptor-leak.md` より先に完了させる。`0021` は `OggWriter.Close` と `opus2ogg` のファイルの後始末を扱うため、この issue の変更後に `0021` の記述と整合させる。
- `issues/0060-bug-fix-detect-client-disconnect-while-connecting.md` は `createSpeechHandler` と `newOpusChannel` を変更する。`0060` を先に完了させ、この issue は `0060` の変更後の `createSpeechHandler` に対して実装する。
