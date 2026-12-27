package usage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/enterpilot/gomodel/internal/storage/sqlutil"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
)

const (
	usageInsertColumnCount = 32

	// Bind-parameter ceilings per statement: SQLite's default
	// SQLITE_MAX_VARIABLE_NUMBER and PostgreSQL's wire-protocol limit.
	sqliteMaxBindParameters   = 999
	postgresMaxBindParameters = 65535

	// usageCleanupBatchSize bounds each retention delete statement so large
	// backlogs commit incremental progress without stalling SQLite's single
	// connection or holding a long PostgreSQL transaction snapshot.
	usageCleanupBatchSize = 5000
	usageCleanupTimeout   = 5 * time.Minute

	// usageCleanupLockKey coordinates PostgreSQL retention sweeps across
	// replicas so only one instance deletes and vacuums at a time.
	usageCleanupLockKey int64 = 0x676d2d75732d636c
)

// SQLStore implements UsageStore and PricingRecalculator for SQLite and
// PostgreSQL.
type SQLStore struct {
	db                     sqlx.DB
	dialect                usageDialect
	retentionDays          int
	recalculationBatchSize int
	stopCleanup            chan struct{}
	cleanupCtx             context.Context
	cancelCleanup          context.CancelFunc
	closeOnce              sync.Once

	// stopIndexBuild stops the background PostgreSQL index build, if any.
	stopIndexBuild func()
}

// usageTable is the usage table as both stores have always created it. The id
// column is TEXT on SQLite and UUID on PostgreSQL; it is a format verb because
// no portable type token covers UUID.
const usageTable = `
	CREATE TABLE IF NOT EXISTS usage (
		id %s PRIMARY KEY,
		request_id TEXT NOT NULL,
		provider_id TEXT NOT NULL,
		timestamp ` + sqlx.TypeTimestamp + ` NOT NULL,
		model TEXT NOT NULL,
		provider TEXT NOT NULL,
		provider_name TEXT,
		endpoint TEXT NOT NULL,
		user_path TEXT,
		session_id TEXT,
		auth_key_id TEXT,
		cache_type TEXT,
		input_tokens INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		total_tokens INTEGER NOT NULL DEFAULT 0,
		rewrite_tokens_saved INTEGER NOT NULL DEFAULT 0,
		rewrite_cost_saved ` + sqlx.TypeFloat + `,
		raw_data ` + sqlx.TypeJSON + `
	)`

// usageMigrations add the columns introduced after the table's first release.
var usageMigrations = []string{
	"ALTER TABLE usage ADD COLUMN input_cost " + sqlx.TypeFloat,
	"ALTER TABLE usage ADD COLUMN output_cost " + sqlx.TypeFloat,
	"ALTER TABLE usage ADD COLUMN total_cost " + sqlx.TypeFloat,
	"ALTER TABLE usage ADD COLUMN cost_source TEXT DEFAULT ''",
	"ALTER TABLE usage ADD COLUMN costs_calculation_caveat TEXT DEFAULT ''",
	"ALTER TABLE usage ADD COLUMN provider_name TEXT",
	"ALTER TABLE usage ADD COLUMN user_path TEXT",
	"ALTER TABLE usage ADD COLUMN session_id TEXT",
	"ALTER TABLE usage ADD COLUMN cache_type TEXT",
	"ALTER TABLE usage ADD COLUMN labels " + sqlx.TypeJSON,
	"ALTER TABLE usage ADD COLUMN rewrite_tokens_saved INTEGER NOT NULL DEFAULT 0",
	"ALTER TABLE usage ADD COLUMN rewrite_cost_saved " + sqlx.TypeFloat,
	"ALTER TABLE usage ADD COLUMN auth_key_id TEXT",
	"ALTER TABLE usage ADD COLUMN markup_percent " + sqlx.TypeFloat,
	"ALTER TABLE usage ADD COLUMN markup_selector TEXT DEFAULT ''",
	"ALTER TABLE usage ADD COLUMN billed_cost " + sqlx.TypeFloat,
	"ALTER TABLE usage ADD COLUMN billable " + sqlx.TypeBool + " NOT NULL DEFAULT TRUE",
	"ALTER TABLE usage ADD COLUMN writer_id TEXT",
	"ALTER TABLE usage ADD COLUMN written_at " + sqlx.TypeInt64,
	"ALTER TABLE usage ADD COLUMN routing_baseline_model TEXT DEFAULT ''",
	"ALTER TABLE usage ADD COLUMN routing_cost_saved " + sqlx.TypeFloat,
}

var usageIndexes = []string{
	"CREATE INDEX IF NOT EXISTS idx_usage_timestamp ON usage(timestamp)",
	"CREATE INDEX IF NOT EXISTS idx_usage_request_id ON usage(request_id)",
	"CREATE INDEX IF NOT EXISTS idx_usage_provider_id ON usage(provider_id)",
	"CREATE INDEX IF NOT EXISTS idx_usage_model ON usage(model)",
	"CREATE INDEX IF NOT EXISTS idx_usage_provider ON usage(provider)",
	"CREATE INDEX IF NOT EXISTS idx_usage_provider_name ON usage(provider_name)",
	"CREATE INDEX IF NOT EXISTS idx_usage_user_path ON usage(user_path)",
	"CREATE INDEX IF NOT EXISTS idx_usage_session_id ON usage(session_id)",
	"CREATE INDEX IF NOT EXISTS idx_usage_user_path_normalized ON usage(COALESCE(NULLIF(TRIM(user_path), ''), '/'))",
	"CREATE INDEX IF NOT EXISTS idx_usage_cache_type ON usage(cache_type)",
}

// NewSQLStore creates the usage table and indexes if needed, and starts a
// background cleanup goroutine when retention is configured.
func NewSQLStore(ctx context.Context, db sqlx.DB, retentionDays int) (*SQLStore, error) {
	if db == nil {
		return nil, fmt.Errorf("database connection is required")
	}
	if err := ensureUsageSchema(ctx, db); err != nil {
		return nil, err
	}

	cleanupCtx, cancelCleanup := context.WithCancel(context.Background())
	store := &SQLStore{
		db:                     db,
		dialect:                usageDialectFor(db.Dialect()),
		retentionDays:          retentionDays,
		recalculationBatchSize: defaultRecalculationBatchSize,
		stopCleanup:            make(chan struct{}),
		cleanupCtx:             cleanupCtx,
		cancelCleanup:          cancelCleanup,
	}
	if retentionDays > 0 {
		go storage.RunCleanupLoop(store.stopCleanup, CleanupInterval, store.cleanup)
	}
	return store, nil
}

// ensureUsageSchema creates the usage table and brings an existing one up to
// the current columns and indexes. It is idempotent.
func ensureUsageSchema(ctx context.Context, db sqlx.DB) error {
	dialect := usageDialectFor(db.Dialect())
	if err := db.Schema(ctx, fmt.Sprintf(usageTable, dialect.idType)); err != nil {
		return fmt.Errorf("failed to create usage table: %w", err)
	}
	if err := sqlx.AddColumns(ctx, db, usageMigrations...); err != nil {
		return fmt.Errorf("failed to migrate usage table: %w", err)
	}
	for _, index := range append(append([]string(nil), usageIndexes...), dialect.indexes...) {
		if err := db.Schema(ctx, index); err != nil {
			slog.Warn("failed to create index", "error", err)
		}
	}
	storage.ConfigurePostgresAutovacuum(ctx, db, "usage")
	return nil
}

// WriteBatch inserts usage entries, skipping ids that are already stored. When
// the insert fails, the entries are retried one by one so a single unstorable
// entry does not take the rest of the batch with it; the entries that still
// fail are reported in a *FailedEntriesError.
func (s *SQLStore) WriteBatch(ctx context.Context, entries []*UsageEntry) error {
	if len(entries) == 0 {
		return nil
	}
	batchErr := s.insert(ctx, entries)
	if batchErr == nil {
		return nil
	}
	batchErr = fmt.Errorf("failed to insert %d usage entries: %w", len(entries), batchErr)
	var failed FailedEntriesError
	if len(entries) == 1 || ctx.Err() != nil {
		failed.add(entries, batchErr)
		return &failed
	}
	for i, entry := range entries {
		if ctx.Err() != nil {
			failed.add(entries[i:], errors.Join(batchErr, ctx.Err()))
			break
		}
		if err := s.insert(ctx, entries[i:i+1]); err != nil {
			failed.add(entries[i:i+1], fmt.Errorf("failed to insert usage entry %s: %w", entry.ID, err))
		}
	}
	switch len(failed.FailedIDs) {
	case 0:
		return nil
	case len(entries):
		// Nothing was stored, so the database is the problem and not an
		// entry: one error says so better than one per entry.
		failed.errs = []error{errors.Join(batchErr, ctx.Err())}
	}
	return &failed
}

// insert writes entries in as few statements as the engine's bind-parameter
// limit allows. Several statements share one transaction.
func (s *SQLStore) insert(ctx context.Context, entries []*UsageEntry) error {
	rowsPerQuery := s.dialect.maxBindParameters / usageInsertColumnCount
	if len(entries) <= rowsPerQuery {
		query, args := buildUsageInsert(s.db.Dialect(), entries)
		_, err := s.db.Exec(ctx, query, args...)
		return err
	}
	return s.db.InTx(ctx, func(q sqlx.Querier) error {
		for start := 0; start < len(entries); start += rowsPerQuery {
			end := min(start+rowsPerQuery, len(entries))
			query, args := buildUsageInsert(s.db.Dialect(), entries[start:end])
			if _, err := q.Exec(ctx, query, args...); err != nil {
				return fmt.Errorf("batch chunk [%d:%d): %w", start, end, err)
			}
		}
		return nil
	})
}

// FailedEntriesError reports the entries a batch write could not store. The
// entries it does not name were stored. It matches ErrPartialWrite.
type FailedEntriesError struct {
	FailedIDs []string
	errs      []error
}

func (e *FailedEntriesError) add(entries []*UsageEntry, err error) {
	for _, entry := range entries {
		e.FailedIDs = append(e.FailedIDs, entry.ID)
	}
	e.errs = append(e.errs, err)
}

// FailedEntryIDs names the entries that were not stored.
func (e *FailedEntriesError) FailedEntryIDs() ([]string, bool) {
	return e.FailedIDs, true
}

func (e *FailedEntriesError) Error() string {
	if len(e.errs) == 0 {
		return ErrPartialWrite.Error()
	}
	return errors.Join(e.errs...).Error()
}

func (e *FailedEntriesError) Unwrap() []error {
	return append([]error{ErrPartialWrite}, e.errs...)
}

const usageInsertPrefix = `
		INSERT INTO usage (id, request_id, provider_id, timestamp, model, provider, provider_name,
			endpoint, user_path, session_id, cache_type, labels, input_tokens, output_tokens, total_tokens,
			rewrite_tokens_saved, rewrite_cost_saved, raw_data,
			input_cost, output_cost, total_cost, cost_source, costs_calculation_caveat, auth_key_id,
			markup_percent, markup_selector, billed_cost, billable, writer_id, written_at,
			routing_baseline_model, routing_cost_saved)
		VALUES `

const usageInsertSuffix = `
		ON CONFLICT (id) DO NOTHING
	`

// usageInsertRow is one VALUES tuple of usageInsertColumnCount placeholders.
var usageInsertRow = "(" + strings.TrimSuffix(strings.Repeat("?, ", usageInsertColumnCount), ", ") + ")"

func buildUsageInsert(dialect sqlx.Dialect, entries []*UsageEntry) (string, []any) {
	var builder strings.Builder
	builder.Grow(len(usageInsertPrefix) + len(usageInsertSuffix) + len(entries)*(len(usageInsertRow)+2))
	builder.WriteString(usageInsertPrefix)
	args := make([]any, 0, len(entries)*usageInsertColumnCount)

	for i, entry := range entries {
		entry = normalizedUsageEntryForStorage(entry)
		if i > 0 {
			builder.WriteString(", ")
		}
		builder.WriteString(usageInsertRow)

		var rawData any
		if rawDataJSON := marshalRawData(entry.RawData, entry.ID); rawDataJSON != nil {
			rawData = string(rawDataJSON)
		}
		// Labels come from the caller and raw usage from the provider, as do
		// the model, the response id and the user path cleaned below. Labels
		// are cleaned one by one, so two that end up the same are stored once.
		entryLabels := entry.Labels
		if dialect == sqlx.PostgreSQL {
			rawData, entryLabels = postgresJSON(rawData), sqlutil.PostgresStrings(entryLabels)
		}
		labels := sqlutil.NullableJSONStrings(entryLabels, entry.ID)
		writerID, writtenAt := entry.Stamp.SQLValues()
		row := len(args)
		args = append(args,
			entry.ID,
			entry.RequestID,
			entry.ProviderID,
			dialect.TimestampArg(entry.Timestamp),
			entry.Model,
			entry.Provider,
			entry.ProviderName,
			entry.Endpoint,
			entry.UserPath,
			entry.SessionID,
			cacheTypeValue(entry.CacheType),
			labels,
			entry.InputTokens,
			entry.OutputTokens,
			entry.TotalTokens,
			entry.RewriteTokensSaved,
			entry.RewriteCostSaved,
			rawData,
			entry.InputCost,
			entry.OutputCost,
			entry.TotalCost,
			entry.CostSource,
			entry.CostsCalculationCaveat,
			entry.AuthKeyID,
			entry.MarkupPercent,
			entry.MarkupSelector,
			entry.BilledCost,
			entry.IsBillable(),
			writerID,
			writtenAt,
			entry.RoutingBaselineModel,
			entry.RoutingCostSaved,
		)
		if dialect == sqlx.PostgreSQL {
			sqlutil.PostgresText(args[row:])
		}
	}

	builder.WriteString(usageInsertSuffix)
	return builder.String(), args
}

// postgresJSON makes a JSON bind value, a string or nil, storable as JSONB.
func postgresJSON(value any) any {
	if doc, ok := value.(string); ok {
		return sqlutil.PostgresJSON(doc)
	}
	return value
}

// Flush is a no-op: writes are synchronous.
func (s *SQLStore) Flush(_ context.Context) error {
	return nil
}

// Close stops the cleanup goroutine. The database is owned by the storage
// layer and stays open. Safe to call multiple times.
func (s *SQLStore) Close() error {
	if s.stopIndexBuild != nil {
		s.stopIndexBuild()
	}
	s.closeOnce.Do(func() {
		if s.cancelCleanup != nil {
			s.cancelCleanup()
		}
		if s.retentionDays > 0 && s.stopCleanup != nil {
			close(s.stopCleanup)
		}
	})
	return nil
}

// cleanup deletes usage entries older than the retention period in bounded
// batches and reclaims freed space (incremental vacuum on SQLite, non-blocking
// VACUUM ANALYZE on PostgreSQL).
func (s *SQLStore) cleanup() {
	if s.retentionDays <= 0 {
		return
	}

	parentCtx := s.cleanupCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, usageCleanupTimeout)
	defer cancel()

	cutoff := s.dialect.timeArg(time.Now().AddDate(0, 0, -s.retentionDays))
	err := storage.WithPostgresCleanupLock(ctx, s.db, usageCleanupLockKey, func(ctx context.Context, db sqlx.DB) error {
		totalDeleted, err := deleteExpiredUsage(ctx, db, s.dialect, cutoff, usageCleanupBatchSize)
		if err != nil && totalDeleted == 0 {
			return err
		}
		if err != nil {
			slog.Error("usage retention cleanup stopped early", "deleted", totalDeleted, "error", err)
		}
		if totalDeleted > 0 {
			slog.Info("cleaned up old usage entries", "deleted", totalDeleted)
			storage.ReclaimAfterDelete(ctx, db, "usage")
		}
		return nil
	})
	if err != nil && parentCtx.Err() == nil {
		slog.Error("failed to cleanup old usage entries", "error", err)
	}
}

func deleteExpiredUsage(ctx context.Context, db sqlx.DB, dialect usageDialect, cutoff any, batchSize int) (int64, error) {
	var query string
	if dialect.Dialect == sqlx.PostgreSQL {
		// Match on (tableoid, ctid) rather than bare ctid so operator-partitioned
		// usage tables cannot accidentally match a fresh row in another partition.
		query = "DELETE FROM usage WHERE (tableoid, ctid)" +
			" IN (SELECT tableoid, ctid FROM usage WHERE " + dialect.timeExpr + " < ? LIMIT ?)"
	} else {
		query = "DELETE FROM usage WHERE rowid" +
			" IN (SELECT rowid FROM usage WHERE " + dialect.timeExpr + " < ? LIMIT ?)"
	}

	var totalDeleted int64
	for ctx.Err() == nil {
		deleted, err := db.Exec(ctx, query, cutoff, batchSize)
		if err != nil {
			return totalDeleted, err
		}
		totalDeleted += deleted
		if deleted < int64(batchSize) {
			return totalDeleted, nil
		}
	}
	return totalDeleted, ctx.Err()
}

// marshalRawData marshals raw_data to JSON for SQL storage.
// Returns nil if data is nil or empty, or "{}" if marshaling fails.
func marshalRawData(data map[string]any, entryID string) []byte {
	if len(data) == 0 {
		return nil
	}
	dataJSON, err := json.Marshal(data)
	if err != nil {
		slog.Warn("failed to marshal usage raw_data", "error", err, "id", entryID)
		return []byte("{}")
	}
	return dataJSON
}
