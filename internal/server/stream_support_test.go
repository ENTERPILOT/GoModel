package server

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrimeStreamReleasesPooledBuffer(t *testing.T) {
	t.Run("releases on drain", func(t *testing.T) {
		payload := strings.Repeat("data: hello\n\n", 10)
		rc := primeStream(io.NopCloser(strings.NewReader(payload)))
		ps, ok := rc.(*primedStream)
		require.True(t, ok)
		require.NotNil(t, ps.pooled)

		got, err := io.ReadAll(rc)
		require.NoError(t, err)
		assert.Equal(t, payload, string(got))
		assert.Nil(t, ps.pooled, "pooled buffer should be returned once head is drained")
		require.NoError(t, rc.Close())
	})

	t.Run("releases on early close", func(t *testing.T) {
		rc := primeStream(io.NopCloser(strings.NewReader("data: partial\n\n")))
		ps, ok := rc.(*primedStream)
		require.True(t, ok)
		require.NotNil(t, ps.pooled)

		require.NoError(t, rc.Close())
		assert.Nil(t, ps.pooled, "pooled buffer should be returned on Close")
		assert.Nil(t, ps.head)
		// Second Close must be idempotent.
		require.NoError(t, rc.Close())
	})

	t.Run("releases immediately on empty read with error", func(t *testing.T) {
		wantErr := errors.New("upstream reset")
		rc := primeStream(io.NopCloser(errReader{err: wantErr}))
		ps, ok := rc.(*primedStream)
		require.True(t, ok)
		assert.Nil(t, ps.pooled)

		buf := make([]byte, 16)
		n, err := rc.Read(buf)
		assert.Equal(t, 0, n)
		require.ErrorIs(t, err, wantErr)
		require.NoError(t, rc.Close())
	})

	t.Run("concurrent primeStream calls are race-safe", func(t *testing.T) {
		errCh := make(chan error, 16*20*2)
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Go(func() {
				body := strings.Repeat("chunk-", 100) + string(rune('a'+i%26))
				for range 20 {
					rc := primeStream(io.NopCloser(strings.NewReader(body)))
					got, err := io.ReadAll(rc)
					if err != nil {
						errCh <- err
					} else {
						assert.Equal(t, body, string(got))
					}
					if err := rc.Close(); err != nil {
						errCh <- err
					}
				}
			})
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			require.NoError(t, err)
		}
	})
}

type errReader struct {
	err error
}

func (e errReader) Read([]byte) (int, error) {
	return 0, e.err
}

func BenchmarkPrimeStream(b *testing.B) {
	payload := bytes.Repeat([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"), 20)
	readBuf := make([]byte, 32*1024)
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	for b.Loop() {
		rc := primeStream(io.NopCloser(bytes.NewReader(payload)))
		for {
			_, err := rc.Read(readBuf)
			if err == io.EOF {
				break
			}
			if err != nil {
				b.Fatal(err)
			}
		}
		_ = rc.Close()
	}
}
