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
// 値 (0 / false を含む) を指定した場合はその値がポインタに入り、未設定の場合は nil のままになる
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

	t.Run("aws_http_* に 0 以外の値や true を指定した場合", func(t *testing.T) {
		configFile := filepath.Join(t.TempDir(), "config.ini")
		content := `listen_addr = 0.0.0.0
aws_http_disable_keep_alives = true
aws_http_idle_conn_timeout_sec = 30
aws_http_max_idle_conns = 20
aws_http_max_idle_conns_per_host = 5
aws_http_max_conns_per_host = 40
aws_http_response_header_timeout_ms = 1500
aws_http_expect_continue_timeout_ms = 750
aws_http_tls_handshake_timeout_ms = 5000
`
		require.NoError(t, os.WriteFile(configFile, []byte(content), 0o600))

		config, err := NewConfig(configFile)
		require.NoError(t, err)

		require.NotNil(t, config.AwsHTTPDisableKeepAlives)
		assert.True(t, *config.AwsHTTPDisableKeepAlives)
		require.NotNil(t, config.AwsHTTPIdleConnTimeoutSec)
		assert.Equal(t, 30, *config.AwsHTTPIdleConnTimeoutSec)
		require.NotNil(t, config.AwsHTTPMaxIdleConns)
		assert.Equal(t, 20, *config.AwsHTTPMaxIdleConns)
		require.NotNil(t, config.AwsHTTPMaxIdleConnsPerHost)
		assert.Equal(t, 5, *config.AwsHTTPMaxIdleConnsPerHost)
		require.NotNil(t, config.AwsHTTPMaxConnsPerHost)
		assert.Equal(t, 40, *config.AwsHTTPMaxConnsPerHost)
		require.NotNil(t, config.AwsHTTPResponseHeaderTimeoutMs)
		assert.Equal(t, 1500, *config.AwsHTTPResponseHeaderTimeoutMs)
		require.NotNil(t, config.AwsHTTPExpectContinueTimeoutMs)
		assert.Equal(t, 750, *config.AwsHTTPExpectContinueTimeoutMs)
		require.NotNil(t, config.AwsHTTPTLSHandshakeTimeoutMs)
		assert.Equal(t, 5000, *config.AwsHTTPTLSHandshakeTimeoutMs)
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

// TestShowConfig_AwsHTTPOptions は、 ShowConfig が aws_http_* のポインタを JSON の値として出力することを確認する
// 設定した項目は値 (真偽値 / 数値) で出力され、未設定 (nil) の項目は null で出力される
func TestShowConfig_AwsHTTPOptions(t *testing.T) {
	logs := captureLog(t)

	keepAlivesDisabled := true
	idleConnTimeoutSec := 0
	c := Config{
		AwsHTTPDisableKeepAlives:  &keepAlivesDisabled,
		AwsHTTPIdleConnTimeoutSec: &idleConnTimeoutSec,
	}
	ShowConfig(&c)

	conf := findLogs(logEntries(t, logs), "CONF")
	require.NotEmpty(t, conf)

	// キーに対応するログの値を返す。キーが出力されていなければ nil と false を返す
	findValue := func(key string) (any, bool) {
		for _, entry := range conf {
			if v, ok := entry[key]; ok {
				return v, true
			}
		}
		return nil, false
	}

	// 設定した項目は値で出力される
	v, ok := findValue("aws_http_disable_keep_alives")
	require.True(t, ok, "aws_http_disable_keep_alives のキーが出力されなかった")
	b, ok := v.(bool)
	require.True(t, ok, "aws_http_disable_keep_alives の値が真偽値ではない : %T", v)
	assert.True(t, b)

	// 0 を指定した場合は null ではなく 0 になり、未設定と区別できる
	v, ok = findValue("aws_http_idle_conn_timeout_sec")
	require.True(t, ok, "aws_http_idle_conn_timeout_sec のキーが出力されなかった")
	assert.Equal(t, float64(0), v)

	// 未設定の項目はキーが出力され、値は null になる
	for _, key := range []string{
		"aws_http_max_idle_conns",
		"aws_http_max_idle_conns_per_host",
		"aws_http_max_conns_per_host",
		"aws_http_response_header_timeout_ms",
		"aws_http_expect_continue_timeout_ms",
		"aws_http_tls_handshake_timeout_ms",
	} {
		v, ok := findValue(key)
		require.True(t, ok, "%s のキーが出力されなかった", key)
		assert.Nil(t, v, "%s は null で出力される", key)
	}
}
