# ログの出力先の検査で panic する経路がある

- Created: 2026-11-20
- Completed: 2026-12-04
- Branch: feature/fix-logger-init-failure-handling
- Polished: 2026-11-23

## 目的

`log_dir` の設定に問題がある場合に、panic ではなく原因の分かるエラーで起動を中止する。

## 現状

- `logger.go` の `NewLogger` は、`if f, err := os.Stat(config.LogDir); os.IsNotExist(err) || !f.IsDir() { return nil, err }` で `log_dir` を検査している。
  - `os.Stat` が存在しない以外のエラー (権限がない、途中の要素がディレクトリでないなど) を返すと、`f` が nil のまま `f.IsDir()` を呼んで panic する。
  - `log_dir` がファイルの場合は、`err` が nil のため `(nil, nil)` を返す。`cmd/suzu/main.go` の `main` は `err` が nil なので続行し、`zlog.Logger = *logger` で nil を参照して panic する。
- `cmd/suzu/main.go` の `main` は、`NewLogger` が失敗した場合も `cannot parse config file` と出力しており、原因と文言が合っていない。
- ログの出力先のパスを `fmt.Sprintf("%s/%s", config.LogDir, logFilename)` で組み立てている。

## 設計方針

- `os.Stat` のエラーはすべてエラーとして返す。ディレクトリでない場合は、その旨のエラーを返す。ディレクトリが存在し `os.Stat` が成功する場合は、書き込めなくてもこの issue では検査しない。
- `main` は、ロガーの生成に失敗した場合に、ロガーの生成の失敗だと分かる文言で終了する。
- パスの組み立てには `filepath.Join` を使う。

## 完了条件

- `log_dir` が存在しない場合、ファイルである場合、`os.Stat` が権限エラーを返す場合のいずれも、panic せず、原因の分かるエラーで起動を中止する。
- 上記の各場合を確認するテストがある。
- ログファイルのパスを `filepath.Join` で組み立てている。

## 解決方法

- `logger.go` に `validateLogDir` を追加し、`log_dir` の検査をここにまとめた。
  - `os.Stat` が返したエラーは、存在しない場合も権限がない場合もエラーとして返す。`%w` で包むため、`errors.Is` で `os.ErrNotExist` や `os.ErrPermission` を辿れる。
  - `os.Stat` が失敗した場合、`FileInfo` は nil になるため参照しない。これにより panic しない。
  - `log_dir` がディレクトリでない場合は、ディレクトリではないことを示すエラーを返す。以前は `(nil, nil)` を返していたため、呼び出し元が nil のロガーを参照して panic していた。
  - ディレクトリが存在する場合に書き込めるかどうかは、issue の設計方針どおり検査しない。
- ログファイルのパスを `fmt.Sprintf("%s/%s", config.LogDir, logFilename)` から `filepath.Join(config.LogDir, logFilename)` に変更した。
- `cmd/suzu/main.go` の、ロガーの生成に失敗したときの文言を `cannot parse config file` から `cannot initialize logger` に変更した。
- `logger_test.go` を追加した。
  - `TestNewLoggerLogDirError`: `log_dir` が存在しない場合 (`os.ErrNotExist`)、ファイルの場合 (ディレクトリではない旨)、`os.Stat` が権限エラーを返す場合 (`os.ErrPermission`) を確認する。権限を落としても権限エラーにならない環境 (root など) では `t.Skip` する。
  - `TestNewLoggerCreatesLogFile`: `log_dir` の直下にログファイルが作られることを確認する。
- 修正前のコードでこのテストを実行すると、2 件が FAIL し panic が発生することを確認した。
- 実際にバイナリを起動して、次の出力を確認した。
  - `log_dir` が存在しない場合: `cannot initialize logger, err=log_dir を確認できない (log_dir="..."): stat ...: no such file or directory`
  - `log_dir` がファイルの場合: `cannot initialize logger, err=log_dir がディレクトリではない (log_dir="...")`
- パッケージ全体の `go test -race` と `cmd/suzu` のビルドが通ることを確認した。
