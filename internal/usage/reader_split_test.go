package usage

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/storage/sqlx"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
)

// splitFixtureEntry is one usage row of the prompt-cache split fixture.
type splitFixtureEntry struct {
	entry *UsageEntry
	day   string
	local bool
	split [3]int64 // uncached, cached, cache write
}

// splitFixture builds rows that cover every provider field the prompt-cache
// split reads: the subset accounting of OpenAI, Gemini, and DeepSeek, the
// separate accounting of Anthropic and Bedrock, a provider that reports a
// cache write on top of the cached prompt, and a local response-cache hit.
func splitFixture() []splitFixtureEntry {
	day1 := time.Date(2026, 3, 10, 9, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 3, 11, 9, 0, 0, 0, time.UTC)

	rows := []struct {
		entry *UsageEntry
		day   time.Time
		local bool
	}{
		{entry: &UsageEntry{
			ID: "00000000-0000-4000-8000-000000000001", RequestID: "r1", Timestamp: day1, Model: "gpt-5", Provider: "openai",
			Endpoint: "/v1/chat/completions", InputTokens: 120, OutputTokens: 30, TotalTokens: 150,
			RawData: map[string]any{"prompt_cached_tokens": 80},
		}, day: day1},
		{entry: &UsageEntry{
			ID: "00000000-0000-4000-8000-000000000002", RequestID: "r2", Timestamp: day1, Model: "claude-sonnet-4-6", Provider: "anthropic",
			Endpoint: "/v1/messages", InputTokens: 50, OutputTokens: 20, TotalTokens: 70,
			RawData: map[string]any{"cache_read_input_tokens": 90, "cache_creation_input_tokens": 30},
		}, day: day1},
		{entry: &UsageEntry{
			ID: "00000000-0000-4000-8000-000000000003", RequestID: "r3", Timestamp: day1, Model: "claude-sonnet-4-6", Provider: "anthropic",
			Endpoint: "/v1/messages", InputTokens: 40, OutputTokens: 10, TotalTokens: 50,
		}, day: day1},
		{entry: &UsageEntry{
			ID: "00000000-0000-4000-8000-000000000004", RequestID: "r4", Timestamp: day1, Model: "gemini-2.5-pro", Provider: "gemini",
			Endpoint: "/v1/chat/completions", InputTokens: 200, OutputTokens: 40, TotalTokens: 240,
			RawData: map[string]any{"cached_tokens": 120},
		}, day: day1},
		{entry: &UsageEntry{
			ID: "00000000-0000-4000-8000-000000000005", RequestID: "r5", Timestamp: day1, Model: "deepseek-chat", Provider: "deepseek",
			Endpoint: "/v1/chat/completions", InputTokens: 90, OutputTokens: 20, TotalTokens: 110,
			RawData: map[string]any{"prompt_cache_hit_tokens": 45},
		}, day: day1},
		{entry: &UsageEntry{
			ID: "00000000-0000-4000-8000-000000000006", RequestID: "r6", Timestamp: day2, Model: "llama-3.3", Provider: "bedrock",
			Endpoint: "/v1/chat/completions", InputTokens: 300, OutputTokens: 60, TotalTokens: 360,
			RawData: map[string]any{"cache_read_input_tokens": 100, "cache_write_input_tokens": 25},
		}, day: day2},
		{entry: &UsageEntry{
			ID: "00000000-0000-4000-8000-000000000007", RequestID: "r7", Timestamp: day2, Model: "gpt-5", Provider: "openai",
			Endpoint: "/v1/chat/completions", InputTokens: 500, OutputTokens: 80, TotalTokens: 580,
			RawData: map[string]any{"prompt_cache_write_tokens": 150},
		}, day: day2},
		{entry: &UsageEntry{
			ID: "00000000-0000-4000-8000-000000000008", RequestID: "r8", Timestamp: day2, Model: "gpt-5", Provider: "openai",
			Endpoint: "/v1/chat/completions", InputTokens: 70, OutputTokens: 10, TotalTokens: 80,
			RawData: map[string]any{"prompt_cached_tokens": 12.7},
		}, day: day2},
		{entry: &UsageEntry{
			ID: "00000000-0000-4000-8000-000000000009", RequestID: "r9", Timestamp: day2, Model: "gpt-5", Provider: "openai",
			Endpoint: "/v1/chat/completions", InputTokens: 70, OutputTokens: 10, TotalTokens: 80,
			RawData: map[string]any{"prompt_cached_tokens": "30"},
		}, day: day2},
		{entry: &UsageEntry{
			ID: "00000000-0000-4000-8000-000000000010", RequestID: "r10", Timestamp: day2, Model: "gpt-5", Provider: "openai",
			Endpoint: "/v1/chat/completions", CacheType: CacheTypeExact, InputTokens: 999, OutputTokens: 999, TotalTokens: 1998,
			RawData: map[string]any{"prompt_cached_tokens": 500},
		}, day: day2, local: true},
	}

	fixture := make([]splitFixtureEntry, 0, len(rows))
	for _, row := range rows {
		uncached, cached, write := EntryInputSegments(UsageLogEntry{
			InputTokens: row.entry.InputTokens,
			Provider:    row.entry.Provider,
			RawData:     row.entry.RawData,
		})
		fixture = append(fixture, splitFixtureEntry{
			entry: row.entry,
			day:   row.day.Format("2006-01-02"),
			local: row.local,
			split: [3]int64{uncached, cached, write},
		})
	}
	return fixture
}

// TestUsageReaderPromptCacheSplit_MatchesGoFold checks that the summary and
// the daily series report the same prompt-cache split as folding
// EntryInputSegments over the same rows in Go.
//
// PostgreSQL computes the split in SQL and SQLite folds it in Go, so this
// holds both paths to the same numbers, including the asymmetry of the local
// response-cache rows: they count towards the summary in every cache mode,
// but never towards the daily split.
func TestUsageReaderPromptCacheSplit_MatchesGoFold(t *testing.T) {
	sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
		ctx := context.Background()
		store, err := NewSQLStore(ctx, db, 0)
		require.NoError(t, err)
		reader, err := NewSQLReader(db)
		require.NoError(t, err)

		fixture := splitFixture()
		entries := make([]*UsageEntry, 0, len(fixture))
		for _, row := range fixture {
			entries = append(entries, row.entry)
		}
		require.NoError(t, store.WriteBatch(ctx, entries))

		params := UsageQueryParams{
			StartDate: time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC),
			EndDate:   time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC),
			Interval:  "daily",
		}

		t.Run("summary", func(t *testing.T) {
			for _, mode := range []string{CacheModeUncached, CacheModeAll, CacheModeCached} {
				params.CacheMode = mode
				summary, err := reader.GetSummary(ctx, params)
				require.NoError(t, err)

				var want [3]int64
				var requests int
				for _, row := range fixture {
					if !splitRowMatchesMode(row, mode) {
						continue
					}
					requests++
					want[0] += row.split[0]
					want[1] += row.split[1]
					want[2] += row.split[2]
				}
				assert.Equal(t, requests, summary.TotalRequests, "cache mode %s", mode)
				assert.Equal(t, want[0], summary.UncachedInputTokens, "cache mode %s", mode)
				assert.Equal(t, want[1], summary.CachedInputTokens, "cache mode %s", mode)
				assert.Equal(t, want[2], summary.CacheWriteInputTokens, "cache mode %s", mode)
			}
		})

		t.Run("daily", func(t *testing.T) {
			for _, mode := range []string{CacheModeUncached, CacheModeAll, CacheModeCached} {
				params.CacheMode = mode
				daily, err := reader.GetDailyUsage(ctx, params)
				require.NoError(t, err)

				want := map[string][3]int64{}
				var requests map[string]int
				for _, row := range fixture {
					if !splitRowMatchesMode(row, mode) {
						continue
					}
					if requests == nil {
						requests = map[string]int{}
					}
					requests[row.day]++
					if row.local {
						// A local response-cache hit is not provider input.
						continue
					}
					split := want[row.day]
					split[0] += row.split[0]
					split[1] += row.split[1]
					split[2] += row.split[2]
					want[row.day] = split
				}

				for _, day := range daily {
					assert.Equal(t, requests[day.Date], day.Requests, "cache mode %s, day %s", mode, day.Date)
					assert.Equal(t, want[day.Date][0], day.UncachedInputTokens, "cache mode %s, day %s", mode, day.Date)
					assert.Equal(t, want[day.Date][1], day.CachedInputTokens, "cache mode %s, day %s", mode, day.Date)
					assert.Equal(t, want[day.Date][2], day.CacheWriteInputTokens, "cache mode %s, day %s", mode, day.Date)
				}
			}
		})
	})
}

// splitRowMatchesMode reports whether a fixture row is part of the rows a
// cache mode selects.
func splitRowMatchesMode(row splitFixtureEntry, mode string) bool {
	switch mode {
	case CacheModeAll:
		return true
	case CacheModeCached:
		return row.local
	default:
		return !row.local
	}
}
