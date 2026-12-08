package suzu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	speech "cloud.google.com/go/speech/apiv1"
	zlog "github.com/rs/zerolog/log"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/types/known/wrapperspb"

	speechpb "cloud.google.com/go/speech/apiv1/speechpb"
)

type SpeechToText struct {
	SampleRate   int32
	ChannelCount int32
	LanguageCode string
	Config       Config
}

func NewSpeechToText(config Config, languageCode string, sampleRate, channelCount int32) SpeechToText {
	return SpeechToText{
		LanguageCode: languageCode,
		SampleRate:   sampleRate,
		ChannelCount: channelCount,
		Config:       config,
	}
}

// speechToTextStream は、SpeechToText.Start が確立したストリームと、そのストリームが使うクライアント
//
// クライアントの後始末は、この値を受け取った側が行う。呼び出し側は、ストリームの受信を終えたら
// Client を閉じる。gRPC の接続は ctx の終了では閉じられないため、明示的に閉じる必要がある。
type speechToTextStream struct {
	// Stream は音声の送受信に使うストリーム
	Stream speechpb.Speech_StreamingRecognizeClient
	// Client はストリームが使うクライアント。受け取った側が閉じる
	Client *speech.Client
}

// Start は、音声の送受信のストリームを開始する
//
// clientOptions は、クライアントの生成時に使う追加のオプションである。呼び出し元が
// 接続先や接続の設定を差し替えたい場合に指定する。テストからローカルのサーバーを
// 接続先にする場合も、ここで指定する。
func (stt SpeechToText) Start(ctx context.Context, r io.ReadCloser, header soraHeader, clientOptions ...option.ClientOption) (*speechToTextStream, error) {
	config := stt.Config

	audioData, err := receiveFirstAudioData(r)
	if err != nil {
		return nil, err
	}

	zlog.Info().
		Str("channel_id", header.SoraChannelID).
		Str("connection_id", header.SoraConnectionID).
		Msg("Starting Speech-to-Text streaming")

	recognitionConfig := NewRecognitionConfig(config, stt.LanguageCode, int32(config.SampleRate), int32(config.ChannelCount))
	speechpbRecognitionConfig := NewSpeechpbRecognitionConfig(recognitionConfig)
	streamingRecognitionConfig := NewStreamingRecognitionConfig(speechpbRecognitionConfig, config.GcpSingleUtterance, config.GcpInterimResults)

	credentialFile := config.GcpCredentialFile
	var opts []option.ClientOption
	if credentialFile != "" {
		opt, err := gcpAuthCredentialsOption(credentialFile)
		if err != nil {
			return nil, NewSuzuConfError(err)
		}
		opts = append(opts, opt)
	}
	// 呼び出し元が指定した追加のオプションを加える
	opts = append(opts, clientOptions...)

	client, err := speech.NewClient(ctx, opts...)
	if err != nil {
		return nil, NewSuzuConfError(err)
	}

	// クライアントの所有権を成功時の goroutine に引き渡すまでは、エラーで return するすべての経路で
	// クライアントを閉じる。gRPC の ClientConn は ctx の終了では閉じられないため、
	// 閉じないまま失敗すると接続と goroutine が残る。
	// 引き渡した後は、引き渡し先の goroutine が defer で閉じる。
	clientOwned := false
	defer func() {
		if !clientOwned {
			if cerr := client.Close(); cerr != nil {
				zlog.Error().
					Err(cerr).
					Str("channel_id", header.SoraChannelID).
					Str("connection_id", header.SoraConnectionID).
					Send()
			}
		}
	}()

	stream, err := client.StreamingRecognize(ctx)
	if err != nil {
		return nil, &SuzuError{
			// TODO: 適切な StatusCode に変更する
			Code:    500,
			Message: err.Error(),
		}
	}

	zlog.Info().
		Str("channel_id", header.SoraChannelID).
		Str("connection_id", header.SoraConnectionID).
		Msg("Started Speech-to-Text streaming")

	if err := stream.Send(&speechpb.StreamingRecognizeRequest{
		StreamingRequest: streamingRecognitionConfig,
	}); err != nil {
		return nil, &SuzuError{
			// TODO: 適切な StatusCode に変更する
			Code:    500,
			Message: err.Error(),
		}
	}

	if err := stream.Send(&speechpb.StreamingRecognizeRequest{
		StreamingRequest: &speechpb.StreamingRecognizeRequest_AudioContent{
			AudioContent: audioData,
		},
	}); err != nil {
		stream.CloseSend()

		return nil, err
	}

	// ここからクライアントの所有権を呼び出し元に引き渡す
	clientOwned = true

	// 音声の送信だけを担当する goroutine
	//
	// クライアントは閉じない。閉じると受信側のストリームも切られ、音声の終了後に
	// GCP が返す最終結果を受け取れなくなる。half-close の CloseSend だけを呼び、
	// クライアントの後始末は、ストリームを受け取った側 (Handle の goroutine) に任せる。
	go func() {
		defer r.Close()
		defer stream.CloseSend()

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			buf := make([]byte, FrameSize)
			n, err := r.Read(buf)
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
					break
				}
				zlog.Error().Err(err).Send()
				break
			}
			if n > 0 {
				audioContent := buf[:n]
				if err := stream.Send(&speechpb.StreamingRecognizeRequest{
					StreamingRequest: &speechpb.StreamingRecognizeRequest_AudioContent{
						AudioContent: audioContent,
					},
				}); err != nil {
					if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
						break
					}
					zlog.Error().Err(err).Send()
					break
				}
			}
		}
	}()

	return &speechToTextStream{
		Stream: stream,
		Client: client,
	}, nil
}

type RecognitionConfig struct {
	Encoding                            speechpb.RecognitionConfig_AudioEncoding
	SampleRateHertz                     int32
	AudioChannelCount                   int32
	EnableSeparateRecognitionPerChannel bool
	LanguageCode                        string
	AlternativeLanguageCodes            []string
	MaxAlternatives                     int32
	ProfanityFilter                     bool
	SpeechContexts                      []*speechpb.SpeechContext
	EnableWordTimeOffsets               bool
	EnableWordConfidence                bool
	EnableAutomaticPunctuation          bool
	EnableSpokenPunctuation             bool
	EnableSpokenEmojis                  bool
	Model                               string
	UseEnhanced                         bool
}

func NewRecognitionConfig(c Config, languageCode string, sampleRate, channelCount int32) RecognitionConfig {
	return RecognitionConfig{
		Encoding:                            speechpb.RecognitionConfig_OGG_OPUS,
		SampleRateHertz:                     sampleRate,
		AudioChannelCount:                   channelCount,
		EnableSeparateRecognitionPerChannel: c.GcpEnableSeparateRecognitionPerChannel,
		LanguageCode:                        languageCode,
		AlternativeLanguageCodes:            c.GcpAlternativeLanguageCodes,
		MaxAlternatives:                     c.GcpMaxAlternatives,
		ProfanityFilter:                     c.GcpProfanityFilter,
		SpeechContexts:                      []*speechpb.SpeechContext{
			// &speechpb.SpeechContext{
			// Phrases: []string{},
			// },
		},
		EnableWordTimeOffsets:      c.GcpEnableWordTimeOffsets,
		EnableWordConfidence:       c.GcpEnableWordConfidence,
		EnableAutomaticPunctuation: c.GcpEnableAutomaticPunctuation,
		EnableSpokenPunctuation:    c.GcpEnableSpokenPunctuation,
		EnableSpokenEmojis:         c.GcpEnableSpokenEmojis,
		Model:                      c.GcpModel,
		UseEnhanced:                c.GcpUseEnhanced,
	}
}

func NewSpeechpbRecognitionConfig(rc RecognitionConfig) *speechpb.RecognitionConfig {
	return &speechpb.RecognitionConfig{
		Encoding:                            rc.Encoding,
		SampleRateHertz:                     rc.SampleRateHertz,
		AudioChannelCount:                   rc.AudioChannelCount,
		EnableSeparateRecognitionPerChannel: rc.EnableSeparateRecognitionPerChannel,
		LanguageCode:                        rc.LanguageCode,
		AlternativeLanguageCodes:            rc.AlternativeLanguageCodes,
		MaxAlternatives:                     rc.MaxAlternatives,
		ProfanityFilter:                     rc.ProfanityFilter,
		SpeechContexts:                      rc.SpeechContexts,
		EnableWordTimeOffsets:               rc.EnableWordTimeOffsets,
		EnableWordConfidence:                rc.EnableWordConfidence,
		EnableAutomaticPunctuation:          rc.EnableAutomaticPunctuation,
		EnableSpokenPunctuation:             wrapperspb.Bool(rc.EnableSpokenPunctuation),
		EnableSpokenEmojis:                  wrapperspb.Bool(rc.EnableSpokenEmojis),
		Model:                               rc.Model,
		UseEnhanced:                         rc.UseEnhanced,
	}
}

func NewStreamingRecognitionConfig(recognitionConfig *speechpb.RecognitionConfig, singleUtterance, interimResults bool) *speechpb.StreamingRecognizeRequest_StreamingConfig {
	return &speechpb.StreamingRecognizeRequest_StreamingConfig{
		StreamingConfig: &speechpb.StreamingRecognitionConfig{
			Config:          recognitionConfig,
			SingleUtterance: singleUtterance,
			InterimResults:  interimResults,
		},
	}
}

// gcpAuthCredentialsOption は credentials JSON の type を読み、
// その種類に対応する WithAuthCredentialsJSON を返す。
func gcpAuthCredentialsOption(credentialFile string) (option.ClientOption, error) {
	data, err := os.ReadFile(credentialFile)
	if err != nil {
		return nil, err
	}

	var f struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("failed to parse credential file %s: %w", credentialFile, err)
	}
	if f.Type == "" {
		return nil, fmt.Errorf("missing `type` field in credential file: %s", credentialFile)
	}

	return option.WithAuthCredentialsJSON(option.CredentialsType(f.Type), data), nil
}
