package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSQLitePing(t *testing.T) {
	store, err := NewSQLite(SQLiteConfig{Path: filepath.Join(t.TempDir(), "ping.db")})
	require.NoError(t, err)

	hc, ok := store.(HealthChecker)
	require.True(t, ok)
	err = hc.Ping(context.Background())
	require.NoError(t, err)
	err = store.Close()
	require.NoError(t, err)
	require.Error(t, hc.Ping(context.Background()))
}

func TestSQLiteConcurrentWriteSafety(t *testing.T) {
	store, err := NewSQLite(SQLiteConfig{Path: filepath.Join(t.TempDir(), "test.db")})
	require.NoError(t, err)

	defer store.Close()

	db := store.DB()

	// Create two tables to simulate request log and usage tracking writing concurrently.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS test_request_log (id TEXT PRIMARY KEY, data TEXT)`)
	require.NoError(t, err)

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS test_usage (id TEXT PRIMARY KEY, data TEXT)`)
	require.NoError(t, err)

	const goroutines = 10
	const insertsPerGoroutine = 50

	var wg sync.WaitGroup
	errs := make(chan error, goroutines*insertsPerGoroutine*2)

	// Half the goroutines write to test_request_log, half to test_usage — mirrors real workload.
	for i := range goroutines {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			table := "test_request_log"
			if id%2 == 1 {
				table = "test_usage"
			}
			for j := range insertsPerGoroutine {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				_, err := db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (id, data) VALUES (?, ?)`, table),
					fmt.Sprintf("%d-%d", id, j), "payload")
				cancel()
				if err != nil {
					errs <- fmt.Errorf("goroutine %d insert %d into %s: %w", id, j, table, err)
				}
			}
		}(i)
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Errorf("concurrent write error: %v", err)
	}

	// Verify all rows were inserted.
	var requestLogCount, usageCount int
	err = db.QueryRow("SELECT COUNT(*) FROM test_request_log").Scan(&requestLogCount)
	require.NoError(t, err)
	err = db.QueryRow("SELECT COUNT(*) FROM test_usage").Scan(&usageCount)
	require.NoError(t, err)

	expectedPerTable := (goroutines / 2) * insertsPerGoroutine
	assert.Equal(t, expectedPerTable, requestLogCount)
	assert.Equal(t, expectedPerTable, usageCount)
}

func TestSQLiteTuningPragmas(t *testing.T) {
	store, err := NewSQLite(SQLiteConfig{Path: filepath.Join(t.TempDir(), "pragmas.db")})
	require.NoError(t, err)
	defer store.Close()

	tests := []struct {
		pragma string
		want   string
	}{
		{pragma: "journal_mode", want: "wal"},
		{pragma: "synchronous", want: "1"},
		{pragma: "busy_timeout", want: "5000"},
		{pragma: "cache_size", want: "-8192"},
		{pragma: "mmap_size", want: "0"},
		{pragma: "journal_size_limit", want: "16777216"},
		{pragma: "analysis_limit", want: "100000"},
	}
	for _, tt := range tests {
		t.Run(tt.pragma, func(t *testing.T) {
			var got string
			require.NoError(t, store.DB().QueryRow("PRAGMA "+tt.pragma).Scan(&got))
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSQLiteMaintenanceAnalyzesTables(t *testing.T) {
	store, err := NewSQLite(SQLiteConfig{Path: filepath.Join(t.TempDir(), "analyze.db")})
	require.NoError(t, err)
	db := store.DB()

	_, err = db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, model TEXT)`)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE INDEX idx_items_model ON items(model)`)
	require.NoError(t, err)
	_, err = db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 100)
		INSERT INTO items (model) SELECT 'model-' || (i % 5) FROM n`)
	require.NoError(t, err)

	StartMaintenance(store)
	StartMaintenance(store) // only the first call does anything

	// The first check completes before StartMaintenance returns.
	var rows int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM sqlite_stat1 WHERE tbl = 'items'`).Scan(&rows))
	assert.Positive(t, rows)

	require.NoError(t, store.Close())
}

func TestSQLiteMaintenanceAfterClose(t *testing.T) {
	store, err := NewSQLite(SQLiteConfig{Path: filepath.Join(t.TempDir(), "closed.db")})
	require.NoError(t, err)
	require.NoError(t, store.Close())

	// Returns at once without touching the closed database or panicking.
	assert.NotPanics(t, func() { StartMaintenance(store) })
}

func TestSQLiteLazyOpen(t *testing.T) {
	t.Run("does not create file until first use", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "lazy.db")
		store, err := NewSQLite(SQLiteConfig{Path: dbPath})
		require.NoError(t, err)

		_, statErr := os.Stat(dbPath)
		require.ErrorIs(t, statErr, os.ErrNotExist, "NewSQLite should not open or create the database file eagerly")
		assert.Equal(t, 0, store.DB().Stats().OpenConnections)

		// Closing an unused handle leaves no file on disk.
		require.NoError(t, store.Close())
		_, statErr = os.Stat(dbPath)
		require.ErrorIs(t, statErr, os.ErrNotExist)
	})

	t.Run("opens on first query with pragmas applied", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "lazy-open.db")
		store, err := NewSQLite(SQLiteConfig{Path: dbPath})
		require.NoError(t, err)
		defer store.Close()

		_, statErr := os.Stat(dbPath)
		require.ErrorIs(t, statErr, os.ErrNotExist)

		var busyTimeout string
		require.NoError(t, store.DB().QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout))
		assert.Equal(t, "5000", busyTimeout)

		_, statErr = os.Stat(dbPath)
		require.NoError(t, statErr)
	})
}

func TestSQLiteLazyOpenConcurrent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "lazy-concurrent.db")
	store, err := NewSQLite(SQLiteConfig{Path: dbPath})
	require.NoError(t, err)
	defer store.Close()

	hc, ok := store.(HealthChecker)
	require.True(t, ok)

	const goroutines = 8
	errCh := make(chan error, goroutines*2)
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			if err := hc.Ping(context.Background()); err != nil {
				errCh <- err
				return
			}
			var v int
			if err := store.DB().QueryRow("SELECT 1").Scan(&v); err != nil {
				errCh <- err
				return
			}
			assert.Equal(t, 1, v)
		})
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
}
