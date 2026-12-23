package suzu

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/transcribestreaming"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewAmazonTranscribeClientV2_WithoutProfile_AppliesHTTPClientAndLogMode(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "dummy-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "dummy-secret-key")
	// 環境の AWS_DEFAULTS_MODE で TLS ハンドシェイクのタイムアウトが上書きされないようにする
	t.Setenv("AWS_DEFAULTS_MODE", "")

	disableKeepAlives := true
	idleConnTimeoutSec := 90
	maxIdleConns := 100
	maxIdleConnsPerHost := 10
	maxConnsPerHost := 20
	responseHeaderTimeoutMs := 1234
	expectContinueTimeoutMs := 567
	tlsHandshakeTimeoutMs := 8901

	c := Config{
		Debug:                          true,
		AwsRegion:                      "ap-northeast-1",
		AwsHTTPDisableKeepAlives:       &disableKeepAlives,
		AwsHTTPIdleConnTimeoutSec:      &idleConnTimeoutSec,
		AwsHTTPMaxIdleConns:            &maxIdleConns,
		AwsHTTPMaxIdleConnsPerHost:     &maxIdleConnsPerHost,
		AwsHTTPMaxConnsPerHost:         &maxConnsPerHost,
		AwsHTTPResponseHeaderTimeoutMs: &responseHeaderTimeoutMs,
		AwsHTTPExpectContinueTimeoutMs: &expectContinueTimeoutMs,
		AwsHTTPTLSHandshakeTimeoutMs:   &tlsHandshakeTimeoutMs,
	}

	client, err := NewAmazonTranscribeClientV2(c)
	require.NoError(t, err)

	opts := client.Options()
	require.NotNil(t, opts.HTTPClient)

	// ボディ付きのダンプは、ストリーミングのボディを EOF まで読もうとして停止するため使わない
	// ボディなしの LogRequest と LogResponse は残し、署名などのログは従来どおり出力する
	assert.NotEqual(t, 0, int(opts.ClientLogMode))
	assert.True(t, opts.ClientLogMode.IsSigning())
	assert.True(t, opts.ClientLogMode.IsRetries())
	assert.True(t, opts.ClientLogMode.IsRequest())
	assert.True(t, opts.ClientLogMode.IsResponse())
	assert.True(t, opts.ClientLogMode.IsDeprecatedUsage())
	assert.False(t, opts.ClientLogMode.IsRequestWithBody())
	assert.False(t, opts.ClientLogMode.IsResponseWithBody())

	httpClient, ok := opts.HTTPClient.(*awshttp.BuildableClient)
	require.True(t, ok)

	tr := httpClient.GetTransport()
	assert.Equal(t, *c.AwsHTTPDisableKeepAlives, tr.DisableKeepAlives)
	assert.Equal(t, time.Duration(*c.AwsHTTPIdleConnTimeoutSec)*time.Second, tr.IdleConnTimeout)
	assert.Equal(t, *c.AwsHTTPMaxIdleConns, tr.MaxIdleConns)
	assert.Equal(t, *c.AwsHTTPMaxIdleConnsPerHost, tr.MaxIdleConnsPerHost)
	assert.Equal(t, *c.AwsHTTPMaxConnsPerHost, tr.MaxConnsPerHost)
	assert.Equal(t, time.Duration(*c.AwsHTTPResponseHeaderTimeoutMs)*time.Millisecond, tr.ResponseHeaderTimeout)
	assert.Equal(t, time.Duration(*c.AwsHTTPExpectContinueTimeoutMs)*time.Millisecond, tr.ExpectContinueTimeout)
	assert.Equal(t, time.Duration(*c.AwsHTTPTLSHandshakeTimeoutMs)*time.Millisecond, tr.TLSHandshakeTimeout)
}

// aws_http_* をすべて未設定にした場合は、 aws_profile の有無にかかわらず、各項目が AWS SDK の既定の
// Transport の値になり、 Proxy が http.ProxyFromEnvironment と同一であることを確認する
func TestNewAmazonTranscribeClientV2_UnsetHTTPOptionsUseDefaults(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "dummy-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "dummy-secret-key")
	// 環境の AWS_DEFAULTS_MODE で TLS ハンドシェイクのタイムアウトが上書きされないようにする
	t.Setenv("AWS_DEFAULTS_MODE", "")

	for _, tc := range []struct {
		name       string
		withConfig func(t *testing.T, c *Config)
	}{
		{"aws_profile なし", func(t *testing.T, c *Config) {}},
		{"aws_profile あり", func(t *testing.T, c *Config) {
			credentialFilePath := filepath.Join(t.TempDir(), "credentials")
			credentialFile := `[profile-a]
aws_access_key_id = profile-a-access-key
aws_secret_access_key = profile-a-secret-key
`
			require.NoError(t, os.WriteFile(credentialFilePath, []byte(credentialFile), 0o600))
			c.AwsProfile = "profile-a"
			c.AwsCredentialFile = credentialFilePath
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{AwsRegion: "ap-northeast-1"}
			tc.withConfig(t, &c)

			client, err := NewAmazonTranscribeClientV2(c)
			require.NoError(t, err)

			httpClient, ok := client.Options().HTTPClient.(*awshttp.BuildableClient)
			require.True(t, ok)

			tr := httpClient.GetTransport()
			// 関数の値は == で比較できないため、関数ポインターで同一の関数かを確認する
			assert.Equal(t, reflect.ValueOf(http.ProxyFromEnvironment).Pointer(), reflect.ValueOf(tr.Proxy).Pointer(), "Proxy は http.ProxyFromEnvironment と同一である")
			assert.Equal(t, time.Duration(90)*time.Second, tr.IdleConnTimeout)
			assert.Equal(t, 100, tr.MaxIdleConns)
			assert.Equal(t, 10, tr.MaxIdleConnsPerHost)
			assert.Equal(t, 2048, tr.MaxConnsPerHost)
			assert.Equal(t, time.Second, tr.ExpectContinueTimeout)
			assert.Equal(t, time.Duration(10)*time.Second, tr.TLSHandshakeTimeout)
		})
	}
}

// aws_http_* に 0 を指定した場合は、その値 (0) が Transport に設定されることを確認する
// net/http の Transport では、 IdleConnTimeout, ExpectContinueTimeout, TLSHandshakeTimeout, ResponseHeaderTimeout の
// 0 がタイムアウトなし (無制限) になり、 MaxIdleConns, MaxConnsPerHost の 0 が接続数の上限なしになる
// MaxIdleConnsPerHost の 0 は net/http の既定値 (2) として扱われる
func TestNewAmazonTranscribeClientV2_ZeroHTTPOptionsAreApplied(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "dummy-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "dummy-secret-key")
	// 環境の AWS_DEFAULTS_MODE で TLS ハンドシェイクのタイムアウトが上書きされないようにする
	t.Setenv("AWS_DEFAULTS_MODE", "")

	zero := 0
	disableKeepAlives := false
	c := Config{
		AwsRegion:                      "ap-northeast-1",
		AwsHTTPDisableKeepAlives:       &disableKeepAlives,
		AwsHTTPIdleConnTimeoutSec:      &zero,
		AwsHTTPMaxIdleConns:            &zero,
		AwsHTTPMaxIdleConnsPerHost:     &zero,
		AwsHTTPMaxConnsPerHost:         &zero,
		AwsHTTPResponseHeaderTimeoutMs: &zero,
		AwsHTTPExpectContinueTimeoutMs: &zero,
		AwsHTTPTLSHandshakeTimeoutMs:   &zero,
	}

	client, err := NewAmazonTranscribeClientV2(c)
	require.NoError(t, err)

	httpClient, ok := client.Options().HTTPClient.(*awshttp.BuildableClient)
	require.True(t, ok)

	tr := httpClient.GetTransport()
	assert.False(t, tr.DisableKeepAlives)
	assert.Equal(t, time.Duration(0), tr.IdleConnTimeout, "IdleConnTimeout は 0 (無制限) になる")
	assert.Equal(t, 0, tr.MaxIdleConns, "MaxIdleConns は 0 (無制限) になる")
	assert.Equal(t, 0, tr.MaxIdleConnsPerHost)
	assert.Equal(t, 0, tr.MaxConnsPerHost, "MaxConnsPerHost は 0 (無制限) になる")
	assert.Equal(t, time.Duration(0), tr.ResponseHeaderTimeout)
	assert.Equal(t, time.Duration(0), tr.ExpectContinueTimeout, "ExpectContinueTimeout は 0 (待ち時間なし) になる")
	assert.Equal(t, time.Duration(0), tr.TLSHandshakeTimeout, "TLSHandshakeTimeout は 0 (タイムアウトなし) になる")
}

// awsHTTPTransportValuesForTest は、 aws_http_* に対応する http.Transport の項目の値をまとめたもの
// 1 項目だけ設定した場合のテストで、設定した項目だけが変わり他の項目は既定値のままであることを比較するために使う
type awsHTTPTransportValuesForTest struct {
	disableKeepAlives     bool
	idleConnTimeout       time.Duration
	maxIdleConns          int
	maxIdleConnsPerHost   int
	maxConnsPerHost       int
	responseHeaderTimeout time.Duration
	expectContinueTimeout time.Duration
	tlsHandshakeTimeout   time.Duration
}

// getAWSHTTPTransportValuesForTest は、 tr の値を awsHTTPTransportValuesForTest にして返す
func getAWSHTTPTransportValuesForTest(tr *http.Transport) awsHTTPTransportValuesForTest {
	return awsHTTPTransportValuesForTest{
		disableKeepAlives:     tr.DisableKeepAlives,
		idleConnTimeout:       tr.IdleConnTimeout,
		maxIdleConns:          tr.MaxIdleConns,
		maxIdleConnsPerHost:   tr.MaxIdleConnsPerHost,
		maxConnsPerHost:       tr.MaxConnsPerHost,
		responseHeaderTimeout: tr.ResponseHeaderTimeout,
		expectContinueTimeout: tr.ExpectContinueTimeout,
		tlsHandshakeTimeout:   tr.TLSHandshakeTimeout,
	}
}

// awsHTTPTransportDefaultsForTest は、 AWS SDK の既定の Transport の aws_http_* に対応する項目の値
func awsHTTPTransportDefaultsForTest() awsHTTPTransportValuesForTest {
	return awsHTTPTransportValuesForTest{
		idleConnTimeout:       90 * time.Second,
		maxIdleConns:          100,
		maxIdleConnsPerHost:   10,
		maxConnsPerHost:       2048,
		expectContinueTimeout: time.Second,
		tlsHandshakeTimeout:   10 * time.Second,
	}
}

// TestNewAmazonTranscribeClientV2_PartialHTTPOptionsOverrideOnlySetItem は、 aws_http_* のうち 1 項目だけを設定した場合に、
// その項目だけが Transport に反映され、他の項目は AWS SDK の既定値のままであることを確認する
// aws_profile の有無にかかわらず確認する
func TestNewAmazonTranscribeClientV2_PartialHTTPOptionsOverrideOnlySetItem(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "dummy-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "dummy-secret-key")
	// 環境の AWS_DEFAULTS_MODE で TLS ハンドシェイクのタイムアウトが上書きされないようにする
	t.Setenv("AWS_DEFAULTS_MODE", "")

	// 設定する値は、 AWS SDK の既定値と区別できるようにする
	disableKeepAlives := true
	idleConnTimeoutSec := 7
	maxIdleConns := 7
	maxIdleConnsPerHost := 7
	maxConnsPerHost := 7
	responseHeaderTimeoutMs := 7
	expectContinueTimeoutMs := 7
	tlsHandshakeTimeoutMs := 7

	for _, withProfile := range []bool{false, true} {
		name := "aws_profile なし"
		if withProfile {
			name = "aws_profile あり"
		}
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				set  func(c *Config)
				// modify は、既定の期待値のうち、設定した項目だけを変更する
				modify func(v *awsHTTPTransportValuesForTest)
			}{
				{
					"aws_http_disable_keep_alives だけを true にした場合",
					func(c *Config) { c.AwsHTTPDisableKeepAlives = &disableKeepAlives },
					func(v *awsHTTPTransportValuesForTest) { v.disableKeepAlives = true },
				},
				{
					"aws_http_idle_conn_timeout_sec だけを設定した場合",
					func(c *Config) { c.AwsHTTPIdleConnTimeoutSec = &idleConnTimeoutSec },
					func(v *awsHTTPTransportValuesForTest) {
						v.idleConnTimeout = time.Duration(idleConnTimeoutSec) * time.Second
					},
				},
				{
					"aws_http_max_idle_conns だけを設定した場合",
					func(c *Config) { c.AwsHTTPMaxIdleConns = &maxIdleConns },
					func(v *awsHTTPTransportValuesForTest) { v.maxIdleConns = maxIdleConns },
				},
				{
					"aws_http_max_idle_conns_per_host だけを設定した場合",
					func(c *Config) { c.AwsHTTPMaxIdleConnsPerHost = &maxIdleConnsPerHost },
					func(v *awsHTTPTransportValuesForTest) { v.maxIdleConnsPerHost = maxIdleConnsPerHost },
				},
				{
					"aws_http_max_conns_per_host だけを設定した場合",
					func(c *Config) { c.AwsHTTPMaxConnsPerHost = &maxConnsPerHost },
					func(v *awsHTTPTransportValuesForTest) { v.maxConnsPerHost = maxConnsPerHost },
				},
				{
					"aws_http_response_header_timeout_ms だけを設定した場合",
					func(c *Config) { c.AwsHTTPResponseHeaderTimeoutMs = &responseHeaderTimeoutMs },
					func(v *awsHTTPTransportValuesForTest) {
						v.responseHeaderTimeout = time.Duration(responseHeaderTimeoutMs) * time.Millisecond
					},
				},
				{
					"aws_http_expect_continue_timeout_ms だけを設定した場合",
					func(c *Config) { c.AwsHTTPExpectContinueTimeoutMs = &expectContinueTimeoutMs },
					func(v *awsHTTPTransportValuesForTest) {
						v.expectContinueTimeout = time.Duration(expectContinueTimeoutMs) * time.Millisecond
					},
				},
				{
					"aws_http_tls_handshake_timeout_ms だけを設定した場合",
					func(c *Config) { c.AwsHTTPTLSHandshakeTimeoutMs = &tlsHandshakeTimeoutMs },
					func(v *awsHTTPTransportValuesForTest) {
						v.tlsHandshakeTimeout = time.Duration(tlsHandshakeTimeoutMs) * time.Millisecond
					},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					c := Config{AwsRegion: "ap-northeast-1"}
					if withProfile {
						credentialFilePath := filepath.Join(t.TempDir(), "credentials")
						credentialFile := `[profile-a]
aws_access_key_id = profile-a-access-key
aws_secret_access_key = profile-a-secret-key
`
						require.NoError(t, os.WriteFile(credentialFilePath, []byte(credentialFile), 0o600))
						c.AwsProfile = "profile-a"
						c.AwsCredentialFile = credentialFilePath
					}
					tc.set(&c)

					client, err := NewAmazonTranscribeClientV2(c)
					require.NoError(t, err)

					httpClient, ok := client.Options().HTTPClient.(*awshttp.BuildableClient)
					require.True(t, ok)

					tr := httpClient.GetTransport()

					// 設定した項目だけが変わり、他の項目は AWS SDK の既定値のままである
					// http.Transport を 1 項目ずつ比較すると、設定していない他の項目の違いも検出できる
					want := awsHTTPTransportDefaultsForTest()
					tc.modify(&want)
					assert.Equal(t, want, getAWSHTTPTransportValuesForTest(tr))
				})
			}
		})
	}
}

// debug が無効の場合は、SDK のログを一切有効にしないことを確認する
func TestNewAmazonTranscribeClientV2_WithoutDebug_DisablesLogMode(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "dummy-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "dummy-secret-key")

	c := Config{
		Debug:     false,
		AwsRegion: "ap-northeast-1",
	}

	client, err := NewAmazonTranscribeClientV2(c)
	require.NoError(t, err)

	// すべてのビットが立っていないことで、すべての種別のログが無効になっていることを確認する
	assert.Equal(t, 0, int(client.Options().ClientLogMode))
}

func TestNewAmazonTranscribeClientV2_WithProfile_UsesCredentialFile(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("HOME", t.TempDir())

	credentialFilePath := filepath.Join(t.TempDir(), "credentials")
	credentialFile := `[profile-a]
aws_access_key_id = profile-a-access-key
aws_secret_access_key = profile-a-secret-key
`
	err := os.WriteFile(credentialFilePath, []byte(credentialFile), 0o600)
	require.NoError(t, err)

	c := Config{
		AwsRegion:         "ap-northeast-1",
		AwsProfile:        "profile-a",
		AwsCredentialFile: credentialFilePath,
	}

	client, err := NewAmazonTranscribeClientV2(c)
	require.NoError(t, err)

	creds, err := client.Options().Credentials.Retrieve(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "profile-a-access-key", creds.AccessKeyID)
	assert.Equal(t, "profile-a-secret-key", creds.SecretAccessKey)
}

// TestCloseInputStreamWriterMiddleware_HandleFinalize は、追加した Finalize ミドルウェアが
// in.Request と ctx を変えずに next へ渡すことと、 ctx の終了でパイプの書き手が閉じられることを確認する
func TestCloseInputStreamWriterMiddleware_HandleFinalize(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		requestToMiddleware interface{}
		requestToNext       interface{}
		ctxToMiddleware     context.Context
		ctxToNext           context.Context
		writer              io.WriteCloser
		stream              io.Reader
		writeDone           chan error
	)
	// next に入ったことをテストの goroutine に知らせる
	nextEntered := make(chan struct{})

	// ctx にパイプの書き手を設定するため、 InitializeStreamWriter を通してから追加したミドルウェアを呼ぶ
	next := middleware.FinalizeHandlerFunc(func(ctx context.Context, in middleware.FinalizeInput) (middleware.FinalizeOutput, middleware.Metadata, error) {
		requestToNext = in.Request
		ctxToNext = ctx
		writer = smithyhttp.GetInputStreamWriter(ctx)
		req, ok := in.Request.(*smithyhttp.Request)
		if !ok {
			return middleware.FinalizeOutput{}, middleware.Metadata{}, fmt.Errorf("in.Request が *smithyhttp.Request ではない : %T", in.Request)
		}
		stream = req.GetStream()

		// ctx が終了すると、ミドルウェアが書き手を閉じるため、パイプの読み取りが戻る
		writeDone = make(chan error, 1)
		go func() {
			_, err := stream.Read(make([]byte, 1))
			writeDone <- err
		}()
		close(nextEntered)

		<-ctx.Done()
		return middleware.FinalizeOutput{Result: in.Request}, middleware.Metadata{}, nil
	})

	mw := &closeInputStreamWriterMiddleware{}
	wrapper := middleware.FinalizeHandlerFunc(func(ctx context.Context, in middleware.FinalizeInput) (middleware.FinalizeOutput, middleware.Metadata, error) {
		requestToMiddleware = in.Request
		ctxToMiddleware = ctx
		return mw.HandleFinalize(ctx, in, next)
	})

	// next は ctx が終了するまで戻らないため、別の goroutine で呼ぶ
	resultErr := make(chan error, 1)
	go func() {
		_, _, err := (&smithyhttp.InitializeStreamWriter{}).HandleFinalize(ctx, middleware.FinalizeInput{Request: smithyhttp.NewStackRequest()}, wrapper)
		resultErr <- err
	}()

	select {
	case <-nextEntered:
	case <-time.After(10 * time.Second):
		t.Fatal("next が呼ばれなかった")
	}

	// in.Request と ctx をそのまま next に渡す
	assert.Same(t, requestToMiddleware, requestToNext)
	assert.Equal(t, ctxToMiddleware, ctxToNext)
	// InitializeStreamWriter が ctx に設定したパイプの書き手を取得できる
	require.NotNil(t, writer)

	// ctx を終了するまでは、書き手は閉じられておらず、パイプの読み取りは戻らない
	//
	// 入口で無条件に書き手を閉じる実装にすると、この確認で検出できる
	// writeDone はバッファ 1 のため、 cancel の後に受信するだけでは、すでに閉じられていても通ってしまう
	select {
	case err := <-writeDone:
		t.Fatalf("ctx を終了する前にパイプの読み取りが戻った : %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	// ctx を終了すると、書き手が閉じられてパイプの読み取りが戻る
	cancel()
	select {
	case err := <-writeDone:
		assert.ErrorIs(t, err, io.EOF)
	case <-time.After(10 * time.Second):
		t.Fatal("ctx を終了してもパイプの書き手が閉じられなかった")
	}

	require.NoError(t, <-resultErr)
}

// TestCloseInputStreamWriterMiddleware_KeepsWriterOpenAfterNextReturns は、
// next.HandleFinalize が戻った後に ctx を終了しても書き手が閉じられず、
// イベントストリームの書き手に書いたデータがパイプの読み手に届くことを確認する
//
// 追加したミドルウェアは next.HandleFinalize が戻ったら goroutine を止める
// 止めない場合、 next が戻った後に ctx が終了すると確立済みのストリームの書き手が閉じられ、
// 書き手への書き込みが失敗する
func TestCloseInputStreamWriterMiddleware_KeepsWriterOpenAfterNextReturns(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var (
		writer     io.WriteCloser
		stream     io.Reader
		streamRead = make(chan []byte, 1)
		readErr    = make(chan error, 1)
	)

	next := middleware.FinalizeHandlerFunc(func(ctx context.Context, in middleware.FinalizeInput) (middleware.FinalizeOutput, middleware.Metadata, error) {
		writer = smithyhttp.GetInputStreamWriter(ctx)
		req, ok := in.Request.(*smithyhttp.Request)
		if !ok {
			return middleware.FinalizeOutput{}, middleware.Metadata{}, fmt.Errorf("in.Request が *smithyhttp.Request ではない : %T", in.Request)
		}
		stream = req.GetStream()

		// ctx を終了させずに next を戻る
		return middleware.FinalizeOutput{Result: in.Request}, middleware.Metadata{}, nil
	})

	mw := &closeInputStreamWriterMiddleware{}
	wrapper := middleware.FinalizeHandlerFunc(func(ctx context.Context, in middleware.FinalizeInput) (middleware.FinalizeOutput, middleware.Metadata, error) {
		return mw.HandleFinalize(ctx, in, next)
	})

	_, _, err := (&smithyhttp.InitializeStreamWriter{}).HandleFinalize(ctx, middleware.FinalizeInput{Request: smithyhttp.NewStackRequest()}, wrapper)
	require.NoError(t, err)
	require.NotNil(t, writer)

	// next が戻った後に ctx を終了しても、書き手は閉じられていない
	cancel()

	// 書き手に書いたデータが、パイプの読み手に届く
	go func() {
		if _, err := writer.Write([]byte("event")); err != nil {
			readErr <- err
			return
		}
		readErr <- nil
	}()

	go func() {
		buf := make([]byte, len("event"))
		_, err := io.ReadFull(stream, buf)
		if err != nil {
			streamRead <- nil
			return
		}
		streamRead <- buf
	}()

	select {
	case buf := <-streamRead:
		assert.Equal(t, []byte("event"), buf, "書き手に書いたデータが読み手に届く")
	case <-time.After(10 * time.Second):
		t.Fatal("書き手に書いたデータが読み手に届かなかった")
	}
	assert.NoError(t, <-readErr, "next が戻った後の書き込みは失敗しない")
}

// TestNewAmazonTranscribeClientV2_AddsCloseInputStreamWriterMiddleware は、
// NewAmazonTranscribeClientV2 が返すクライアントの APIOptions を適用した
// Finalize の並びに Signing と InitializeStreamWriter が残り、
// 追加したミドルウェアが InitializeStreamWriter より後に実行されることを確認する
func TestNewAmazonTranscribeClientV2_AddsCloseInputStreamWriterMiddleware(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "dummy-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "dummy-secret-key")

	c := Config{AwsRegion: "ap-northeast-1"}
	client, err := NewAmazonTranscribeClientV2(c)
	require.NoError(t, err)

	// StartStreamTranscription の操作で stack が組み立てられた後、 APIOptions が適用される
	// 適用の最後に stack の Finalize の並びを取得する
	var finalizeIDs []string
	probe := func(stack *middleware.Stack) error {
		finalizeIDs = stack.Finalize.List()
		return nil
	}

	// 接続は行わずに middleware stack の組み立てだけを確認するため、 ctx は先に終了しておく
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	at := NewAmazonTranscribeV2(c, "ja-JP", 48000, 1)
	input := NewStartStreamTranscriptionInputV2(at)
	_, err = client.StartStreamTranscription(ctx, &input, transcribestreaming.WithAPIOptions(probe))
	require.Error(t, err)

	require.NotEmpty(t, finalizeIDs)

	indexOf := func(id string) int {
		for i, v := range finalizeIDs {
			if v == id {
				return i
			}
		}
		return -1
	}

	// Signing と InitializeStreamWriter が並びに残っている
	signing := indexOf("Signing")
	require.NotEqual(t, -1, signing, "Signing が Finalize の並びにない : %v", finalizeIDs)
	initStream := indexOf("InitializeStreamWriter")
	require.NotEqual(t, -1, initStream, "InitializeStreamWriter が Finalize の並びにない : %v", finalizeIDs)
	// 追加したミドルウェアが InitializeStreamWriter より後に実行される
	mw := indexOf("SuzuCloseInputStreamWriter")
	require.NotEqual(t, -1, mw, "追加したミドルウェアが Finalize の並びにない : %v", finalizeIDs)
	assert.Less(t, signing, initStream, "Signing は InitializeStreamWriter より前にある : %v", finalizeIDs)
	assert.Less(t, initStream, mw, "追加したミドルウェアは InitializeStreamWriter より後にある : %v", finalizeIDs)
}

// TestAmazonTranscribeV2StartReturnsErrorWithoutSharedClient は、 Config に共有するクライアントが
// 設定されていない場合に、 Start が音声を読む前にエラーを返すことを確認する
// NewServer を経由せずに Config を直接組み立てた場合はクライアントが設定されない
func TestAmazonTranscribeV2StartReturnsErrorWithoutSharedClient(t *testing.T) {
	c := Config{}
	at := NewAmazonTranscribeV2(c, "ja-JP", 48000, 1)

	// 音声を読まないことを確認するため、 Read が呼ばれたら記録する
	r := &readCalledReaderForTest{}
	_, err := at.Start(t.Context(), io.NopCloser(r), soraHeader{})
	assert.EqualError(t, err, "aws transcribe client is not configured", "クライアントが設定されていなければ Start はエラーを返す")
	assert.False(t, r.readCalled, "クライアントが未設定なら音声を読まない")
}

// readCalledReaderForTest は、 Read が呼ばれたかどうかを記録するテスト用の io.Reader
type readCalledReaderForTest struct {
	readCalled bool
}

// Read は Read が呼ばれたことを記録して io.EOF を返す
func (r *readCalledReaderForTest) Read([]byte) (int, error) {
	r.readCalled = true
	return 0, io.EOF
}

// sharedClientForProbeTest は、 StartStreamTranscription が呼ばれたことを記録するプローブを
// APIOptions に追加したクライアントを返す
//
// プローブは、操作のミドルウェアのスタックを組み立てるときに呼ばれる。 Start や Handle が
// 共有クライアントの StartStreamTranscription を呼ぶとプローブが呼ばれ、返したエラーで操作を止める。
// 引数の err はプローブから返すエラーである。
func sharedClientForProbeTest(calls *int, err error) *transcribestreaming.Client {
	probe := func(stack *middleware.Stack) error {
		*calls++
		return err
	}
	cfg := aws.Config{
		Region:     "us-east-1",
		APIOptions: []func(*middleware.Stack) error{probe},
	}
	return transcribestreaming.NewFromConfig(cfg)
}

// TestAmazonTranscribeV2StartCallsStartStreamTranscriptionOnSharedClient は、 Start が
// Server が保持する共有クライアントの StartStreamTranscription を呼ぶことを確認する
//
// 共有クライアントにプローブを追加し、 Start が別のクライアントを作るようになると
// プローブが呼ばれなくなる。
func TestAmazonTranscribeV2StartCallsStartStreamTranscriptionOnSharedClient(t *testing.T) {
	probeErr := errors.New("probe")
	calls := 0
	client := sharedClientForProbeTest(&calls, probeErr)

	c := Config{
		DisableSilentPacket: true,
	}
	at := NewAmazonTranscribeV2(c, "ja-JP", 48000, 1)
	at.awsTranscribeClient = client

	_, err := at.Start(t.Context(), io.NopCloser(strings.NewReader("\xfc\xff\xfe")), soraHeader{})
	assert.ErrorIs(t, err, probeErr, "Start は共有クライアントのエラーを返す")
	assert.Equal(t, 1, calls, "共有クライアントの StartStreamTranscription が 1 回呼ばれる")
}

// TestAmazonTranscribeV2HandlerHandleCallsStartStreamTranscriptionOnSharedClient は、
// AmazonTranscribeV2Handler.Handle が Server が保持する共有クライアントの
// StartStreamTranscription を呼ぶことを確認する
//
// リトライでは同じハンドラーの Handle が繰り返し呼ばれ、そのたびに共有クライアントを使う。
func TestAmazonTranscribeV2HandlerHandleCallsStartStreamTranscriptionOnSharedClient(t *testing.T) {
	setAwsEnvForTest(t, "")

	probeErr := errors.New("probe")
	calls := 0
	client := sharedClientForProbeTest(&calls, probeErr)

	config := Config{
		ListenAddr:          "127.0.0.1",
		DisableSilentPacket: true,
		MaxRetry:            1,
		RetryIntervalMs:     1,
	}
	header := soraHeader{
		SoraChannelID:    "test-channel-id",
		SoraSessionID:    "test-session-id",
		SoraConnectionID: "test-connection-id",
	}
	h, ok := NewAmazonTranscribeV2Handler(config, header.SoraChannelID, header.SoraConnectionID, 48000, 1, "ja-JP", onResultFuncForTest).(*AmazonTranscribeV2Handler)
	require.True(t, ok, "AWS のサービスハンドラー")
	h.awsTranscribeClient = client

	opusCh := make(chan opus, 1)
	opusCh <- opus{Payload: []byte{0xFC, 0xFF, 0x01}}
	reader, release, err := h.Handle(t.Context(), opusCh, nil, header)
	assert.ErrorIs(t, err, probeErr, "Handle は共有クライアントのエラーを返す")
	assert.Nil(t, reader, "Handle の reader")
	assert.Nil(t, release, "Handle の release")
	assert.Equal(t, 1, calls, "共有クライアントの StartStreamTranscription が 1 回呼ばれる")
}
