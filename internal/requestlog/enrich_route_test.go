package requestlog

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
)

func TestSanitizeRoutingTraceAndEnrichEntryWithRoutePlan(t *testing.T) {
	assert.Nil(t, sanitizeRoutingTrace(nil))
	assert.Nil(t, sanitizeRoutingTrace(make(chan int)))

	// Forbidden keys are stripped and long strings are truncated.
	longText := strings.Repeat("x", maxRoutingTraceStringLen+25)
	clean := sanitizeRoutingTrace(map[string]any{
		"tier":          "standard",
		"raw_body":      "secret prompt",
		"messages":      []string{"user hi"},
		"Authorization": "Bearer sk-secret",
		"api_key":       "sk-123",
		"reason":        longText,
		"candidates": []map[string]any{
			{"model": "openai/gpt-5-mini", "token": "drop-me", "score": 0.91},
		},
	})
	mapped, ok := clean.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "standard", mapped["tier"])
	assert.NotContains(t, mapped, "raw_body")
	assert.NotContains(t, mapped, "messages")
	assert.NotContains(t, mapped, "Authorization")
	assert.NotContains(t, mapped, "api_key")
	reason, _ := mapped["reason"].(string)
	assert.Len(t, reason, maxRoutingTraceStringLen+3)
	assert.True(t, strings.HasSuffix(reason, "..."))

	candidates, ok := mapped["candidates"].([]any)
	require.True(t, ok)
	require.Len(t, candidates, 1)
	cand0, _ := candidates[0].(map[string]any)
	assert.Equal(t, "openai/gpt-5-mini", cand0["model"])
	assert.NotContains(t, cand0, "token")

	// Payloads exceeding MaxRoutingTraceBytes collapse to a truncation marker.
	oversized := map[string]any{
		"items": make([]string, 600),
	}
	for i := range oversized["items"].([]string) {
		oversized["items"].([]string)[i] = strings.Repeat("a", 64)
	}
	trunc, ok := sanitizeRoutingTrace(oversized).(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, trunc["truncated"])

	// Deeply nested arrays whose raw JSON fits under MaxRoutingTraceBytes (e.g. [""])
	// but expand past MaxRoutingTraceBytes when "[TRUNCATED]" markers replace deep leaves
	// must still collapse to the truncation marker after scrubbing.
	var buildDeep func(depth int) any
	buildDeep = func(depth int) any {
		if depth == 8 {
			return make([]string, 1600)
		}
		return map[string]any{"n": buildDeep(depth + 1)}
	}
	deepExpanded, ok := sanitizeRoutingTrace(buildDeep(0)).(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, deepExpanded["truncated"])

	// EnrichEntryWithRoutePlan populates LogEntry.Data.RoutingTrace.
	c, _ := echotest.Request(t, http.MethodPost, "/v1/audio/speech", "")
	entry := &LogEntry{ID: "req-1"}
	c.Set(string(LogEntryKey), entry)

	EnrichEntryWithRoutePlan(c, &core.ResolvedRoutePlan{
		Trace: map[string]any{
			"objective": "cost",
			"prompt":    "must-not-appear",
		},
	})
	require.NotNil(t, entry.Data)
	traceMap, ok := entry.Data.RoutingTrace.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "cost", traceMap["objective"])
	assert.NotContains(t, traceMap, "prompt")
}
