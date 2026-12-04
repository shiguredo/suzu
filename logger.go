package suzu

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rs/zerolog"
	"gopkg.in/natefinch/lumberjack.v2"
)

func InitLogger(config *Config) {
	// https://github.com/rs/zerolog/issues/77
	zerolog.TimestampFunc = func() time.Time {
		return time.Now().UTC()
	}

	zerolog.TimeFieldFormat = "2006-01-02T15:04:05.000000Z"

	if config.LogMessageKeyName != "" {
		zerolog.MessageFieldName = config.LogMessageKeyName
	}
	if config.LogTimestampKeyName != "" {
		zerolog.TimestampFieldName = config.LogTimestampKeyName
	}

	if config.Debug {
		zerolog.SetGlobalLevel(zerolog.DebugLevel)
	} else {
		zerolog.SetGlobalLevel(zerolog.InfoLevel)
	}
}

func NewLogger(config *Config, logFilename string, logDomain string) (*zerolog.Logger, error) {
	if config.Debug && config.DebugConsoleLog {
		// デバッグコンソールを JSON 形式で出力
		if config.DebugConsoleLogJSON {
			logger := zerolog.New(os.Stdout).With().Caller().Timestamp().Str("domain", logDomain).Logger()
			return &logger, nil
		}

		writer := zerolog.ConsoleWriter{
			Out: os.Stdout,
			FormatTimestamp: func(i any) string {
				darkGray := "\x1b[90m"
				reset := "\x1b[0m"
				return strings.Join([]string{darkGray, i.(string), reset}, "")
			},
			NoColor: false,
		}
		prettyFormat(&writer)
		logger := zerolog.New(writer).With().Caller().Timestamp().Str("domain", logDomain).Logger()
		return &logger, nil
	}

	if config.LogStdout {
		logger := zerolog.New(os.Stdout).With().Timestamp().Str("domain", logDomain).Logger()
		return &logger, nil
	}

	if err := validateLogDir(config.LogDir); err != nil {
		return nil, err
	}

	logPath := filepath.Join(config.LogDir, logFilename)

	writer := &lumberjack.Logger{
		Filename:   logPath,
		MaxSize:    config.LogRotateMaxSize,
		MaxBackups: config.LogRotateMaxBackups,
		MaxAge:     config.LogRotateMaxAge,
		Compress:   config.LogRotateCompress,
	}
	logger := zerolog.New(writer).With().Timestamp().Str("domain", logDomain).Logger()

	return &logger, nil
}

// validateLogDir は、ログの出力先のディレクトリが使えるかを確認する
//
// os.Stat が返したエラーは、存在しない場合も権限がない場合もそのまま返す。
// ファイルの場合は、ディレクトリではないことを示すエラーを返す。
// ディレクトリが存在する場合、書き込めるかどうかはここでは検査しない。
func validateLogDir(logDir string) error {
	fi, err := os.Stat(logDir)
	if err != nil {
		// os.Stat が失敗した場合、fi は nil になるため fi を参照しない
		return fmt.Errorf("log_dir を確認できない (log_dir=%q): %w", logDir, err)
	}

	if !fi.IsDir() {
		return fmt.Errorf("log_dir がディレクトリではない (log_dir=%q)", logDir)
	}

	return nil
}

// 現時点での prettyFormat
// 2023-04-17 12:51:56.333485Z [INFO] config.go:102 > CONF | debug=true
func prettyFormat(w *zerolog.ConsoleWriter) {
	const Reset = "\x1b[0m"

	w.FormatLevel = func(i any) string {
		var color, level string
		// TODO: 各色を定数に置き換える
		// TODO: 他の logLevel が必要な場合は追加する
		switch i.(string) {
		case "info":
			color = "\x1b[32m"
		case "error":
			color = "\x1b[31m"
		case "warn":
			color = "\x1b[33m"
		case "debug":
			color = "\x1b[34m"
		default:
			color = "\x1b[37m"
		}

		level = strings.ToUpper(i.(string))
		return fmt.Sprintf("%s[%s]%s", color, level, Reset)
	}
	w.FormatCaller = func(i any) string {
		return fmt.Sprintf("[%s]", filepath.Base(i.(string)))
	}
	// TODO: Caller をファイル名と行番号だけの表示で出力する
	//       以下のようなフォーマットにしたい
	//       2023-04-17 12:50:09.334758Z [INFO] [config.go:102] CONF | debug=true
	// TODO: name=value が無い場合に | を消す方法がわからなかった
	w.FormatMessage = func(i any) string {
		if i == nil {
			return ""
		} else {
			return fmt.Sprintf("%s |", i)
		}
	}
	w.FormatFieldName = func(i any) string {
		const Cyan = "\x1b[36m"
		return fmt.Sprintf("%s%s=%s", Cyan, i, Reset)
	}
	// TODO: カンマ区切りを同実現するかわからなかった
	w.FormatFieldValue = func(i any) string {
		return fmt.Sprintf("%s", i)
	}
}
