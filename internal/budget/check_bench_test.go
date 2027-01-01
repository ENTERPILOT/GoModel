package budget

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
	"github.com/enterpilot/gomodel/internal/usage"
	"github.com/stretchr/testify/require"
)

// BenchmarkCheck measures budget admission on SQLite with a month of usage
// behind a monthly user-path budget and a monthly provider budget: "admission"
// is the check every request runs, "status" the uncached read reporting uses.
//
//	go test -run '^$' -bench BenchmarkCheck -benchtime 3s ./internal/budget/
func BenchmarkCheck(b *testing.B) {
	for _, rows := range []int{100_000, 1_000_000} {
		b.Run(fmt.Sprintf("rows=%d", rows), func(b *testing.B) {
			ctx := context.Background()
			now := time.Date(2026, time.April, 25, 12, 0, 0, 0, time.UTC)
			service := newBenchService(b, rows, now)
			subjects := Subjects{UserPath: "/team-0/app", Provider: "openai"}

			b.Run("admission", func(b *testing.B) {
				for b.Loop() {
					if err := service.Check(ctx, subjects, now); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("status", func(b *testing.B) {
				for b.Loop() {
					if _, err := service.StatusesFor(ctx, subjects, now); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

// newBenchService returns a service on a SQLite file holding rows usage rows
// spread evenly over the month up to now, a tenth of them under /team-0 and a
// third on the openai provider.
func newBenchService(b *testing.B, rows int, now time.Time) *Service {
	b.Helper()
	ctx := context.Background()
	shared, err := storage.NewSQLite(storage.SQLiteConfig{Path: filepath.Join(b.TempDir(), "bench.db")})
	require.NoError(b, err)
	b.Cleanup(func() { _ = shared.Close() })
	db, err := sqlx.NewSQLite(shared.DB())
	require.NoError(b, err)
	usageStore, err := usage.NewSQLStore(ctx, db, 0)
	require.NoError(b, err)

	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	step := now.Sub(monthStart) / time.Duration(rows)
	providers := []string{"openai", "anthropic", "gemini"}
	const batchSize = 5000
	batch := make([]*usage.UsageEntry, 0, batchSize)
	for i := range rows {
		name := fmt.Sprintf("bench-%d", i)
		entry := usageEntryWithCost(name, fmt.Sprintf("/team-%d/app", i%10), "", monthStart.Add(time.Duration(i)*step), 0.0001)
		entry.Provider = providers[i%len(providers)]
		entry.ProviderName = entry.Provider
		batch = append(batch, entry)
		if len(batch) == batchSize || i == rows-1 {
			require.NoError(b, usageStore.WriteBatch(ctx, batch))
			batch = batch[:0]
		}
	}

	store, err := NewSQLStore(ctx, db)
	require.NoError(b, err)
	// Limits far above the seeded spend, so every check is admitted.
	err = store.UpsertBudgets(ctx, []Budget{
		{Scope: ScopeUserPath, Subject: "/team-0", PeriodSeconds: PeriodMonthlySeconds, Amount: 1_000_000},
		{Scope: ScopeProvider, Subject: "openai", PeriodSeconds: PeriodMonthlySeconds, Amount: 1_000_000},
	})
	require.NoError(b, err)
	service, err := NewService(ctx, store)
	require.NoError(b, err)
	return service
}
