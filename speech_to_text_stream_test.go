package suzu

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/durationpb"

	speechpb "cloud.google.com/go/speech/apiv1/speechpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// finalResultServerForTest は、半クローズを受けた後に最終結果を 1 つ返す Speech サーバー
//
// GCP の StreamingRecognize は、クライアントからの送信が終わって半クローズを受けると、
// 残っている発話の確定結果を返してからストリームを正常に終了する。
// その挙動を再現する。
type finalResultServerForTest struct {
	speechpb.UnimplementedSpeechServer
	// finalDelay は、半クローズを受けてから最終結果を返すまでの待ち時間
	finalDelay time.Duration
	// sent は、最終結果を返したことを通知する
	sent chan struct{}
}

// StreamingRecognize は、設定と音声を受け取り、送信の終了を待って最終結果を返す
func (s *finalResultServerForTest) StreamingRecognize(stream speechpb.Speech_StreamingRecognizeServer) error {
	for {
		req, err := stream.Recv()
		if err == io.EOF {
			// クライアントが半クローズした
			break
		}
		if err != nil {
			return err
		}
		// 設定と音声は読み捨てる
		_ = req
	}

	// 半クローズの後に確定結果を返す
	time.Sleep(s.finalDelay)

	err := stream.Send(&speechpb.StreamingRecognizeResponse{
		Results: []*speechpb.StreamingRecognitionResult{
			{
				IsFinal:       true,
				Stability:     1,
				ResultEndTime: durationpb.New(time.Second),
				Alternatives: []*speechpb.SpeechRecognitionAlternative{
					{Transcript: "最終結果", Confidence: 1},
				},
			},
		},
	})
	if err != nil {
		return err
	}
	close(s.sent)

	// ストリームを正常に終了する。クライアントの Recv は io.EOF を受け取る
	return nil
}

// startFinalResultServerForTest は、テスト用の gRPC サーバーを起動し、接続するためのオプションを返す
func startFinalResultServerForTest(t *testing.T, finalDelay time.Duration) []option.ClientOption {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("待ち受けに失敗した: %v", err)
	}

	server := grpc.NewServer()
	speechpb.RegisterSpeechServer(server, &finalResultServerForTest{
		finalDelay: finalDelay,
		sent:       make(chan struct{}),
	})

	go func() {
		_ = server.Serve(ln)
	}()
	t.Cleanup(func() {
		server.Stop()
		ln.Close()
	})

	return []option.ClientOption{
		option.WithEndpoint(ln.Addr().String()),
		option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
	}
}

// TestSpeechToTextStartKeepsReceivingAfterHalfClose は、音声の送信を終えた後も
// 受信を続けられること、GCP が返す最終結果を受け取れることを確認する
//
// 送信用の goroutine がクライアントを閉じると、受信側のストリームも切られて
// 最終結果を受け取れなくなる。このテストはその退行を検出する。
func TestSpeechToTextStartKeepsReceivingAfterHalfClose(t *testing.T) {
	opts := startFinalResultServerForTest(t, 100*time.Millisecond)

	stt := NewSpeechToText(Config{}, "ja-JP", 48000, 1)

	// 音声を 1 パケット送ったら終わるボディ
	r := io.NopCloser(strings.NewReader("\xfc\xff\xfe"))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	stream, err := stt.Start(ctx, r, soraHeader{SoraChannelID: "test-channel-id", SoraConnectionID: "test-connection-id"}, opts...)
	require.NoError(t, err, "Start")
	defer func() {
		_ = stream.Client.Close()
	}()

	// 送信側は半クローズだけを行い、クライアントを閉じない
	var recvErr error
	recvDone := make(chan struct{})
	go func() {
		defer close(recvDone)
		for {
			resp, err := stream.Stream.Recv()
			if err != nil {
				recvErr = err
				return
			}

			if len(resp.Results) == 0 {
				continue
			}

			// 最終結果を受け取れた
			assert.True(t, resp.Results[0].IsFinal, "確定結果")
			if assert.Len(t, resp.Results[0].Alternatives, 1, "候補") {
				assert.Equal(t, "最終結果", resp.Results[0].Alternatives[0].Transcript, "内容")
			}
			recvErr = nil
			return
		}
	}()

	select {
	case <-recvDone:
	case <-time.After(10 * time.Second):
		t.Fatal("最終結果を受け取れなかった")
	}

	// クライアントが閉じられていれば、受信は接続の終了エラーになる
	assert.NoError(t, recvErr, "受信のエラー")
}

// TestSpeechToTextStartReturnsEOFAfterStreamEnd は、GCP がストリームを正常に終了した場合に、
// 受信が io.EOF で終わることを確認する
func TestSpeechToTextStartReturnsEOFAfterStreamEnd(t *testing.T) {
	opts := startFinalResultServerForTest(t, 10*time.Millisecond)

	stt := NewSpeechToText(Config{}, "ja-JP", 48000, 1)

	r := io.NopCloser(strings.NewReader("\xfc\xff\xfe"))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	stream, err := stt.Start(ctx, r, soraHeader{SoraChannelID: "test-channel-id", SoraConnectionID: "test-connection-id"}, opts...)
	require.NoError(t, err, "Start")
	defer func() {
		_ = stream.Client.Close()
	}()

	for {
		_, err := stream.Stream.Recv()
		if err == nil {
			continue
		}

		// ストリームの終了は io.EOF になる
		assert.ErrorIs(t, err, io.EOF, "受信の終了")
		return
	}
}
