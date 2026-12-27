package usage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
)

func TestBuildUsageInsert(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	inputCost := 0.1
	outputCost := 0.2
	totalCost := 0.3
	rewriteCostSaved := 0.05
	markupPercent := 20.0
	billedCost := 0.36

	query, args := buildUsageInsert(sqlx.PostgreSQL, []*UsageEntry{
		{
			ID:                     "usage-1",
			RequestID:              "req-1",
			ProviderID:             "provider-1",
			Timestamp:              now,
			Model:                  "gpt-4o-mini",
			Provider:               "openai",
			ProviderName:           "primary-openai",
			Endpoint:               "/v1/chat/completions",
			SessionID:              "session-1",
			AuthKeyID:              "key-1",
			CacheType:              CacheTypeExact,
			Labels:                 []string{"alpha", "prod"},
			InputTokens:            10,
			OutputTokens:           5,
			TotalTokens:            15,
			RewriteTokensSaved:     42,
			RewriteCostSaved:       &rewriteCostSaved,
			RawData:                map[string]any{"cached_tokens": 3},
			InputCost:              &inputCost,
			OutputCost:             &outputCost,
			TotalCost:              &totalCost,
			CostSource:             CostSourceModelPricing,
			CostsCalculationCaveat: "none",
			MarkupPercent:          &markupPercent,
			MarkupSelector:         "/",
			BilledCost:             &billedCost,
			Stamp:                  &storage.WriteStamp{WriterID: "writer-1", WrittenAt: 1_700_000_000_000_000},
		},
		{
			ID:                     "usage-2",
			RequestID:              "req-2",
			ProviderID:             "provider-2",
			Timestamp:              now.Add(time.Second),
			Model:                  "gpt-4.1",
			Provider:               "openai",
			Endpoint:               "/v1/responses",
			CacheType:              "unexpected-cache-type",
			InputTokens:            20,
			OutputTokens:           8,
			TotalTokens:            28,
			RawData:                nil,
			InputCost:              nil,
			OutputCost:             nil,
			TotalCost:              nil,
			CostsCalculationCaveat: "missing pricing for tool tokens",
			Billable:               new(false),
		},
	})

	normalized := strings.Join(strings.Fields(query), " ")
	wantQuery := "INSERT INTO usage (id, request_id, provider_id, timestamp, model, provider, provider_name, endpoint, user_path, session_id, cache_type, labels, input_tokens, output_tokens, total_tokens, rewrite_tokens_saved, rewrite_cost_saved, raw_data, input_cost, output_cost, total_cost, cost_source, costs_calculation_caveat, auth_key_id, markup_percent, markup_selector, billed_cost, billable, writer_id, written_at, routing_baseline_model, routing_cost_saved) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?), (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING"
	require.Equal(t, wantQuery, normalized)

	require.Len(t, args, 64)
	require.Equal(t, "usage-1", args[0])
	require.Equal(t, "primary-openai", args[6])
	require.Equal(t, CostSourceModelPricing, args[21])
	require.Equal(t, "key-1", args[23])
	require.Equal(t, &markupPercent, args[24])
	require.Equal(t, "/", args[25])
	require.Equal(t, &billedCost, args[26])
	require.Equal(t, true, args[27], "billable defaults to true")
	require.Equal(t, "writer-1", args[28])
	require.Equal(t, int64(1_700_000_000_000_000), args[29])
	require.Empty(t, args[30])
	require.Nil(t, args[31].(*float64), "routing_cost_saved")
	require.Equal(t, "usage-2", args[32])
	require.Equal(t, "session-1", args[9])
	require.Equal(t, CacheTypeExact, args[10])
	require.Equal(t, `["alpha","prod"]`, args[11])
	require.Equal(t, 42, args[15])
	require.Equal(t, &rewriteCostSaved, args[16])
	require.Equal(t, now, args[3])
	require.JSONEq(t, `{"cached_tokens":3}`, args[17].(string))
	require.Nil(t, args[42])
	require.Nil(t, args[43])
	require.Equal(t, 0, args[47])
	require.Nil(t, args[48].(*float64), "rewrite_cost_saved")
	require.Nil(t, args[49], "raw_data")
	require.Empty(t, args[55], "auth_key_id")
	require.Nil(t, args[56].(*float64), "markup_percent")
	require.Nil(t, args[58].(*float64), "billed_cost")
	require.Equal(t, false, args[59], "billable")
	require.Nil(t, args[60], "writer_id")
	require.Nil(t, args[61], "written_at")
	require.Empty(t, args[62])
	require.Nil(t, args[63].(*float64), "routing_cost_saved")
}

func TestBuildUsageInsertWritesSQLiteTimestampsAsRFC3339Text(t *testing.T) {
	at := time.Date(2026, 1, 16, 12, 0, 0, 123, time.FixedZone("CET", 3600))
	_, args := buildUsageInsert(sqlx.SQLite, []*UsageEntry{{ID: "usage-1", Timestamp: at}})
	require.Equal(t, "2026-01-16T11:00:00.000000123Z", args[3])
}

func TestPostgreSQLSessionUsageQueriesArePagedAndExcludeCachedCost(t *testing.T) {
	countQuery, dataQuery, args, dataArgs, limit, offset, err := usageDialectFor(sqlx.PostgreSQL).sessionUsageQueries(SessionUsageParams{
		SessionID: "scoped-session", CacheMode: CacheModeUncached,
		Limit:  25,
		Offset: 10,
	})
	require.NoError(t, err)
	require.Equal(t, 25, limit)
	require.Equal(t, 10, offset)
	require.Contains(t, countQuery, "GROUP BY session_id")
	require.NotContains(t, countQuery, "cache_type")

	for _, fragment := range []string{
		"session_id = ?",
		"COUNT(CASE WHEN (cache_type IS NULL OR cache_type = '') THEN 1 END)",
		"ORDER BY MAX(timestamp) DESC, session_id ASC, user_path ASC",
		"LIMIT ? OFFSET ?",
	} {
		require.Contains(t, dataQuery, fragment)
	}
	require.Equal(t, []any{"scoped-session"}, args)
	require.Equal(t, []any{"scoped-session", 25, 10}, dataArgs)
}

// PostgreSQL stores what it would otherwise reject, and SQLite is left alone.
// Labels that cleaning makes equal are stored once, so a label query counts
// the entry once.
func TestBuildUsageInsertCleansValuesForPostgreSQL(t *testing.T) {
	entry := &UsageEntry{
		ID:         "usage-1",
		ProviderID: "chatcmpl\x00-1",
		Model:      "gpt\x00-4o\xff",
		UserPath:   "/team\xff",
		Labels:     []string{"ab", "a\x00b", "\x00"},
		RawData:    map[string]any{"tier": "a\x00b"},
	}
	tests := []struct {
		name                                         string
		dialect                                      sqlx.Dialect
		providerID, model, userPath, labels, rawData string
	}{
		{"postgresql", sqlx.PostgreSQL, "chatcmpl-1", "gpt-4o\uFFFD", "/team\uFFFD", `["ab"]`, `{"tier":"ab"}`},
		{"sqlite", sqlx.SQLite, "chatcmpl\x00-1", "gpt\x00-4o\xff", "/team\xff", `["ab","a\u0000b","\u0000"]`, `{"tier":"a\u0000b"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, args := buildUsageInsert(tt.dialect, []*UsageEntry{entry})
			assert.Equal(t, tt.providerID, args[2], "provider_id")
			assert.Equal(t, tt.model, args[4], "model")
			assert.Equal(t, tt.userPath, args[8], "user_path")
			assert.Equal(t, tt.labels, args[11], "labels")
			assert.Equal(t, tt.rawData, args[17], "raw_data")
		})
	}
}

// usageTestID is a UUID, as PostgreSQL stores usage ids in a UUID column.
func usageTestID(n int) string {
	return fmt.Sprintf("6f1c3a52-0000-4000-8000-%012d", n)
}

func testUsageEntry(n int) *UsageEntry {
	return &UsageEntry{
		ID: usageTestID(n), RequestID: fmt.Sprintf("req-%d", n), Timestamp: time.Unix(1700000000, 0).UTC(),
		Model: "gpt-4o-mini", Provider: "openai", Endpoint: "/v1/chat/completions", TotalTokens: 1,
	}
}

func newTestSQLStore(t *testing.T, db sqlx.DB) *SQLStore {
	t.Helper()
	store, err := NewSQLStore(context.Background(), db, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func countUsageRows(t *testing.T, db sqlx.DB) int {
	t.Helper()
	var count int
	require.NoError(t, db.QueryRow(context.Background(), `SELECT COUNT(*) FROM usage`).Scan(&count))
	return count
}

// PostgreSQL rejects NUL bytes and invalid UTF-8 in text and the \u0000
// escape in JSON. A LiteLLM tag in a request body reaches the labels with a
// NUL, and none of them may cost the entry or the rest of its batch.
func TestSQLStoreWriteBatchStoresUnstorableText(t *testing.T) {
	sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
		ctx := context.Background()
		store := newTestSQLStore(t, db)
		odd := testUsageEntry(2)
		odd.Model = "gpt\x00-4o\xff"
		odd.UserPath = "/team\xff"
		odd.Labels = []string{"a\x00b"}
		odd.RawData = map[string]any{"tier": "a\x00b"}

		require.NoError(t, store.WriteBatch(ctx, []*UsageEntry{testUsageEntry(1), odd}))

		assert.Equal(t, 2, countUsageRows(t, db))
	})
}

// An entry the database still refuses fails alone: the rest of its batch is
// stored and the error names only that entry.
func TestSQLStoreWriteBatchIsolatesFailingEntries(t *testing.T) {
	// Entries sharing a request id are refused by the test's unique index; a
	// repeated usage id is a replay, which the insert skips.
	rejected := func(n int) *UsageEntry {
		entry := testUsageEntry(n)
		entry.RequestID = "req-0"
		return entry
	}
	// More entries than fit one SQLite statement, the refused one mid-batch.
	large := make([]*UsageEntry, 0, 80)
	for n := 1; n <= 80; n++ {
		large = append(large, testUsageEntry(n))
	}
	large[50] = rejected(51)

	tests := []struct {
		name       string
		entries    []*UsageEntry
		wantFailed []int
		wantStored int
	}{
		{name: "clean batch", entries: []*UsageEntry{testUsageEntry(1), testUsageEntry(2)}, wantStored: 2},
		{name: "replayed id", entries: []*UsageEntry{testUsageEntry(0), testUsageEntry(1)}, wantStored: 1},
		{
			name:       "one refused entry",
			entries:    []*UsageEntry{testUsageEntry(1), rejected(2), testUsageEntry(3)},
			wantFailed: []int{2},
			wantStored: 2,
		},
		{name: "several statements", entries: large, wantFailed: []int{51}, wantStored: 79},
		{name: "single entry", entries: []*UsageEntry{rejected(1)}, wantFailed: []int{1}},
		{name: "every entry refused", entries: []*UsageEntry{rejected(1), rejected(2)}, wantFailed: []int{1, 2}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
				ctx := context.Background()
				store := newTestSQLStore(t, db)
				_, err := db.Exec(ctx, `CREATE UNIQUE INDEX test_unique_request_id ON usage(request_id)`)
				require.NoError(t, err)
				require.NoError(t, store.WriteBatch(ctx, []*UsageEntry{testUsageEntry(0)}))

				err = store.WriteBatch(ctx, tt.entries)

				if tt.wantFailed == nil {
					require.NoError(t, err)
				} else {
					var failed *FailedEntriesError
					require.ErrorAs(t, err, &failed)
					wantIDs := make([]string, len(tt.wantFailed))
					for i, n := range tt.wantFailed {
						wantIDs[i] = usageTestID(n)
					}
					assert.Equal(t, wantIDs, failed.FailedIDs)
					require.ErrorIs(t, err, ErrPartialWrite)
				}
				assert.Equal(t, 1+tt.wantStored, countUsageRows(t, db))
			})
		})
	}
}

// When no entry can be stored the batch error is reported once, not once per
// entry.
func TestSQLStoreWriteBatchReportsOneErrorWhenNothingIsStored(t *testing.T) {
	sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
		ctx := context.Background()
		store := newTestSQLStore(t, db)
		_, err := db.Exec(ctx, `DROP TABLE usage`)
		require.NoError(t, err)

		err = store.WriteBatch(ctx, []*UsageEntry{testUsageEntry(1), testUsageEntry(2), testUsageEntry(3)})

		var failed *FailedEntriesError
		require.ErrorAs(t, err, &failed)
		assert.Equal(t, []string{usageTestID(1), usageTestID(2), usageTestID(3)}, failed.FailedIDs)
		assert.Equal(t, 1, strings.Count(err.Error(), "failed to insert"))
		assert.Contains(t, err.Error(), "failed to insert 3 usage entries")
	})
}

// Once the write is canceled nothing is retried, and every entry is named as
// not stored.
func TestSQLStoreWriteBatchNamesEveryEntryWhenCanceled(t *testing.T) {
	sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
		store := newTestSQLStore(t, db)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := store.WriteBatch(ctx, []*UsageEntry{testUsageEntry(1), testUsageEntry(2)})

		var failed *FailedEntriesError
		require.ErrorAs(t, err, &failed)
		assert.Equal(t, []string{usageTestID(1), usageTestID(2)}, failed.FailedIDs)
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, countUsageRows(t, db))
	})
}

func TestFailedEntriesErrorWithoutCauses(t *testing.T) {
	assert.Equal(t, ErrPartialWrite.Error(), (&FailedEntriesError{}).Error())
}

func TestSQLStoreCleanupBatchesAndReclaimsSQLiteSpace(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "usage-reclaim.db")

	rawStore, err := storage.NewSQLite(storage.SQLiteConfig{Path: dbPath})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawStore.Close() })

	db, err := sqlx.NewSQLite(rawStore.DB())
	require.NoError(t, err)

	store, err := NewSQLStore(ctx, db, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.retentionDays = 1

	now := time.Now().UTC()
	expiredAt := now.AddDate(0, 0, -5)
	bigPayload := map[string]any{"blob": strings.Repeat("u", 8192)}

	const expiredCount = 250
	entries := make([]*UsageEntry, 0, expiredCount+2)
	for i := 1; i <= expiredCount; i++ {
		entry := testUsageEntry(i)
		entry.Timestamp = expiredAt
		entry.RawData = bigPayload
		entries = append(entries, entry)
	}
	for i := expiredCount + 1; i <= expiredCount+2; i++ {
		entry := testUsageEntry(i)
		entry.Timestamp = now
		entries = append(entries, entry)
	}
	require.NoError(t, store.WriteBatch(ctx, entries))

	_, err = db.Exec(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	peakInfo, err := os.Stat(dbPath)
	require.NoError(t, err)
	require.Greater(t, peakInfo.Size(), int64(1024*1024))

	// Exercise multi-batch deletion explicitly with a small batch size first on
	// half the rows, then verify full cleanup + SQLite file shrinking.
	deletedBatch, err := deleteExpiredUsage(ctx, db, store.dialect, store.dialect.timeArg(now.AddDate(0, 0, -1)), 60)
	require.NoError(t, err)
	assert.Equal(t, int64(expiredCount), deletedBatch)
	assert.Equal(t, 2, countUsageRows(t, db))

	// Re-insert expired rows and run store.cleanup() end to end to verify
	// automatic space reclamation shrinks the SQLite file.
	require.NoError(t, store.WriteBatch(ctx, entries[:expiredCount]))
	_, err = db.Exec(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	require.NoError(t, err)
	peakInfo, err = os.Stat(dbPath)
	require.NoError(t, err)

	store.cleanup()

	assert.Equal(t, 2, countUsageRows(t, db))

	var freelist int64
	require.NoError(t, db.QueryRow(ctx, "PRAGMA freelist_count").Scan(&freelist))
	assert.Zero(t, freelist)

	afterInfo, err := os.Stat(dbPath)
	require.NoError(t, err)
	assert.Less(t, afterInfo.Size(), peakInfo.Size()/2, "expected usage cleanup to shrink SQLite DB file")
}
