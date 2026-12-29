package storage

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/enterpilot/gomodel/internal/storage/mongotest"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
)

func TestSQLiteIncrementalReclaimShrinksFile(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "incremental.db")

	store, err := NewSQLite(SQLiteConfig{Path: dbPath})
	require.NoError(t, err)
	defer func() { _ = store.Close() }()

	db, err := sqlx.NewSQLite(store.DB())
	require.NoError(t, err)

	_, err = db.Exec(ctx, `CREATE TABLE logs (id INTEGER PRIMARY KEY, payload TEXT)`)
	require.NoError(t, err)

	payload := strings.Repeat("x", 8192)
	require.NoError(t, db.InTx(ctx, func(q sqlx.Querier) error {
		for i := range 300 {
			if _, err := q.Exec(ctx, `INSERT INTO logs (id, payload) VALUES (?, ?)`, i, payload); err != nil {
				return err
			}
		}
		return nil
	}))
	_, err = db.Exec(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)

	peakInfo, err := os.Stat(dbPath)
	require.NoError(t, err)
	require.Greater(t, peakInfo.Size(), int64(1024*1024))

	// Delete almost all rows; freelist grows but the file has not shrunk yet.
	_, err = db.Exec(ctx, `DELETE FROM logs WHERE id >= 10`)
	require.NoError(t, err)

	var freelistBefore int64
	require.NoError(t, db.QueryRow(ctx, "PRAGMA freelist_count").Scan(&freelistBefore))
	require.Positive(t, freelistBefore)

	ReclaimAfterDelete(ctx, db, "request_logs")

	var freelistAfter int64
	require.NoError(t, db.QueryRow(ctx, "PRAGMA freelist_count").Scan(&freelistAfter))
	assert.Zero(t, freelistAfter)

	afterInfo, err := os.Stat(dbPath)
	require.NoError(t, err)
	assert.Less(t, afterInfo.Size(), peakInfo.Size()/2, "expected incremental_vacuum + checkpoint to shrink DB file")
}

func TestSQLiteLegacyNoneReclaimAndVacuumUpgrade(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	// Create a legacy database with auto_vacuum = NONE (as previous releases did).
	raw, err := sql.Open("sqlite", dbPath+"?_journal=WAL&_pragma=auto_vacuum(NONE)")
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `CREATE TABLE logs (id INTEGER PRIMARY KEY, payload TEXT)`)
	require.NoError(t, err)

	payload := strings.Repeat("y", 8192)
	tx, err := raw.BeginTx(ctx, nil)
	require.NoError(t, err)
	for i := range 300 {
		_, err = tx.ExecContext(ctx, `INSERT INTO logs (id, payload) VALUES (?, ?)`, i, payload)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
	_, err = raw.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `DELETE FROM logs WHERE id >= 10`)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	modeBefore, err := readSQLiteHeaderAutoVacuum(dbPath)
	require.NoError(t, err)
	assert.Equal(t, 0, modeBefore)

	// Reopening via NewSQLite sets _pragma=auto_vacuum(INCREMENTAL) in the DSN,
	// which does not rewrite an existing NONE database. reclaimSQLite must
	// detect that no pages can be reclaimed incrementally and stop immediately.
	store, err := NewSQLite(SQLiteConfig{Path: dbPath})
	require.NoError(t, err)
	db, err := sqlx.NewSQLite(store.DB())
	require.NoError(t, err)

	stats := reclaimSQLite(ctx, db, 2*time.Second, sqliteIncrementalVacuumMaxPages)
	assert.True(t, stats.LegacyNone)
	assert.Zero(t, stats.PagesReclaimed)
	assert.Positive(t, stats.FreelistRemaining)
	require.NoError(t, store.Close())

	// Running Vacuum converts the legacy database to INCREMENTAL and shrinks it.
	report, err := Vacuum(ctx, Config{
		Type:   TypeSQLite,
		SQLite: SQLiteConfig{Path: dbPath},
	}, VacuumOptions{})
	require.NoError(t, err)
	assert.Equal(t, TypeSQLite, report.Backend)
	assert.Equal(t, "vacuum", report.Mode)
	assert.Equal(t, "NONE", report.AutoVacuumBefore)
	assert.Equal(t, "INCREMENTAL", report.AutoVacuumAfter)
	assert.Less(t, report.BytesAfter, report.BytesBefore/2)

	modeAfter, err := readSQLiteHeaderAutoVacuum(dbPath)
	require.NoError(t, err)
	assert.Equal(t, sqliteAutoVacuumIncremental, modeAfter)

	// Subsequent deletes now reclaim space automatically without a full VACUUM.
	store2, err := NewSQLite(SQLiteConfig{Path: dbPath})
	require.NoError(t, err)
	defer func() { _ = store2.Close() }()
	db2, err := sqlx.NewSQLite(store2.DB())
	require.NoError(t, err)

	require.NoError(t, db2.InTx(ctx, func(q sqlx.Querier) error {
		for i := 1000; i < 1200; i++ {
			if _, err := q.Exec(ctx, `INSERT INTO logs (id, payload) VALUES (?, ?)`, i, payload); err != nil {
				return err
			}
		}
		return nil
	}))
	_, err = db2.Exec(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	peakAfterUpgrade := sqliteFileFootprint(dbPath)

	_, err = db2.Exec(ctx, `DELETE FROM logs WHERE id >= 1000`)
	require.NoError(t, err)

	stats2 := reclaimSQLite(ctx, db2, 2*time.Second, sqliteIncrementalVacuumMaxPages)
	assert.False(t, stats2.LegacyNone)
	assert.Positive(t, stats2.PagesReclaimed)
	assert.Zero(t, stats2.FreelistRemaining)
	assert.Less(t, sqliteFileFootprint(dbPath), peakAfterUpgrade/2)
}

func TestSQLiteVacuumAlreadyIncremental(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "already-inc.db")

	store, err := NewSQLite(SQLiteConfig{Path: dbPath})
	require.NoError(t, err)
	db := store.DB()
	_, err = db.ExecContext(ctx, `CREATE TABLE items (id INTEGER PRIMARY KEY, body TEXT)`)
	require.NoError(t, err)
	body := strings.Repeat("z", 8192)
	for i := range 200 {
		_, err = db.ExecContext(ctx, `INSERT INTO items (id, body) VALUES (?, ?)`, i, body)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `DELETE FROM items WHERE id >= 5`)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	report, err := Vacuum(ctx, Config{
		Type:   TypeSQLite,
		SQLite: SQLiteConfig{Path: dbPath},
	}, VacuumOptions{})
	require.NoError(t, err)
	assert.Equal(t, "incremental_vacuum", report.Mode)
	assert.Equal(t, "INCREMENTAL", report.AutoVacuumBefore)
	assert.Equal(t, "INCREMENTAL", report.AutoVacuumAfter)
	assert.Less(t, report.BytesAfter, report.BytesBefore/2)

	// --full forces a full VACUUM even when already INCREMENTAL.
	fullReport, err := Vacuum(ctx, Config{
		Type:   TypeSQLite,
		SQLite: SQLiteConfig{Path: dbPath},
	}, VacuumOptions{Full: true})
	require.NoError(t, err)
	assert.Equal(t, "vacuum", fullReport.Mode)
	assert.Equal(t, "INCREMENTAL", fullReport.AutoVacuumAfter)
}

func TestVacuumErrors(t *testing.T) {
	ctx := context.Background()

	_, err := Vacuum(ctx, Config{Type: TypeMongoDB}, VacuumOptions{})
	require.ErrorContains(t, err, "MongoDB URL is required")

	_, err = Vacuum(ctx, Config{
		Type:   TypeSQLite,
		SQLite: SQLiteConfig{Path: ":memory:"},
	}, VacuumOptions{})
	require.ErrorContains(t, err, "in-memory")

	_, err = Vacuum(ctx, Config{
		Type:   TypeSQLite,
		SQLite: SQLiteConfig{Path: filepath.Join(t.TempDir(), "does-not-exist.db")},
	}, VacuumOptions{})
	require.Error(t, err)
}

func TestSQLiteFilePath(t *testing.T) {
	tests := []struct {
		name string
		in   string
		goos string
		want string
	}{
		{name: "plain path", in: "/var/lib/gomodel/gomodel.db", goos: "linux", want: "/var/lib/gomodel/gomodel.db"},
		{name: "plain path with percent literal", in: "/tmp/100%20literal.db", goos: "linux", want: "/tmp/100%20literal.db"},
		{name: "plain path with query", in: "/tmp/gomodel.db?cache=shared", goos: "linux", want: "/tmp/gomodel.db"},
		{name: "file uri relative escaped", in: "file:my%20db.sqlite?mode=rwc", goos: "linux", want: "my db.sqlite"},
		{name: "file uri absolute escaped", in: "file:/data/my%20db.db", goos: "linux", want: "/data/my db.db"},
		{name: "file uri triple slash", in: "file:///data/my%20db.db?cache=shared", goos: "linux", want: "/data/my db.db"},
		{name: "file uri localhost authority", in: "file://localhost/data/my%20db.db", goos: "linux", want: "/data/my db.db"},
		{name: "windows drive letter triple slash", in: "file:///C:/data/my%20db.db?cache=shared", goos: "windows", want: "C:/data/my db.db"},
		{name: "windows drive letter localhost", in: "file://localhost/D:/gomodel/gomodel.db", goos: "windows", want: "D:/gomodel/gomodel.db"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sqliteFilePathForOS(tt.in, tt.goos)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestSQLiteVacuumEscapedFileURI(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	actualPath := filepath.Join(dir, "my gomodel.db")

	raw, err := sql.Open("sqlite", actualPath+"?_journal=WAL&_pragma=auto_vacuum(NONE)")
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `CREATE TABLE t (id INTEGER PRIMARY KEY, body TEXT)`)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, `INSERT INTO t (id, body) VALUES (1, ?)`, strings.Repeat("x", 4096))
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	uri := "file:" + filepath.ToSlash(filepath.Join(dir, "my%20gomodel.db")) + "?cache=shared"
	report, err := Vacuum(ctx, Config{
		Type:   TypeSQLite,
		SQLite: SQLiteConfig{Path: uri},
	}, VacuumOptions{})
	require.NoError(t, err)
	assert.Equal(t, "vacuum", report.Mode)
	assert.Equal(t, "NONE", report.AutoVacuumBefore)
	assert.Equal(t, "INCREMENTAL", report.AutoVacuumAfter)

	// Verify the original decoded file on disk was upgraded, not a literal %20 file.
	modeAfter, err := readSQLiteHeaderAutoVacuum(actualPath)
	require.NoError(t, err)
	assert.Equal(t, sqliteAutoVacuumIncremental, modeAfter)
	_, literalErr := os.Stat(filepath.Join(dir, "my%20gomodel.db"))
	require.ErrorIs(t, literalErr, os.ErrNotExist)

	// An open read transaction holding a WAL snapshot must make full VACUUM fail
	// fast upfront before rewriting the database.
	reader, err := sql.Open("sqlite", actualPath+"?_journal=WAL")
	require.NoError(t, err)
	defer func() { _ = reader.Close() }()
	tx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	var count int
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM t`).Scan(&count))
	// Write a WAL frame via a short-lived writer so the WAL is non-empty and
	// pinned by tx's snapshot.
	writer, err := sql.Open("sqlite", actualPath+"?_journal=WAL")
	require.NoError(t, err)
	_, err = writer.ExecContext(ctx, `INSERT INTO t (id, body) VALUES (2, 'wal-frame')`)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	_, busyErr := Vacuum(ctx, Config{
		Type:   TypeSQLite,
		SQLite: SQLiteConfig{Path: actualPath},
	}, VacuumOptions{Full: true})
	require.ErrorContains(t, busyErr, "stop the gateway before running a full VACUUM")
	require.NoError(t, tx.Rollback())
	require.NoError(t, reader.Close())

	// NewSQLite with a file: URI must not create a literal "./file:" directory.
	cwd := t.TempDir()
	t.Chdir(cwd)
	nestedDir := filepath.Join(dir, "nested dir")
	nestedURI := "file:" + filepath.ToSlash(filepath.Join(dir, "nested%20dir", "sub.db")) + "?mode=rwc"
	s, err := NewSQLite(SQLiteConfig{Path: nestedURI})
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, dirErr := os.Stat(nestedDir)
	require.NoError(t, dirErr)
	_, bogusErr := os.Stat(filepath.Join(cwd, "file:"))
	require.ErrorIs(t, bogusErr, os.ErrNotExist)
}

func TestEnsureMongoTimestampIndexAndCompact(t *testing.T) {
	mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
		ctx := context.Background()
		coll := db.Collection("usage")

		// Start with retention disabled (non-TTL index).
		require.NoError(t, EnsureMongoTimestampIndex(ctx, coll, 0))
		spec, found, err := findMongoTimestampIndex(ctx, coll)
		require.NoError(t, err)
		require.True(t, found)
		assert.Nil(t, spec.ExpireAfterSeconds)

		// Enable retention (non-TTL -> TTL: drops and recreates).
		require.NoError(t, EnsureMongoTimestampIndex(ctx, coll, 30))
		spec, found, err = findMongoTimestampIndex(ctx, coll)
		require.NoError(t, err)
		require.True(t, found)
		require.NotNil(t, spec.ExpireAfterSeconds)
		assert.Equal(t, int32(30*mongoSecondsPerDay), *spec.ExpireAfterSeconds)

		// Lower retention (TTL -> different TTL: updates online via collMod).
		require.NoError(t, EnsureMongoTimestampIndex(ctx, coll, 7))
		spec, found, err = findMongoTimestampIndex(ctx, coll)
		require.NoError(t, err)
		require.True(t, found)
		require.NotNil(t, spec.ExpireAfterSeconds)
		assert.Equal(t, int32(7*mongoSecondsPerDay), *spec.ExpireAfterSeconds)

		// Idempotent re-run with same retention.
		require.NoError(t, EnsureMongoTimestampIndex(ctx, coll, 7))

		// Disable retention (TTL -> non-TTL: drops and recreates without TTL).
		require.NoError(t, EnsureMongoTimestampIndex(ctx, coll, 0))
		spec, found, err = findMongoTimestampIndex(ctx, coll)
		require.NoError(t, err)
		require.True(t, found)
		assert.Nil(t, spec.ExpireAfterSeconds)

		// Insert a document and verify compact runs cleanly on existing collections.
		_, err = coll.InsertOne(ctx, bson.M{"_id": "row-1", "timestamp": time.Now().UTC()})
		require.NoError(t, err)
		report, err := vacuumMongoDatabase(ctx, db, VacuumOptions{Force: true})
		require.NoError(t, err)
		assert.Equal(t, TypeMongoDB, report.Backend)
		assert.Equal(t, "compact", report.Mode)
		require.Len(t, report.Tables, 1)
		assert.Equal(t, "usage", report.Tables[0].Table)

		// Operator-assigned custom index name is preserved across retention toggles.
		require.NoError(t, coll.Indexes().DropOne(ctx, spec.Name))
		_, err = coll.Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.D{{Key: "timestamp", Value: -1}},
			Options: options.Index().SetName("custom_operator_ts_idx"),
		})
		require.NoError(t, err)
		require.NoError(t, EnsureMongoTimestampIndex(ctx, coll, 14))
		spec, found, err = findMongoTimestampIndex(ctx, coll)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "custom_operator_ts_idx", spec.Name)
		require.NotNil(t, spec.ExpireAfterSeconds)
		assert.Equal(t, int32(14*mongoSecondsPerDay), *spec.ExpireAfterSeconds)

		// Operator-customized partial TTL index is never overwritten by collMod or dropped on toggle.
		require.NoError(t, coll.Indexes().DropOne(ctx, spec.Name))
		customTTL := int32(3 * mongoSecondsPerDay)
		_, err = coll.Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys: bson.D{{Key: "timestamp", Value: -1}},
			Options: options.Index().
				SetName("partial_ts_ttl").
				SetExpireAfterSeconds(customTTL).
				SetPartialFilterExpression(bson.D{{Key: "ephemeral", Value: true}}),
		})
		require.NoError(t, err)
		require.NoError(t, EnsureMongoTimestampIndex(ctx, coll, 30))
		spec, found, err = findMongoTimestampIndex(ctx, coll)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "partial_ts_ttl", spec.Name)
		require.NotNil(t, spec.ExpireAfterSeconds)
		assert.Equal(t, customTTL, *spec.ExpireAfterSeconds)

		require.NoError(t, EnsureMongoTimestampIndex(ctx, coll, 0))
		spec, found, err = findMongoTimestampIndex(ctx, coll)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "partial_ts_ttl", spec.Name)
		require.NotNil(t, spec.ExpireAfterSeconds)
		assert.Equal(t, customTTL, *spec.ExpireAfterSeconds)
	})
}

func TestMongoIndexSpecHasCustomOptions(t *testing.T) {
	mustDecode := func(doc bson.D) mongoIndexSpec {
		spec, err := decodeMongoIndexSpec(doc)
		require.NoError(t, err)
		return spec
	}
	assert.False(t, mustDecode(bson.D{
		{Key: "v", Value: 2},
		{Key: "key", Value: bson.D{{Key: "timestamp", Value: -1}}},
		{Key: "name", Value: "timestamp_-1"},
		{Key: "ns", Value: "gomodel.usage"},
		{Key: "expireAfterSeconds", Value: int32(86400)},
	}).hasCustomOptions())
	assert.False(t, mustDecode(bson.D{
		{Key: "v", Value: 2},
		{Key: "key", Value: bson.D{{Key: "timestamp", Value: -1}}},
		{Key: "name", Value: "operator_custom_timestamp_idx"},
	}).hasCustomOptions())
	assert.True(t, mustDecode(bson.D{{Key: "partialFilterExpression", Value: bson.D{{Key: "kind", Value: "temp"}}}}).hasCustomOptions())
	assert.True(t, mustDecode(bson.D{{Key: "collation", Value: bson.D{{Key: "locale", Value: "en"}}}}).hasCustomOptions())
	assert.True(t, mustDecode(bson.D{{Key: "storageEngine", Value: bson.D{{Key: "wiredTiger", Value: bson.D{{Key: "configString", Value: "block_compressor=zstd"}}}}}}).hasCustomOptions())
	assert.True(t, mustDecode(bson.D{{Key: "unique", Value: true}}).hasCustomOptions())
	assert.True(t, mustDecode(bson.D{{Key: "sparse", Value: true}}).hasCustomOptions())
	assert.True(t, mustDecode(bson.D{{Key: "hidden", Value: true}}).hasCustomOptions())
	assert.True(t, mustDecode(bson.D{{Key: "wildcardProjection", Value: bson.D{{Key: "a", Value: 1}}}}).hasCustomOptions())
}

func TestResolveMongoCompactFootprint(t *testing.T) {
	tests := []struct {
		name          string
		before        int64
		beforeOK      bool
		after         int64
		afterOK       bool
		bytesFreed    int64
		wantBefore    int64
		wantAfter     int64
		wantReclaimed int64
		wantOK        bool
	}{
		{name: "both available", before: 1000, beforeOK: true, after: 400, afterOK: true, bytesFreed: 600, wantBefore: 1000, wantAfter: 400, wantReclaimed: 600, wantOK: true},
		{name: "both available prefers measured delta over larger bytesFreed", before: 1000, beforeOK: true, after: 700, afterOK: true, bytesFreed: 600, wantBefore: 1000, wantAfter: 700, wantReclaimed: 300, wantOK: true},
		{name: "before unavailable after available", before: 0, beforeOK: false, after: 400, afterOK: true, bytesFreed: 600, wantBefore: 1000, wantAfter: 400, wantReclaimed: 600, wantOK: true},
		{name: "before available after unavailable", before: 1000, beforeOK: true, after: 0, afterOK: false, bytesFreed: 600, wantBefore: 1000, wantAfter: 400, wantReclaimed: 600, wantOK: true},
		{name: "both unavailable marks footprint unavailable", before: 0, beforeOK: false, after: 0, afterOK: false, bytesFreed: 600, wantBefore: 0, wantAfter: 0, wantReclaimed: 600, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotBefore, gotAfter, gotReclaimed, gotOK := resolveMongoCompactFootprint(tt.before, tt.beforeOK, tt.after, tt.afterOK, tt.bytesFreed)
			assert.Equal(t, tt.wantBefore, gotBefore)
			assert.Equal(t, tt.wantAfter, gotAfter)
			assert.Equal(t, tt.wantReclaimed, gotReclaimed)
			assert.Equal(t, tt.wantOK, gotOK)
		})
	}
}

func TestHasRelOption(t *testing.T) {
	tests := []struct {
		name    string
		options string
		key     string
		want    bool
	}{
		{name: "empty", options: "", key: "autovacuum_vacuum_scale_factor", want: false},
		{name: "single match", options: "autovacuum_vacuum_scale_factor=0.05", key: "autovacuum_vacuum_scale_factor", want: true},
		{name: "multiple with spaces", options: "fillfactor=90, autovacuum_vacuum_scale_factor=0.01", key: "autovacuum_vacuum_scale_factor", want: true},
		{name: "case insensitive", options: "AutoVacuum_Vacuum_Scale_Factor=0.05", key: "autovacuum_vacuum_scale_factor", want: true},
		{name: "prefix mismatch", options: "autovacuum_vacuum_scale_factor_extra=1", key: "autovacuum_vacuum_scale_factor", want: false},
		{name: "other option only", options: "fillfactor=80", key: "autovacuum_vacuum_scale_factor", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, hasRelOption(tt.options, tt.key))
		})
	}
}

func TestPostgresAutovacuumLockAndReclaim(t *testing.T) {
	pool := sqlxtest.NewPostgresPool(t)
	if pool == nil {
		return
	}
	ctx := context.Background()
	db, err := sqlx.NewPostgreSQL(pool)
	require.NoError(t, err)

	// Create a retention-managed table with a JSONB column (guarantees a TOAST table).
	require.NoError(t, db.Schema(ctx, `
		CREATE TABLE IF NOT EXISTS usage (
			id TEXT PRIMARY KEY,
			raw_data JSONB
		)
	`))

	ConfigurePostgresAutovacuum(ctx, db, "usage")

	needsTable, needsToast, err := postgresNeedsAutovacuumTuning(ctx, db, "usage")
	require.NoError(t, err)
	assert.False(t, needsTable, "table autovacuum_vacuum_scale_factor should be configured")
	assert.False(t, needsToast, "toast autovacuum_vacuum_scale_factor should be configured")

	// Operator-customized scale factor must not be overwritten on subsequent starts.
	_, err = db.Exec(ctx, `ALTER TABLE usage SET (autovacuum_vacuum_scale_factor = 0.01)`)
	require.NoError(t, err)
	ConfigurePostgresAutovacuum(ctx, db, "usage")

	var tableOpts string
	require.NoError(t, db.QueryRow(ctx, `SELECT COALESCE(array_to_string(reloptions, ','), '') FROM pg_class WHERE oid = to_regclass('usage')`).Scan(&tableOpts))
	assert.Contains(t, tableOpts, "autovacuum_vacuum_scale_factor=0.01")

	// WithPostgresCleanupLock allows only one holder at a time.
	const testLockKey int64 = 0x676d2d7465737431
	started := make(chan struct{})
	release := make(chan struct{})
	errCh := make(chan error, 1)
	go func() {
		errCh <- WithPostgresCleanupLock(ctx, db, testLockKey, func(ctx context.Context, session sqlx.DB) error {
			close(started)
			<-release
			// ReclaimAfterDelete runs VACUUM (SKIP_LOCKED, ANALYZE) on the locked session.
			ReclaimAfterDelete(ctx, session, "usage")
			return nil
		})
	}()

	<-started
	ranSecond := false
	err = WithPostgresCleanupLock(ctx, db, testLockKey, func(context.Context, sqlx.DB) error {
		ranSecond = true
		return nil
	})
	require.NoError(t, err)
	assert.False(t, ranSecond, "second caller should skip while first holds cleanup advisory lock")

	close(release)
	require.NoError(t, <-errCh)

	// Vacuum online and full both work on existing retention tables.
	onlineReport, err := vacuumPostgreSQLPool(ctx, pool, VacuumOptions{})
	require.NoError(t, err)
	assert.Equal(t, "vacuum_analyze", onlineReport.Mode)
	require.Len(t, onlineReport.Tables, 1)
	assert.Equal(t, "usage", onlineReport.Tables[0].Table)

	fullReport, err := vacuumPostgreSQLPool(ctx, pool, VacuumOptions{Full: true})
	require.NoError(t, err)
	assert.Equal(t, "vacuum_full", fullReport.Mode)
	require.Len(t, fullReport.Tables, 1)
	assert.Equal(t, "usage", fullReport.Tables[0].Table)
}
