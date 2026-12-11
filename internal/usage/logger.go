package usage

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/enterpilot/gomodel/internal/storage"
)

// Logger provides async buffered logging with batch writes.
// It collects usage entries in a channel and flushes them to storage
// either when the buffer is full or at regular intervals.
type Logger struct {
	store         UsageStore
	config        Config
	buffer        chan *UsageEntry
	done          chan struct{}
	wg            sync.WaitGroup
	writes        sync.WaitGroup // tracks in-flight Write calls
	flushInterval time.Duration
	closed        atomic.Bool
	liveMu        sync.RWMutex
	livePublisher LiveEventPublisher
	// writerID is stamped on every entry the logger flushes; see
	// UsageEntry.Stamp.
	writerID string
}

// NewLogger creates a new async buffered Logger.
// The logger starts a background goroutine for flushing entries.
func NewLogger(store UsageStore, cfg Config) *Logger {
	if cfg.BufferSize <= 0 {
		cfg.BufferSize = 1000
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 5 * time.Second
	}

	l := &Logger{
		store:         store,
		config:        cfg,
		buffer:        make(chan *UsageEntry, cfg.BufferSize),
		done:          make(chan struct{}),
		flushInterval: cfg.FlushInterval,
		writerID:      storage.WriterID(),
	}

	l.wg.Add(1)
	go l.flushLoop()

	return l
}

// usageEntriesDropped counts usage entries the logger could not store. Spend
// they carry is missing from usage views, budgets and invoices.
var usageEntriesDropped = func() *prometheus.CounterVec {
	c := promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "gomodel_usage_entries_dropped_total",
			Help: "Usage entries the logger could not store, by reason: buffer_full (USAGE_BUFFER_SIZE reached), write_failed (the batch write returned an error) or logger_closed (recorded after the logger shut down, by a request or session still running at shutdown)",
		},
		[]string{"reason"},
	)
	// Export every reason from the start, so an increase() alert has a
	// baseline before the first drop.
	for _, reason := range []string{dropBufferFull, dropWriteFailed, dropLoggerClosed} {
		c.WithLabelValues(reason)
	}
	return c
}()

// Values of the reason label of usageEntriesDropped.
const (
	dropBufferFull   = "buffer_full"
	dropWriteFailed  = "write_failed"
	dropLoggerClosed = "logger_closed"
)

// dropEntry counts and logs one entry Write could not queue. Operators alert
// on the message texts, so they stay as they are.
func dropEntry(reason, message string, entry *UsageEntry) {
	usageEntriesDropped.WithLabelValues(reason).Inc()
	slog.Warn(message, "request_id", cmp.Or(entry.RequestID, "unknown"), "model", entry.Model)
}

// Write queues a usage entry for async writing.
// This method is non-blocking. If the buffer is full or the logger is closed,
// the entry is dropped and a warning is logged.
func (l *Logger) Write(entry *UsageEntry) {
	l.write(entry)
}

// write is Write, reporting whether the entry was queued or was nil.
func (l *Logger) write(entry *UsageEntry) bool {
	if entry == nil {
		return true
	}

	// Check if logger is shut down to avoid sending on closed channel
	if l.closed.Load() {
		dropEntry(dropLoggerClosed, "usage logger closed, dropping entry", entry)
		return false
	}

	// Track this write to prevent Close from closing buffer while we're sending
	l.writes.Add(1)
	defer l.writes.Done()

	// Double-check after registering - Close() may have set closed between first check and Add(1)
	if l.closed.Load() {
		dropEntry(dropLoggerClosed, "usage logger closed, dropping entry", entry)
		return false
	}

	l.publishLiveEvent(LiveEventUsageCompleted, entry)
	select {
	case l.buffer <- entry:
		return true
	default:
		l.publishLiveEvent(LiveEventUsageFailed, entry)
		dropEntry(dropBufferFull, "usage log buffer full, dropping entry", entry)
		return false
	}
}

// writeWaitTimeout is how long WriteWait waits for buffer space, which is as
// long as one batch write may take. writeWaitPoll is how often it looks.
const (
	writeWaitTimeout = 30 * time.Second
	writeWaitPoll    = time.Millisecond
)

// WriteWait queues a usage entry like Write, but waits for buffer space
// instead of dropping the entry. It is for a caller that hands over more
// entries at once than the buffer holds, and that can wait. It takes space
// only while half the buffer is free, so Write keeps finding room.
//
// It reports whether the entry was queued. It was not when the logger is
// closed, or when no space came up in time; the caller should then stop
// handing over entries, as the next one would wait as long.
func (l *Logger) WriteWait(entry *UsageEntry) bool {
	if entry == nil {
		return true
	}
	room := max(cap(l.buffer)/2, 1)
	deadline := time.Now().Add(writeWaitTimeout)
	// Close does not wait for a writer that sleeps here: it is not in
	// l.writes, and finds the logger closed when it wakes.
	for len(l.buffer) >= room && !l.closed.Load() {
		if !time.Now().Before(deadline) {
			dropEntry(dropBufferFull, "usage log buffer full, dropping entry", entry)
			return false
		}
		time.Sleep(writeWaitPoll)
	}
	return l.write(entry)
}

// WriteWait writes entry with logger.WriteWait and reports its result. A
// logger without one writes it with Write, which reports nothing, so the
// result is true. A logger that wraps another must forward WriteWait, or a
// large batch's usage is dropped once the buffer is full.
func WriteWait(logger LoggerInterface, entry *UsageEntry) bool {
	if waiter, ok := logger.(interface{ WriteWait(*UsageEntry) bool }); ok {
		return waiter.WriteWait(entry)
	}
	logger.Write(entry)
	return true
}

// SetLivePublisher attaches the optional realtime dashboard publisher.
func (l *Logger) SetLivePublisher(p LiveEventPublisher) {
	if l == nil {
		return
	}
	l.liveMu.Lock()
	defer l.liveMu.Unlock()
	l.livePublisher = p
}

func (l *Logger) publishLiveEvent(eventType string, entry *UsageEntry) {
	if l == nil || entry == nil {
		return
	}
	l.liveMu.RLock()
	publisher := l.livePublisher
	l.liveMu.RUnlock()
	if publisher == nil {
		return
	}
	publisher.PublishUsageEvent(eventType, entry)
}

// Config returns the logger configuration
func (l *Logger) Config() Config {
	return l.config
}

// Close stops the logger and flushes remaining entries.
// This should be called during graceful shutdown.
// Close is idempotent - calling it multiple times is safe.
func (l *Logger) Close() error {
	// Make Close idempotent - if already closed, return immediately
	if l.closed.Swap(true) {
		return nil
	}

	// Wait for any in-flight Write calls to complete
	l.writes.Wait()

	// Signal the flush loop to stop
	close(l.done)

	// Wait for the flush loop to finish
	l.wg.Wait()

	// Close the store
	return l.store.Close()
}

// flushLoop runs in the background and periodically flushes the buffer.
func (l *Logger) flushLoop() {
	defer l.wg.Done()

	ticker := time.NewTicker(l.flushInterval)
	defer ticker.Stop()

	batch := make([]*UsageEntry, 0, BatchFlushThreshold)

	for {
		select {
		case entry := <-l.buffer:
			batch = append(batch, entry)
			// Flush when batch reaches threshold
			if len(batch) >= BatchFlushThreshold {
				l.flushBatch(batch)
				batch = make([]*UsageEntry, 0, BatchFlushThreshold)
			}

		case <-ticker.C:
			// Periodic flush
			if len(batch) > 0 {
				l.flushBatch(batch)
				batch = make([]*UsageEntry, 0, BatchFlushThreshold)
			}

		case <-l.done:
			// Shutdown: drain remaining entries from buffer using non-blocking loop.
			// Note: l.closed is already set by Close() before sending on l.done.
			// We do NOT close(l.buffer) — closing is unnecessary since flushLoop
			// exits via l.done, and closing creates a race with concurrent Write() calls.
			for {
				select {
				case entry := <-l.buffer:
					batch = append(batch, entry)
				default:
					goto drainComplete
				}
			}
		drainComplete:
			// Final flush
			if len(batch) > 0 {
				l.flushBatch(batch)
			}
			// Flush the store
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := l.store.Flush(ctx); err != nil {
				slog.Error("failed to flush usage store", "error", err)
			}
			cancel()
			return
		}
	}
}

// flushBatch writes a batch of entries to the store.
func (l *Logger) flushBatch(batch []*UsageEntry) {
	if len(batch) == 0 {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// The batch is one write, so all of it carries one stamp. Other replicas
	// find it by that stamp to show it in their live log view.
	stamp := &storage.WriteStamp{WriterID: l.writerID, WrittenAt: time.Now().UnixMicro()}
	for _, entry := range batch {
		entry.Stamp = stamp
	}

	if err := l.store.WriteBatch(ctx, batch); err != nil {
		// A store that names the entries it could not write stored the rest.
		failed, named := failedEntryIDs(err)
		dropped := len(batch)
		if named {
			dropped = len(failed)
		}
		usageEntriesDropped.WithLabelValues(dropWriteFailed).Add(float64(dropped))
		slog.Error("failed to write usage batch",
			"error", err,
			"count", len(batch),
			"failed", dropped,
		)
		for _, entry := range batch {
			event := LiveEventUsageFailed
			if _, lost := failed[entry.ID]; named && !lost {
				event = LiveEventUsageFlushed
			}
			l.publishLiveEvent(event, entry)
		}
		return
	}

	for _, entry := range batch {
		l.publishLiveEvent(LiveEventUsageFlushed, entry)
	}
}

// failedEntryIDs returns the entries a store error names as not stored, and
// whether it names them at all. Both stores' partial-write errors do.
func failedEntryIDs(err error) (map[string]struct{}, bool) {
	var named interface{ FailedEntryIDs() ([]string, bool) }
	if !errors.As(err, &named) {
		return nil, false
	}
	ids, known := named.FailedEntryIDs()
	if !known {
		return nil, false
	}
	failed := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		failed[id] = struct{}{}
	}
	return failed, true
}

// NoopLogger is a logger that does nothing (used when usage tracking is disabled)
type NoopLogger struct {
	config     Config
	configured bool
}

// NewNoopLogger creates a disabled logger that still carries policy config such as
// whether streaming requests should ask providers to include usage.
func NewNoopLogger(cfg Config) *NoopLogger {
	cfg.Enabled = false
	return &NoopLogger{config: cfg, configured: true}
}

// Write does nothing
func (l *NoopLogger) Write(_ *UsageEntry) {}

// Config returns the effective config with logging disabled.
func (l *NoopLogger) Config() Config {
	cfg := l.config
	if !l.configured {
		cfg = DefaultConfig()
	}
	cfg.Enabled = false
	return cfg
}

// Close does nothing
func (l *NoopLogger) Close() error {
	return nil
}

// LoggerInterface defines the interface for loggers (both real and noop)
type LoggerInterface interface {
	Write(entry *UsageEntry)
	Config() Config
	Close() error
}
