package storage

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	// sqliteVacuumHeadroomMarginBytes adds a small buffer on top of estimated
	// live data when verifying free disk space before a full SQLite VACUUM.
	sqliteVacuumHeadroomMarginBytes = 16 * 1024 * 1024
)

// VacuumOptions controls how Vacuum compacts the configured storage backend.
type VacuumOptions struct {
	// Full forces a full rewrite:
	//   - SQLite: runs VACUUM even if auto_vacuum is already INCREMENTAL.
	//   - PostgreSQL: runs VACUUM (FULL, ANALYZE) (takes ACCESS EXCLUSIVE locks
	//     per table to physically return freed space to the OS).
	Full bool

	// Force skips the SQLite free-disk-space headroom check before a full
	// VACUUM, or passes force: true to MongoDB's compact command (required on
	// replica set primaries).
	Force bool
}

// TableVacuumReport records before/after storage sizes for one table or collection.
type TableVacuumReport struct {
	Table                string
	BytesBefore          int64
	BytesAfter           int64
	BytesReclaimed       int64
	FootprintUnavailable bool
	Duration             time.Duration
}

// VacuumResult summarizes what Vacuum did.
type VacuumResult struct {
	Backend              string
	Path                 string // SQLite database file path
	Mode                 string // e.g. "incremental_vacuum", "vacuum", "vacuum_analyze", "vacuum_full", "noop"
	AutoVacuumBefore     string // SQLite auto_vacuum mode before compaction
	AutoVacuumAfter      string // SQLite auto_vacuum mode after compaction
	BytesBefore          int64
	BytesAfter           int64
	BytesReclaimed       int64
	FootprintUnavailable bool
	Tables               []TableVacuumReport
	Duration             time.Duration
	Note                 string
}

// Vacuum compacts the configured storage backend and reclaims unused space.
func Vacuum(ctx context.Context, cfg Config, opts VacuumOptions) (VacuumResult, error) {
	switch cfg.Type {
	case "", TypeSQLite:
		return vacuumSQLite(ctx, cfg.SQLite, opts)
	case TypePostgreSQL:
		return vacuumPostgreSQL(ctx, cfg.PostgreSQL, opts)
	case TypeMongoDB:
		return vacuumMongoDB(ctx, cfg.MongoDB, opts)
	default:
		return VacuumResult{}, fmt.Errorf("unknown storage type: %s (valid: sqlite, postgresql, mongodb)", cfg.Type)
	}
}

func vacuumSQLite(ctx context.Context, cfg SQLiteConfig, opts VacuumOptions) (VacuumResult, error) {
	if cfg.Path == "" {
		cfg.Path = DefaultSQLitePath()
	}
	if isMemorySQLitePath(cfg.Path) {
		return VacuumResult{}, fmt.Errorf("cannot vacuum an in-memory SQLite database (%s)", cfg.Path)
	}
	filePath, err := sqliteFilePath(cfg.Path)
	if err != nil {
		return VacuumResult{}, fmt.Errorf("parse SQLite path %s: %w", cfg.Path, err)
	}
	if _, err := os.Stat(filePath); err != nil {
		return VacuumResult{}, fmt.Errorf("SQLite database %s: %w", filePath, err)
	}

	started := time.Now()
	bytesBefore := sqliteFileFootprint(filePath)
	onDiskMode, err := readSQLiteHeaderAutoVacuum(filePath)
	if err != nil {
		return VacuumResult{}, fmt.Errorf("inspect SQLite header: %w", err)
	}

	// Open without forcing auto_vacuum in the DSN so PRAGMA auto_vacuum reflects
	// the true on-disk setting until we explicitly switch it.
	sep := "?"
	if strings.Contains(cfg.Path, "?") {
		sep = "&"
	}
	dsn := fmt.Sprintf("%s%s_journal=WAL&_busy_timeout=5000&_synchronous=NORMAL&_pragma=busy_timeout(5000)&_pragma=cache_size(-8192)&_pragma=mmap_size(0)&_pragma=journal_size_limit(16777216)", cfg.Path, sep)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return VacuumResult{}, fmt.Errorf("open SQLite database: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	defer func() { _ = db.Close() }()

	var pageSize, pageCount, freelistCount int64
	if err := db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil {
		return VacuumResult{}, fmt.Errorf("read page_size: %w", err)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pageCount); err != nil {
		return VacuumResult{}, fmt.Errorf("read page_count: %w", err)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freelistCount); err != nil {
		return VacuumResult{}, fmt.Errorf("read freelist_count: %w", err)
	}

	result := VacuumResult{
		Backend:          TypeSQLite,
		Path:             filePath,
		AutoVacuumBefore: sqliteAutoVacuumName(onDiskMode),
		BytesBefore:      bytesBefore,
	}

	needFull := opts.Full || onDiskMode != sqliteAutoVacuumIncremental
	if needFull {
		var preBusy, preLog, preCheckpointed int
		if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&preBusy, &preLog, &preCheckpointed); err != nil {
			return result, fmt.Errorf("wal_checkpoint(TRUNCATE) before full VACUUM failed: %w", err)
		}
		if preBusy != 0 {
			return result, fmt.Errorf("SQLite database has active readers or writers (%d/%d WAL pages checkpointed); stop the gateway before running a full VACUUM", preCheckpointed, preLog)
		}

		livePages := max(pageCount-freelistCount, 0)
		liveBytes := livePages * pageSize
		if !opts.Force && liveBytes > 0 {
			// Full VACUUM in WAL mode writes a temporary copy of live pages and
			// copies them back through the WAL (~2x live data size).
			required := uint64(liveBytes)*2 + sqliteVacuumHeadroomMarginBytes
			avail, availErr := availableDiskBytes(filepath.Dir(filePath))
			if availErr != nil {
				return result, fmt.Errorf("check free disk space for full VACUUM: %w (re-run with --force to override)", availErr)
			}
			if avail < required {
				return result, fmt.Errorf(
					"insufficient free disk space for full VACUUM: need ~%s free (2x live data), have %s available (re-run with --force to override)",
					formatUintBytes(required),
					formatUintBytes(avail),
				)
			}
		}

		if _, err := db.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
			return result, fmt.Errorf("set auto_vacuum=INCREMENTAL: %w", err)
		}
		if _, err := db.ExecContext(ctx, "VACUUM"); err != nil {
			return result, fmt.Errorf("VACUUM failed: %w", err)
		}
		result.Mode = "vacuum"
	} else {
		if _, err := db.ExecContext(ctx, "PRAGMA incremental_vacuum"); err != nil {
			return result, fmt.Errorf("incremental_vacuum failed: %w", err)
		}
		result.Mode = "incremental_vacuum"
	}

	var busy, logPages, checkpointed int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logPages, &checkpointed); err != nil {
		return result, fmt.Errorf("wal_checkpoint(TRUNCATE) failed: %w", err)
	}
	if busy != 0 {
		return result, fmt.Errorf("wal_checkpoint(TRUNCATE) could not truncate the WAL because another connection holds an active snapshot (%d/%d pages checkpointed); stop the gateway and retry", checkpointed, logPages)
	}
	_, _ = db.ExecContext(ctx, sqliteShrinkMemory)

	var afterMode int
	if err := db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&afterMode); err == nil {
		result.AutoVacuumAfter = sqliteAutoVacuumName(afterMode)
	} else {
		result.AutoVacuumAfter = result.AutoVacuumBefore
	}
	result.BytesAfter = sqliteFileFootprint(filePath)
	result.Duration = time.Since(started)
	return result, nil
}

// sqliteFilePath extracts the underlying filesystem path from a plain SQLite
// path or a file: URI (stripping query parameters and percent-decoding URI
// paths while leaving plain filesystem paths unchanged).
func sqliteFilePath(path string) (string, error) {
	return sqliteFilePathForOS(path, runtime.GOOS)
}

func sqliteFilePathForOS(path, goos string) (string, error) {
	if len(path) < len("file:") || !strings.EqualFold(path[:len("file:")], "file:") {
		base, _, _ := strings.Cut(path, "?")
		return base, nil
	}
	rest, _, _ := strings.Cut(path[len("file:"):], "?")
	rest, _, _ = strings.Cut(rest, "#")
	// Strip optional URI authority (file://localhost/path or file:///path).
	if strings.HasPrefix(rest, "//") {
		withoutSlashes := rest[2:]
		if slash := strings.IndexByte(withoutSlashes, '/'); slash >= 0 {
			rest = withoutSlashes[slash:]
		}
	}
	decoded, err := url.PathUnescape(rest)
	if err != nil {
		return "", err
	}
	// Standard Windows file URIs encode drive letters as /C:/path; strip the
	// leading slash so os.Stat and filepath.Dir see C:/path.
	if goos == "windows" && len(decoded) >= 3 && decoded[0] == '/' &&
		((decoded[1] >= 'A' && decoded[1] <= 'Z') || (decoded[1] >= 'a' && decoded[1] <= 'z')) &&
		decoded[2] == ':' {
		decoded = decoded[1:]
	}
	return decoded, nil
}

// readSQLiteHeaderAutoVacuum inspects the 100-byte SQLite database header on
// disk to determine the true auto_vacuum mode without being masked by an
// in-memory PRAGMA setting:
//   - bytes 52..55 (largest root b-tree page): 0 => NONE
//   - bytes 64..67 (incremental vacuum flag): 0 => FULL (1), non-zero => INCREMENTAL (2)
func readSQLiteHeaderAutoVacuum(path string) (int, error) {
	f, err := os.Open(path) //nolint:gosec // operator-configured database path
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()

	var hdr [100]byte
	n, err := io.ReadFull(f, hdr[:])
	if err == io.EOF || err == io.ErrUnexpectedEOF || n < 100 {
		// Empty / newly-created file has no pages yet.
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	largestRoot := binary.BigEndian.Uint32(hdr[52:56])
	if largestRoot == 0 {
		return 0, nil // NONE
	}
	incremental := binary.BigEndian.Uint32(hdr[64:68])
	if incremental != 0 {
		return sqliteAutoVacuumIncremental, nil // INCREMENTAL
	}
	return 1, nil // FULL
}

func sqliteAutoVacuumName(mode int) string {
	switch mode {
	case 0:
		return "NONE"
	case 1:
		return "FULL"
	case sqliteAutoVacuumIncremental:
		return "INCREMENTAL"
	default:
		return fmt.Sprintf("UNKNOWN(%d)", mode)
	}
}

func sqliteFileFootprint(path string) int64 {
	var total int64
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if info, err := os.Stat(p); err == nil {
			total += info.Size()
		}
	}
	return total
}

func vacuumPostgreSQL(ctx context.Context, cfg PostgreSQLConfig, opts VacuumOptions) (VacuumResult, error) {
	store, err := NewPostgreSQL(ctx, cfg)
	if err != nil {
		return VacuumResult{}, err
	}
	defer func() { _ = store.Close() }()

	return vacuumPostgreSQLPool(ctx, store.Pool(), opts)
}

func vacuumPostgreSQLPool(ctx context.Context, pool *pgxpool.Pool, opts VacuumOptions) (VacuumResult, error) {
	started := time.Now()
	mode := "vacuum_analyze"
	stmtMap := postgresVacuumOnlineSQL
	if opts.Full {
		mode = "vacuum_full"
		stmtMap = postgresVacuumFullSQL
	}

	result := VacuumResult{
		Backend: TypePostgreSQL,
		Mode:    mode,
	}

	for _, table := range RetentionTables {
		stmt, ok := stmtMap[table]
		if !ok {
			continue
		}
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&exists); err != nil {
			return result, fmt.Errorf("check table %s: %w", table, err)
		}
		if !exists {
			continue
		}

		var before int64
		if err := pool.QueryRow(ctx, `SELECT pg_total_relation_size(to_regclass($1))`, table).Scan(&before); err != nil {
			return result, fmt.Errorf("measure table %s before vacuum: %w", table, err)
		}

		tableStart := time.Now()
		if _, err := pool.Exec(ctx, stmt); err != nil {
			return result, fmt.Errorf("vacuum table %s: %w", table, err)
		}

		var after int64
		if err := pool.QueryRow(ctx, `SELECT pg_total_relation_size(to_regclass($1))`, table).Scan(&after); err != nil {
			return result, fmt.Errorf("measure table %s after vacuum: %w", table, err)
		}

		result.Tables = append(result.Tables, TableVacuumReport{
			Table:       table,
			BytesBefore: before,
			BytesAfter:  after,
			Duration:    time.Since(tableStart),
		})
		result.BytesBefore += before
		result.BytesAfter += after
	}

	result.Duration = time.Since(started)
	return result, nil
}

// MongoRetentionCollections lists the MongoDB collections that hold
// retention-managed documents and can be compacted via `gomodel storage vacuum`.
// Includes the legacy audit_logs collection in case a deployment still writes
// to it after a refused rename.
var MongoRetentionCollections = []string{
	"request_logs",
	"audit_logs",
	"usage",
	"response_snapshots",
	"conversation_snapshots",
}

func vacuumMongoDB(ctx context.Context, cfg MongoDBConfig, opts VacuumOptions) (VacuumResult, error) {
	store, err := NewMongoDB(ctx, cfg)
	if err != nil {
		return VacuumResult{}, err
	}
	defer func() { _ = store.Close() }()

	return vacuumMongoDatabase(ctx, store.Database(), opts)
}

func vacuumMongoDatabase(ctx context.Context, db *mongo.Database, opts VacuumOptions) (VacuumResult, error) {
	started := time.Now()
	result := VacuumResult{
		Backend: TypeMongoDB,
		Mode:    "compact",
	}

	existingNames, err := db.ListCollectionNames(
		ctx,
		bson.D{{Key: "name", Value: bson.D{{Key: "$in", Value: MongoRetentionCollections}}}},
		options.ListCollections().SetAuthorizedCollections(true).SetNameOnly(true),
	)
	if err != nil {
		return result, fmt.Errorf("list MongoDB collections: %w", err)
	}

	for _, name := range MongoRetentionCollections {
		if !slices.Contains(existingNames, name) {
			continue
		}
		before, beforeOK := mongoCollectionFootprint(ctx, db.Collection(name))

		cmd := bson.D{{Key: "compact", Value: name}}
		if opts.Force {
			cmd = append(cmd, bson.E{Key: "force", Value: true})
		}

		collStart := time.Now()
		var compactResp struct {
			BytesFreed int64 `bson:"bytesFreed"`
		}
		if err := db.RunCommand(ctx, cmd).Decode(&compactResp); err != nil {
			return result, fmt.Errorf("compact collection %s: %w", name, err)
		}

		after, afterOK := mongoCollectionFootprint(ctx, db.Collection(name))
		reportedBefore, reportedAfter, reclaimed, footprintOK := resolveMongoCompactFootprint(before, beforeOK, after, afterOK, compactResp.BytesFreed)
		result.Tables = append(result.Tables, TableVacuumReport{
			Table:                name,
			BytesBefore:          reportedBefore,
			BytesAfter:           reportedAfter,
			BytesReclaimed:       reclaimed,
			FootprintUnavailable: !footprintOK,
			Duration:             time.Since(collStart),
		})
		result.BytesReclaimed += reclaimed
		if footprintOK {
			result.BytesBefore += reportedBefore
			result.BytesAfter += reportedAfter
		} else {
			result.FootprintUnavailable = true
		}
	}

	if result.FootprintUnavailable {
		result.BytesBefore = 0
		result.BytesAfter = 0
	}
	result.Duration = time.Since(started)
	return result, nil
}

// resolveMongoCompactFootprint combines $collStats storage measurements with
// the compact command's bytesFreed without conflating unavailable stats with 0.
func resolveMongoCompactFootprint(before int64, beforeOK bool, after int64, afterOK bool, bytesFreed int64) (reportedBefore, reportedAfter, reclaimed int64, footprintOK bool) {
	freed := max(bytesFreed, 0)
	switch {
	case beforeOK && afterOK:
		return before, after, max(before-after, freed), true
	case !beforeOK && afterOK:
		return after + freed, after, freed, true
	case beforeOK && !afterOK:
		afterEst := max(before-freed, 0)
		return before, afterEst, before - afterEst, true
	default:
		return 0, 0, freed, false
	}
}

// mongoCollectionFootprint returns the allocated WiredTiger storage + index
// size in bytes for coll via $collStats, and whether the measurement succeeded.
func mongoCollectionFootprint(ctx context.Context, coll *mongo.Collection) (int64, bool) {
	cursor, err := coll.Aggregate(ctx, bson.A{
		bson.D{{Key: "$collStats", Value: bson.D{{Key: "storageStats", Value: bson.D{}}}}},
	})
	if err != nil {
		return 0, false
	}
	defer func() { _ = cursor.Close(ctx) }()

	var stats []struct {
		StorageStats struct {
			StorageSize    int64 `bson:"storageSize"`
			TotalIndexSize int64 `bson:"totalIndexSize"`
		} `bson:"storageStats"`
	}
	if err := cursor.All(ctx, &stats); err != nil || len(stats) == 0 {
		return 0, false
	}
	return stats[0].StorageStats.StorageSize + stats[0].StorageStats.TotalIndexSize, true
}

func formatUintBytes(b uint64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.2f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.2f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
