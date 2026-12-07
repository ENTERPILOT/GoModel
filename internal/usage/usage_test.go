package usage

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// mockStore implements UsageStore for testing
type mockStore struct {
	entries  []*UsageEntry
	writeErr error
	mu       sync.Mutex
	closed   bool
}

func (m *mockStore) WriteBatch(ctx context.Context, entries []*UsageEntry) error {
	if m.writeErr != nil {
		return m.writeErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, entries...)
	return nil
}

type capturedUsageLiveEvent struct {
	eventType string
	entry     *UsageEntry
}

type capturingUsageLivePublisher struct {
	mu     sync.Mutex
	events []capturedUsageLiveEvent
}

func (p *capturingUsageLivePublisher) PublishUsageEvent(eventType string, entry *UsageEntry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, capturedUsageLiveEvent{eventType: eventType, entry: entry})
}

func (p *capturingUsageLivePublisher) snapshot() []capturedUsageLiveEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	events := make([]capturedUsageLiveEvent, len(p.events))
	copy(events, p.events)
	return events
}

func (m *mockStore) Flush(ctx context.Context) error {
	return nil
}

func (m *mockStore) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	return nil
}

func (m *mockStore) getEntries() []*UsageEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]*UsageEntry, len(m.entries))
	copy(result, m.entries)
	return result
}

func TestLogger(t *testing.T) {
	store := &mockStore{}
	cfg := Config{
		Enabled:       true,
		BufferSize:    100,
		FlushInterval: 100 * time.Millisecond,
	}

	logger := NewLogger(store, cfg)

	// Write some entries
	for i := range 5 {
		logger.Write(&UsageEntry{
			ID:           "test-" + string(rune('0'+i)),
			RequestID:    "req-" + string(rune('0'+i)),
			Model:        "gpt-4",
			Provider:     "openai",
			InputTokens:  100,
			OutputTokens: 50,
			TotalTokens:  150,
		})
	}

	// Poll for entries with timeout
	timeout := time.After(2 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	var entries []*UsageEntry
	for {
		select {
		case <-timeout:
			t.Fatalf("timeout waiting for entries: expected 5, got %d", len(entries))
		case <-ticker.C:
			entries = store.getEntries()
			if len(entries) == 5 {
				goto entriesReady
			}
		}
	}
entriesReady:

	require.NoError(t, logger.Close())

	// Verify store was closed
	assert.True(t, store.closed)
}

func TestLoggerFlushBatchPublishesFailedLiveEvent(t *testing.T) {
	entry := &UsageEntry{ID: "usage-1", RequestID: "req-1"}
	publisher := &capturingUsageLivePublisher{}
	logger := &Logger{store: &mockStore{writeErr: errors.New("write failed")}}
	logger.SetLivePublisher(publisher)

	logger.flushBatch([]*UsageEntry{entry})

	events := publisher.snapshot()
	require.Len(t, events, 1)
	require.Equal(t, LiveEventUsageFailed, events[0].eventType)
	require.Same(t, entry, events[0].entry)
}

// A store error that names the entries it lost marks only those as failed;
// the rest of the batch was stored.
func TestLoggerFlushBatchMarksOnlyLostEntriesAsFailed(t *testing.T) {
	refused := errors.New("refused")
	tests := []struct {
		name string
		err  error
		want []string
	}{
		{
			name: "whole batch failed",
			err:  errors.New("database unavailable"),
			want: []string{LiveEventUsageFailed, LiveEventUsageFailed, LiveEventUsageFailed},
		},
		{
			name: "SQL store names the refused entry",
			err:  &FailedEntriesError{FailedIDs: []string{"bad"}, errs: []error{refused}},
			want: []string{LiveEventUsageFlushed, LiveEventUsageFailed, LiveEventUsageFlushed},
		},
		{
			name: "SQL store names every entry",
			err:  &FailedEntriesError{FailedIDs: []string{"before", "bad", "after"}, errs: []error{refused}},
			want: []string{LiveEventUsageFailed, LiveEventUsageFailed, LiveEventUsageFailed},
		},
		{
			name: "MongoDB names the rejected entry",
			err:  &PartialWriteError{TotalEntries: 3, FailedCount: 1, FailedIDs: []string{"bad"}},
			want: []string{LiveEventUsageFlushed, LiveEventUsageFailed, LiveEventUsageFlushed},
		},
		{
			name: "MongoDB rejected only a replayed id",
			err:  &PartialWriteError{TotalEntries: 3, FailedCount: 1},
			want: []string{LiveEventUsageFlushed, LiveEventUsageFlushed, LiveEventUsageFlushed},
		},
		{
			name: "MongoDB write concern error leaves every entry unknown",
			err: &PartialWriteError{
				TotalEntries: 3, FailedIDs: []string{"bad"},
				Cause: mongo.BulkWriteException{WriteConcernError: &mongo.WriteConcernError{}},
			},
			want: []string{LiveEventUsageFailed, LiveEventUsageFailed, LiveEventUsageFailed},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			publisher := &capturingUsageLivePublisher{}
			logger := &Logger{store: &mockStore{writeErr: tt.err}}
			logger.SetLivePublisher(publisher)
			counter := usageEntriesDropped.WithLabelValues(dropWriteFailed)
			before := testutil.ToFloat64(counter)

			batch := []*UsageEntry{{ID: "before"}, {ID: "bad"}, {ID: "after"}}
			logger.flushBatch(batch)

			events := publisher.snapshot()
			require.Len(t, events, len(tt.want))
			wantDropped := 0.0
			for i, want := range tt.want {
				assert.Equal(t, want, events[i].eventType)
				assert.Same(t, batch[i], events[i].entry)
				if want == LiveEventUsageFailed {
					wantDropped++
				}
			}
			assert.Equal(t, wantDropped, testutil.ToFloat64(counter)-before)
		})
	}
}

func TestLoggerClose(t *testing.T) {
	store := &mockStore{}
	cfg := Config{
		Enabled:       true,
		BufferSize:    1000,
		FlushInterval: 1 * time.Hour, // Long interval so flush is triggered by close
	}

	logger := NewLogger(store, cfg)

	// Write entries
	for i := range 10 {
		logger.Write(&UsageEntry{
			ID:        "test-" + string(rune('0'+i)),
			RequestID: "req-" + string(rune('0'+i)),
		})
	}
	// Close immediately - should flush pending entries
	require.NoError(t, logger.Close())

	// Verify all entries were flushed
	entries := store.getEntries()
	assert.Len(t, entries, 10)
}

func TestLoggerCloseIdempotent(t *testing.T) {
	store := &mockStore{}
	cfg := Config{
		Enabled:       true,
		BufferSize:    100,
		FlushInterval: 1 * time.Hour,
	}

	logger := NewLogger(store, cfg)

	// Write an entry
	logger.Write(&UsageEntry{ID: "test-1", RequestID: "req-1"})
	// First close should succeed
	assert.NoError(t, logger.Close())
	// Second close should not panic and should return nil
	assert.NoError(t, logger.Close())
	// Third close for good measure
	assert.NoError(t, logger.Close())

	// Verify entry was flushed only once
	entries := store.getEntries()
	assert.Len(t, entries, 1)
}

func TestNoopLogger(t *testing.T) {
	logger := &NoopLogger{}

	// Write should not panic
	logger.Write(&UsageEntry{ID: "test"})

	// Config should show disabled
	cfg := logger.Config()
	assert.False(t, cfg.Enabled)
	assert.True(t, cfg.EnforceReturningUsageData)
	// Close should not error
	assert.NoError(t, logger.Close())
}

func TestNewNoopLogger_PreservesConfiguredUsagePolicy(t *testing.T) {
	logger := NewNoopLogger(Config{
		Enabled:                   true,
		EnforceReturningUsageData: false,
	})

	cfg := logger.Config()
	assert.False(t, cfg.Enabled)
	assert.False(t, cfg.EnforceReturningUsageData)
}

func TestLoggerBufferFull(t *testing.T) {
	store := &mockStore{}
	cfg := Config{
		Enabled:       true,
		BufferSize:    2, // Very small buffer
		FlushInterval: 1 * time.Hour,
	}

	logger := NewLogger(store, cfg)
	defer logger.Close()

	// Track dropped entries via atomic counter
	var written atomic.Int32

	// Try to write more than buffer size
	for i := range 10 {
		logger.Write(&UsageEntry{ID: "test-" + string(rune('0'+i))})
		written.Add(1)
	}

	// Some entries may be dropped
	// Just verify it doesn't panic/deadlock
}

func TestLoggerCountsEntriesItFailsToStore(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want float64
	}{
		{name: "failed batch", err: errors.New("database unavailable"), want: 3},
		{name: "partial write", err: &PartialWriteError{TotalEntries: 3, FailedCount: 1, FailedIDs: []string{"drop-1"}}, want: 1},
		{name: "one entry refused", err: &FailedEntriesError{FailedIDs: []string{"drop-1"}, errs: []error{errors.New("refused")}}, want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			counter := usageEntriesDropped.WithLabelValues("write_failed")
			before := testutil.ToFloat64(counter)
			logger := NewLogger(&mockStore{writeErr: tt.err}, Config{Enabled: true, BufferSize: 100, FlushInterval: time.Hour})
			for i := range 3 {
				logger.Write(&UsageEntry{ID: fmt.Sprintf("drop-%d", i)})
			}
			require.NoError(t, logger.Close())
			assert.Equal(t, tt.want, testutil.ToFloat64(counter)-before)
		})
	}
}

func TestLoggerCountsEntriesWrittenAfterClose(t *testing.T) {
	counter := usageEntriesDropped.WithLabelValues("logger_closed")
	before := testutil.ToFloat64(counter)
	logger := NewLogger(&mockStore{}, Config{Enabled: true, BufferSize: 10, FlushInterval: time.Hour})
	require.NoError(t, logger.Close())
	logger.Write(&UsageEntry{ID: "late"})
	assert.Equal(t, 1.0, testutil.ToFloat64(counter)-before)
}
