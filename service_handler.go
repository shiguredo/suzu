package suzu

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/exp/slices"
)

var (
	NewServiceHandlerFuncs = make(newServiceHandlerFuncs)

	ErrServiceNotFound = fmt.Errorf("SERVICE-NOT-FOUND")
)

type serviceHandlerInterface interface {
	// Handle は音声を受けて結果を返す。外部サービスに接続するサービスでは、
	// 外部サービスへの音声の送信と結果の受信を行う。
	//
	// oggFile は、 createSpeechHandler が開いた音声の保存先の Ogg ファイルであり、
	// 保存しない場合は nil になる。実装は、このファイルを開き直したり閉じたりしない。
	//
	// 戻り値の release は、音声を書き込む goroutine が EOS のページの書き直しを終えるまで待つ。
	// Handle は、成功して接続を保ったまま戻る場合は release を呼ばずに返し、
	// createSpeechHandler が試行の終了時 (リトライする場合とリクエストの終了時) に release を呼ぶ。
	// 接続を続けられない場合は、 Handle が release を呼んでから戻る。
	// release が nil の場合は、 createSpeechHandler は何もしない。
	Handle(context.Context, chan opus, *os.File, soraHeader) (*io.PipeReader, func(), error)
	UpdateRetryCount() int
	GetRetryCount() int
	ResetRetryCount() int
	IsRetryTarget(any) bool
}

type newServiceHandlerFunc func(Config, string, string, uint32, uint16, string, any) serviceHandlerInterface

type newServiceHandlerFuncs map[string]newServiceHandlerFunc

func (sh *newServiceHandlerFuncs) register(name string, f newServiceHandlerFunc) {
	(*sh)[name] = f
}

func (sh *newServiceHandlerFuncs) get(name string) (*newServiceHandlerFunc, error) {
	h, ok := (*sh)[name]
	if !ok {
		return nil, ErrServiceNotFound
	}
	return &h, nil
}

func (sh *newServiceHandlerFuncs) GetNames(exclude []string) []string {
	names := make([]string, 0, len(*sh))
	for name := range *sh {
		if slices.Contains(exclude, name) {
			continue
		}
		names = append(names, name)
	}

	return names
}

// message が retry_targets に含まれているかどうかを判定する
func isRetryTargetByConfig(config Config, message string) bool {
	// retry_targets が設定されていない場合は固定のエラー判定処理へ
	retryTargets := config.RetryTargets

	// retry_targets が設定されている場合は、リトライ対象のエラーかどうかを判定する
	if len(retryTargets) > 0 {
		for _, target := range retryTargets {
			if strings.Contains(message, target) {
				return true
			}
		}
	}

	return false
}
