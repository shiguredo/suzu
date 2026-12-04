package suzu

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewLoggerLogDirError は、log_dir に問題がある場合に、panic せずに原因の分かるエラーを返すことを確認する
//
// NewLogger は log_dir を検査する。以前は os.Stat が存在しない以外のエラーを返した場合に
// nil の FileInfo を参照して panic し、log_dir がファイルの場合は (nil, nil) を返していた。
func TestNewLoggerLogDirError(t *testing.T) {
	t.Run("log_dir が存在しない", func(t *testing.T) {
		// 存在しないディレクトリを指す
		logDir := filepath.Join(t.TempDir(), "not-exist")

		logger, err := NewLogger(newFileLoggerConfig(logDir), "suzu.jsonl", "suzu")
		assert.Nil(t, logger, "ロガー")
		require.Error(t, err, "エラー")
		assert.Contains(t, err.Error(), "log_dir", "エラーに log_dir を含む")
		assert.ErrorIs(t, err, os.ErrNotExist, "存在しないエラー")
	})

	t.Run("log_dir がファイル", func(t *testing.T) {
		// ディレクトリではなくファイルを指す
		logDir := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(logDir, []byte("not a directory"), 0o644); err != nil {
			t.Fatalf("テストファイルの作成に失敗しました: %v", err)
		}

		logger, err := NewLogger(newFileLoggerConfig(logDir), "suzu.jsonl", "suzu")
		// 以前は (nil, nil) を返し、呼び出し元が nil のロガーを参照して panic していた
		assert.Nil(t, logger, "ロガー")
		require.Error(t, err, "エラー")
		assert.Contains(t, err.Error(), "ディレクトリではない", "エラーに理由を含む")
	})

	t.Run("log_dir の確認で権限エラーになる", func(t *testing.T) {
		// 権限のない親ディレクトリの下を指す
		// 親ディレクトリの権限を落とすことで、os.Stat が権限エラーを返す
		parent := t.TempDir()
		locked := filepath.Join(parent, "locked")
		if err := os.Mkdir(locked, 0o755); err != nil {
			t.Fatalf("テスト用ディレクトリの作成に失敗しました: %v", err)
		}
		if err := os.Mkdir(filepath.Join(locked, "inner"), 0o755); err != nil {
			t.Fatalf("テスト用ディレクトリの作成に失敗しました: %v", err)
		}
		if err := os.Chmod(locked, 0o000); err != nil {
			t.Fatalf("権限の変更に失敗しました: %v", err)
		}
		// 権限を戻さないと、テンポラリディレクトリの削除に失敗する
		t.Cleanup(func() {
			_ = os.Chmod(locked, 0o755)
		})

		logDir := filepath.Join(locked, "inner")

		// 権限を落とせない環境 (root など) では、この確認は意味を持たない
		if _, statErr := os.Stat(logDir); statErr == nil || os.IsNotExist(statErr) {
			t.Skip("権限を落としても os.Stat が権限エラーを返さないため、確認できない")
		}

		logger, err := NewLogger(newFileLoggerConfig(logDir), "suzu.jsonl", "suzu")
		// 以前は nil の FileInfo を参照して panic していた
		assert.Nil(t, logger, "ロガー")
		require.Error(t, err, "エラー")
		assert.Contains(t, err.Error(), "log_dir", "エラーに log_dir を含む")
		assert.ErrorIs(t, err, os.ErrPermission, "権限エラー")
	})
}

// TestNewLoggerCreatesLogFile は、log_dir がディレクトリの場合に、
// そのディレクトリの直下にログファイルが作られることを確認する
//
// パスの組み立てに filepath.Join を使っているため、log_dir の末尾の区切り文字が
// 重複しない。ログファイルが log_dir の直下に作られることを確認する。
func TestNewLoggerCreatesLogFile(t *testing.T) {
	logDir := t.TempDir()
	const logName = "suzu.jsonl"

	logger, err := NewLogger(newFileLoggerConfig(logDir), logName, "suzu")
	require.NoError(t, err, "ロガーの生成")
	require.NotNil(t, logger, "ロガー")

	// lumberjack は最初の書き込みでファイルを作る
	logger.Info().Msg("テスト用のログ")

	assert.FileExists(t, filepath.Join(logDir, logName), "ログファイル")
}

// newFileLoggerConfig は、ログの出力先をディレクトリにする Config を返す
//
// log_stdout を有効にすると、log_dir を検査せずに標準出力へ出力するため、
// log_dir の検査を確認するには無効にする必要がある
func newFileLoggerConfig(logDir string) *Config {
	return &Config{
		LogDir:    logDir,
		LogName:   "suzu.jsonl",
		LogStdout: false,
		Debug:     false,
	}
}
