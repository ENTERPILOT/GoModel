package server

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/budget"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/usage"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

type modelCallRejectingBudgetChecker struct {
	err error
}

func (r modelCallRejectingBudgetChecker) Check(_ context.Context, _ budget.Subjects, _ time.Time) error {
	return r.err
}

type staticRouteEngine struct {
	strategy string
	plan     ext.RoutePlan
}

func (e staticRouteEngine) Name() string                                             { return "test-engine" }
func (e staticRouteEngine) Strategy() string                                         { return e.strategy }
func (e staticRouteEngine) ValidateConfig(_ map[string]any, _ []map[string]any) error { return nil }
func (e staticRouteEngine) Route(_ context.Context, _ ext.RouteContext) (ext.RoutePlan, bool) {
	return e.plan, true
}
func (e staticRouteEngine) OnAttemptStart(_ ext.RouteTarget)          {}
func (e staticRouteEngine) OnAttemptHeader(_ ext.AttemptHeaderOutcome) {}
func (e staticRouteEngine) OnStreamClose(_ ext.StreamCloseOutcome)     {}

type captureUsageLogger struct {
	entries []*usage.UsageEntry
}

func (l *captureUsageLogger) Config() usage.Config            { return usage.Config{Enabled: true} }
func (l *captureUsageLogger) Write(entry *usage.UsageEntry)   { l.entries = append(l.entries, entry) }
func (l *captureUsageLogger) Close() error                    { return nil }

type mapPricingResolver map[string]*core.ModelPricing

func (m mapPricingResolver) ResolvePricing(model, provider string) *core.ModelPricing {
	if p, ok := m[provider+"/"+model]; ok {
		return p
	}
	return m[model]
}

func TestModelCallServiceDefersRoutePlanUntilAfterBudgetAndAttributesRoutingSavings(t *testing.T) {
	catalog := &aliasesTestCatalog{
		supported: map[string]bool{
			"openai/tts-1":    true,
			"openai/tts-1-hd": true,
		},
		providerTypes: map[string]string{
			"openai/tts-1":    "openai",
			"openai/tts-1-hd": "openai",
		},
		models: map[string]core.Model{
			"openai/tts-1":    {ID: "tts-1", Object: "model"},
			"openai/tts-1-hd": {ID: "tts-1-hd", Object: "model"},
		},
	}
	vmSvc, err := virtualmodels.NewService(newAliasesTestStore(), catalog, true)
	require.NoError(t, err)
	vmSvc.SetRouteEngines([]ext.RouteEngine{staticRouteEngine{
		strategy: "intelligent",
		plan: ext.RoutePlan{
			Primary:           "openai/tts-1",
			Failovers:         []string{"openai/tts-1-hd"},
			BaselineModel:     "openai/tts-1-hd",
			ClassifierCostUSD: 0.001,
			ResponseHeaders:   map[string]string{"X-Gomodel-Route-Tier": "budget"},
			Trace:             map[string]any{"tier": "budget"},
		},
	}})
	require.NoError(t, vmSvc.Upsert(t.Context(), virtualmodels.VirtualModel{
		Source:   "smart-tts",
		Strategy: "intelligent",
		Enabled:  true,
		Targets: []virtualmodels.Target{
			{Provider: "openai", Model: "tts-1"},
			{Provider: "openai", Model: "tts-1-hd"},
		},
	}))

	mockProv := &mockProvider{supportedModels: []string{"tts-1", "tts-1-hd"}}

	// 1. Budget-rejected call must NOT emit extension route headers or request-log trace.
	cReject, recReject := echotest.Request(t, http.MethodPost, "/v1/audio/speech", "")
	logReject := &requestlog.LogEntry{ID: "req-reject"}
	cReject.Set(string(requestlog.LogEntryKey), logReject)

	rejectSvc := modelCallService{
		provider:      mockProv,
		modelResolver: vmSvc,
		budgetChecker: modelCallRejectingBudgetChecker{err: core.NewRateLimitError("openai", "budget exceeded")},
	}
	_, _, err = rejectSvc.prepare(cReject, "smart-tts", "")
	require.Error(t, err)
	assert.Empty(t, recReject.Header().Get("X-Gomodel-Route-Tier"))
	assert.Nil(t, logReject.Data)

	// 2. Admitted call applies headers, logs trace, and attributes routing savings in logUsage.
	cAllow, recAllow := echotest.Request(t, http.MethodPost, "/v1/audio/speech", "")
	logAllow := &requestlog.LogEntry{ID: "req-allow"}
	cAllow.Set(string(requestlog.LogEntryKey), logAllow)

	usageCapture := &captureUsageLogger{}
	pricing := mapPricingResolver{
		"openai/tts-1":    {InputPerMtok: new(15.0)},
		"openai/tts-1-hd": {InputPerMtok: new(30.0)},
	}
	allowSvc := modelCallService{
		provider:        mockProv,
		modelResolver:   vmSvc,
		usageLogger:     usageCapture,
		pricingResolver: pricing,
	}
	ctx, route, err := allowSvc.prepare(cAllow, "smart-tts", "")
	require.NoError(t, err)
	assert.Equal(t, "budget", recAllow.Header().Get("X-Gomodel-Route-Tier"))
	require.NotNil(t, logAllow.Data)
	assert.Equal(t, map[string]any{"tier": "budget"}, logAllow.Data.RoutingTrace)

	allowSvc.logUsage(ctx, route, func(p *core.ModelPricing) *usage.UsageEntry {
		require.NotNil(t, p)
		actualCost := 15.0
		return &usage.UsageEntry{
			Timestamp:   time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
			Model:       route.model,
			Provider:    route.providerType,
			Endpoint:    "/v1/audio/speech",
			InputTokens: 1_000_000,
			TotalCost:   &actualCost,
		}
	})
	require.Len(t, usageCapture.entries, 1)
	assert.Equal(t, "openai/tts-1-hd", usageCapture.entries[0].RoutingBaselineModel)
	require.NotNil(t, usageCapture.entries[0].RoutingCostSaved)
	// Baseline $30.00 - Actual $15.00 - Classifier $0.001 = $14.999
	assert.InDelta(t, 14.999, *usageCapture.entries[0].RoutingCostSaved, 1e-9)
}

func TestRealtimeWriteUsageClaimsClassifierCostOncePerSession(t *testing.T) {
	usageCapture := &captureUsageLogger{}
	rtSvc := &realtimeService{
		usageLogger: usageCapture,
		pricingResolver: mapPricingResolver{
			"openai/gpt-realtime-mini": {InputPerMtok: new(5.0)},
			"openai/gpt-realtime":      {InputPerMtok: new(20.0)},
		},
	}
	route := realtimeRoute{
		model:        "gpt-realtime-mini",
		providerType: "openai",
		providerName: "openai",
		requestID:    "rt-1",
		routePlan: &core.ResolvedRoutePlan{
			BaselineModel:     "openai/gpt-realtime",
			ClassifierCostUSD: 0.05,
		},
		classifierCostClaimed: new(atomic.Bool),
	}

	turnCost := 5.0
	// Zero-usage intermediate response.done frames must not consume the one-time classifier charge.
	rtSvc.writeUsage(&usage.UsageEntry{
		Timestamp: time.Date(2026, 7, 1, 9, 59, 0, 0, time.UTC),
		Model:     "gpt-realtime-mini",
		Provider:  "openai",
		Endpoint:  "/v1/realtime",
	}, route)
	rtSvc.writeUsage(&usage.UsageEntry{
		Timestamp:   time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
		Model:       "gpt-realtime-mini",
		Provider:    "openai",
		Endpoint:    "/v1/realtime",
		InputTokens: 1_000_000,
		TotalCost:   &turnCost,
	}, route)
	rtSvc.writeUsage(&usage.UsageEntry{
		Timestamp:   time.Date(2026, 7, 1, 10, 1, 0, 0, time.UTC),
		Model:       "gpt-realtime-mini",
		Provider:    "openai",
		Endpoint:    "/v1/realtime",
		InputTokens: 1_000_000,
		TotalCost:   &turnCost,
	}, route)

	require.Len(t, usageCapture.entries, 3)
	assert.Nil(t, usageCapture.entries[0].RoutingCostSaved)
	require.NotNil(t, usageCapture.entries[1].RoutingCostSaved)
	require.NotNil(t, usageCapture.entries[2].RoutingCostSaved)
	// First billable turn deducts ClassifierCostUSD ($20 - $5 - $0.05 = $14.95); second turn deducts $0 ($20 - $5 = $15.00).
	assert.InDelta(t, 14.95, *usageCapture.entries[1].RoutingCostSaved, 1e-9)
	assert.InDelta(t, 15.00, *usageCapture.entries[2].RoutingCostSaved, 1e-9)
}
