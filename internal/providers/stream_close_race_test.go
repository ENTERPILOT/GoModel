package providers

import (
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/streaming"
)

type closeTrackingReader struct {
	io.ReadCloser
	closed atomic.Bool
}

func (r *closeTrackingReader) Close() error {
	r.closed.Store(true)
	return r.ReadCloser.Close()
}

// A request cancelled mid-stream closes a draining wrapper from another
// goroutine while its drain is reading the stream converter. The converter
// must not be closed, and its pooled buffers released, under that Read.
// Meaningful under -race.
func TestStreamConverterNotClosedDuringDrainRead(t *testing.T) {
	wrappers := map[string]func(context.Context, io.ReadCloser) io.ReadCloser{
		"buffered": func(ctx context.Context, converter io.ReadCloser) io.ReadCloser {
			return streaming.NewBufferedSSEStream(ctx, converter, streaming.ResponsesCodec(), nil, streaming.BufferOptions{KeepAliveInterval: time.Millisecond})
		},
		"slowdown": func(ctx context.Context, converter io.ReadCloser) io.ReadCloser {
			return streaming.NewSlowdownStream(ctx, converter, 0.001, time.Now())
		},
	}

	for name, wrap := range wrappers {
		t.Run(name, func(t *testing.T) {
			for i := range 200 {
				pr, pw := io.Pipe()
				body := &closeTrackingReader{ReadCloser: pr}
				ctx, cancel := context.WithCancel(context.Background())
				cancelled := make(chan struct{})
				// The provider keeps streaming; the client goes away after a
				// varying number of chunks, while the drain is busy.
				go func() {
					for j := 0; ; j++ {
						if j == 3+i%40 {
							cancel()
							close(cancelled)
						}
						_, err := fmt.Fprintf(pw, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"tok%d \"},\"finish_reason\":null}]}\n\n", j)
						if err != nil {
							return
						}
					}
				}()
				stream := wrap(ctx, NewOpenAIResponsesStreamConverter(body, "m", "p"))
				go func() {
					buf := make([]byte, 4096)
					for {
						if _, err := stream.Read(buf); err != nil {
							return
						}
					}
				}()

				<-cancelled
				require.NoError(t, stream.Close())
				require.Eventually(t, body.closed.Load, time.Second, time.Millisecond, "provider body was not closed")
				require.NoError(t, pw.Close())
			}
		})
	}
}
