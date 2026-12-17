# 外部サービスに再接続すると保存中の Ogg ファイルが切り詰められる

- Created: 2026-11-20
- Completed: 2026-12-14
- Branch: feature/fix-ogg-file-truncated-on-reconnect
- Deps-Open: 0041, 0042
- Deps-Closed: 0004, 0005, 0021, 0060
- Polished: 2026-12-14

## 目的

`enable_ogg_file_output` で音声を保存しているセッションで、次のどちらが起きても、それまでに保存した音声が失われないようにする。

- リトライ: 同じリクエストの中で、外部サービスに接続し直して `Handle` が呼び直される。
- 接続し直し: `sora-session-id` と `sora-connection-id` が同じまま、クライアントが新しいリクエストを送る。

どちらも保存先のファイル名が `<sora-session-id>-<sora-connection-id>.ogg` で同じになるため、`os.Create` による切り詰めをなくせば同じ対応で解決できる。

この機能は、問題が起きたときの音声の共有やデータの解析に使うデバッグ用の機能である。音声を出力しながら運用を続けることは想定しないため、同じファイルが長期間育ち続けることは考慮しない。

## 現状

- `handler.go` の `opus2ogg` は、呼ばれるたびに `<sora-session-id>-<sora-connection-id>.ogg` を `os.Create` で開く。`os.Create` は既存のファイルを長さ 0 に切り詰める。
- `opus2ogg` は `AmazonTranscribeV2Handler.Handle` / `SpeechToTextHandler.Handle` から呼ばれ、`Handle` は外部サービスに接続し直すたびに呼ばれる。
  - `createSpeechHandler` は、`ErrServerDisconnected` で切断された場合とリトライの対象となる `SuzuError` の場合に、外側のループに戻って `Handle` を再び呼ぶ。
  - `SuzuError` の経路でも `Handle` は再び呼ばれる。`reader` が nil のときに `reader.Close()` を呼ぶ panic は、`0004-bug-fix-retry-nil-reader-panic.md` で修正済みである。
- そのため、`enable_ogg_file_output = true`、`max_retry` が 1 以上、`-service aws`、`awsv2`、または `gcp` のときに再接続すると、それまでに保存した音声が消える。`awsv2` は `aws` と同じハンドラーに登録されている。
  - `ErrServerDisconnected` の経路も `SuzuError` の経路も、いまは `opus2ogg` が再度呼ばれる。
- 前の試行の `opus2ogg` の goroutine は、 ctx のキャンセル後に defer で `OggWriter.Close` を実行する。`Close` は後ろにシークして最後のページを EOS として書き直したあと、`fd.Close()` でファイルを閉じる。
  - `OggWriter.Close` が必ず `fd.Close()` に到達する修正は、`0021-bug-fix-ogg-file-descriptor-leak.md` で完了している。ただし、この issue の完了条件を満たすには `OggWriter.Close` を変更する必要があることが実装時に判明した (「前提の補正」と「解決方法」を参照)。
- echo を使っていた頃から同じコードで、 HTTP サーバーの実装とは関係ない。

### 再現手順

1. `enable_ogg_file_output = true`、`ogg_dir` に任意のディレクトリ、`max_retry` を 1 以上に設定し、`-service aws`、`awsv2`、または `gcp` で起動する。
2. 音声を送信し、外部サービスに接続して Ogg ファイルに音声が書き込まれることを確認する。
3. 外部サービスから切断されて再接続する (`ErrServerDisconnected` が発生する) と、`opus2ogg` が同じファイルを `os.Create` で開き直し、それまでの音声が消える。
4. 同じ `sora-session-id` と `sora-connection-id` で、新しいリクエストを送る場合も同じことが起きる。

## 設計方針

### 方針の要約

保存先のファイルを切り詰めない。既存のファイルがある場合は末尾に追記し、ファイルがない場合だけ新しく作る。

- リトライ: ファイルをリクエストごとに 1 回だけ開き、試行をまたいで書き続ける。
- 接続し直し: 前のリクエストが残したファイルに追記する。

`os.Create` は既存のファイルを長さ 0 に切り詰めるため使わない。`os.OpenFile` に `os.O_CREATE` と `os.O_RDWR` を指定し、開いた後に `Seek(0, io.SeekEnd)` で末尾へ移動する。`O_APPEND` は付けない (`writeEndOfStreamPage` が EOS のページを `WriteAt` で書き直すため)。`O_RDWR` にするのは、 EOS のページの書き直しで `ReadAt` を使うためである (`O_WRONLY` では読み出しが `EBADF` になる)。開いた直後の書き込みの位置は先頭であるため、`Seek` は必須である。

### 前提の補正

- `OggWriter.Close` は、`i.fd` が設定されている場合だけ `fd.Close()` でファイルを閉じる。`opus2ogg` が `o.fd` を設定する。
- `OggWriter.Close` は `0021-bug-fix-ogg-file-descriptor-leak.md` で修正済みで、必ず `fd.Close()` に到達する。
  - ただし、`o.fd` を設定したまま試行を繰り返すと、試行が終わるたびに `OggWriter.Close` が同じファイルを閉じる。閉じたファイルには次の試行が書き込めないため、リトライの前後の音声を同じファイルに残せない。
  - そのため、この issue では `OggWriter` に `writeEndOfStream func() error` を追加し、設定されている場合は `Close` が EOS のページの書き直しをこの関数に任せ、ファイルを閉じないようにする。ファイルを閉じる責務は `createSpeechHandler` が持つ。
  - あわせて、共有されたファイルに書き直すページを作れるよう、`createEndOfStreamPage` を追加する。
  - `0021` の変更で `opus2ogg` は `fileClosed` の状態を持っているが、この issue では `opus2ogg` はファイルを開かないため、`fileClosed` は不要になる。
- 現行の `OggWriter.Close` は、 EOS のページを `fd.WriteAt` で書く。この issue では、この書き直しを `writeEndOfStreamPage` が行うようにする (OggWriter には `fd` を渡さない)。`O_APPEND` を付けて開くと `WriteAt` がエラー (`os: invalid use of WriteAt on file opened with O_APPEND`) を返し、 EOS のページを書き直せない。そのためファイルは `O_APPEND` を付けずに開く。

### 変更内容

- 変更対象は `handler.go` の `createSpeechHandler`、`opus2ogg`、`service_handler.go` の `serviceHandlerInterface` とする。
- `createSpeechHandler` は、`EnableOggFileOutput` が有効なときに、`newOpusChannel` の直後に Ogg ファイルを 1 回だけ開く。試行のループの外で開くため、試行がやり直されても開き直さない。
  - 既存のファイルがある場合は切り詰めず、末尾に追記する。接続し直しで同じファイル名になった場合も、それまでの音声が残る。
  - 既存のファイルが途中で切れている場合 (前回のプロセスがクラッシュした場合など) は、そのまま追記する。壊れたファイルの検出と修復は、この issue の範囲外とする。
  - ファイル名の組み立てと検証は、既存の `oggFilePath` を `createSpeechHandler` から呼ぶ。検証の失敗は、現行と同じくアダプターが 500 と `{"message":"Internal Server Error"}` を返す。`0005-bug-fix-ogg-file-path-traversal.md` は closed で、この検証が入っている。
  - 開いたファイルは、`createSpeechHandler` の defer でリクエストの終了時に閉じる。`createSpeechHandler` の defer は後から登録したものが先に実行されるため、ファイルを閉じる defer は、ボディの読み込みを待つ defer との順序を決めて登録する。
- `serviceHandlerInterface` の `Handle` に、開いたファイル (`*os.File` または `nil`) を受け取る引数を追加する。`newServiceHandlerFunc` のシグネチャは変えず、`Config` にもファイルを入れない。
  - ファイルを開くかどうかの判断は `createSpeechHandler` だけが行い、`opus2ogg` は受け取ったファイルを使うだけにする。`EnableOggFileOutput` を `opus2ogg` でも参照すると、判断が二重になるため参照しない。
  - `AmazonTranscribeV2Handler.Handle` と `SpeechToTextHandler.Handle` は、受け取ったファイルを `opus2ogg` に渡す。`nil` の場合はファイルに書かない。
  - `TestHandler.Handle` と `PacketDumpHandler.Handle` は、受け取ったファイルを使わず、`opus2ogg` を呼ばない (現状と同じ)。
  - `service_handler.go` のインターフェースと、4 つの実装のシグネチャを合わせる。あわせて `test_handler_test.go` の `ConnectErrorTestHandler` (テストで使う 5 つ目の実装) も更新する。
- `opus2ogg` は、 Ogg ファイルを開かず、受け取ったファイルを `io.MultiWriter` に加える。`o.fd` は設定しない。ファイルを閉じない。ファイルを閉じるのは `createSpeechHandler` だけとする。
  - `o.fd` を設定すると、試行が終わるたびに `OggWriter.Close` がファイルを閉じてしまう。そのため、 EOS のページの書き直しは `OggWriter.writeEndOfStream` に処理として渡し、`opus2ogg` 側で書き直す。
  - `opus2ogg` は、試行の終わりに音声を書き込む goroutine が EOS のページの書き直しを終えるまで待つ `release` を返す。次の試行が始まる前にファイルの末尾を確定させる必要があるためである。
- `createSpeechHandler` はサービス種別にかかわらず 1 つの関数であるため、`EnableOggFileOutput` が有効なら `test` と `dump` でもファイルを開くことになる。何も書かれない空のファイルが `ogg_dir` に残るのは現行からの退行になるため、次のどちらかを選ぶ。
  - `createSpeechHandler` がサービス種別を見て、 Ogg ファイルを書くサービス (`aws`、`awsv2`、`gcp`) のときだけ開く。この issue ではこの方法を採る。
  - サービスによらず開き、空のファイルを残す。この場合は `CHANGES.md` に挙動の変更として書く。
- 試行ごとの `OggWriter` は、現状どおり試行ごとに作り直す。ファイルには試行ごとの Ogg ストリーム (`OpusHead` / `OpusTags`) が並ぶ chained Ogg になるが、音声が失われなければよい。
  - ファイルは `O_APPEND` を付けずに開き、後ろの試行の `OggWriter` は、前の試行の EOS のページの直後から書き始める。

## 完了条件

- 再接続の前後の音声が、同じ Ogg ファイルに失われずに保存される。1 つのファイルに chained Ogg (試行ごとの `OpusHead` / `OpusTags` を持つ Ogg ストリームが並ぶ) として両方の試行の音声のページが残る。
- `createSpeechHandler` は、リクエストの中で Ogg ファイルを 1 回だけ開く。試行がやり直されても開き直さない。
- 接続し直しで同じファイル名になった場合も、既存の内容が残る。`os.Create` を使わず、既存のファイルがあれば末尾に追記する。
- `createSpeechHandler` が作ったファイルは、リクエストの終了後に閉じられる。閉じる処理は `createSpeechHandler` の defer の 1 箇所だけとし、`opus2ogg` と試行ごとの `OggWriter` はファイルを閉じない。
- `test` と `dump` では、`EnableOggFileOutput` が有効でも `ogg_dir` に Ogg ファイルが作られない。
- 上記を確認するテストがある。テストは次を含む。
  - `opus2ogg` に同じ `*os.File` を渡して 2 回続けて呼び、書き込んだ後にファイルを読み直すと、前の呼び出しの音声のページと後の呼び出しの音声のページがどちらも残っている。`TestOggFileWriting` と同じ形で `opus2ogg` を直接呼ぶ。
  - 同じファイル名で 2 回 `createSpeechHandler` を通し、2 回目の後も 1 回目の音声が残っていることを確認する (接続し直しの再現)。外部サービスは接続しないため、`/speech` に空のボディを送るなど、ファイルを開いて閉じるだけの経路で確認する。
  - `handler_test.go` の `TestOggFileWriting` の `success` にある「`OpusHead` と `OpusTags` が 1 つだけ」の確認は、`opus2ogg` を 1 回だけ呼ぶテストなので従来どおり通る。2 回呼ぶテストでは、`OpusHead` が 2 つになることを許す。
  - `createSpeechHandler` を通すテストで、`-service test` では `ogg_dir` にファイルが作られないことと、`-service aws` ではファイルが作られることを確認する (`server_test.go` の `TestServerOggFileOutput` と同型)。
  - `createSpeechHandler` の 2 回目の試行でも Ogg ファイルを開き直さないことを、試行ループの構造 (ファイルを開くのはループの外) と、`opus2ogg` に同じ `*os.File` を渡す上のテストで確認する。外部サービスを経由して `ErrServerDisconnected` を起こすテストは書かない (決まった方法がないため)。
  - `opus2ogg` に同じ `*os.File` を渡すテストでは、1 回目の試行を切断として中断させる。さらに、試行の後にファイルのディスクリプタが開いたままであることも確認する。試行ごとに `OggWriter` がファイルを閉じると、2 回目の試行が同じファイルに書けないためである。
  - リクエストの終了後に、 Ogg ファイルのディスクリプタが閉じられていることを確認する。`test` と `dump` ではファイルを作らないため、この確認は `-service aws` の経路で行う。`ogg_file_close_test.go` の `waitUntilFileClosedForCloseTest` と同じく、`/dev/fd` の各エントリを開いて `Stat` し、対象のファイルとデバイスと inode が一致するエントリがなくなるまで待つ。
- モックやスタブは使わない。
- 次の呼び出しを新しいシグネチャに合わせて更新する。
  - `service_handler.go` の `serviceHandlerInterface`
  - その実装である `AmazonTranscribeV2Handler` / `SpeechToTextHandler` / `TestHandler` / `PacketDumpHandler`
  - `test_handler_test.go` の `ConnectErrorTestHandler`
  - `handler_test.go` で `opus2ogg` を直接呼ぶテストのうち、ファイルを開くかを `opus2ogg` に渡す形にするもの
- `handler_test.go` の `TestOggFileWriting` にある次のサブテストは、`opus2ogg` がファイルを開かなくなるため、そのままでは成立しない。`createSpeechHandler` 経由 (または `oggFilePath` の直接呼び出し) に移すか、削除する。どちらにしたかをコミット時に判断できるよう、実装時に選ぶ。
  - `invalid file name` (`errInvalidOggFileName` を返すことを確認する)
  - `no permission` (`os.ErrPermission` を確認する)
  - `directory does not exist` (`os.ErrNotExist` を確認する)
  - `disable_ogg_file_output` (ファイルが作られないことを確認する)
  - パス検証の検証が消えないことを優先し、`createSpeechHandler` 経由で確認できるものはそちらへ移す。
  - 実際の対応: `invalid file name`、`no permission`、`directory does not exist` は `oggFilePath` と `openOggFile` を直接呼ぶ形に移した。`disable_ogg_file_output` は、`enable_ogg_file_output` が無効の `aws` で `createSpeechHandler` を通し、`ogg_dir` にファイルが作られないことを確認する形に置き換えた。
- `issues/0021-bug-fix-ogg-file-descriptor-leak.md` の `OggWriter.Close` の変更を前提にする。`0021` は完了済み (`Deps-Closed` に含む)。
- `OggWriter.Close` は、この issue で `writeEndOfStream` の分岐だけを追加する。`0021` で入れた EOS のページの書き直しと `fd.Close()` の処理は変えない。
- `issues/0060-bug-fix-detect-client-disconnect-while-connecting.md` (完了済み) の変更後の `createSpeechHandler` に対して実装する。
- `issues/0041-refactor-create-speech-handler.md` と `issues/0042-refactor-service-handler-interface.md` は、この issue が変更する `createSpeechHandler` と `serviceHandlerInterface` をさらに変更する。どちらを先に完了させるかは決まっていないため、着手時にどちらかを決める。この issue を先に完了させる場合は、`0041` と `0042` の設計方針をこの issue の変更に合わせて更新する。

## 解決方法

- `handler.go`
  - `createSpeechHandler` は、リクエストの中で Ogg ファイルを 1 回だけ開く。`oggFilePath` によるファイル名の検証は開くかどうかによらず行い、`enable_ogg_file_output` が有効で、かつ音声を Ogg に変換するサービス (`aws`、`awsv2`、`gcp`) のときだけ `openOggFile` で開く。試行のループの外で開いたファイルを、リトライしても開き直さずに使い続ける。
  - ファイル名の検証を常に行うため、`enable_ogg_file_output` が無効のときや、`test` と `dump` でも、`sora-session-id` と `sora-connection-id` にパスの区切り文字や `".."` を含むリクエストは 500 を返す (以前は出力が有効な `opus2ogg` だけが検証していた)。
  - `openOggFile` は、`os.Create` ではなく `os.OpenFile` に `os.O_RDWR` と `os.O_CREATE` を指定して開き、`Seek(0, io.SeekEnd)` で末尾へ移動する。`O_APPEND` は付けない。`O_RDWR` にするのは、 EOS のページの書き直しで `ReadAt` を使うためである。
  - ファイルを閉じるのは `createSpeechHandler` の defer の 1 箇所だけとする。
  - `opus2ogg` は、受け取ったファイルを書くだけで、開き直しも閉じもしない。
  - `isOggFileOutputTarget` を追加し、`test` と `dump` では `enable_ogg_file_output` が有効でもファイルを開かない (空のファイルを残さない)。
- `patch/oggwriter.go.patch` (`OggWriter` の生成元に当たる `_third_party/pion/oggwriter.go` のパッチ)
  - `OggWriter` に `writeEndOfStream func() error` を追加した。設定されている場合、`Close` は EOS のページの書き直しをこの関数に任せ、ファイルを閉じない。`Close` は失敗しても、同じ `Close` をもう一度呼んでも関数を呼ばない。
  - この追加が必要な理由は、1 つの `*os.File` を試行ごとの `OggWriter` に渡すと (`fd` を設定すると)、`writeEndOfStream` を設定しない限り試行の終了時に `OggWriter.Close` がファイルを閉じてしまい、2 回目以降の試行が同じファイルに書けなくなるためである。この issue は当初 `OggWriter.Close` を変更しない方針だったが、`createSpeechHandler` で開いたファイルを使い続ける以上、前提が成立しないことが実測で分かったため、書き直しの処理だけを分離する最小限の変更を行った。
  - `createEndOfStreamPage` を追加し、共有されたファイルのためのページ生成を、`OggWriter` の状態に依存せずに行えるようにした。
- `handler.go` の EOS 書き直し
  - 最後に書き込みに成功したページの値 (`oggPage`) を試行ごとに記録し、`writeEndOfStreamPage` で `WriteAt` により EOS を立てて書き直す。書き直す前に、記録した位置のページが記録したページと一致することを確認し (granule position とヘッダーの種別を含む)、一致しない場合はページを壊さずにエラーにする。
  - 書き直した後は書き込みの位置をページの末尾へ戻し、次の試行が続きのページを書けるようにする。
- `handler.go` のページの書き込み (`oggPageWriter`)
  - `io.MultiWriter` では、ファイルへの書き込みが成功した後に pipe への書き込みが失敗すると、`OggWriter` が書き込みの失敗を受け取り、最後のページの記録を取り消す。その場合、 EOS のページが書かれないままファイルにページが残り、次の試行のページがその後に続く。
  - そのため、ファイルと pipe への書き込みを分けて扱う。ファイルへの書き込みが成功していれば、 pipe への書き込みが失敗しても `OggWriter` には成功として伝え、 pipe の失敗は書き込みの goroutine に別に伝えて試行を終える。ファイルへの書き込みが失敗した場合は、これまでどおり `OggWriter` にエラーを伝える。
- `opus2ogg` と `Handle`
  - `opus2ogg` は `release` を返す。`release` は pipe の書き手を閉じ、音声を書き込む goroutine が EOS の書き直しまで終わるのを待つ。`release` を待たずに次の試行が書き始めると、同じファイルに書きかけのページが残る。
  - `AmazonTranscribeV2Handler.Handle` と `SpeechToTextHandler.Handle` は、`Start` に成功した場合は `release` を返したまま戻る (`Handle` が戻った時点では `release` を呼ばない)。`Start` に失敗した場合だけ、`release` を呼んでから戻る。
  - `createSpeechHandler` は、試行を closure にまとめ、`Handle` が返した `release` を closure が終わった後 (リトライの前と、リクエストの終わり) に呼ぶ。これにより、次の試行が始まる前とファイルを閉じる前に、書き込みの goroutine が EOS のページの書き直しを終えるまで待つ。ファイルを閉じる defer でも `release` を待ってから閉じる。
  - `serviceHandlerInterface` の `Handle` に `*os.File` の引数を追加し、4 つの実装と `ConnectErrorTestHandler` を合わせた。
- テスト
  - `TestOggFileOutputKeepsAudioOnRetry` (`ogg_file_close_test.go`) を追加した。同じファイルを開いたまま `opus2ogg` を 2 回呼び、1 回目は切断として中断し、2 回目の音声が保存されることと、試行の後にファイルのディスクリプタが開いたままであることを確認する。
  - `TestOggFileOutputAppendsToExistingFile` を追加し、既存のファイルを切り詰めずに末尾から書くことを確認する。
  - `TestServerOggFileOutputForServices` (`server_test.go`) を追加し、`test` と `dump` ではファイルを作らず、`aws`、`awsv2`、`gcp` では作ることを確認する。
  - `TestOggFileWriting` の `invalid file name`、`no permission`、`directory does not exist` は、`oggFilePath` と `openOggFile` を直接呼ぶ形に移した。
  - `TestOggFileWriting` の `disable_ogg_file_output` は、`enable_ogg_file_output` が無効の `aws` で `createSpeechHandler` を通し、`ogg_dir` にファイルが作られないことを確認する形に置き換えた。
  - `TestOggFileOutputClosesFileDescriptor` と `TestOggFileOutputWithoutAudioDoesNotLogError` は、`createSpeechHandler` と `opus2ogg` の新しい形に合わせて書き直した。
  - `TestCreateSpeechHandlerKeepsAudioOnReconnect` (`ogg_file_reconnect_test.go`) を追加した。同じ sora-session-id と sora-connection-id で `createSpeechHandler` を 2 回通し、1 回目の音声が残ることと、リクエストの終了後にファイルのディスクリプタが閉じられていることを確認する。
  - `TestCreateSpeechHandlerKeepsStreamingAfterHandleReturns` (`handler_handle_test.go`) を追加した。成功した `Handle` が戻った後に `release` が呼ばれず、音声を読み続けられることと、リクエストの終了時に `release` が呼ばれることを確認する。
  - `TestOpenOggFileSerializesSameFile`、`TestOpenOggFileDifferentFilesDoNotWait`、`TestOpenOggFileConcurrentRequestsDoNotInterleave` (`ogg_file_lock_test.go`) を追加した。同じファイル名のリクエストが重なったときの排他と、ページが混ざらないことを確認する。
  - `TestOggFileOutputWritesEOSAfterPipeFailure` (`ogg_file_close_test.go`) を追加した。ファイルへの書き込みが成功した後に pipe への書き込みが失敗した場合でも、最後のページが EOS になることを確認する。
  - `TestWriteEndOfStreamPageChecksGranuleAndHeaderType` (`ogg_file_close_test.go`) を追加した。ファイルにあるページの granule position やヘッダーの種別が記録と一致しない場合に、`writeEndOfStreamPage` がページを書き換えずに `errInvalidOggPage` を返すことを確認する。
  - `TestOggWriterCloseCallsWriteEndOfStreamOnce` (`ogg_file_close_test.go`) を追加した。`writeEndOfStream` がエラーを返しても、`OggWriter.Close` を 2 回呼んだときに 1 回しか呼ばれないことを確認する。
- 変更したこと (実装の途中で追加したもの)
  - 同じファイル名のリクエストが重なると、別々に開いたファイルに互いのページが書き込まれ、ページが混ざる。そのため、`lockOggFile` でファイルのパスごとに排他し、`openOggFile` は排他を取ってからファイルを開き、閉じるときに排他を解く。
- 後続の issue への反映
  - この issue を `0041` / `0042` より先に完了させたため、`issues/0041-refactor-create-speech-handler.md` と `issues/0042-refactor-service-handler-interface.md` の設計方針と完了条件を、この issue の変更 (Ogg ファイルはリクエストの中で 1 回だけ開き、試行ごとの関数では閉じない、`Handle` は `*os.File` を受け取り、成功時は `release` を返したまま戻る、試行の終了時に `createSpeechHandler` が `release` を呼んで書き込みの goroutine を待つ) に合わせて更新した。
- 確認したこと
  - `go test -race` がすべて通る。
  - `OggWriter` にファイルを渡す退行を入れると `TestOggFileOutputKeepsAudioOnRetry` が失敗する。
  - `release` が書き込みの goroutine を待たない退行を入れると同テストが失敗する。
  - ファイルを切り詰める退行を入れると `TestCreateSpeechHandlerKeepsAudioOnReconnect` が失敗する。
  - 排他を外す退行を入れると `TestOpenOggFileSerializesSameFile` と `TestOpenOggFileConcurrentRequestsDoNotInterleave` が失敗する。
  - pipe の失敗を `OggWriter` に伝える退行を入れると `TestOggFileOutputWritesEOSAfterPipeFailure` が失敗する。
