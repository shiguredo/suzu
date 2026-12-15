package suzu

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type oggPageForTest struct {
	GranulePosition uint64
	Payload         []byte
}

func parseOggPagesForTest(data []byte) ([]oggPageForTest, error) {
	pages := []oggPageForTest{}

	offset := 0
	for offset < len(data) {
		if len(data[offset:]) < 27 {
			return nil, fmt.Errorf("invalid ogg page header length: %d", len(data[offset:]))
		}

		header := data[offset:]
		if string(header[:4]) != "OggS" {
			return nil, fmt.Errorf("invalid ogg page signature at offset: %d", offset)
		}

		segmentCount := int(header[26])
		pageHeaderLength := 27 + segmentCount
		if len(header) < pageHeaderLength {
			return nil, fmt.Errorf("invalid ogg segment table length: %d", len(header))
		}

		payloadLength := 0
		for i := range segmentCount {
			payloadLength += int(header[27+i])
		}

		pageLength := pageHeaderLength + payloadLength
		if len(header) < pageLength {
			return nil, fmt.Errorf("invalid ogg payload length: %d", len(header))
		}

		payload := make([]byte, payloadLength)
		copy(payload, header[pageHeaderLength:pageLength])

		granulePosition := binary.LittleEndian.Uint64(header[6:14])
		pages = append(pages, oggPageForTest{
			GranulePosition: granulePosition,
			Payload:         payload,
		})

		offset += pageLength
	}

	return pages, nil
}

// Read 時にエラーを返す ReadCloser
type ErrReadCloser struct {
	Error error
}

func NewErrReadCloser(err error) ErrReadCloser {
	return ErrReadCloser{
		Error: err,
	}
}

func (e *ErrReadCloser) Read(p []byte) (n int, err error) {
	return 0, e.Error
}

func (e *ErrReadCloser) Close() error {
	return nil
}

func TestOpusPacketReader(t *testing.T) {
	t.Run("enable silent packet", func(t *testing.T) {
		c := Config{}

		t.Run("success", func(t *testing.T) {
			c.TimeToWaitForOpusPacketMs = 3000
			r := readDumpFile(t, "testdata/000.jsonl", 0)
			defer r.Close()

			ctx := t.Context()

			packetReaderOptions := []packetReaderOption{
				optionSilentPacket,
			}
			opusCh, _, _ := newOpusChannel(ctx, c, r, packetReaderOptions)

			for {
				select {
				case <-ctx.Done():
					return
				case opus := <-opusCh:
					if opus.Err != nil {
						assert.ErrorIs(t, opus.Err, io.EOF)
						return
					}
					assert.Equal(t, []byte{0, 0, 0}, opus.Payload)
				}
			}
		})

		t.Run("silent packet", func(t *testing.T) {
			// 000.jsonl による 1 パケットを読み込む前に、2 回 silent packet を channel で受信する想定
			c.TimeToWaitForOpusPacketMs = 500
			// 1 パケットを読み込むまでに 1100 ms かかるように設定して、silent packet が 2 回送信されることを確認する
			r := readDumpFile(t, "testdata/000.jsonl", 1100*time.Millisecond)
			defer r.Close()

			ctx := t.Context()

			packetReaderOptions := []packetReaderOption{
				optionSilentPacket,
			}
			opusCh, _, _ := newOpusChannel(ctx, c, r, packetReaderOptions)

			count := 0
		L:
			for {
				select {
				case <-ctx.Done():
					break L
				case opus := <-opusCh:
					if opus.Err != nil {
						assert.ErrorIs(t, opus.Err, io.EOF)
						break L
					}

					if count%3 == 2 {
						// 3 回中 1 回は 000.jsonl のパケットを受信する
						assert.Equal(t, []byte{0, 0, 0}, opus.Payload)
					} else {
						// silent packet
						assert.Equal(t, []byte{252, 255, 254}, opus.Payload)
					}
					count += 1
				}
			}
			// パケット数の確認（受信パケット: 1 + silent packet: 2 * 000.jsonl の行数: 9 = 27）
			assert.Equal(t, 27, count)
		})

		t.Run("read error", func(t *testing.T) {
			c.TimeToWaitForOpusPacketMs = 500
			errPacketRead := errors.New("packet read error")
			r := NewErrReadCloser(errPacketRead)

			ctx := t.Context()

			packetReaderOptions := []packetReaderOption{
				optionSilentPacket,
			}
			opusCh, _, _ := newOpusChannel(ctx, c, &r, packetReaderOptions)

		L:
			for {
				select {
				case <-ctx.Done():
					break L
				case opus := <-opusCh:
					if opus.Err != nil {
						assert.ErrorIs(t, opus.Err, errPacketRead)
						break L
					}

					assert.Fail(t, "should not receive packet: %v", opus)
				}
			}
		})

		t.Run("closed reader", func(t *testing.T) {
			c.TimeToWaitForOpusPacketMs = 500
			r := readDumpFile(t, "testdata/000.jsonl", 0)
			// すでに閉じている場合の動作を確認する
			r.Close()

			ctx := t.Context()

			packetReaderOptions := []packetReaderOption{
				optionSilentPacket,
			}
			opusCh, _, _ := newOpusChannel(ctx, c, r, packetReaderOptions)

			count := 0
		L:
			for {
				select {
				case <-ctx.Done():
					break L
				case opus := <-opusCh:
					if opus.Err != nil {
						assert.ErrorIs(t, opus.Err, io.ErrClosedPipe)
						break L
					}

					count += 1
				}
			}
			assert.Equal(t, 0, count)
		})
	})

	t.Run("disable silent packet", func(t *testing.T) {
		c := Config{}

		t.Run("success", func(t *testing.T) {
			c.TimeToWaitForOpusPacketMs = 3000
			r := readDumpFile(t, "testdata/000.jsonl", 0)
			defer r.Close()

			ctx := t.Context()

			// silent packet 無効化
			packetReaderOptions := []packetReaderOption{}
			opusCh, _, _ := newOpusChannel(ctx, c, r, packetReaderOptions)

			for {
				select {
				case <-ctx.Done():
					return
				case opus := <-opusCh:
					if opus.Err != nil {
						assert.ErrorIs(t, opus.Err, io.EOF)
						return
					}

					assert.Equal(t, []byte{0, 0, 0}, opus.Payload)
				}
			}
		})

		t.Run("no silent packet", func(t *testing.T) {
			c.TimeToWaitForOpusPacketMs = 100
			r := readDumpFile(t, "testdata/000.jsonl", 1000*time.Millisecond)
			defer r.Close()

			ctx := t.Context()

			// silent packet 無効化
			packetReaderOptions := []packetReaderOption{}
			opusCh, _, _ := newOpusChannel(ctx, c, r, packetReaderOptions)

			count := 0
		L:
			for {
				select {
				case <-ctx.Done():
					break L
				case opus := <-opusCh:
					if opus.Err != nil {
						assert.ErrorIs(t, opus.Err, io.EOF)
						break L
					}

					// silent packet を無効にしているので、silent packet は来ない
					assert.Equal(t, []byte{0, 0, 0}, opus.Payload)

					count += 1
				}
			}

			// testdata/000.jsonl は 9 パケット分
			assert.Equal(t, 9, count)
		})

		t.Run("read error", func(t *testing.T) {
			c.TimeToWaitForOpusPacketMs = 500
			errPacketRead := errors.New("packet read error")
			r := NewErrReadCloser(errPacketRead)

			ctx := t.Context()

			packetReaderOptions := []packetReaderOption{}
			opusCh, _, _ := newOpusChannel(ctx, c, &r, packetReaderOptions)

		L:
			for {
				select {
				case <-ctx.Done():
					break L
				case opus := <-opusCh:
					if opus.Err != nil {
						assert.ErrorIs(t, opus.Err, errPacketRead)
						break L
					}
					assert.Fail(t, "should not receive packet: %v", opus)
				}
			}
		})

		t.Run("closed reader", func(t *testing.T) {
			c.TimeToWaitForOpusPacketMs = 500
			r := readDumpFile(t, "testdata/000.jsonl", 0)
			// すでに閉じている場合の動作を確認する
			r.Close()

			ctx := t.Context()

			packetReaderOptions := []packetReaderOption{}
			opusCh, _, _ := newOpusChannel(ctx, c, r, packetReaderOptions)

		L:
			for {
				select {
				case <-ctx.Done():
					break L
				case opus := <-opusCh:
					if opus.Err != nil {
						assert.ErrorIs(t, opus.Err, io.ErrClosedPipe)
						break L
					}

					assert.Failf(t, "should not receive packet: %v", string(opus.Payload))
				}
			}
		})
	})
	t.Run("enable audio streaming header", func(t *testing.T) {
		c := Config{}

		t.Run("success", func(t *testing.T) {
			r := readDumpFile(t, "testdata/header.jsonl", 0)
			defer r.Close()

			ctx := t.Context()

			packetReaderOptions := []packetReaderOption{
				optionReadPacketWithHeader,
			}
			opusCh, _, _ := newOpusChannel(ctx, c, r, packetReaderOptions)

			for {
				select {
				case <-ctx.Done():
					return
				case opus := <-opusCh:
					if opus.Err != nil {
						assert.ErrorIs(t, opus.Err, io.EOF)
						return
					}

					assert.Equal(t, []byte{0xfc, 0xff, 0xfe}, opus.Payload)
				}
			}
		})

		t.Run("read error", func(t *testing.T) {
			errPacketRead := errors.New("packet read error")
			r := NewErrReadCloser(errPacketRead)

			ctx := t.Context()

			packetReaderOptions := []packetReaderOption{
				optionReadPacketWithHeader,
			}
			opusCh, _, _ := newOpusChannel(ctx, c, &r, packetReaderOptions)

		L:
			for {
				select {
				case <-ctx.Done():
					break L
				case opus := <-opusCh:
					if opus.Err != nil {
						assert.ErrorIs(t, opus.Err, errPacketRead)
						break L
					}

					assert.Fail(t, "should not receive packet: %v", opus)
				}
			}
		})

		t.Run("closed reader", func(t *testing.T) {
			r := readDumpFile(t, "testdata/header.jsonl", 0)
			// すでに閉じている場合の動作を確認する
			r.Close()

			ctx := t.Context()

			packetReaderOptions := []packetReaderOption{
				optionReadPacketWithHeader,
			}
			opusCh, _, _ := newOpusChannel(ctx, c, r, packetReaderOptions)

		L:
			for {
				select {
				case <-ctx.Done():
					break L
				case opus := <-opusCh:
					if opus.Err != nil {
						assert.ErrorIs(t, opus.Err, io.ErrClosedPipe)
						break L
					}

					assert.Failf(t, "should not receive packet: %v", string(opus.Payload))
				}
			}
		})
	})
}

func TestReadPacketWithHeader(t *testing.T) {
	testCaces := []struct {
		Name   string
		Data   [][]byte
		Expect [][]byte
	}{
		{
			Name: "success",
			Data: [][]byte{
				{
					0, 5, 236, 96, 167, 215, 194, 192,
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 3,
					252, 255, 254,
				},
				{
					0, 5, 236, 96, 167, 215, 194, 193,
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 3,
					252, 255, 255,
				},
			},
			Expect: [][]byte{
				{
					252, 255, 254,
				},
				{
					252, 255, 255,
				},
			},
		},
		{
			Name: "multiple data",
			Data: [][]byte{
				{
					0, 5, 236, 96, 167, 215, 194, 192,
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 3,
					252, 255, 254,
					0, 5, 236, 96, 167, 215, 194, 193,
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 3,
					252, 255, 255,
				},
			},
			Expect: [][]byte{
				{
					252, 255, 254,
				},
				{
					252, 255, 255,
				},
			},
		},
		{
			Name: "split data",
			Data: [][]byte{
				{
					0, 5, 236, 96, 167, 215, 194, 192,
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 3,
				},
				{
					252, 255, 254,
				},
			},
			Expect: [][]byte{
				{
					252, 255, 254,
				},
			},
		},
		{
			Name: "split data",
			Data: [][]byte{
				{
					0, 5, 236, 96, 167, 215, 194, 192,
					0, 0, 0, 0, 0, 0, 0, 0,
				},
				{
					0, 0, 0, 3,
					252, 255, 254,
				},
			},
			Expect: [][]byte{
				{
					252, 255, 254,
				},
			},
		},
		{
			Name: "split data",
			Data: [][]byte{
				{
					0, 5, 236, 96, 167, 215, 194, 192,
				},
				{
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 3,
					252, 255, 254,
				},
			},
			Expect: [][]byte{
				{
					252, 255, 254,
				},
			},
		},
		{
			Name: "split data",
			Data: [][]byte{
				{
					0, 5, 236, 96, 167, 215, 194, 192,
					0, 0, 0, 0, 0, 0, 0, 0,
				},
				{
					0, 0, 0, 3,
					252, 255, 254,
					0, 5, 236, 96, 167, 215, 194, 193,
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 3,
					252, 255, 255,
				},
			},
			Expect: [][]byte{
				{
					252, 255, 254,
				},
				{
					252, 255, 255,
				},
			},
		},
		{
			Name: "split data",
			Data: [][]byte{
				{
					0, 5, 236, 96, 167, 215, 194, 192,
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 3,
					252, 255, 254,
					0, 5, 236, 96, 167, 215, 194, 193,
					0, 0, 0, 0, 0, 0, 0, 0,
					0, 0, 0, 3,
				},
				{
					252, 255, 255,
				},
			},
			Expect: [][]byte{
				{
					252, 255, 254,
				},
				{
					252, 255, 255,
				},
			},
		},
	}

	for _, tc := range testCaces {
		t.Run(tc.Name, func(t *testing.T) {
			ch := make(chan opus)

			go func() {
				defer close(ch)

				for _, data := range tc.Data {
					ch <- opus{Payload: data}
				}
			}()

			c := Config{}
			ctx := t.Context()

			packetCh := optionReadPacketWithHeader(ctx, c, ch)

			i := 0
			for packet := range packetCh {
				if packet.Err != nil {
					assert.Fail(t, "should not receive error: %v", packet.Err)
					return
				}

				assert.Equal(t, tc.Expect[i], packet.Payload)
				i += 1
			}

			assert.Equal(t, len(tc.Expect), i)
		})
	}
}

func TestOggFileWriting(t *testing.T) {
	t.Run("audio_streaming_header disabled converts received payload to ogg opus", func(t *testing.T) {
		c := Config{
			AudioStreamingHeader: false,
			DisableSilentPacket:  true,
		}

		// testdata/000_long.jsonl のペイロード
		expectedPayload := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}

		r := readDumpFile(t, "testdata/000_long.jsonl", 0)
		defer r.Close()

		ctx := t.Context()

		opusCh, _, _ := newOpusChannel(ctx, c, r, newPacketReaderOptions(c))

		header := soraHeader{
			SoraChannelID:    "ogg-test",
			SoraSessionID:    "C2TFB1QBDS4WD5SX317SWMJ6FM",
			SoraConnectionID: "1X0Z8JXZAD5A93X68M2S9NTC4G",
		}

		reader, release, err := opus2ogg(ctx, opusCh, 48000, 1, nil, header)
		if !assert.NoError(t, err) {
			return
		}
		defer reader.Close()
		defer release()

		data, err := io.ReadAll(reader)
		if !assert.NoError(t, err) {
			return
		}

		pages, err := parseOggPagesForTest(data)
		if !assert.NoError(t, err) {
			return
		}

		if !assert.GreaterOrEqual(t, len(pages), 3) {
			return
		}

		assert.Equal(t, []byte("OpusHead"), pages[0].Payload[:8])
		assert.Equal(t, []byte("OpusTags"), pages[1].Payload[:8])

		audioPages := pages[2:]
		assert.Equal(t, 9, len(audioPages))
		for _, page := range audioPages {
			assert.Equal(t, expectedPayload, page.Payload)
		}
	})

	t.Run("audio_streaming_header enabled converts received payload to ogg opus", func(t *testing.T) {
		c := Config{
			AudioStreamingHeader: true,
			DisableSilentPacket:  true,
		}

		expectedPayload := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}

		r := readDumpFile(t, "testdata/header_long.jsonl", 0)
		defer r.Close()

		ctx := t.Context()

		opusCh, _, _ := newOpusChannel(ctx, c, r, newPacketReaderOptions(c))

		header := soraHeader{
			SoraChannelID:    "ogg-test",
			SoraSessionID:    "C2TFB1QBDS4WD5SX317SWMJ6FM",
			SoraConnectionID: "1X0Z8JXZAD5A93X68M2S9NTC4G",
		}

		reader, release, err := opus2ogg(ctx, opusCh, 48000, 1, nil, header)
		if !assert.NoError(t, err) {
			return
		}
		defer reader.Close()
		defer release()

		data, err := io.ReadAll(reader)
		if !assert.NoError(t, err) {
			return
		}

		pages, err := parseOggPagesForTest(data)
		if !assert.NoError(t, err) {
			return
		}

		if !assert.GreaterOrEqual(t, len(pages), 3) {
			return
		}

		assert.Equal(t, []byte("OpusHead"), pages[0].Payload[:8])
		assert.Equal(t, []byte("OpusTags"), pages[1].Payload[:8])

		audioPages := pages[2:]
		assert.Equal(t, 9, len(audioPages))
		for _, page := range audioPages {
			assert.Equal(t, expectedPayload, page.Payload)
		}
	})

	t.Run("success", func(t *testing.T) {
		oggDir, err := os.MkdirTemp("", "ogg-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(oggDir)

		c := Config{
			EnableOggFileOutput: true,
			OggDir:              oggDir,
		}

		header := soraHeader{
			SoraChannelID:    "ogg-test",
			SoraSessionID:    "C2TFB1QBDS4WD5SX317SWMJ6FM",
			SoraConnectionID: "1X0Z8JXZAD5A93X68M2S9NTC4G",
		}

		opusCh := make(chan opus)
		defer close(opusCh)

		// 音声データの受信をシミュレート
		go func() {
			opusCh <- opus{Payload: []byte{0}}
		}()

		sampleRate := uint32(48000)
		channelCount := uint16(1)

		ctx := context.Background()
		// ファイルを開くのは createSpeechHandler の役割のため、テストでは opus2ogg に直接開いたファイルを渡す
		filePath, err := oggFilePath(c.OggDir, header)
		if !assert.NoError(t, err) {
			return
		}
		f, closeOggFile, err := openOggFile(filePath)
		if !assert.NoError(t, err) {
			return
		}
		defer closeOggFile()

		reader, release, err := opus2ogg(ctx, opusCh, sampleRate, channelCount, f, header)
		if assert.NoError(t, err) {
			assert.NotNil(t, reader)
		}
		defer reader.Close()
		defer release()

		// Ogg データは送信しないため、ここでは音声データの受信をシミュレートする
		go func() {
			for {
				buf := make([]byte, 1024)
				_, err := reader.Read(buf)
				if err != nil {
					if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
						return
					}
					t.Error(err)
					return
				}
			}
		}()

		// ファイルへの書き込み待ち
		time.Sleep(100 * time.Millisecond)

		_, err = os.Stat(filePath)
		assert.NoError(t, err)

		// Ogg ファイルのヘッダーを確認
		written, err := os.Open(filePath)
		if err != nil {
			t.Fatal(err)
		}
		defer written.Close()

		var data []byte
		for {
			buf := make([]byte, 1024)
			n, err := written.Read(buf)
			if err != nil && err != io.EOF {
				t.Fatal(err)
			}
			if n == 0 {
				break
			}
			data = append(data, buf[:n]...)
		}
		// OggS で始まることの確認
		assert.Equal(t, []byte(`OggS`), data[:4])
		// OpusHeader, OpusTags が 1 つだけ含まれることの確認
		assert.Equal(t, 1, strings.Count(string(data), "OpusHead"))
		assert.Equal(t, 1, strings.Count(string(data), "OpusTags"))
	})

	// sora-session-id と sora-connection-id はクライアントが指定できるため、値にパスの区切り文字や ".." を含む場合は
	// ogg_dir の外にファイルを作成させず、エラーにする
	t.Run("invalid file name", func(t *testing.T) {
		cases := []struct {
			name         string
			sessionID    string
			connectionID string
		}{
			// ogg_dir の親ディレクトリを指す値
			{"session id contains parent directory", "../escaped", "x"},
			// サブディレクトリを指す値
			{"session id contains slash", "a/b", "x"},
			{"session id contains backslash", `a\b`, "x"},
			// ".." だけでなく、区切り文字を含まない ".." も拒否する
			{"session id is parent directory marker", "..", "x"},
			{"connection id contains parent directory", "session", "../escaped"},
			{"connection id contains slash", "session", "a/b"},
			{"connection id contains backslash", "session", `a\b`},
			{"connection id is parent directory marker", "session", ".."},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				oggDir := t.TempDir()

				c := Config{
					EnableOggFileOutput: true,
					OggDir:              oggDir,
				}

				header := soraHeader{
					SoraChannelID:    "ogg-test",
					SoraSessionID:    tc.sessionID,
					SoraConnectionID: tc.connectionID,
				}

				// ファイル名の検証は、ファイルを開く前に行う
				fileName, err := oggFilePath(c.OggDir, header)
				if !assert.ErrorIs(t, err, errInvalidOggFileName) {
					return
				}
				// ファイルを作らないため、パスも返さない
				assert.Empty(t, fileName)

				// ogg_dir にファイルが作成されていないこと
				entries, err := os.ReadDir(oggDir)
				if err != nil {
					t.Fatalf("ogg_dir の読み込みに失敗した: %v", err)
				}
				assert.Empty(t, entries)

				// ogg_dir の親ディレクトリにもファイルが作成されていないこと
				parentEntries, err := os.ReadDir(filepath.Dir(oggDir))
				if err != nil {
					t.Fatalf("ogg_dir の親ディレクトリの読み込みに失敗した: %v", err)
				}
				// t.TempDir() は ogg_dir しか作らないため、親ディレクトリは空のまま
				for _, entry := range parentEntries {
					assert.NotEqual(t, "escaped-x.ogg", entry.Name())
				}
			})
		}
	})

	t.Run("disable_ogg_file_output", func(t *testing.T) {
		// ファイルの出力が無効の場合は、ファイルを開かず、ogg_dir にファイルを作らない
		//
		// createSpeechHandler を通して確認する。音声を送らずにボディを終えると、
		// 外部サービスへの接続の前に終わるため、外部サービスには接続しない。
		// それでも AWS の SDK が実在の環境を読まないよう、AWS の環境変数だけはテスト用の値にする
		setAwsEnvForTest(t, startSilentServerForTest(t))

		oggDir := t.TempDir()
		config := Config{
			ListenAddr:          "127.0.0.1",
			AwsRegion:           "us-east-1",
			DisableSilentPacket: true,
			EnableOggFileOutput: false,
			OggDir:              oggDir,
		}

		s, err := NewServer(&config, "aws")
		if err != nil {
			t.Fatalf("サーバーの生成に失敗した: %v", err)
		}

		mux := http.NewServeMux()
		handleRoute(mux, http.MethodPost, "/speech", s.createSpeechHandler("aws", nil), false)
		handler := newMainHandler(mux, true)

		// 音声を送らずにボディを終える
		handler.ServeHTTP(httptest.NewRecorder(), newSpeechRequest(http.NoBody))

		// ogg_dir にファイルが作成されていないこと
		entries, err := os.ReadDir(oggDir)
		if err != nil {
			t.Fatalf("ogg_dir の読み込みに失敗した: %v", err)
		}
		assert.Empty(t, entries)
	})

	t.Run("no permission", func(t *testing.T) {
		oggDir, err := os.MkdirTemp("", "ogg-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(oggDir)

		// 書き込み権限を剥奪
		if err := os.Chmod(oggDir, 0000); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Chmod(oggDir, 0700); err != nil {
				t.Fatal(err)
			}
		}()

		c := Config{
			EnableOggFileOutput: true,
			OggDir:              oggDir,
		}

		header := soraHeader{
			SoraChannelID:    "ogg-test",
			SoraSessionID:    "C2TFB1QBDS4WD5SX317SWMJ6FM",
			SoraConnectionID: "1X0Z8JXZAD5A93X68M2S9NTC4G",
		}

		filePath, err := oggFilePath(c.OggDir, header)
		if !assert.NoError(t, err) {
			return
		}
		f, closeOggFile, err := openOggFile(filePath)
		assert.ErrorIs(t, err, os.ErrPermission)
		assert.Nil(t, f)
		assert.Nil(t, closeOggFile)
	})

	t.Run("directory does not exist", func(t *testing.T) {
		oggDir, err := os.MkdirTemp("", "ogg-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(oggDir)

		c := Config{
			EnableOggFileOutput: true,
			// 既存のディレクトリ名に 0 を付与して存在しないディレクトリを指定する
			OggDir: oggDir + "0",
		}

		header := soraHeader{
			SoraChannelID:    "ogg-test",
			SoraSessionID:    "C2TFB1QBDS4WD5SX317SWMJ6FM",
			SoraConnectionID: "1X0Z8JXZAD5A93X68M2S9NTC4G",
		}

		filePath, err := oggFilePath(c.OggDir, header)
		if !assert.NoError(t, err) {
			return
		}
		f, closeOggFile, err := openOggFile(filePath)
		assert.ErrorIs(t, err, os.ErrNotExist)
		assert.Nil(t, f)
		assert.Nil(t, closeOggFile)
	})
}

func TestReceiveFirstAudioData(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		// testData := []byte(`012`)
		testData := [][]byte{
			[]byte(`012`),
			[]byte(`345`),
			[]byte(`678`),
		}

		reader, writer := io.Pipe()
		defer reader.Close()

		go func() {
			defer writer.Close()
			for _, data := range testData {
				_, err := writer.Write(data)
				if err != nil {
					if assert.ErrorIs(t, err, io.EOF) {
						// EOF の場合は終了
						return
					}

					t.Error(t, err)
					return
				}
			}
		}()

		for _, data := range testData {
			audioData, err := receiveFirstAudioData(reader)
			if assert.NoError(t, err) {
				assert.NotNil(t, audioData)
				assert.Equal(t, data, audioData)
			}
		}
	})
}

// blockingReadCloserForTest は、Close されるまで Read がブロックし、Close されたら io.ErrClosedPipe を返す io.ReadCloser
// r.Body のブロックを再現するための最小の部品であり、サービスハンドラーを置き換えるものではない
type blockingReadCloserForTest struct {
	closed chan struct{}
	once   sync.Once
}

func newBlockingReadCloserForTest() *blockingReadCloserForTest {
	return &blockingReadCloserForTest{closed: make(chan struct{})}
}

// Read は Close されるまでブロックし、Close されたら io.ErrClosedPipe を返す
func (r *blockingReadCloserForTest) Read([]byte) (int, error) {
	<-r.closed
	return 0, io.ErrClosedPipe
}

// Close は Read を終わらせる。複数回呼んでも安全
func (r *blockingReadCloserForTest) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

// TestNewOpusChannelReadErrorNotifies は、リクエストのボディの読み取りのエラーが
// *bodyReadEvent で通知されることを確認する
//
// opusCh を読まない状態でも通知され、readPacket の goroutine が送信で止まらないことを確認する。
func TestNewOpusChannelReadErrorNotifies(t *testing.T) {
	c := Config{
		AudioStreamingHeader: false,
		DisableSilentPacket:  true,
	}
	body := newBlockingReadCloserForTest()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// opusCh はこのテストでは読まない
	_, bodyEvent, _ := newOpusChannel(ctx, c, body, newPacketReaderOptions(c))

	// ボディの Read をエラーにする
	if err := body.Close(); err != nil {
		t.Fatalf("ボディの Close に失敗しました: %v", err)
	}

	select {
	case err := <-bodyEvent.events():
		if assert.Error(t, err) {
			assert.ErrorIs(t, err, io.ErrClosedPipe)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ボディの読み取りのエラーが通知されなかった")
	}
}

// TestOpus2OggContextCancelEndsGoroutine は、opus2ogg の ctx の終了で
// opus2ogg の goroutine が終了することを確認する
// このテストは opus2ogg の戻り値の oggReader を持っているため、読み続ける goroutine を置ける
func TestOpus2OggContextCancelEndsGoroutine(t *testing.T) {
	header := soraHeader{
		SoraChannelID:    "ctx-cancel-test",
		SoraSessionID:    "C2TFB1QBDS4WD5SX317SWMJ6FM",
		SoraConnectionID: "1X0Z8JXZAD5A93X68M2S9NTC4G",
	}

	opusCh := make(chan opus)
	ctx, cancel := context.WithCancel(t.Context())
	// テストの途中で cancel するが、途中で return する経路のため defer でも呼ぶ
	defer cancel()

	reader, _, err := opus2ogg(ctx, opusCh, 48000, 1, nil, header)
	if !assert.NoError(t, err) {
		return
	}
	defer reader.Close()

	// oggWriter への書き込みを止めないよう、oggReader を読み続ける
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(io.Discard, reader)
	}()

	// 音声を 1 つ送って、opus2ogg を書き込みまで進める
	go func() {
		select {
		case <-ctx.Done():
		case opusCh <- opus{Payload: []byte{0}}:
		}
	}()

	// ctx を終了させると、opus2ogg が oggWriter を閉じ、oggReader の読み取りが終わる
	cancel()
	select {
	case <-readDone:
	case <-time.After(5 * time.Second):
		t.Fatal("ctx の終了後、opus2ogg の goroutine が終了しなかった")
	}
}
