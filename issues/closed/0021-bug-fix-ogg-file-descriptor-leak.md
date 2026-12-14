# Ogg ファイルの出力を有効にするとファイルディスクリプタを閉じずに終了する

- Created: 2026-11-20
- Completed: 2026-12-14
- Branch: feature/fix-ogg-file-descriptor-leak
- Polished: 2026-12-01

## 目的

`enable_ogg_file_output = true` のとき、セッションの終了時に Ogg ファイルを確実に閉じ、ファイルの末尾 (EOS のページ) を正しく書き終える。

## 現状

- `handler.go` の `opus2ogg` の goroutine は、`NewWithoutHeader` が成功した後のどの経路でも `oggWriter.CloseWithError` で pipe を閉じてから、defer の `o.Close()` を実行する。`o.Close()` のエラーは捨てている。
- `OggWriter.Close` (パッチの適用後の `oggwriter.go`) は、ファイルの最後のページを読み直して EOS のページとして `writeToStream` で書き直し、最後に `fd.Close()` を呼ぶ。
  - `writeToStream` の書き込み先は、ファイルと pipe をまとめた `io.MultiWriter` である。ファイルへの書き込みは成功するが、pipe は先に閉じているため `io.MultiWriter` 全体としてはエラーになり、`fd.Close()` に到達しない。
  - `OggWriter.Close` のシークは `lastPayloadSize+pageHeaderSize+1` で、1 セグメントのページを前提にしている。ペイロードが 255 バイト以上のページでは、シーク位置が実際のページの先頭より後ろになり、EOS のページを書く位置がずれる。読み出しの位置は、シークのずれと `+1` の仮定が打ち消し合って正しいが、書き込みの位置はずれる。
  - 音声を 1 つも受信せずに終わった場合は、ファイルは空で、空のファイルに対する `Seek` が失敗し、同じく `fd.Close()` に到達しない。
- 実測では、Ogg ファイルの出力を有効にした 10 リクエストの後、`.ogg` のファイルディスクリプタが 8 個開いたままだった。GC のファイナライザーで後から閉じられるとみられるが、閉じられるまでの間は開いたままになる。
- `NewWithoutHeader` が失敗した場合は、作成したファイルを閉じずに return する。
- echo を使っていた頃から同じコードで、HTTP サーバーの実装とは関係ない。

### 再現手順

1. `enable_ogg_file_output = true` と `ogg_dir` に任意のディレクトリを設定し、`-service aws` または `gcp` で起動する。
2. `/speech` に音声を送り、音声の送信を終了してリクエストを終了する。
3. `.ogg` のファイルディスクリプタが閉じられていることを `lsof` や `/proc/<pid>/fd` で確認する。閉じられていない場合は、GC が走るまで開いたままになる。

## 設計方針

- EOS のページの書き直しはファイルにだけ行い、閉じた pipe に書き込まない。`OggWriter.Close` は `i.stream` (ファイルと pipe をまとめた `io.MultiWriter`) ではなく `i.fd` に書く。
- `OggWriter.Close` のシークと読み出しのオフセットは、最後のページのセグメント数 (`lastPayloadSize/255+1`) を使って計算する。
- `OggWriter.Close` がエラーを返す場合も、ファイルは必ず閉じる。`fd.Close()` のエラーも返す。
- `opus2ogg` が作成したファイルは、`OggWriter` の生成に失敗した場合も含めて、すべての経路で閉じる。
- `opus2ogg` の defer で `o.Close()` のエラーを捨てずにログに出す。
- `OggWriter.Close` を変更するため、`patch/oggwriter.go.patch` と生成される `oggwriter.go` の両方を更新する。`oggwriter.go` は `make patch` で生成されるため、パッチを更新せずに `oggwriter.go` だけを編集しない。
- `0012-bug-fix-ogg-file-truncated-on-reconnect.md` が、ファイルを `createSpeechHandler` で開いてリクエストの終了時に 1 回だけ閉じる設計に変える場合、`opus2ogg` が `OggWriter` にファイルを渡すかどうかに合わせて、ファイルを閉じる場所を決める。この issue は、`opus2ogg` がファイルを開く現状の構成に対して、ファイルが必ず閉じられるようにする。
  - `0012` を先に実装する場合は、この行を `0012` の設計に合わせて読み替える。

## 完了条件

- Ogg ファイルの出力を有効にしたセッションが終わると、ファイルディスクリプタが閉じられている。
- 音声を 1 つ以上受信した場合、保存した Ogg ファイルの最後のページが EOS になっている。ペイロードが 255 バイト以上のページでも、最後のページが正しい位置に書かれている。
- 上記を確認するテストがある。モックやスタブは使わない。

## 解決方法

- `patch/oggwriter.go.patch` を更新し、`make patch` で `oggwriter.go` を生成し直した。
  - `OggWriter.Close` は、EOS のページを `i.stream` (ファイルと pipe をまとめた `io.MultiWriter`) ではなく `i.fd` に `WriteAt` で書くようにした。pipe が先に閉じていても、ファイルへの書き込みは成功する。
  - シーク位置と読み出しのオフセットを、最後のページのセグメント数 (`lastPayloadSize/255+1`) から求めるようにした。ペイロードが 255 バイト以上のページでも、EOS のページが正しい位置に書かれる。
  - シーク、読み出し、EOS のページの書き込みのいずれかが失敗した場合も、`fd.Close()` を呼ぶようにした。`fd.Close()` のエラーも返す。
  - エラーの文言は、同じファイルの既存のエラーに合わせて英語にした (`failed to seek`、`failed to read the last page`、`failed to write the end of stream page`)。
- 書き込みに成功したページの値を記録し、失敗した場合は記録を取り消すようにした。
  - `createPage` が作った値ではなく、書き込みに成功したページの `pageIndex`、granule、ヘッダーの種別を覚える。
  - 書き込みに失敗したページは、ファイルに残っているページと値が一致しない場合がある。記録を取り消すことで、`Close` がそのページを EOS で上書きしない。
  - 書き込みに成功したページがない場合は、シークや読み出しを行わず、`fd.Close()` の結果だけを返す。空のファイルへのシークが失敗して、正常な終了がエラーのログになるのを防ぐ。
  - EOS を書くときは、覚えたページの値を使い、ヘッダーの種別に EOS を足す。ID ヘッダーのページなら BOS を残す。
- `oggwriter_ext.go` の `Write` も、書き込みに成功した後に `pageIndex` を増やす順序に揃えた。
- `handler.go` の `opus2ogg` を修正した。
  - 作成したファイルは、`NewWithoutHeader` に失敗した場合も含めて、すべての経路で閉じる。
  - `o.Close()` のエラーを捨てずにログに出す。
  - `*os.File` の `Close` は 2 回目でエラーを返すため、`OggWriter` に後始末を任せたかどうかを記録し、二重に閉じないようにした。
- テストを追加した (`ogg_file_close_test.go`)。モックやスタブは使っていない。
  - `TestOggFileOutputClosesFileDescriptor`: セッションの終了後に `/dev/fd` を調べ、ファイルディスクリプタが閉じられていることを確認する。あわせて、最後のページが EOS であることを確認する。`/dev/fd` の各エントリを開いて `Stat` し、対象のファイルとデバイスと inode が一致するかで判定する。Darwin では、開いているファイルディスクリプタへの `Readlink` が失敗するため、リンクの参照先では判定できない。
  - `TestOggFileOutputWritesEOSForLargePayload`: 500 バイトのペイロードを送り、最後のページが EOS で、セグメントの表とペイロードの長さが一致することを確認する。
  - `TestOggFileOutputWithoutAudioDoesNotLogError`: 音声を 1 つも受信せずに終わった場合でも、ファイルが閉じられ、error レベルのログが出ないことを確認する。
  - `TestOggWriterPageWriteFailureDoesNotOverwrite`: ページの書き込みがファイルに届いた後に失敗した場合に、EOS のページでファイルにあるページを上書きしないことを確認する。ID ヘッダーとコメントヘッダーの両方で確認する。記録の取り消しを外すと、2 つのテストの両方が失敗することを確認した。
- 実際に Amazon Transcribe に接続して音声を保存し、確認した。
  - セッション中は `.ogg` のファイルディスクリプタが `lsof` に表示され、停止後は表示されなくなった。
  - 保存した Ogg ファイルは 2938 ページで、最後のページのヘッダーの種別は `0x4` (EOS) だった。
- `CHANGES.md` の `## develop` に `[FIX]` を追加した。
