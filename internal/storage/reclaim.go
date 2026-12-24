package storage

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/enterpilot/gomodel/internal/storage/sqlx"
)

const (
	// sqliteAutoVacuumIncremental is SQLite's PRAGMA auto_vacuum value for INCREMENTAL mode.
	sqliteAutoVacuumIncremental = 2

	// sqliteIncrementalVacuumChunkPages is the number of pages reclaimed per
	// PRAGMA incremental_vacuum call. At the default 4 KiB page size this is
	// 8 MiB per call, releasing the single SQLite connection between chunks so
	// live reads and writes interleave cleanly.
	sqliteIncrementalVacuumChunkPages = 2048

	// sqliteIncrementalVacuumMaxPages caps total pages reclaimed in one
	// maintenance pass (256 MiB at 4 KiB pages) so a huge backlog drains
	// steadily without monopolizing disk I/O.
	sqliteIncrementalVacuumMaxPages = 65536

	// sqliteIncrementalVacuumBudget bounds wall-clock time spent reclaiming
	// pages in one pass, keeping well below the 30-second log flush deadline.
	sqliteIncrementalVacuumBudget = 5 * time.Second

	// sqliteLegacyFreelistWarnBytes is the minimum reclaimable freelist size on
	// an auto_vacuum=NONE database before logging an actionable compaction hint.
	sqliteLegacyFreelistWarnBytes = 16 * 1024 * 1024

	// postgresAutovacuumScaleFactor lowers PostgreSQL's dead-tuple trigger from
	// the default 20% to 5% on append-heavy retention tables (and their TOAST
	// tables) so dead JSONB/TEXT payloads are returned to the FSM promptly.
	postgresAutovacuumScaleFactor = "0.05"
)

// RetentionTables lists the SQL tables whose rows are periodically deleted by
// retention sweeps and can be compacted by `gomodel storage vacuum`.
var RetentionTables = []string{
	"request_log_attempts",
	"request_logs",
	"usage",
	"response_snapshots",
	"conversation_snapshots",
}

var (
	postgresVacuumAnalyzeSQL = map[string]string{
		"request_log_attempts":   "VACUUM (SKIP_LOCKED, TRUNCATE FALSE, ANALYZE) request_log_attempts",
		"request_logs":           "VACUUM (SKIP_LOCKED, TRUNCATE FALSE, ANALYZE) request_logs",
		"usage":                  "VACUUM (SKIP_LOCKED, TRUNCATE FALSE, ANALYZE) usage",
		"response_snapshots":     "VACUUM (SKIP_LOCKED, TRUNCATE FALSE, ANALYZE) response_snapshots",
		"conversation_snapshots": "VACUUM (SKIP_LOCKED, TRUNCATE FALSE, ANALYZE) conversation_snapshots",
	}

	postgresVacuumOnlineSQL = map[string]string{
		"request_log_attempts":   "VACUUM (SKIP_LOCKED, ANALYZE) request_log_attempts",
		"request_logs":           "VACUUM (SKIP_LOCKED, ANALYZE) request_logs",
		"usage":                  "VACUUM (SKIP_LOCKED, ANALYZE) usage",
		"response_snapshots":     "VACUUM (SKIP_LOCKED, ANALYZE) response_snapshots",
		"conversation_snapshots": "VACUUM (SKIP_LOCKED, ANALYZE) conversation_snapshots",
	}

	postgresVacuumFullSQL = map[string]string{
		"request_log_attempts":   "VACUUM (FULL, ANALYZE) request_log_attempts",
		"request_logs":           "VACUUM (FULL, ANALYZE) request_logs",
		"usage":                  "VACUUM (FULL, ANALYZE) usage",
		"response_snapshots":     "VACUUM (FULL, ANALYZE) response_snapshots",
		"conversation_snapshots": "VACUUM (FULL, ANALYZE) conversation_snapshots",
	}

	postgresAutovacuumTableSQL = map[string]string{
		"request_log_attempts": "ALTER TABLE request_log_attempts SET (autovacuum_vacuum_scale_factor = " + postgresAutovacuumScaleFactor + ")",
		"request_logs":         "ALTER TABLE request_logs SET (autovacuum_vacuum_scale_factor = " + postgresAutovacuumScaleFactor + ")",
		"usage":                "ALTER TABLE usage SET (autovacuum_vacuum_scale_factor = " + postgresAutovacuumScaleFactor + ")",
	}

	postgresAutovacuumToastSQL = map[string]string{
		"request_log_attempts": "ALTER TABLE request_log_attempts SET (toast.autovacuum_vacuum_scale_factor = " + postgresAutovacuumScaleFactor + ")",
		"request_logs":         "ALTER TABLE request_logs SET (toast.autovacuum_vacuum_scale_factor = " + postgresAutovacuumScaleFactor + ")",
		"usage":                "ALTER TABLE usage SET (toast.autovacuum_vacuum_scale_factor = " + postgresAutovacuumScaleFactor + ")",
	}

	sqliteLegacyWarnOnce   sync.Once
	postgresVacuumWarnOnce sync.Once
)

// sqliteReclaimStats records the outcome of one incremental vacuum pass.
type sqliteReclaimStats struct {
	AutoVacuum        int
	PageSize          int64
	FreelistBefore    int64
	FreelistRemaining int64
	PagesReclaimed    int64
	LegacyNone        bool
}

// ReclaimAfterDelete reclaims disk/table space after a retention sweep deleted
// rows from tables.
//
// On SQLite it runs bounded PRAGMA incremental_vacuum chunks followed by a
// non-blocking passive WAL checkpoint so freed pages are returned to the OS
// without stalling the single connection.
//
// On PostgreSQL it runs VACUUM (SKIP_LOCKED, TRUNCATE FALSE, ANALYZE) on each
// listed table so dead heap, TOAST, and index tuples are immediately returned
// to PostgreSQL's Free Space Map for reuse without taking an ACCESS EXCLUSIVE
// tail-truncation lock during live traffic.
func ReclaimAfterDelete(ctx context.Context, db sqlx.DB, tables ...string) {
	if db == nil || ctx.Err() != nil {
		return
	}
	switch db.Dialect() {
	case sqlx.SQLite:
		reclaimSQLite(ctx, db, sqliteIncrementalVacuumBudget, sqliteIncrementalVacuumMaxPages)
	case sqlx.PostgreSQL:
		reclaimPostgres(ctx, db, tables...)
	}
}

// WithPostgresCleanupLock coordinates a retention sweep across PostgreSQL
// replicas using a non-blocking session advisory lock. When another replica
// already holds lockKey, WithPostgresCleanupLock returns nil immediately
// without running fn. On SQLite or a single-connection DB it runs fn directly.
func WithPostgresCleanupLock(ctx context.Context, db sqlx.DB, lockKey int64, fn func(context.Context, sqlx.DB) error) error {
	pool := sqlx.PostgreSQLPool(db)
	if pool == nil {
		return fn(ctx, db)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire cleanup lock connection: %w", err)
	}
	defer conn.Release()

	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, lockKey).Scan(&locked); err != nil {
		return fmt.Errorf("acquire cleanup advisory lock: %w", err)
	}
	if !locked {
		return nil
	}
	defer unlockPostgresSession(conn, lockKey)

	sessionDB, err := sqlx.NewPostgreSQLConn(conn)
	if err != nil {
		return err
	}
	return fn(ctx, sessionDB)
}

func unlockPostgresSession(conn *pgxpool.Conn, lockKey int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, lockKey); err != nil {
		_ = conn.Conn().Close(ctx)
	}
}

// ConfigurePostgresAutovacuum tunes PostgreSQL's per-table (and TOAST)
// autovacuum_vacuum_scale_factor on retention-managed tables when not already
// customized by the operator (globally, per database/role, or per table). It
// is best-effort: insufficient privileges or lock contention are logged and do
// not fail startup.
func ConfigurePostgresAutovacuum(ctx context.Context, db sqlx.DB, tables ...string) {
	if db == nil || db.Dialect() != sqlx.PostgreSQL {
		return
	}
	var settingSource string
	if err := db.QueryRow(ctx, `SELECT source FROM pg_settings WHERE name = 'autovacuum_vacuum_scale_factor'`).Scan(&settingSource); err == nil && settingSource != "" && settingSource != "default" {
		// Respect operator-configured server/database/role autovacuum policy.
		return
	}
	for _, table := range tables {
		tableSQL, ok := postgresAutovacuumTableSQL[table]
		if !ok {
			continue
		}
		needsTable, needsToast, err := postgresNeedsAutovacuumTuning(ctx, db, table)
		if err != nil {
			slog.Debug("failed to inspect PostgreSQL autovacuum settings", "table", table, "error", err)
			continue
		}
		if needsTable {
			applyPostgresTableOption(ctx, db, table, tableSQL)
		}
		if needsToast {
			if toastSQL, hasToast := postgresAutovacuumToastSQL[table]; hasToast {
				applyPostgresTableOption(ctx, db, table, toastSQL)
			}
		}
	}
}

func postgresNeedsAutovacuumTuning(ctx context.Context, db sqlx.DB, table string) (needsTable, needsToast bool, err error) {
	var tableOpts, toastOpts string
	var hasToast bool
	err = db.QueryRow(ctx, `
		SELECT
			COALESCE(array_to_string(c.reloptions, ','), ''),
			c.reltoastrelid <> 0,
			COALESCE(array_to_string(t.reloptions, ','), '')
		FROM pg_class c
		LEFT JOIN pg_class t ON t.oid = c.reltoastrelid
		WHERE c.oid = to_regclass(?)
	`, table).Scan(&tableOpts, &hasToast, &toastOpts)
	if err != nil {
		return false, false, err
	}
	needsTable = !hasRelOption(tableOpts, "autovacuum_vacuum_scale_factor")
	needsToast = hasToast && !hasRelOption(toastOpts, "autovacuum_vacuum_scale_factor")
	return needsTable, needsToast, nil
}

func hasRelOption(options, key string) bool {
	if options == "" {
		return false
	}
	prefix := strings.ToLower(key) + "="
	for opt := range strings.SplitSeq(options, ",") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(opt)), prefix) {
			return true
		}
	}
	return false
}

func applyPostgresTableOption(ctx context.Context, db sqlx.DB, table, statement string) {
	err := db.InTx(ctx, func(q sqlx.Querier) error {
		if _, err := q.Exec(ctx, "SET LOCAL lock_timeout = 500"); err != nil {
			return err
		}
		_, err := q.Exec(ctx, statement)
		return err
	})
	if err != nil {
		slog.Debug("skipped PostgreSQL autovacuum tuning", "table", table, "error", err)
	}
}

func reclaimPostgres(ctx context.Context, db sqlx.DB, tables ...string) {
	for _, table := range tables {
		if ctx.Err() != nil {
			return
		}
		stmt, ok := postgresVacuumAnalyzeSQL[table]
		if !ok {
			continue
		}
		started := time.Now()
		if _, err := db.Exec(ctx, stmt); err != nil {
			if ctx.Err() != nil {
				return
			}
			warned := false
			postgresVacuumWarnOnce.Do(func() {
				warned = true
				slog.Warn("failed to vacuum PostgreSQL table after retention cleanup", "table", table, "error", err)
			})
			if !warned {
				slog.Debug("failed to vacuum PostgreSQL table after retention cleanup", "table", table, "error", err)
			}
			continue
		}
		slog.Debug("vacuumed PostgreSQL table after retention cleanup",
			"table", table,
			"duration", time.Since(started).Round(time.Millisecond))
	}
}

// reclaimSQLite performs bounded incremental vacuum passes on SQLite, returning
// statistics about reclaimed pages.
func reclaimSQLite(ctx context.Context, db sqlx.DB, timeBudget time.Duration, maxPages int64) sqliteReclaimStats {
	var stats sqliteReclaimStats
	if db == nil || ctx.Err() != nil {
		return stats
	}

	if err := db.QueryRow(ctx, "PRAGMA page_size").Scan(&stats.PageSize); err != nil {
		slog.Debug("failed to read SQLite page_size", "error", err)
		return stats
	}
	if err := db.QueryRow(ctx, "PRAGMA freelist_count").Scan(&stats.FreelistBefore); err != nil {
		slog.Debug("failed to read SQLite freelist_count", "error", err)
		return stats
	}
	stats.FreelistRemaining = stats.FreelistBefore
	if stats.FreelistBefore <= 0 {
		return stats
	}
	if err := db.QueryRow(ctx, "PRAGMA auto_vacuum").Scan(&stats.AutoVacuum); err != nil {
		slog.Debug("failed to read SQLite auto_vacuum mode", "error", err)
		return stats
	}
	if stats.AutoVacuum != sqliteAutoVacuumIncremental {
		stats.LegacyNone = stats.AutoVacuum == 0
		maybeWarnLegacySQLite(stats)
		return stats
	}

	started := time.Now()
	deadline := started.Add(timeBudget)
	var reclaimed int64
	chunkQuery := fmt.Sprintf("PRAGMA incremental_vacuum(%d)", sqliteIncrementalVacuumChunkPages)

	for reclaimed < maxPages && time.Now().Before(deadline) && ctx.Err() == nil {
		chunkCtx, cancel := context.WithDeadline(ctx, deadline)
		var before, after int64
		err := db.InTx(chunkCtx, func(q sqlx.Querier) error {
			if err := q.QueryRow(chunkCtx, "PRAGMA freelist_count").Scan(&before); err != nil {
				return err
			}
			if before <= 0 {
				after = before
				return nil
			}
			if _, err := q.Exec(chunkCtx, chunkQuery); err != nil {
				return err
			}
			return q.QueryRow(chunkCtx, "PRAGMA freelist_count").Scan(&after)
		})
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				slog.Debug("SQLite incremental_vacuum failed", "error", err)
			}
			break
		}
		stats.FreelistRemaining = after
		if before <= 0 {
			break
		}
		if after >= before {
			// PRAGMA incremental_vacuum made no progress. On a legacy database
			// opened with _pragma=auto_vacuum(INCREMENTAL) before a VACUUM has
			// rewritten its header, SQLite reports auto_vacuum=2 in memory while
			// the on-disk file still has no pointer-map pages.
			if reclaimed == 0 {
				stats.LegacyNone = true
				maybeWarnLegacySQLite(stats)
			}
			break
		}
		reclaimed += before - after
		if after == 0 {
			break
		}
	}

	stats.PagesReclaimed = reclaimed
	if reclaimed > 0 {
		// Passive WAL checkpoint flushes the truncated database state to the
		// main .db file without blocking concurrent readers.
		if _, err := db.Exec(ctx, "PRAGMA wal_checkpoint(PASSIVE)"); err != nil {
			slog.Debug("failed to checkpoint SQLite WAL after incremental_vacuum", "error", err)
		}
		if _, err := db.Exec(ctx, sqliteShrinkMemory); err != nil {
			slog.Debug("failed to release SQLite page cache memory", "error", err)
		}
		slog.Info("reclaimed SQLite disk space",
			"pages_reclaimed", reclaimed,
			"bytes_reclaimed", reclaimed*stats.PageSize,
			"freelist_remaining", stats.FreelistRemaining,
			"duration", time.Since(started).Round(time.Millisecond))
	}
	return stats
}

func maybeWarnLegacySQLite(stats sqliteReclaimStats) {
	reclaimableBytes := stats.FreelistRemaining * stats.PageSize
	if !stats.LegacyNone || reclaimableBytes < sqliteLegacyFreelistWarnBytes {
		return
	}
	sqliteLegacyWarnOnce.Do(func() {
		slog.Warn("SQLite database has reclaimable free pages but auto_vacuum is disabled; run `gomodel storage vacuum` (while the gateway is stopped) to shrink the file and enable incremental auto-vacuum",
			"reclaimable_bytes", reclaimableBytes,
			"freelist_pages", stats.FreelistRemaining)
	})
}

func (s *sqliteStorage) reclaim() {
	if s.db == nil || s.maintenanceCtx == nil || s.maintenanceCtx.Err() != nil {
		return
	}
	db, err := sqlx.NewSQLite(s.db)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.maintenanceCtx, sqliteOptimizeTimeout)
	defer cancel()
	reclaimSQLite(ctx, db, sqliteIncrementalVacuumBudget, sqliteIncrementalVacuumMaxPages)
}
