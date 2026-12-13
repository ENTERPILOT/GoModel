package app

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/usage"
)

type stubUsageLogger struct {
	written []*usage.UsageEntry
	stamped []*usage.UsageEntry
}

func (l *stubUsageLogger) Write(entry *usage.UsageEntry)        { l.written = append(l.written, entry) }
func (l *stubUsageLogger) StampBilling(entry *usage.UsageEntry) { l.stamped = append(l.stamped, entry) }
func (l *stubUsageLogger) Config() usage.Config                 { return usage.Config{Enabled: true} }
func (l *stubUsageLogger) Close() error                         { return nil }

type usageObservingRouteEngine struct {
	name     string
	strategy string
	panicOn  bool
	outcomes []ext.RouteUsageOutcome
}

func (e *usageObservingRouteEngine) Name() string     { return e.name }
func (e *usageObservingRouteEngine) Strategy() string { return e.strategy }
func (e *usageObservingRouteEngine) ValidateConfig(map[string]any, []map[string]any) error {
	return nil
}
func (e *usageObservingRouteEngine) Route(context.Context, ext.RouteContext) (ext.RoutePlan, bool) {
	return ext.RoutePlan{}, false
}
func (e *usageObservingRouteEngine) OnAttemptStart(ext.RouteTarget)           {}
func (e *usageObservingRouteEngine) OnAttemptHeader(ext.AttemptHeaderOutcome) {}
func (e *usageObservingRouteEngine) OnStreamClose(ext.StreamCloseOutcome)     {}
func (e *usageObservingRouteEngine) OnRouteUsage(outcome ext.RouteUsageOutcome) {
	if e.panicOn {
		panic("boom")
	}
	e.outcomes = append(e.outcomes, outcome)
}

func TestWrapUsageLoggerForRouteEngines(t *testing.T) {
	inner := &stubUsageLogger{}

	// Without RouteUsageObserver implementations, inner is returned unwrapped.
	unwrapped := wrapUsageLoggerForRouteEngines(inner, []ext.RouteEngine{&routeObservationEngine{}}, true)
	assert.Same(t, inner, unwrapped)

	engine := &usageObservingRouteEngine{name: "pro-intelligent", strategy: "intelligent"}
	wrapped := wrapUsageLoggerForRouteEngines(inner, []ext.RouteEngine{engine}, true)
	require.NotSame(t, inner, wrapped)

	// StampBilling forwards transparently to underlying logger.
	billEntry := &usage.UsageEntry{ID: "bill-1"}
	usage.StampBilling(wrapped, billEntry)
	require.Len(t, inner.stamped, 1)
	assert.Same(t, billEntry, inner.stamped[0])

	origin := &usage.RouteOrigin{Source: "smart-router", Strategy: "intelligent"}

	// Anthropic disjoint segments + RoutedModel preservation (upstream snapshot date vs catalog model ID).
	wrapped.Write(&usage.UsageEntry{
		Provider:     "anthropic",
		ProviderName: "anthropic-eu",
		Model:        "claude-opus-4-6-20260201",
		RoutedModel:  "claude-opus-4-6",
		RouteOrigin:  origin,
		SessionID:    "sess-42",
		Endpoint:     "/v1/messages",
		InputTokens:  200,
		OutputTokens: 50,
		RawData: map[string]any{
			"cache_read_input_tokens":     1800,
			"cache_creation_input_tokens": 400,
		},
	})
	require.Len(t, engine.outcomes, 1)
	assert.Equal(t, ext.RouteUsageOutcome{
		Provider:              "anthropic-eu",
		Model:                 "claude-opus-4-6",
		ProviderType:          "anthropic",
		Source:                "smart-router",
		SessionID:             "sess-42",
		Endpoint:              "/v1/messages",
		InputTokens:           2400,
		CachedInputTokens:     1800,
		CacheWriteInputTokens: 400,
		OutputTokens:          50,
	}, engine.outcomes[0])

	// Response-cache hits, repeated batch entries, unattributed requests, and empty usage are ignored.
	wrapped.Write(&usage.UsageEntry{
		Provider:    "openai",
		Model:       "gpt-5.4",
		RouteOrigin: origin,
		CacheType:   usage.CacheTypeExact,
		InputTokens: 500,
	})
	wrapped.Write(&usage.UsageEntry{
		Provider:    "openai",
		Model:       "gpt-5.4",
		RouteOrigin: origin,
		Repeated:    true,
		InputTokens: 500,
	})
	wrapped.Write(&usage.UsageEntry{
		Provider:    "openai",
		Model:       "gpt-5.4",
		InputTokens: 500,
	})
	wrapped.Write(&usage.UsageEntry{
		Provider:    "openai",
		Model:       "gpt-5.4",
		RouteOrigin: origin,
	})
	assert.Len(t, engine.outcomes, 1)

	// Panicking observer is isolated and still writes usage to inner logger.
	engine.panicOn = true
	prevWritten := len(inner.written)
	assert.NotPanics(t, func() {
		wrapped.Write(&usage.UsageEntry{
			Provider:     "openai",
			ProviderName: "openai",
			Model:        "gpt-5.4",
			RouteOrigin:  origin,
			InputTokens:  1200,
			OutputTokens: 30,
		})
	})
	assert.Len(t, inner.written, prevWritten+1)
}
