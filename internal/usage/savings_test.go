package usage

import (
	"context"
	"database/sql"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/stretchr/testify/require"
)

func TestApplyRewriteSavings(t *testing.T) {
	flatPricing := &core.ModelPricing{InputPerMtok: new(2.0), OutputPerMtok: new(8.0)}

	t.Run("nil entry and non-positive savings are no-ops", func(t *testing.T) {
		ApplyRewriteSavings(nil, 100, flatPricing)

		entry := &UsageEntry{InputTokens: 500}
		ApplyRewriteSavings(entry, 0, flatPricing)
		require.Equal(t, 0, entry.RewriteTokensSaved)
		require.Nil(t, entry.RewriteCostSaved)
	})

	t.Run("nil pricing records tokens without cost", func(t *testing.T) {
		entry := &UsageEntry{InputTokens: 500}
		ApplyRewriteSavings(entry, 250, nil)
		require.Equal(t, 250, entry.RewriteTokensSaved)
		require.Nil(t, entry.RewriteCostSaved)
	})

	t.Run("flat input rate prices the removed tokens", func(t *testing.T) {
		entry := &UsageEntry{Endpoint: "/v1/chat/completions", Provider: "openai", InputTokens: 1000, OutputTokens: 100}
		ApplyRewriteSavings(entry, 500_000, flatPricing)
		require.Equal(t, 500_000, entry.RewriteTokensSaved)
		require.NotNil(t, entry.RewriteCostSaved)

		// 500k tokens at $2/Mtok = $1.00; output rate must not leak in.
		require.InDelta(t, 1.0, *entry.RewriteCostSaved, 1e-9)
	})

	t.Run("observed blended rate includes OpenAI prompt-cache reads", func(t *testing.T) {
		// 20k uncached at $3/Mtok + 80k cached at $0.30/Mtok = $0.084.
		// The 10k removed tokens inherit that observed $0.84/Mtok blend.
		inputCost := 0.084
		entry := &UsageEntry{
			Provider:    "openai",
			InputTokens: 100_000,
			InputCost:   &inputCost,
			RawData:     map[string]any{"prompt_cached_tokens": 80_000},
		}
		ApplyRewriteSavings(entry, 10_000, nil)
		require.NotNil(t, entry.RewriteCostSaved)

		require.InDelta(t, 0.0084, *entry.RewriteCostSaved, 1e-9, "observed blended input rate")
	})

	t.Run("observed blended rate includes Anthropic additive cache parts", func(t *testing.T) {
		// Anthropic input_tokens is the 20k uncached portion; cache reads and
		// writes are additive, making 110k full input parts behind $0.1215.
		inputCost := 0.1215
		entry := &UsageEntry{
			Provider:    "anthropic",
			InputTokens: 20_000,
			InputCost:   &inputCost,
			RawData: map[string]any{
				"cache_read_input_tokens":     80_000,
				"cache_creation_input_tokens": 10_000,
			},
		}
		ApplyRewriteSavings(entry, 10_000, flatPricing)
		require.NotNil(t, entry.RewriteCostSaved)

		require.InDelta(t, inputCost*10_000/110_000, *entry.RewriteCostSaved, 1e-9, "all additive input parts")
	})

	t.Run("observed rate excludes retained fixed input charges", func(t *testing.T) {
		tests := []struct {
			name      string
			provider  string
			inputCost float64
			pricing   *core.ModelPricing
			rawData   map[string]any
			want      float64
		}{
			{
				name:      "xAI image",
				provider:  "xai",
				inputCost: 0.0092,
				pricing: &core.ModelPricing{
					InputPerMtok:  new(2.0),
					InputPerImage: new(0.009),
				},
				rawData: map[string]any{"image_tokens": 1},
				want:    0.0018,
			},
			{
				name:      "audio second",
				provider:  "openai",
				inputCost: 0.0502,
				pricing: &core.ModelPricing{
					InputPerMtok:   new(2.0),
					PerSecondInput: new(0.05),
				},
				rawData: map[string]any{rawKeyAudioSeconds: 1.0},
				want:    0.0018,
			},
			{
				name:      "input characters",
				provider:  "openai",
				inputCost: 0.0502,
				pricing: &core.ModelPricing{
					InputPerMtok:      new(2.0),
					PerCharacterInput: new(0.00005),
				},
				rawData: map[string]any{rawKeyInputCharacters: 1000},
				want:    0.0018,
			},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				inputCost := test.inputCost
				entry := &UsageEntry{
					Provider:    test.provider,
					InputTokens: 100,
					InputCost:   &inputCost,
					RawData:     test.rawData,
				}
				ApplyRewriteSavings(entry, 900, test.pricing)
				require.NotNil(t, entry.RewriteCostSaved)

				require.InDelta(t, test.want, *entry.RewriteCostSaved, 1e-9, "retained fixed charge excluded")
			})
		}
	})

	t.Run("unseparated fixed charges do not use the observed shortcut", func(t *testing.T) {
		inputCost := 0.0092
		entry := &UsageEntry{
			Provider:    "xai",
			InputTokens: 100,
			InputCost:   &inputCost,
			RawData:     map[string]any{"image_tokens": 1},
		}
		ApplyRewriteSavings(entry, 900, nil)
		require.Nil(t, entry.RewriteCostSaved)
	})

	t.Run("tier crossing re-rates the whole input with a request cost present", func(t *testing.T) {
		tiered := &core.ModelPricing{
			InputPerMtok: new(10.0),
			Tiers: []core.ModelPricingTier{
				{UpToTokens: new(float64(1000)), InputPerMtok: new(1.0)},
				{UpToTokens: new(float64(1_000_000)), InputPerMtok: new(3.0)},
			},
		}
		inputCost := 0.0008
		entry := &UsageEntry{
			Endpoint:    "/v1/chat/completions",
			Provider:    "openai",
			InputTokens: 800,
			InputCost:   &inputCost,
		}
		ApplyRewriteSavings(entry, 400, tiered)
		require.NotNil(t, entry.RewriteCostSaved)

		// As forwarded: 800 tokens in the $1/Mtok tier = $0.0008.
		// As sent: 1200 tokens land in the $3/Mtok tier = $0.0036.
		require.InDelta(t, 0.0036-0.0008, *entry.RewriteCostSaved, 1e-9)
	})

	t.Run("batch endpoint uses batch input rate", func(t *testing.T) {
		pricing := &core.ModelPricing{InputPerMtok: new(2.0), BatchInputPerMtok: new(1.0)}
		entry := &UsageEntry{Endpoint: "/v1/batches", Provider: "openai", InputTokens: 0}
		ApplyRewriteSavings(entry, 1_000_000, pricing)
		require.NotNil(t, entry.RewriteCostSaved)

		require.InDelta(t, 1.0, *entry.RewriteCostSaved, 1e-9, "batch rate")
	})
}

func TestRecalculatePricingUsesObservedBlendedRateForRewriteSavings(t *testing.T) {
	update := recalculateEntryCosts(recalculationEntry{
		ID:                 "cached-savings",
		Model:              "gpt-5",
		Provider:           "openai",
		Endpoint:           "/v1/chat/completions",
		InputTokens:        100_000,
		RewriteTokensSaved: 10_000,
		RawData:            map[string]any{"prompt_cached_tokens": 80_000},
	}, staticSavingsPricingResolver{pricing: &core.ModelPricing{
		InputPerMtok:       new(3.0),
		CachedInputPerMtok: new(0.30),
	}})

	require.NotNil(t, update.RewriteCostSaved)

	// Recalculated input cost is $0.084 over 100k full input parts, so
	// 10k removed tokens inherit $0.0084 of the observed blended cost.
	require.InDelta(t, 0.0084, *update.RewriteCostSaved, 1e-9)
}

func TestSQLiteSummaryAggregatesRewriteSavings(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)

	defer db.Close()

	store, err := newSQLiteStore(db, 0)
	require.NoError(t, err)

	ctx := context.Background()
	entries := []*UsageEntry{
		{
			ID: "with-savings", RequestID: "req-1", ProviderID: "p-1",
			Timestamp: time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
			Model:     "gpt-5", Provider: "openai", Endpoint: "/v1/chat/completions",
			InputTokens: 1000, OutputTokens: 50, TotalTokens: 1050,
			RewriteTokensSaved: 400, RewriteCostSaved: new(0.0008),
		},
		{
			ID: "with-unpriced-savings", RequestID: "req-2", ProviderID: "p-2",
			Timestamp: time.Date(2026, 7, 1, 11, 0, 0, 0, time.UTC),
			Model:     "local-model", Provider: "ollama", Endpoint: "/v1/chat/completions",
			InputTokens: 500, OutputTokens: 20, TotalTokens: 520,
			RewriteTokensSaved: 100,
		},
		{
			ID: "no-savings", RequestID: "req-3", ProviderID: "p-3",
			Timestamp: time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC),
			Model:     "gpt-5", Provider: "openai", Endpoint: "/v1/chat/completions",
			InputTokens: 200, OutputTokens: 10, TotalTokens: 210,
		},
	}
	err = store.WriteBatch(ctx, entries)
	require.NoError(t, err)

	reader, err := newSQLiteReader(db)
	require.NoError(t, err)

	summary, err := reader.GetSummary(ctx, UsageQueryParams{})
	require.NoError(t, err)
	require.Equal(t, int64(500), summary.RewriteTokensSaved)
	require.NotNil(t, summary.RewriteCostSaved)

	require.InDelta(t, 0.0008, *summary.RewriteCostSaved, 1e-9)

	// A slice with no priced savings keeps the cost null rather than zero.
	unpriced, err := reader.GetSummary(ctx, UsageQueryParams{Provider: "ollama"})
	require.NoError(t, err)
	require.Equal(t, int64(100), unpriced.RewriteTokensSaved)
	require.Nil(t, unpriced.RewriteCostSaved)
}

type staticSavingsPricingResolver struct {
	pricing *core.ModelPricing
}

func (r staticSavingsPricingResolver) ResolvePricing(_, _ string) *core.ModelPricing {
	return r.pricing
}

type namedInstancePricingResolver struct {
	types   map[string]string
	pricing *core.ModelPricing
}

func (r namedInstancePricingResolver) ResolvePricing(_, _ string) *core.ModelPricing {
	return r.pricing
}

func (r namedInstancePricingResolver) GetProviderTypeForName(name string) string {
	return r.types[name]
}

func TestSQLiteRecalculatePricingRefreshesRewriteCostSaved(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)

	defer db.Close()

	store, err := newSQLiteStore(db, 0)
	require.NoError(t, err)

	ctx := context.Background()
	err = store.WriteBatch(ctx, []*UsageEntry{{
		ID: "stale-savings", RequestID: "req-1", ProviderID: "p-1",
		Timestamp: time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
		Model:     "gpt-5", Provider: "openai", Endpoint: "/v1/chat/completions",
		InputTokens: 1000, OutputTokens: 50, TotalTokens: 1050,
		RewriteTokensSaved: 500_000, RewriteCostSaved: new(123.0),
	}})
	require.NoError(t, err)

	resolver := staticSavingsPricingResolver{pricing: &core.ModelPricing{
		InputPerMtok:  new(2.0),
		OutputPerMtok: new(8.0),
	}}
	_, err = store.RecalculatePricing(ctx, RecalculatePricingParams{}, resolver)
	require.NoError(t, err)

	reader, err := newSQLiteReader(db)
	require.NoError(t, err)

	summary, err := reader.GetSummary(ctx, UsageQueryParams{})
	require.NoError(t, err)
	require.Equal(t, int64(500_000), summary.RewriteTokensSaved)
	require.NotNil(t, summary.RewriteCostSaved)

	require.InDelta(t, 1.0, *summary.RewriteCostSaved, 1e-9, "500k tokens at $2/Mtok")
}

func TestApplyRoutingSavings(t *testing.T) {
	opusPricing := &core.ModelPricing{
		InputPerMtok:       new(15.0),
		CachedInputPerMtok: new(1.5),
		OutputPerMtok:      new(75.0),
	}

	t.Run("subtracts actual and classifier cost from baseline", func(t *testing.T) {
		entry := &UsageEntry{
			Timestamp:    time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
			Model:        "gpt-5-mini",
			Provider:     "openai",
			Endpoint:     "/v1/chat/completions",
			InputTokens:  1_000_000,
			OutputTokens: 100_000,
			TotalCost:    new(0.45),
		}
		// Baseline cost = 15.0 + 7.5 = 22.5; net saved = 22.5 - 0.45 - 0.05 = 22.0
		ApplyRoutingSavings(entry, "anthropic/claude-opus-4-6", opusPricing, 0.05)
		require.Equal(t, "anthropic/claude-opus-4-6", entry.RoutingBaselineModel)
		require.NotNil(t, entry.RoutingCostSaved)
		require.InDelta(t, 22.0, *entry.RoutingCostSaved, 1e-9)
		require.Equal(t, 0.05, entry.RawData[rawKeyRoutingClassifierCost])
	})

	t.Run("cross-provider OpenAI cached tokens do not double-count against Anthropic baseline", func(t *testing.T) {
		// OpenAI includes prompt_cached_tokens (500k) inside InputTokens (1M).
		// Baseline cost must be 500k * $15 + 500k * $1.5 + 100k * $75 = $7.50 + $0.75 + $7.50 = $15.75
		entry := &UsageEntry{
			Timestamp:    time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
			Model:        "gpt-5-mini",
			Provider:     "openai",
			Endpoint:     "/v1/chat/completions",
			InputTokens:  1_000_000,
			OutputTokens: 100_000,
			RawData:      map[string]any{"prompt_cached_tokens": 500_000},
			TotalCost:    new(0.75),
		}
		ApplyRoutingSavings(entry, "anthropic/claude-opus-4-6", opusPricing, 0)
		require.NotNil(t, entry.RoutingCostSaved)
		require.InDelta(t, 15.00, *entry.RoutingCostSaved, 1e-9)
	})

	t.Run("Anthropic split stream events recompute routing savings after merge", func(t *testing.T) {
		resolver := staticTestPricingResolver{
			"anthropic/claude-haiku-4-5": {
				InputPerMtok:  new(1.0),
				OutputPerMtok: new(5.0),
			},
			"anthropic/claude-opus-4-6": opusPricing,
		}
		var written []*UsageEntry
		logger := &recordingStreamLogger{onWrite: func(e *UsageEntry) { written = append(written, e) }}
		obs := NewStreamUsageObserver(logger, "claude-haiku-4-5", "anthropic", "req-stream-1", "/v1/messages", resolver)
		obs.SetRoutingSavings("anthropic/claude-opus-4-6", 0.01)

		// Event 1: message_start with input_tokens only (1,000,000)
		obs.OnJSONEvent(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":    "msg_1",
				"model": "claude-haiku-4-5",
				"usage": map[string]any{"input_tokens": float64(1_000_000)},
			},
		})
		// Event 2: message_delta with output_tokens only (100,000)
		obs.OnJSONEvent(map[string]any{
			"type":  "message_delta",
			"usage": map[string]any{"output_tokens": float64(100_000)},
		})
		obs.OnStreamClose()

		require.Len(t, written, 1)
		// Actual = 1M * $1 + 0.1M * $5 = $1.50
		// Baseline = 1M * $15 + 0.1M * $75 = $22.50
		// Saved = $22.50 - $1.50 - $0.01 = $20.99
		require.NotNil(t, written[0].RoutingCostSaved)
		require.InDelta(t, 20.99, *written[0].RoutingCostSaved, 1e-9)
	})

	t.Run("xAI multimodal cross-provider baseline preserves InputPerImage", func(t *testing.T) {
		xaiEnterprisePricing := &core.ModelPricing{
			InputPerMtok:  new(5.0),
			OutputPerMtok: new(15.0),
			InputPerImage: new(0.02),
		}
		entry := &UsageEntry{
			Timestamp:    time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
			Model:        "grok-2-vision-mini",
			Provider:     "xai",
			Endpoint:     "/v1/chat/completions",
			InputTokens:  100_000,
			OutputTokens: 50_000,
			RawData:      map[string]any{"image_tokens": 2},
			TotalCost:    new(0.10),
		}
		ApplyRoutingSavings(entry, "xai-enterprise/grok-4", xaiEnterprisePricing, 0)
		require.NotNil(t, entry.RoutingCostSaved)
		// Baseline = 0.1M * $5 + 0.05M * $15 + 2 * $0.02 = $0.50 + $0.75 + $0.04 = $1.29
		// Saved = $1.29 - $0.10 = $1.19
		require.InDelta(t, 1.19, *entry.RoutingCostSaved, 1e-9)
	})

	t.Run("named Anthropic provider instance preserves 1h cache-write TTL surcharge and inherited stream cost clears stale savings", func(t *testing.T) {
		opus1hPricing := &core.ModelPricing{
			InputPerMtok:        new(15.0),
			CacheWritePerMtok:   new(18.75),
			CacheWrite1hPerMtok: new(30.0),
			OutputPerMtok:       new(75.0),
		}
		entry := &UsageEntry{
			Timestamp:    time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
			Model:        "claude-haiku-4-5",
			Provider:     "anthropic",
			Endpoint:     "/v1/messages",
			InputTokens:  100_000,
			OutputTokens: 0,
			RawData: map[string]any{
				"cache_creation_input_tokens":              100_000,
				"cache_creation_ephemeral_1h_input_tokens": 100_000,
			},
			TotalCost: new(0.20),
		}
		resolver := namedInstancePricingResolver{
			types:   map[string]string{"anthropic-prod": "anthropic", "openai": "azure"},
			pricing: opus1hPricing,
		}
		baselineType := ResolveRoutingBaselineProviderType(resolver, "anthropic-prod/claude-opus-4-6", "anthropic")
		require.Equal(t, "anthropic", baselineType)
		// Unqualified baseline keeps fallbackProviderType without treating it as an instance name.
		require.Equal(t, "openai", ResolveRoutingBaselineProviderType(resolver, "claude-opus-4-6", "openai"))
		// 100k 1h cache writes ($3.00 at $30/Mtok) + 100k uncached input ($1.50 at $15/Mtok) = $4.50 baseline.
		ApplyRoutingSavings(
			entry,
			"anthropic-prod/claude-opus-4-6",
			opus1hPricing,
			0,
			baselineType,
		)
		require.NotNil(t, entry.RoutingCostSaved)
		require.InDelta(t, 4.50-0.20, *entry.RoutingCostSaved, 1e-9)

		// Stream observer computes non-nil savings on the initial costed chunk, then drops stale
		// RoutingCostSaved (and marks raw_data so RecalculatePricing keeps it nil) when a later
		// delta alters tokens without repricing an inherited provider cost.
		var written []*UsageEntry
		logger := &recordingStreamLogger{onWrite: func(e *UsageEntry) { written = append(written, e) }}
		obs := NewStreamUsageObserver(logger, "custom-model", "openrouter", "req-inherited", "/v1/chat/completions", resolver)
		obs.SetRoutingSavings("anthropic/claude-opus-4-6", 0)
		obs.OnJSONEvent(map[string]any{
			"usage": map[string]any{
				"prompt_tokens":     float64(1_000_000),
				"completion_tokens": float64(10_000),
				"cost":              float64(0.01),
			},
		})
		require.NotNil(t, obs.cachedEntry)
		require.NotNil(t, obs.cachedEntry.RoutingCostSaved, "first costed chunk must establish non-nil routing savings")
		obs.OnJSONEvent(map[string]any{
			"usage": map[string]any{
				"prompt_tokens":     float64(1_000_000),
				"completion_tokens": float64(500_000),
			},
		})
		obs.OnStreamClose()
		require.Len(t, written, 1)
		require.Nil(t, written[0].RoutingCostSaved)
		require.Equal(t, true, written[0].RawData[rawKeyRoutingInheritedCost])

		recalc := recalculateEntryCosts(recalculationEntry{
			ID:                   "req-inherited",
			Model:                written[0].Model,
			Provider:             written[0].Provider,
			Endpoint:             written[0].Endpoint,
			InputTokens:          written[0].InputTokens,
			OutputTokens:         written[0].OutputTokens,
			TotalTokens:          written[0].TotalTokens,
			RoutingBaselineModel: written[0].RoutingBaselineModel,
			RawData:              written[0].RawData,
		}, resolver)
		require.Nil(t, recalc.RoutingCostSaved, "pricing recalculation must not recreate savings from inherited provider cost")

		// When a subsequent stream chunk supplies its own cost, the inherited-cost marker is cleared.
		var recovered []*UsageEntry
		obsRecovered := NewStreamUsageObserver(&recordingStreamLogger{onWrite: func(e *UsageEntry) { recovered = append(recovered, e) }}, "custom-model", "openrouter", "req-recovered", "/v1/chat/completions", resolver)
		obsRecovered.SetRoutingSavings("anthropic/claude-opus-4-6", 0)
		obsRecovered.OnJSONEvent(map[string]any{"usage": map[string]any{"prompt_tokens": float64(1_000_000), "completion_tokens": float64(10_000), "cost": float64(0.01)}})
		obsRecovered.OnJSONEvent(map[string]any{"usage": map[string]any{"prompt_tokens": float64(1_000_000), "completion_tokens": float64(500_000)}})
		obsRecovered.OnJSONEvent(map[string]any{"usage": map[string]any{"prompt_tokens": float64(1_000_000), "completion_tokens": float64(500_000), "cost": float64(0.50)}})
		obsRecovered.OnStreamClose()
		require.Len(t, recovered, 1)
		require.NotNil(t, recovered[0].RoutingCostSaved)
		require.NotContains(t, recovered[0].RawData, rawKeyRoutingInheritedCost)
	})

	t.Run("clamps negative savings to zero", func(t *testing.T) {
		entry := &UsageEntry{
			Timestamp:    time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
			Model:        "claude-opus-4-6",
			Provider:     "anthropic",
			Endpoint:     "/v1/chat/completions",
			InputTokens:  1000,
			OutputTokens: 100,
			TotalCost:    new(5.0),
		}
		ApplyRoutingSavings(entry, "anthropic/claude-opus-4-6", opusPricing, 0.01)
		require.NotNil(t, entry.RoutingCostSaved)
		require.InDelta(t, 0.0, *entry.RoutingCostSaved, 1e-9)
	})
}

type recordingStreamLogger struct {
	onWrite func(*UsageEntry)
}

func (l *recordingStreamLogger) Config() Config { return Config{Enabled: true} }
func (l *recordingStreamLogger) Write(e *UsageEntry) {
	if l.onWrite != nil {
		l.onWrite(e)
	}
}
func (l *recordingStreamLogger) Close() error { return nil }

func TestStreamOutputTokenObserver(t *testing.T) {
	require.Nil(t, NewStreamOutputTokenObserver(nil, "openai"))

	t.Run("xAI chat completions includes reasoning tokens on top of completion_tokens", func(t *testing.T) {
		var counter atomic.Int64
		obs := NewStreamOutputTokenObserver(&counter, "xai")
		require.NotNil(t, obs)
		require.True(t, obs.WantsJSONEvent([]byte(`{"usage":{"completion_tokens":20}}`)))

		obs.OnJSONEvent(map[string]any{
			"usage": map[string]any{
				"prompt_tokens":     float64(50),
				"completion_tokens": float64(20),
				"total_tokens":      float64(100),
				"completion_tokens_details": map[string]any{
					"reasoning_tokens": float64(30),
				},
			},
		})
		obs.OnStreamClose()
		require.Equal(t, int64(50), counter.Load())
	})

	t.Run("Anthropic message_start followed by message_delta and Responses completed", func(t *testing.T) {
		var counter atomic.Int64
		obs := NewStreamOutputTokenObserver(&counter, "anthropic")
		obs.OnJSONEvent(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"usage": map[string]any{"input_tokens": float64(200)},
			},
		})
		require.Zero(t, counter.Load())

		obs.OnJSONEvent(map[string]any{
			"type":  "message_delta",
			"usage": map[string]any{"output_tokens": float64(75)},
		})
		require.Equal(t, int64(75), counter.Load())

		obs.OnJSONEvent(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"usage": map[string]any{"output_tokens": float64(90)},
			},
		})
		require.Equal(t, int64(90), counter.Load())
	})
}
