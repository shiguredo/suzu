package suzu

import (
	_ "embed"
	"fmt"
	"net/netip"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/transcribestreaming"
	zlog "github.com/rs/zerolog/log"
	"gopkg.in/ini.v1"
)

// VERSION ファイルの内容をそのまま埋め込んだもの
// ファイルの末尾には改行が含まれるため、直接は使わず Version を使うこと
//
//go:embed VERSION
var versionFile string

// Version は Suzu のバージョン
// VERSION ファイルの末尾の改行がヘルスチェックのレスポンスや -V の出力に混ざらないよう、
// 前後の空白を取り除いている
var Version = strings.TrimSpace(versionFile)

const (
	defaultLogDir  = "."
	defaultLogName = "suzu.jsonl"

	defaultLogRotateMaxSize    = 200
	defaultLogRotateMaxBackups = 7
	defaultLogRotateMaxAge     = 30

	defaultExporterListenAddr = "0.0.0.0"
	defaultExporterListenPort = 5891

	// 10s
	defaultTimeToWaitForOpusPacketMs = 10000

	// リトライ間隔 100ms
	defaultRetryIntervalMs = 100
)

type Config struct {
	Version string

	Debug bool `ini:"debug"`

	HTTPS      bool   `ini:"https"`
	ListenAddr string `ini:"listen_addr"`
	ListenPort int    `ini:"listen_port"`

	AudioStreamingHeader bool `ini:"audio_streaming_header"`

	TLSFullchainFile    string `ini:"tls_fullchain_file"`
	TLSPrivkeyFile      string `ini:"tls_privkey_file"`
	TLSVerifyCacertPath string `ini:"tls_verify_cacert_path"` // クライアント認証用

	HTTP2MaxConcurrentStreams uint32 `ini:"http2_max_concurrent_streams"`
	HTTP2MaxReadFrameSize     uint32 `ini:"http2_max_read_frame_size"`
	HTTP2IdleTimeout          uint32 `ini:"http2_idle_timeout"`

	// 末尾スラッシュ付きのパスを、末尾スラッシュなしのルートとして受け付けないようにするかどうか
	DisableTrailingSlashRemoval bool `ini:"disable_trailing_slash_removal"`
	// 登録したパスへの OPTIONS に、204 と Allow ヘッダーを返さないようにするかどうか
	DisableOptionsResponse bool `ini:"disable_options_response"`

	MaxRetry        int      `ini:"max_retry"`
	RetryIntervalMs int      `ini:"retry_interval_ms"`
	RetryTargets    []string `ini:"retry_targets"`

	ExporterHTTPS      bool   `ini:"exporter_https"`
	ExporterListenAddr string `ini:"exporter_listen_addr"`
	ExporterListenPort int    `ini:"exporter_listen_port"`

	SkipBasicAuth     bool   `ini:"skip_basic_auth"`
	BasicAuthUsername string `ini:"basic_auth_username"`
	BasicAuthPassword string `ini:"basic_auth_password"`

	SampleRate   int `ini:"audio_sample_rate"`
	ChannelCount int `ini:"audio_channel_count"`

	EnableOggFileOutput bool   `ini:"enable_ogg_file_output"`
	OggDir              string `ini:"ogg_dir"`

	DumpFile string `ini:"dump_file"`

	LogDir    string `ini:"log_dir"`
	LogName   string `ini:"log_name"`
	LogStdout bool   `ini:"log_stdout"`

	LogRotateMaxSize    int  `ini:"log_rotate_max_size"`
	LogRotateMaxBackups int  `ini:"log_rotate_max_backups"`
	LogRotateMaxAge     int  `ini:"log_rotate_max_age"`
	LogRotateCompress   bool `ini:"log_rotate_compress"`

	LogMessageKeyName   string `ini:"log_message_key_name"`
	LogTimestampKeyName string `ini:"log_timestamp_key_name"`

	DebugConsoleLog     bool `ini:"debug_console_log"`
	DebugConsoleLogJSON bool `ini:"debug_console_log_json"`

	DisableSilentPacket       bool `ini:"disable_silent_packet"`
	TimeToWaitForOpusPacketMs int  `ini:"time_to_wait_for_opus_packet_ms"`

	// aws の場合は IsPartial が false, gcp の場合は IsFinal が true の場合にのみ結果を返す指定
	FinalResultOnly bool `ini:"final_result_only"`

	MinimumConfidenceScore float64 `ini:"minimum_confidence_score"`
	MinimumTranscribedTime float64 `ini:"minimum_transcribed_time"`

	// Amazon Web Services
	AwsCredentialFile                    string `ini:"aws_credential_file"`
	AwsProfile                           string `ini:"aws_profile"`
	AwsRegion                            string `ini:"aws_region"`
	AwsEnablePartialResultsStabilization bool   `ini:"aws_enable_partial_results_stabilization"`
	AwsPartialResultsStability           string `ini:"aws_partial_results_stability"`
	AwsEnableChannelIdentification       bool   `ini:"aws_enable_channel_identification"`
	// 変換結果に含める項目の有無の指定
	AwsResultChannelID bool `ini:"aws_result_channel_id"`
	AwsResultIsPartial bool `ini:"aws_result_is_partial"`
	AwsResultID        bool `ini:"aws_result_id"`
	// AWS HTTP Transport 設定
	// ポインタで持ち、 nil は未設定 (AWS SDK の既定値を使う) とする
	// 0 (真偽値は false) を指定した場合は、その値をそのまま Transport に設定する
	AwsHTTPDisableKeepAlives       *bool `ini:"aws_http_disable_keep_alives"`
	AwsHTTPIdleConnTimeoutSec      *int  `ini:"aws_http_idle_conn_timeout_sec"`
	AwsHTTPMaxIdleConns            *int  `ini:"aws_http_max_idle_conns"`
	AwsHTTPMaxIdleConnsPerHost     *int  `ini:"aws_http_max_idle_conns_per_host"`
	AwsHTTPMaxConnsPerHost         *int  `ini:"aws_http_max_conns_per_host"`
	AwsHTTPResponseHeaderTimeoutMs *int  `ini:"aws_http_response_header_timeout_ms"`
	AwsHTTPExpectContinueTimeoutMs *int  `ini:"aws_http_expect_continue_timeout_ms"`
	AwsHTTPTLSHandshakeTimeoutMs   *int  `ini:"aws_http_tls_handshake_timeout_ms"`

	// Google Cloud Platform
	GcpCredentialFile                      string   `ini:"gcp_credential_file"`
	GcpEnableSeparateRecognitionPerChannel bool     `ini:"gcp_enable_separate_recognition_per_channel"`
	GcpAlternativeLanguageCodes            []string `ini:"gcp_alternative_language_codes"`
	GcpMaxAlternatives                     int32    `ini:"gcp_max_alternatives"`
	GcpProfanityFilter                     bool     `ini:"gcp_profanity_filter"`
	GcpEnableWordTimeOffsets               bool     `ini:"gcp_enable_word_time_offsets"`
	GcpEnableWordConfidence                bool     `ini:"gcp_enable_word_confidence"`
	GcpEnableAutomaticPunctuation          bool     `ini:"gcp_enable_automatic_punctuation"`
	GcpEnableSpokenPunctuation             bool     `ini:"gcp_enable_spoken_punctuation"`
	GcpEnableSpokenEmojis                  bool     `ini:"gcp_enable_spoken_emojis"`
	GcpModel                               string   `ini:"gcp_model"`
	GcpUseEnhanced                         bool     `ini:"gcp_use_enhanced"`
	GcpSingleUtterance                     bool     `ini:"gcp_single_utterance"`
	GcpInterimResults                      bool     `ini:"gcp_interim_results"`
	// 変換結果に含める項目の有無の指定
	GcpResultIsFinal   bool `ini:"gcp_result_is_final"`
	GcpResultStability bool `ini:"gcp_result_stability"`

	// AWS SDK (Amazon Transcribe) のクライアント
	// NewServer が起動時に 1 回だけ生成して設定し、すべてのストリームとリトライで共有する
	// config.ini には対応する項目がないため、 ini のタグは付けない
	awsTranscribeClient *transcribestreaming.Client
}

func NewConfig(configFilePath string) (*Config, error) {
	config := new(Config)

	iniConfig, err := ini.InsensitiveLoad(configFilePath)
	if err != nil {
		return nil, err
	}

	if err := iniConfig.StrictMapTo(config); err != nil {
		return nil, err
	}

	setDefaultsConfig(config)

	if err := validateConfig(config); err != nil {
		return nil, err
	}

	return config, nil
}

func setDefaultsConfig(config *Config) {
	config.Version = Version

	if config.LogDir == "" {
		config.LogDir = defaultLogDir
	}

	if config.LogName == "" {
		config.LogName = defaultLogName
	}

	if config.LogRotateMaxSize == 0 {
		config.LogRotateMaxSize = defaultLogRotateMaxSize
	}

	if config.LogRotateMaxBackups == 0 {
		config.LogRotateMaxBackups = defaultLogRotateMaxBackups
	}

	if config.LogRotateMaxAge == 0 {
		config.LogRotateMaxAge = defaultLogRotateMaxAge
	}

	if config.ExporterListenAddr == "" {
		config.ExporterListenAddr = defaultExporterListenAddr
	}

	if config.ExporterListenPort == 0 {
		config.ExporterListenPort = defaultExporterListenPort
	}

	if config.TimeToWaitForOpusPacketMs == 0 {
		config.TimeToWaitForOpusPacketMs = defaultTimeToWaitForOpusPacketMs
	}

	if config.RetryIntervalMs == 0 {
		config.RetryIntervalMs = defaultRetryIntervalMs
	}

	if config.OggDir == "" {
		config.OggDir = "."
	}
}

func validateConfig(config *Config) error {
	var err error
	// アドレスとして正しいことを確認する
	_, err = netip.ParseAddr(config.ListenAddr)
	if err != nil {
		return err
	}

	// アドレスとして正しいことを確認する
	_, err = netip.ParseAddr(config.ExporterListenAddr)
	if err != nil {
		return err
	}

	if config.HTTPS || config.ExporterHTTPS {
		if config.TLSFullchainFile == "" {
			return fmt.Errorf("tls_fullchain_file is required")
		}

		if config.TLSPrivkeyFile == "" {
			return fmt.Errorf("tls_privkey_file is required")
		}
	}

	return nil
}

func ShowConfig(config *Config) {

	zlog.Info().Bool("debug", config.Debug).Msg("CONF")

	zlog.Info().Str("log_dir", config.LogDir).Msg("CONF")
	zlog.Info().Str("log_name", config.LogName).Msg("CONF")
	zlog.Info().Bool("log_stdout", config.LogStdout).Msg("CONF")

	zlog.Info().Int("log_rotate_max_size", config.LogRotateMaxSize).Msg("CONF")
	zlog.Info().Int("log_rotate_max_backups", config.LogRotateMaxBackups).Msg("CONF")
	zlog.Info().Int("log_rotate_max_age", config.LogRotateMaxAge).Msg("CONF")
	zlog.Info().Bool("log_rotate_compress", config.LogRotateCompress).Msg("CONF")
	zlog.Info().Bool("debug_console_log", config.DebugConsoleLog).Msg("CONF")
	zlog.Info().Bool("debug_console_log_json", config.DebugConsoleLogJSON).Msg("CONF")

	zlog.Info().Bool("https", config.HTTPS).Msg("CONF")
	zlog.Info().Str("listen_addr", config.ListenAddr).Msg("CONF")
	zlog.Info().Int("listen_port", config.ListenPort).Msg("CONF")
	zlog.Info().Bool("disable_trailing_slash_removal", config.DisableTrailingSlashRemoval).Msg("CONF")
	zlog.Info().Bool("disable_options_response", config.DisableOptionsResponse).Msg("CONF")

	zlog.Info().Bool("exporter_https", config.ExporterHTTPS).Msg("CONF")
	zlog.Info().Str("exporter_listen_addr", config.ExporterListenAddr).Msg("CONF")
	zlog.Info().Int("exporter_listen_port", config.ExporterListenPort).Msg("CONF")

	zlog.Info().Int("max_retry", config.MaxRetry).Msg("CONF")
	zlog.Info().Int("retry_interval_ms", config.RetryIntervalMs).Msg("CONF")

	zlog.Info().Interface("aws_http_disable_keep_alives", config.AwsHTTPDisableKeepAlives).Msg("CONF")
	zlog.Info().Interface("aws_http_idle_conn_timeout_sec", config.AwsHTTPIdleConnTimeoutSec).Msg("CONF")
	zlog.Info().Interface("aws_http_max_idle_conns", config.AwsHTTPMaxIdleConns).Msg("CONF")
	zlog.Info().Interface("aws_http_max_idle_conns_per_host", config.AwsHTTPMaxIdleConnsPerHost).Msg("CONF")
	zlog.Info().Interface("aws_http_max_conns_per_host", config.AwsHTTPMaxConnsPerHost).Msg("CONF")
	zlog.Info().Interface("aws_http_response_header_timeout_ms", config.AwsHTTPResponseHeaderTimeoutMs).Msg("CONF")
	zlog.Info().Interface("aws_http_expect_continue_timeout_ms", config.AwsHTTPExpectContinueTimeoutMs).Msg("CONF")
	zlog.Info().Interface("aws_http_tls_handshake_timeout_ms", config.AwsHTTPTLSHandshakeTimeoutMs).Msg("CONF")
}
