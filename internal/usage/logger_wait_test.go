package usage

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gatedStore holds its first batch write until release is closed.
type gatedStore struct {
	mockStore
	entered chan struct{}
	release chan struct{}
}

func (s *gatedStore) WriteBatch(ctx context.Context, entries []*UsageEntry) error {
	select {
	case s.entered <- struct{}{}:
		<-s.release
	default:
	}
	return s.mockStore.WriteBatch(ctx, entries)
}

// newStalledLogger returns a logger with a buffer of ten entries, half of
// them taken, whose store holds a batch write until release is called. Call
// it in a synctest bubble.
func newStalledLogger(t *testing.T) (logger *Logger, store *gatedStore, release func()) {
	t.Helper()
	store = &gatedStore{entered: make(chan struct{}, 1), release: make(chan struct{})}
	logger = NewLogger(store, Config{Enabled: true, BufferSize: 10, FlushInterval: time.Hour})
	for i := range BatchFlushThreshold + 5 {
		require.True(t, logger.WriteWait(&UsageEntry{ID: fmt.Sprintf("entry-%d", i)}))
	}
	synctest.Wait()
	require.Len(t, logger.buffer, 5)
	return logger, store, func() { close(store.release) }
}

func TestLoggerWriteWaitWaitsForSpaceAndLeavesRoomForWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, store, release := newStalledLogger(t)

		queued := make(chan bool, 1)
		go func() { queued <- logger.WriteWait(&UsageEntry{ID: "waited"}) }()
		synctest.Wait()
		require.Empty(t, queued, "WriteWait waits while half the buffer is taken")
		for i := range 5 {
			logger.Write(&UsageEntry{ID: fmt.Sprintf("request-%d", i)})
		}
		assert.Len(t, logger.buffer, 10, "Write takes the half WriteWait leaves free")

		release()
		assert.True(t, <-queued)
		require.NoError(t, logger.Close())
		assert.Len(t, store.getEntries(), BatchFlushThreshold+5+5+1)
	})
}

func TestLoggerWriteWaitGivesUp(t *testing.T) {
	t.Run("when no space comes up in time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			counter := usageEntriesDropped.WithLabelValues(dropBufferFull)
			before := testutil.ToFloat64(counter)
			logger, _, release := newStalledLogger(t)

			start := time.Now()
			assert.False(t, logger.WriteWait(&UsageEntry{ID: "late"}))
			assert.Equal(t, writeWaitTimeout, time.Since(start))
			assert.Equal(t, 1.0, testutil.ToFloat64(counter)-before)
			release()
			require.NoError(t, logger.Close())
		})
	})

	t.Run("when the logger closes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logger, _, release := newStalledLogger(t)
			queued := make(chan bool)
			go func() { queued <- logger.WriteWait(&UsageEntry{ID: "late"}) }()
			closed := make(chan error)
			go func() { closed <- logger.Close() }()

			// The store still holds its write, so Close has not drained the buffer.
			assert.False(t, <-queued)
			release()
			require.NoError(t, <-closed)
		})
	})
}

func TestWriteWaitFallsBackToWrite(t *testing.T) {
	inner := &recordingTapLogger{}
	assert.True(t, WriteWait(inner, &UsageEntry{ID: "entry"}))
	assert.Len(t, inner.entries, 1)
}
