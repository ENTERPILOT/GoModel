package usage

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/enterpilot/gomodel/internal/storage/mongotest"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
)

const stalePageTestCost = 99.0

// pricingResolverFunc lets a test act on each row a recalculation prices.
type pricingResolverFunc func() *core.ModelPricing

func (f pricingResolverFunc) ResolvePricing(_, _ string) *core.ModelPricing { return f() }

func pageTestEntries(n int) []*UsageEntry {
	entries := make([]*UsageEntry, 0, n)
	for i := range n {
		entries = append(entries, &UsageEntry{
			ID: fmt.Sprintf("00000000-0000-0000-0000-%012d", i), RequestID: fmt.Sprintf("req-%d", i), ProviderID: "provider",
			Timestamp: time.Date(2026, 4, 12, 10, 0, 0, 0, time.UTC),
			Model:     "gpt-4o", Provider: "openai", Endpoint: "/v1/chat/completions",
			InputTokens: 1_000_000, TotalTokens: 1_000_000, TotalCost: new(stalePageTestCost),
		})
	}
	return entries
}

// cancelAtCall returns a resolver that cancels the run while it prices row n.
func cancelAtCall(n int64, cancel context.CancelFunc) PricingResolver {
	var calls atomic.Int64
	return pricingResolverFunc(func() *core.ModelPricing {
		if calls.Add(1) == n {
			cancel()
		}
		return &core.ModelPricing{InputPerMtok: new(2.0)}
	})
}

// SQLite serves the whole gateway from one connection. A recalculation that
// kept it for the whole run made every other write wait for the last row.
func TestSQLiteRecalculatePricingLetsOtherWritesIn(t *testing.T) {
	st, err := storage.NewSQLite(storage.SQLiteConfig{Path: filepath.Join(t.TempDir(), "gomodel.db")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	db, err := sqlx.NewSQLite(st.DB())
	require.NoError(t, err)

	ctx := context.Background()
	store, err := NewSQLStore(ctx, db, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.recalculationBatchSize = 1

	const rows = 20
	require.NoError(t, store.WriteBatch(ctx, pageTestEntries(rows)))

	var priced, pricedWhenWritten atomic.Int64
	written := make(chan error, 1)
	resolver := pricingResolverFunc(func() *core.ModelPricing {
		if priced.Add(1) == 1 {
			waiting := st.DB().Stats().WaitCount
			go func() {
				err := store.WriteBatch(ctx, []*UsageEntry{{
					ID: "live", RequestID: "req-live", ProviderID: "provider", Timestamp: time.Now().UTC(),
					Model: "gpt-4o", Provider: "openai", Endpoint: "/v1/chat/completions",
				}})
				pricedWhenWritten.Store(priced.Load())
				written <- err
			}()
			// The write is queued for the connection before this page commits.
			require.Eventually(t, func() bool { return st.DB().Stats().WaitCount > waiting }, 5*time.Second, time.Millisecond)
		}
		return &core.ModelPricing{InputPerMtok: new(2.0)}
	})

	result, err := store.RecalculatePricing(ctx, RecalculatePricingParams{}, resolver)
	require.NoError(t, err)
	require.NoError(t, <-written)
	assert.GreaterOrEqual(t, result.Recalculated, int64(rows))
	assert.Less(t, pricedWhenWritten.Load(), int64(rows), "the write waited for the whole recalculation")
}

// A run that stops halfway keeps the pages it committed, and a rerun finishes.
func TestSQLStoreRecalculatePricingKeepsCommittedPages(t *testing.T) {
	sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
		ctx := context.Background()
		store, err := NewSQLStore(ctx, db, 0)
		require.NoError(t, err)
		store.recalculationBatchSize = 2
		require.NoError(t, store.WriteBatch(ctx, pageTestEntries(5)))

		stale := func() (n int) {
			require.NoError(t, db.QueryRow(ctx, "SELECT COUNT(*) FROM usage WHERE total_cost = ?", stalePageTestCost).Scan(&n))
			return n
		}

		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		result, err := store.RecalculatePricing(runCtx, RecalculatePricingParams{}, cancelAtCall(3, cancel))
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, result, "a failed run reports no counts")
		assert.Equal(t, 3, stale(), "the first page of two rows stays recalculated")

		result, err = store.RecalculatePricing(ctx, RecalculatePricingParams{}, cancelAtCall(0, cancel))
		require.NoError(t, err)
		assert.Equal(t, int64(5), result.Recalculated)
		assert.Zero(t, stale())
	})
}

// MongoDB aborts a transaction older than 60 seconds, so a large run has to
// commit page by page to finish at all.
func TestMongoDBStoreRecalculatePricingKeepsCommittedPages(t *testing.T) {
	mongotest.Run(t, func(t *testing.T, db *mongo.Database) {
		ctx := context.Background()
		store, err := NewMongoDBStore(db, 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		const rows = defaultRecalculationBatchSize + 100
		require.NoError(t, store.WriteBatch(ctx, pageTestEntries(rows)))

		stale := func() int64 {
			n, err := db.Collection("usage").CountDocuments(ctx, bson.D{{Key: "total_cost", Value: stalePageTestCost}})
			require.NoError(t, err)
			return n
		}

		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		result, err := store.RecalculatePricing(runCtx, RecalculatePricingParams{}, cancelAtCall(defaultRecalculationBatchSize+50, cancel))
		require.Error(t, err)
		assert.Zero(t, result, "a failed run reports no counts")
		assert.Equal(t, int64(100), stale(), "the first page stays recalculated")

		result, err = store.RecalculatePricing(ctx, RecalculatePricingParams{}, cancelAtCall(0, cancel))
		require.NoError(t, err)
		assert.Equal(t, int64(rows), result.Recalculated)
		assert.Zero(t, stale())
	})
}
