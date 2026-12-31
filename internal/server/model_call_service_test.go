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

func (e staticRouteEngine) Name() string                                              { return "test-engine" }
func (e staticRouteEngine) Strategy() string                                          { return e.strategy }
func (e staticRouteEngine) ValidateConfig(_ map[string]any, _ []map[string]any) error { return nil }
func (e staticRouteEngine) Route(_ context.Context, _ ext.RouteContext) (ext.RoutePlan, bool) {
	return e.plan, true
}
func (e staticRouteEngine) OnAttemptStart(_ ext.RouteTarget)           {}
func (e staticRouteEngine) OnAttemptHeader(_ ext.AttemptHeaderOutcome) {}
func (e staticRouteEngine) OnStreamClose(_ ext.StreamCloseOutcome)     {}

type captureUsageLogger struct {
	entries []*usage.UsageEntry
}

func (l *captureUsageLogger) Config() usage.Config          { return usage.Config{Enabled: true} }
func (l *captureUsageLogger) Write(entry *usage.UsageEntry) { l.entries = append(l.entries, entry) }
func (l *captureUsageLogger) Close() error                  { return nil }

type mapPricingResolver map[string]*core.ModelPricing

func (m mapPricingResolver) ResolvePricing(model, provider string) *core.ModelPricing {
	if p, ok := m[provider+"/"+model]; ok {
		return p
	}
	return m[model]
}

type namedMapPricingResolver struct {
	prices map[string]*core.ModelPricing
	types  map[string]string
}

func (m namedMapPricingResolver) ResolvePricing(model, provider string) *core.ModelPricing {
	if p, ok := m.prices[provider+"/"+model]; ok {
		return p
	}
	return m.prices[model]
}

func (m namedMapPricingResolver) GetProviderTypeForName(name string) string {
	return m.types[name]
}

type countingRouteEngine struct {
	calls atomic.Int32
	plan  ext.RoutePlan
}

func (e *countingRouteEngine) Name() string                                              { return "counting-engine" }
func (e *countingRouteEngine) Strategy() string                                          { return "intelligent" }
func (e *countingRouteEngine) ValidateConfig(_ map[string]any, _ []map[string]any) error { return nil }
func (e *countingRouteEngine) Route(_ context.Context, _ ext.RouteContext) (ext.RoutePlan, bool) {
	e.calls.Add(1)
	return e.plan, true
}
func (e *countingRouteEngine) OnAttemptStart(_ ext.RouteTarget)           {}
func (e *countingRouteEngine) OnAttemptHeader(_ ext.AttemptHeaderOutcome) {}
func (e *countingRouteEngine) OnStreamClose(_ ext.StreamCloseOutcome)     {}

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

func TestDecisionWorkflowExecutesRouteEngineOnce(t *testing.T) {
	catalog := &aliasesTestCatalog{
		supported: map[string]bool{
			"openai/gpt-4o-mini": true,
			"openai/gpt-4o":      true,
		},
		providerTypes: map[string]string{
			"openai/gpt-4o-mini": "openai",
			"openai/gpt-4o":      "openai",
		},
		models: map[string]core.Model{
			"openai/gpt-4o-mini": {ID: "gpt-4o-mini", Object: "model"},
			"openai/gpt-4o":      {ID: "gpt-4o", Object: "model"},
		},
	}
	vmSvc, err := virtualmodels.NewService(newAliasesTestStore(), catalog, true)
	require.NoError(t, err)
	engine := &countingRouteEngine{
		plan: ext.RoutePlan{
			Primary:         "openai/gpt-4o-mini",
			Failovers:       []string{"openai/gpt-4o"},
			ResponseHeaders: map[string]string{"X-GoModel-Route-Target": "openai/gpt-4o-mini"},
		},
	}
	vmSvc.SetRouteEngines([]ext.RouteEngine{engine})
	require.NoError(t, vmSvc.Upsert(t.Context(), virtualmodels.VirtualModel{
		Source:   "auto",
		Strategy: "intelligent",
		Enabled:  true,
		Targets: []virtualmodels.Target{
			{Provider: "openai", Model: "gpt-4o-mini"},
			{Provider: "openai", Model: "gpt-4o"},
		},
	}))

	svc := &translatedInferenceService{
		provider:      &mockProvider{supportedModels: []string{"openai/gpt-4o-mini", "openai/gpt-4o", "gpt-4o-mini", "gpt-4o"}},
		modelResolver: vmSvc,
	}

	c, rec := echotest.Post(t, "/v1/decisions", `{"model":"auto"}`)
	wf, err := svc.decisionWorkflow(c, "auto")
	require.NoError(t, err)
	require.NotNil(t, wf)
	require.NotNil(t, wf.Resolution)
	assert.Equal(t, int32(1), engine.calls.Load(), "decisionWorkflow must invoke engine.Route exactly once")
	assert.Equal(t, "openai/gpt-4o-mini", wf.Resolution.ResolvedQualifiedModel())
	assert.Equal(t, "openai/gpt-4o-mini", rec.Header().Get("X-Gomodel-Route-Target"))
}

func TestRealtimeWriteUsageClaimsClassifierCostAcrossTurnsAndResolvesProviderTypes(t *testing.T) {
	usageCapture := &captureUsageLogger{}
	rtSvc := &realtimeService{
		usageLogger: usageCapture,
		pricingResolver: namedMapPricingResolver{
			prices: map[string]*core.ModelPricing{
				"openai-east/gpt-realtime-mini": {InputPerMtok: new(5.0)},
				"openai-east/gpt-realtime":      {InputPerMtok: new(20.0)},
			},
			types: map[string]string{
				"openai-east": "openai",
			},
		},
	}
	route := realtimeRoute{
		model:        "gpt-realtime-mini",
		providerType: "openai-east",
		providerName: "openai-east",
		requestID:    "rt-1",
		routePlan: &core.ResolvedRoutePlan{
			BaselineModel:     "openai-east/gpt-realtime",
			ClassifierCostUSD: 0.05,
		},
		classifierBudget: newRealtimeClassifierBudget(0.05),
	}

	// Zero-usage intermediate response.done frames must not consume the classifier charge.
	rtSvc.writeUsage(&usage.UsageEntry{
		Timestamp: time.Date(2026, 7, 1, 9, 59, 0, 0, time.UTC),
		Model:     "gpt-realtime-mini",
		Provider:  "openai",
		Endpoint:  "/v1/realtime",
	}, route)
	// Tiny first billable turn (1,000 tokens -> $0.02 baseline vs $0.005 actual = $0.015 gross savings)
	// clamps to $0.00 and carries the remaining $0.035 classifier charge into the second turn.
	smallTurnCost := 0.005
	rtSvc.writeUsage(&usage.UsageEntry{
		Timestamp:   time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC),
		Model:       "gpt-realtime-mini",
		Provider:    "openai",
		Endpoint:    "/v1/realtime",
		InputTokens: 1_000,
		TotalCost:   &smallTurnCost,
	}, route)
	turnCost := 5.0
	rtSvc.writeUsage(&usage.UsageEntry{
		Timestamp:   time.Date(2026, 7, 1, 10, 1, 0, 0, time.UTC),
		Model:       "gpt-realtime-mini",
		Provider:    "openai",
		Endpoint:    "/v1/realtime",
		InputTokens: 1_000_000,
		TotalCost:   &turnCost,
	}, route)
	rtSvc.writeUsage(&usage.UsageEntry{
		Timestamp:   time.Date(2026, 7, 1, 10, 2, 0, 0, time.UTC),
		Model:       "gpt-realtime-mini",
		Provider:    "openai",
		Endpoint:    "/v1/realtime",
		InputTokens: 1_000_000,
		TotalCost:   &turnCost,
	}, route)

	require.Len(t, usageCapture.entries, 4)
	assert.Nil(t, usageCapture.entries[0].RoutingCostSaved)
	require.NotNil(t, usageCapture.entries[1].RoutingCostSaved)
	require.NotNil(t, usageCapture.entries[2].RoutingCostSaved)
	require.NotNil(t, usageCapture.entries[3].RoutingCostSaved)
	assert.InDelta(t, 0.0, *usageCapture.entries[1].RoutingCostSaved, 1e-9)
	assert.InDelta(t, 14.965, *usageCapture.entries[2].RoutingCostSaved, 1e-9)
	assert.InDelta(t, 15.00, *usageCapture.entries[3].RoutingCostSaved, 1e-9)

	// When baseline pricing is missing at session time, the first billable row still persists
	// routing_classifier_cost in RawData so historical repricing deducts it once pricing is added.
	unpricedCapture := &captureUsageLogger{}
	unpricedSvc := &realtimeService{
		usageLogger:     unpricedCapture,
		pricingResolver: namedMapPricingResolver{},
	}
	unpricedRoute := realtimeRoute{
		model:        "gpt-realtime-mini",
		providerType: "openai",
		providerName: "openai",
		requestID:    "rt-unpriced",
		routePlan: &core.ResolvedRoutePlan{
			BaselineModel:     "openai/gpt-realtime",
			ClassifierCostUSD: 0.05,
		},
		classifierBudget: newRealtimeClassifierBudget(0.05),
	}
	unpricedSvc.writeUsage(&usage.UsageEntry{
		Timestamp:   time.Date(2026, 7, 1, 11, 0, 0, 0, time.UTC),
		Model:       "gpt-realtime-mini",
		Provider:    "openai",
		Endpoint:    "/v1/realtime",
		InputTokens: 1_000_000,
		TotalCost:   &turnCost,
	}, unpricedRoute)
	require.Len(t, unpricedCapture.entries, 1)
	assert.Nil(t, unpricedCapture.entries[0].RoutingCostSaved)
	assert.Equal(t, "openai/gpt-realtime", unpricedCapture.entries[0].RoutingBaselineModel)
	assert.Equal(t, 0.05, unpricedCapture.entries[0].RawData["routing_classifier_cost"])
}

func TestApplyRouteResponseHeadersSanitizesUnsafeHeaders(t *testing.T) {
	dst := http.Header{}
	dst.Set("Content-Type", "application/json")

	applyRouteResponseHeaders(dst, map[string]string{
		"X-GoModel-Route-Target":    "openai/gpt-4o-mini",
		"X-Injected-CRLF":           "ok\r\nSet-Cookie: pwn=1",
		"Bad Header Name":           "ignored",
		"Content-Type":              "text/html",
		"Content-Length":            "99999",
		"Transfer-Encoding":         "chunked",
		"Set-Cookie":                "session=evil",
		"Strict-Transport-Security": "max-age=0",
	})

	assert.Equal(t, "openai/gpt-4o-mini", dst.Get("X-Gomodel-Route-Target"))
	assert.Empty(t, dst.Get("X-Injected-Crlf"))
	assert.Empty(t, dst.Get("Set-Cookie"))
	assert.Empty(t, dst.Get("Content-Length"))
	assert.Empty(t, dst.Get("Transfer-Encoding"))
	assert.Empty(t, dst.Get("Strict-Transport-Security"))
	assert.Equal(t, "application/json", dst.Get("Content-Type"))
}
