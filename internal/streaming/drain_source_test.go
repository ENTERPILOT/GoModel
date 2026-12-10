package streaming

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// exclusiveSource stands in for a stream converter: Close must not overlap a
// Read. Read blocks until release is closed.
type exclusiveSource struct {
	release    chan struct{}
	closed     chan struct{}
	closeOnce  sync.Once
	reading    atomic.Bool
	overlapped atomic.Bool
}

func newExclusiveSource() *exclusiveSource {
	return &exclusiveSource{release: make(chan struct{}), closed: make(chan struct{})}
}

func (s *exclusiveSource) Read([]byte) (int, error) {
	s.reading.Store(true)
	<-s.release
	s.reading.Store(false)
	return 0, io.ErrUnexpectedEOF
}

func (s *exclusiveSource) Close() error {
	if s.reading.Load() {
		s.overlapped.Store(true)
	}
	s.closeOnce.Do(func() { close(s.closed) })
	return nil
}

func (s *exclusiveSource) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

func TestDrainingStreamsCloseSourceOnlyBetweenReads(t *testing.T) {
	wrappers := map[string]func(context.Context, io.ReadCloser) io.ReadCloser{
		"buffered": func(ctx context.Context, source io.ReadCloser) io.ReadCloser {
			return NewBufferedSSEStream(ctx, source, ChatCodec(), nil, BufferOptions{KeepAliveInterval: -1})
		},
		"slowdown": func(ctx context.Context, source io.ReadCloser) io.ReadCloser {
			return NewSlowdownStream(ctx, source, 1, time.Now())
		},
	}
	shutdowns := map[string]func(context.CancelFunc, io.Closer){
		"request cancelled": func(cancel context.CancelFunc, _ io.Closer) { cancel() },
		"stream closed":     func(_ context.CancelFunc, stream io.Closer) { _ = stream.Close() },
	}

	for wrapperName, wrap := range wrappers {
		for shutdownName, shutdown := range shutdowns {
			t.Run(wrapperName+"/"+shutdownName, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					defer cancel()
					source := newExclusiveSource()
					stream := wrap(ctx, source)
					go func() {
						buf := make([]byte, 64)
						for {
							if _, err := stream.Read(buf); err != nil {
								return
							}
						}
					}()
					synctest.Wait()
					require.True(t, source.reading.Load(), "drain is not reading the source")

					shutdown(cancel, stream)
					synctest.Wait()
					assert.False(t, source.isClosed(), "source closed while its Read was in flight")

					close(source.release)
					synctest.Wait()
					assert.True(t, source.isClosed(), "source was not closed after its Read returned")
					assert.False(t, source.overlapped.Load(), "source closed while its Read was in flight")
					require.NoError(t, stream.Close())
				})
			})
		}
	}
}

func TestDrainSourceCloseWaitsForReadInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := newExclusiveSource()
		drained := &drainSource{src: source}

		readDone := make(chan error, 1)
		go func() {
			_, err := drained.Read(make([]byte, 8))
			readDone <- err
		}()
		synctest.Wait()

		require.NoError(t, drained.Close())
		require.False(t, source.isClosed(), "source closed while its Read was in flight")

		close(source.release)
		require.ErrorIs(t, <-readDone, io.ErrUnexpectedEOF)
		synctest.Wait()
		assert.True(t, source.isClosed())
		assert.False(t, source.overlapped.Load())

		_, err := drained.Read(make([]byte, 8))
		require.ErrorIs(t, err, ErrStreamClosed)
		require.NoError(t, drained.Close())
	})
}
