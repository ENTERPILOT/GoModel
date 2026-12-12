package usage

import (
	"context"
	"database/sql"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestRecalculateEntryCostsResolvesPricingByResolvedModel(t *testing.T) {
	const answered, resolved = "Qwen/Qwen4-35B-A3B-FP8", "qwen4-35b-a3b"
	resolvedPricing := &core.ModelPricing{InputPerMtok: new(2.0)}
	answeredPricing := &core.ModelPricing{InputPerMtok: new(5.0)}

	tests := []struct {
		name          string
		resolvedModel string
		hasCost       bool
		resolver      staticTestPricingResolver
		wantInputCost *float64
		wantKeep      bool
	}{
		{
			name:          "pricing keyed on the resolved model",
			resolvedModel: resolved,
			hasCost:       true,
			resolver:      staticTestPricingResolver{"vllm/" + resolved: resolvedPricing},
			wantInputCost: new(2.0),
		},
		{
			name:          "resolved model wins over the answering model",
			resolvedModel: resolved,
			resolver:      staticTestPricingResolver{"vllm/" + resolved: resolvedPricing, "vllm/" + answered: answeredPricing},
			wantInputCost: new(2.0),
		},
		{
			name:          "answering model prices a resolved model without pricing",
			resolvedModel: resolved,
			resolver:      staticTestPricingResolver{"vllm/" + answered: answeredPricing},
			wantInputCost: new(5.0),
		},
		{
			name:          "row without a resolved model is priced by the answering model",
			resolver:      staticTestPricingResolver{"vllm/" + resolved: resolvedPricing, "vllm/" + answered: answeredPricing},
			wantInputCost: new(5.0),
		},
		{
			name:     "stored cost is kept when nothing prices the row",
			hasCost:  true,
			resolver: staticTestPricingResolver{"vllm/" + resolved: resolvedPricing},
			wantKeep: true,
		},
		{
			name:     "row without cost or pricing is rewritten unpriced",
			resolver: staticTestPricingResolver{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			update := recalculateEntryCosts(recalculationEntry{
				ID:            "usage-1",
				Model:         answered,
				ResolvedModel: tt.resolvedModel,
				HasCost:       tt.hasCost,
				Provider:      "vllm",
				InputTokens:   1_000_000,
			}, tt.resolver)

			assert.Equal(t, tt.wantInputCost, update.InputCost)
			assert.Equal(t, tt.wantInputCost != nil, update.HasPricing)
			assert.Equal(t, tt.wantKeep, update.KeepStored)
		})
	}
}

// A provider that answers under another name than the one the gateway routed
// to (a vLLM model ID behind a configured alias) stores both names, so a
// pricing override keyed on the configured name still prices the row when it
// is recalculated. Rows that nothing can price keep the cost they have.
func TestSQLiteStoreRecalculatePricingUsesResolvedModel(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	defer db.Close()

	store, err := newSQLiteStore(db, 0)
	require.NoError(t, err)
	reader, err := newSQLiteReader(db)
	require.NoError(t, err)

	const answered, resolved = "Qwen/Qwen4-35B-A3B-FP8", "qwen4-35b-a3b"
	ts := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	oldCost := 9.0
	row := func(id, resolvedModel string, cost *float64) *UsageEntry {
		entry := &UsageEntry{
			ID: id, RequestID: "req-" + id, ProviderID: "chatcmpl-" + id, Timestamp: ts,
			Model: answered, ResolvedModel: resolvedModel, Provider: "vllm", Endpoint: "/v1/chat/completions",
			InputTokens: 1_000_000, TotalTokens: 1_000_000,
			InputCost: cost, TotalCost: cost,
		}
		if cost != nil {
			entry.CostSource = CostSourceModelPricing
		}
		return entry
	}
	ctx := context.Background()
	require.NoError(t, store.WriteBatch(ctx, []*UsageEntry{
		row("with-resolved", resolved, &oldCost),
		row("legacy-priced", "", &oldCost),
		row("legacy-unpriced", "", nil),
	}))

	result, err := store.RecalculatePricing(ctx, RecalculatePricingParams{}, staticTestPricingResolver{
		"vllm/" + resolved: {InputPerMtok: new(2.0)},
	})
	require.NoError(t, err)
	assert.Equal(t, RecalculatePricingResult{Status: "ok", Matched: 3, Recalculated: 2, WithPricing: 1, WithoutPricing: 2}, result)

	log, err := reader.GetUsageLog(ctx, UsageLogParams{CacheMode: CacheModeAll})
	require.NoError(t, err)
	byID := make(map[string]UsageLogEntry, len(log.Entries))
	for _, entry := range log.Entries {
		byID[entry.ID] = entry
	}
	require.Len(t, byID, 3)

	repriced := byID["with-resolved"]
	assert.Equal(t, answered, repriced.Model)
	assert.Equal(t, resolved, repriced.ResolvedModel)
	require.NotNil(t, repriced.TotalCost)
	assert.Equal(t, 2.0, *repriced.TotalCost)

	kept := byID["legacy-priced"]
	assert.Empty(t, kept.ResolvedModel)
	require.NotNil(t, kept.TotalCost)
	assert.Equal(t, oldCost, *kept.TotalCost, "a cost that nothing can reprice is kept")
	assert.Equal(t, CostSourceModelPricing, kept.CostSource)

	assert.Nil(t, byID["legacy-unpriced"].TotalCost)
}
