package requestlog

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/enterpilot/gomodel/internal/storage"
)

// Logger provides async buffered logging with batch writes.
// It collects log entries in a channel and flushes them to storage
// either when the buffer is full or at regular intervals.
type Logger struct {
	store         LogStore
	config        Config
	buffer        chan *LogEntry
	done          chan struct{}
	wg            sync.WaitGroup
	writes        sync.WaitGroup // tracks in-flight Write calls
	flushInterval time.Duration
	closed        atomic.Bool
	liveMu        sync.RWMutex
	livePublisher LiveEventPublisher
	// writerID is stamped on every entry the logger flushes; see
	// LogEntry.Stamp.
	writerID string
	// next takes the entries written after Close; see HandOver.
	next atomic.Pointer[LoggerInterface]
}

// NewLogger creates a new async buffered Logger.
// The logger starts a background goroutine for flushing entries.
func NewLogger(store LogStore, cfg Config) *Logger {
	if cfg.BufferSize <= 0 {
		cfg.BufferSize = 1000
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 5 * time.Second
	}

	l := &Logger{
		store:         store,
		config:        cfg,
		buffer:        make(chan *LogEntry, cfg.BufferSize),
		done:          make(chan struct{}),
		flushInterval: cfg.FlushInterval,
		writerID:      storage.WriterID(),
	}

	l.wg.Add(1)
	go l.flushLoop()

	return l
}

// Write queues a log entry for async writing.
// This method is non-blocking. If the buffer is full the entry is dropped and
// a warning is logged; if the logger is closed and has not handed over to
// another one, the entry is dropped silently.
func (l *Logger) Write(entry *LogEntry) {
	if entry == nil {
		return
	}

	// Check if logger is shut down to avoid sending on closed channel
	if l.closed.Load() {
		l.writeClosed(entry)
		return
	}

	// Track this write to prevent Close from closing buffer while we're sending
	l.writes.Add(1)
	defer l.writes.Done()

	// Double-check after registering - Close() may have set closed between first check and Add(1)
	if l.closed.Load() {
		l.writeClosed(entry)
		return
	}

	l.PublishLiveEvent(LiveEventRequestLogCompleted, entry)
	select {
	case l.buffer <- entry:
	default:
		l.PublishLiveEvent(LiveEventRequestLogRemoved, entry)
		// Buffer full - drop entry and log warning
		requestID := entry.RequestID
		if requestID == "" {
			requestID = "unknown"
		}
		slog.Warn("request log buffer full, dropping entry",
			"request_id", requestID,
			"requested_model", entry.RequestedModel,
		)
	}
}

// HandOver sends the entries written after Close to next instead of dropping
// them. A configuration reload closes this logger while requests it served
// are still running; the logger of the generation that replaced it stores
// what they record.
func (l *Logger) HandOver(next LoggerInterface) {
	l.next.Store(&next)
}

// writeClosed passes an entry written after Close to the logger this one
// handed over to, or drops it when there is none.
func (l *Logger) writeClosed(entry *LogEntry) {
	if next := l.next.Load(); next != nil {
		(*next).Write(entry)
	}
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

// PublishLiveEvent publishes a compact lifecycle preview when live logs are enabled.
func (l *Logger) PublishLiveEvent(eventType string, entry *LogEntry) {
	if l == nil || entry == nil {
		return
	}
	l.liveMu.RLock()
	publisher := l.livePublisher
	l.liveMu.RUnlock()
	if publisher == nil {
		return
	}
	publisher.PublishRequestLogEvent(eventType, entry)
}

// HasLiveSubscribers reports whether the attached live publisher currently has
// connected dashboard subscribers. Used to skip building live body previews
// that nobody would receive; a publisher that cannot tell counts as subscribed.
func (l *Logger) HasLiveSubscribers() bool {
	if l == nil {
		return false
	}
	l.liveMu.RLock()
	publisher := l.livePublisher
	l.liveMu.RUnlock()
	if publisher == nil {
		return false
	}
	if reporter, ok := publisher.(LiveSubscriberReporter); ok {
		return reporter.HasLiveSubscribers()
	}
	return true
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

	batch := make([]*LogEntry, 0, BatchFlushThreshold)

	for {
		select {
		case entry := <-l.buffer:
			batch = append(batch, entry)
			// Flush when batch reaches threshold
			if len(batch) >= BatchFlushThreshold {
				l.flushBatch(batch)
				batch = make([]*LogEntry, 0, BatchFlushThreshold)
			}

		case <-ticker.C:
			// Periodic flush
			if len(batch) > 0 {
				l.flushBatch(batch)
				batch = make([]*LogEntry, 0, BatchFlushThreshold)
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
				slog.Error("failed to flush request log store", "error", err)
			}
			cancel()
			return
		}
	}
}

// flushBatch writes a batch of entries to the store.
func (l *Logger) flushBatch(batch []*LogEntry) {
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

	err := l.store.WriteBatch(ctx, batch)
	if err == nil {
		for _, entry := range batch {
			l.PublishLiveEvent(LiveEventRequestLogFlushed, entry)
		}
		return
	}

	// A store that names the entries it could not write stored the rest.
	failed, known := failedEntryIDs(err)
	if !known {
		slog.Error("failed to write request log batch", "error", err, "count", len(batch))
		for _, entry := range batch {
			l.PublishLiveEvent(LiveEventRequestLogFailed, entry)
		}
		return
	}
	slog.Error("failed to write some request log entries",
		"error", err,
		"failed", len(failed),
		"count", len(batch),
	)
	for _, entry := range batch {
		event := LiveEventRequestLogFlushed
		if _, ok := failed[entry.ID]; ok {
			event = LiveEventRequestLogFailed
		}
		l.PublishLiveEvent(event, entry)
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

// NoopLogger is a logger that does nothing (used when logging is disabled)
type NoopLogger struct{}

// Write does nothing
func (l *NoopLogger) Write(_ *LogEntry) {}

// Config returns an empty config
func (l *NoopLogger) Config() Config {
	return Config{Enabled: false}
}

// Close does nothing
func (l *NoopLogger) Close() error {
	return nil
}

// LoggerInterface defines the interface for loggers (both real and noop)
type LoggerInterface interface {
	Write(entry *LogEntry)
	Config() Config
	Close() error
}
