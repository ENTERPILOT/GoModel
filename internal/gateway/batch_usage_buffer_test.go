package gateway

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	batchstore "github.com/enterpilot/gomodel/internal/batch"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/usage"
)

// roundTripUsageStore counts the entries written to it, after the round trip
// a database takes for each batch.
type roundTripUsageStore struct {
	roundTrip func()
	stored    int
}

func (s *roundTripUsageStore) WriteBatch(_ context.Context, entries []*usage.UsageEntry) error {
	s.roundTrip()
	s.stored += len(entries)
	return nil
}

func (s *roundTripUsageStore) Flush(context.Context) error { return nil }
func (s *roundTripUsageStore) Close() error                { return nil }

// A batch holds more entries than the usage logger buffers. Every one of them
// is stored all the same.
func TestBatchResultsStoreUsageBeyondTheLoggerBuffer(t *testing.T) {
	for _, items := range []int{2_000, 10_000} {
		t.Run(fmt.Sprintf("%d items", items), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				usageStore := &roundTripUsageStore{roundTrip: func() { time.Sleep(time.Millisecond) }}
				// The default buffer and flush interval.
				logger := usage.NewLogger(usageStore, usage.Config{Enabled: true, BufferSize: 1000, FlushInterval: 5 * time.Second})
				result, err := (&batchItemsProvider{items: items}).GetBatchResults(context.Background(), "", "")
				require.NoError(t, err)
				stored := &batchstore.StoredBatch{Batch: &core.BatchResponse{ID: "batch_large", Provider: "openai"}}

				require.True(t, LogBatchUsageFromBatchResults(stored, result, "req-results", logger, nil))
				require.NoError(t, logger.Close())

				assert.Equal(t, items, usageStore.stored)
				assert.NotNil(t, stored.UsageLoggedAt)
			})
		})
	}
}

// refusingUsageLogger takes room entries and refuses the rest, as a usage
// logger whose buffer stays full does.
type refusingUsageLogger struct {
	countingUsageLogger
	room int
}

func (l *refusingUsageLogger) WriteWait(entry *usage.UsageEntry) bool {
	if l.count() == l.room {
		return false
	}
	l.Write(entry)
	return true
}

// Usage the logger refused partway is not marked as logged. A later fetch
// takes the stale claim over and writes every entry.
func TestBatchResultsRetryUsageTheLoggerRefused(t *testing.T) {
	const items = 3
	ctx := context.Background()
	provider := &batchItemsProvider{items: items}
	store := batchstore.NewMemoryStore()
	refusing := &refusingUsageLogger{room: 2}
	id := createUsageBatch(t, newUsageOrchestrator(provider, store, refusing))

	_, err := newUsageOrchestrator(provider, store, refusing).Results(ctx, id, "req-results")
	require.NoError(t, err)
	require.Equal(t, 2, refusing.count())
	stored, err := store.Get(ctx, id)
	require.NoError(t, err)
	require.Nil(t, stored.UsageLoggedAt)

	logger := &countingUsageLogger{}
	later := newUsageOrchestrator(provider, store, logger)
	later.usageClaimTimeout = 50 * time.Millisecond
	_, err = later.Results(ctx, id, "req-results")
	require.NoError(t, err)

	assert.Len(t, logger.ids(), items)
	stored, err = store.Get(ctx, id)
	require.NoError(t, err)
	assert.NotNil(t, stored.UsageLoggedAt)
}
