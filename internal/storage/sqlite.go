package storage

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // Pure Go SQLite driver
)

// sqliteTuningPragmas size the connection's caches and bound its files. The
// modernc driver runs each _pragma on every new connection.
//   - busy_timeout: wait up to 5 seconds when another connection holds a lock,
//     applied on every new connection so pooled/reopened connections keep it.
//   - cache_size: 8 MiB page cache (4x SQLite's 2 MiB default) to keep hot
//     indexes fast without inflating process RSS under write-heavy workloads.
//   - mmap_size: disabled (0) so SQLite reads through the OS page cache
//     instead of mapping up to 256 MiB of the DB file into process RSS.
//   - journal_size_limit: truncates the WAL to 16 MiB when it resets, so it
//     shrinks again after large retention deletes. A long-lived reader can
//     delay the reset.
//   - analysis_limit: ANALYZE reads at most 100k entries per index, so it
//     stays well under a second however large a table grows. A lower limit
//     caps the estimated rows per key too far: at 1000, a day-range usage
//     query still chose the model index over the timestamp index.
//   - auto_vacuum: INCREMENTAL on new databases so PRAGMA incremental_vacuum
//     can return freed pages to the OS after retention deletes without a full
//     blocking VACUUM. Existing databases created with auto_vacuum = NONE are
//     unchanged until compacted once via `gomodel storage vacuum`.
const sqliteTuningPragmas = "&_pragma=busy_timeout(5000)" +
	"&_pragma=cache_size(-8192)" +
	"&_pragma=mmap_size(0)" +
	"&_pragma=journal_size_limit(16777216)" +
	"&_pragma=analysis_limit(100000)" +
	"&_pragma=auto_vacuum(INCREMENTAL)"

const (
	// sqliteConnMaxIdleTime closes an idle file-backed SQLite connection so
	// SQLite's page cache and driver allocations are released when unused.
	// Reopening is transparent because all pragmas live in the DSN.
	sqliteConnMaxIdleTime = 2 * time.Minute
	// sqliteOptimizeInterval is how often the planner statistics are checked.
	sqliteOptimizeInterval = time.Hour
	// sqliteOptimizeTimeout bounds one check, which holds the single
	// connection. It stays well under the 30-second usage and request log flush
	// deadlines and bounds how long the startup check delays serving.
	sqliteOptimizeTimeout = 10 * time.Second
	// sqliteOptimize runs ANALYZE (0x02) on every table (0x10000) whose
	// statistics are missing or whose row count changed tenfold since it was
	// last analyzed, so it is cheap when nothing changed. It leaves out 0x10,
	// which would lower analysis_limit to 2000. Without statistics the planner
	// picks poor indexes for the usage and request log queries.
	sqliteOptimize = "PRAGMA optimize=0x10002"
	// sqliteShrinkMemory releases unused page cache memory from the open
	// connection after startup schema/analyze work and periodic maintenance.
	sqliteShrinkMemory = "PRAGMA shrink_memory"
)

// sqliteStorage implements Storage for SQLite
type sqliteStorage struct {
	db *sql.DB

	maintenanceCtx  context.Context
	stopMaintenance context.CancelFunc
	maintenanceOnce sync.Once
	maintenanceMu   sync.Mutex // orders worker registration against Close
	maintenance     sync.WaitGroup
}

// NewSQLite creates a new lazily-opened SQLite storage handle.
// The underlying database file and driver memory are not allocated until the
// first query or Ping. WAL mode and tuning pragmas are applied automatically
// on every new connection via the DSN.
func NewSQLite(cfg SQLiteConfig) (SQLiteStorage, error) {
	if cfg.Path == "" {
		cfg.Path = DefaultSQLitePath()
	}

	inMemory := isMemorySQLitePath(cfg.Path)
	if !inMemory {
		// Ensure directory exists eagerly so misconfigured paths fail fast.
		filePath, err := sqliteFilePath(cfg.Path)
		if err != nil {
			return nil, fmt.Errorf("invalid SQLite path %s: %w", cfg.Path, err)
		}
		dir := filepath.Dir(filePath)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	// Open database lazily with WAL mode and tuning pragmas.
	sep := "?"
	if strings.Contains(cfg.Path, "?") {
		sep = "&"
	}
	dsn := fmt.Sprintf("%s%s_journal=WAL&_busy_timeout=5000&_synchronous=NORMAL%s", cfg.Path, sep, sqliteTuningPragmas)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open SQLite database: %w", err)
	}

	// Serialize all SQLite access through a single connection.
	// SQLite only permits one writer at a time. With multiple open connections,
	// concurrent flush loops (request log + usage tracking) cause SQLITE_BUSY errors.
	// A single connection lets database/sql queue callers in Go, eliminating contention.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if !inMemory {
		db.SetConnMaxIdleTime(sqliteConnMaxIdleTime)
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &sqliteStorage{db: db, maintenanceCtx: ctx, stopMaintenance: cancel}, nil
}

func isMemorySQLitePath(path string) bool {
	base, query, hasQuery := strings.Cut(path, "?")
	if base == ":memory:" {
		return true
	}
	if len(base) >= len("file:") && strings.EqualFold(base[:len("file:")], "file:") {
		if base[len("file:"):] == ":memory:" {
			return true
		}
	}
	if hasQuery {
		values, err := url.ParseQuery(query)
		if err == nil && slices.Contains(values["mode"], "memory") {
			return true
		}
	}
	return false
}

func (s *sqliteStorage) DB() *sql.DB {
	return s.db
}

// Ping verifies connectivity to the SQLite database.
func (s *sqliteStorage) Ping(ctx context.Context) error {
	if s.db == nil {
		return fmt.Errorf("sqlite database is not initialized")
	}
	return s.db.PingContext(ctx)
}

func (s *sqliteStorage) Close() error {
	if s.stopMaintenance != nil {
		s.maintenanceMu.Lock()
		s.stopMaintenance()
		s.maintenanceMu.Unlock()
		s.maintenance.Wait()
	}
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

// startMaintenance checks the planner statistics before returning, so the
// first requests do not queue behind it on the single connection, and then
// hourly until Close. Only the first call does anything.
func (s *sqliteStorage) startMaintenance() {
	s.maintenanceOnce.Do(func() {
		if s.maintenanceCtx == nil || s.maintenanceCtx.Err() != nil {
			return
		}
		warned := false
		s.optimize(&warned)

		s.maintenanceMu.Lock()
		defer s.maintenanceMu.Unlock()
		if s.maintenanceCtx.Err() != nil {
			return
		}
		s.maintenance.Go(func() {
			ticker := time.NewTicker(sqliteOptimizeInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					s.optimize(&warned)
					s.reclaim()
				case <-s.maintenanceCtx.Done():
					return
				}
			}
		})
	})
}

// optimize runs one PRAGMA optimize. A failure only costs query plans, so it
// is logged, at warn level the first time and at debug level after that.
func (s *sqliteStorage) optimize(warned *bool) {
	ctx, cancel := context.WithTimeout(s.maintenanceCtx, sqliteOptimizeTimeout)
	defer cancel()
	started := time.Now()
	if _, err := s.db.ExecContext(ctx, sqliteOptimize); err != nil {
		if s.maintenanceCtx.Err() != nil {
			return
		}
		if !*warned {
			*warned = true
			slog.Warn("failed to refresh SQLite query planner statistics", "error", err)
			return
		}
		slog.Debug("failed to refresh SQLite query planner statistics", "error", err)
		return
	}
	if _, err := s.db.ExecContext(ctx, sqliteShrinkMemory); err != nil {
		slog.Debug("failed to release SQLite page cache memory", "error", err)
	}
	slog.Debug("refreshed SQLite query planner statistics", "duration", time.Since(started).Round(time.Millisecond))
}
