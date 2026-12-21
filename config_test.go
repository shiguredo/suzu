package suzu

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Version は VERSION ファイルを埋め込んだ値から作っている
// VERSION ファイルは末尾に改行を含むため、取り除かずに使うと
// ヘルスチェックのレスポンスや -V の出力に改行が混ざる
func TestVersion(t *testing.T) {
	// 空の場合は VERSION ファイルの埋め込みに失敗している
	assert.NotEmpty(t, Version, "バージョンが空です")

	// 前後に空白や改行が残っていないことを確認する
	assert.Equal(t, strings.TrimSpace(Version), Version, "バージョンの前後に空白や改行が含まれています")
}

// TestNewConfig_AwsHTTPOptions は、 aws_http_* の各項目が config.ini の値から
// ポインタとして読み込まれることを確認する
// 0 を指定した場合はポインタに 0 が入り、未設定の場合は nil のままになる
func TestNewConfig_AwsHTTPOptions(t *testing.T) {
	t.Run("aws_http_* を指定した場合", func(t *testing.T) {
		configFile := filepath.Join(t.TempDir(), "config.ini")
		content := `listen_addr = 0.0.0.0
aws_http_disable_keep_alives = false
aws_http_idle_conn_timeout_sec = 0
aws_http_max_idle_conns = 0
aws_http_max_idle_conns_per_host = 0
aws_http_max_conns_per_host = 0
aws_http_response_header_timeout_ms = 0
aws_http_expect_continue_timeout_ms = 0
aws_http_tls_handshake_timeout_ms = 0
`
		require.NoError(t, os.WriteFile(configFile, []byte(content), 0o600))

		config, err := NewConfig(configFile)
		require.NoError(t, err)

		require.NotNil(t, config.AwsHTTPDisableKeepAlives)
		assert.False(t, *config.AwsHTTPDisableKeepAlives)
		require.NotNil(t, config.AwsHTTPIdleConnTimeoutSec)
		assert.Equal(t, 0, *config.AwsHTTPIdleConnTimeoutSec)
		require.NotNil(t, config.AwsHTTPMaxIdleConns)
		assert.Equal(t, 0, *config.AwsHTTPMaxIdleConns)
		require.NotNil(t, config.AwsHTTPMaxIdleConnsPerHost)
		assert.Equal(t, 0, *config.AwsHTTPMaxIdleConnsPerHost)
		require.NotNil(t, config.AwsHTTPMaxConnsPerHost)
		assert.Equal(t, 0, *config.AwsHTTPMaxConnsPerHost)
		require.NotNil(t, config.AwsHTTPResponseHeaderTimeoutMs)
		assert.Equal(t, 0, *config.AwsHTTPResponseHeaderTimeoutMs)
		require.NotNil(t, config.AwsHTTPExpectContinueTimeoutMs)
		assert.Equal(t, 0, *config.AwsHTTPExpectContinueTimeoutMs)
		require.NotNil(t, config.AwsHTTPTLSHandshakeTimeoutMs)
		assert.Equal(t, 0, *config.AwsHTTPTLSHandshakeTimeoutMs)
	})

	t.Run("aws_http_* を指定しない場合", func(t *testing.T) {
		configFile := filepath.Join(t.TempDir(), "config.ini")
		content := "listen_addr = 0.0.0.0\n"
		require.NoError(t, os.WriteFile(configFile, []byte(content), 0o600))

		config, err := NewConfig(configFile)
		require.NoError(t, err)

		assert.Nil(t, config.AwsHTTPDisableKeepAlives)
		assert.Nil(t, config.AwsHTTPIdleConnTimeoutSec)
		assert.Nil(t, config.AwsHTTPMaxIdleConns)
		assert.Nil(t, config.AwsHTTPMaxIdleConnsPerHost)
		assert.Nil(t, config.AwsHTTPMaxConnsPerHost)
		assert.Nil(t, config.AwsHTTPResponseHeaderTimeoutMs)
		assert.Nil(t, config.AwsHTTPExpectContinueTimeoutMs)
		assert.Nil(t, config.AwsHTTPTLSHandshakeTimeoutMs)
	})
}
