package virtualmodels

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestparams"
)

type scriptedEngine struct {
	name            string
	strategy        string
	validateErr     error
	panicOnValidate bool
	primary         string
	failovers       []string
	baseline        string
	costUSD         float64
	headers         map[string]string
	trace           any
	decline         bool
	panicOnCall     bool
	mutateRawBody   bool
	lastReq         ext.RouteContext
	calls           int
}

func (e *scriptedEngine) Name() string {
	if e.name == "" {
		return "scripted-engine"
	}
	return e.name
}

func (e *scriptedEngine) Strategy() string { return e.strategy }

func (e *scriptedEngine) ValidateConfig(map[string]any, []map[string]any) error {
	if e.panicOnValidate {
		panic("validate boom")
	}
	return e.validateErr
}

func (e *scriptedEngine) Route(_ context.Context, req ext.RouteContext) (ext.RoutePlan, bool) {
	e.calls++
	e.lastReq = req
	if e.mutateRawBody && len(req.RawBody) > 0 {
		req.RawBody[0] = 'X'
	}
	if e.panicOnCall {
		panic("boom")
	}
	if e.decline {
		return ext.RoutePlan{}, false
	}
	return ext.RoutePlan{
		Primary:           e.primary,
		Failovers:         e.failovers,
		BaselineModel:     e.baseline,
		ClassifierCostUSD: e.costUSD,
		ResponseHeaders:   e.headers,
		Trace:             e.trace,
	}, true
}

func (e *scriptedEngine) OnAttemptStart(ext.RouteTarget)          {}
func (e *scriptedEngine) OnAttemptHeader(ext.AttemptHeaderOutcome) {}
func (e *scriptedEngine) OnStreamClose(ext.StreamCloseOutcome)    {}

func TestRouteEngineResolutionAndFailoverPlan(t *testing.T) {
	t.Parallel()

	ctxWindow := 128000
	elo := 1350.0
	inPrice := 0.25
	cachedPrice := 0.05
	outPrice := 2.0

	catalog := fakeCatalog{
		providers: []string{"groq", "openai", "anthropic"},
		supported: map[string]core.Model{
		"groq/llama": {
			ID: "llama",
			Metadata: &core.ModelMetadata{
				ContextWindow: &ctxWindow,
				Capabilities:  map[string]bool{"tools": true},
				Pricing:       &core.ModelPricing{InputPerMtok: &inPrice, CachedInputPerMtok: &cachedPrice, OutputPerMtok: &outPrice},
				Rankings:      map[string]core.ModelRanking{"arena": {Elo: &elo}},
			},
		},
		"openai/gpt-5": {
			ID: "gpt-5",
			Metadata: &core.ModelMetadata{
				Capabilities: map[string]bool{"vision": true, "tools": true},
			},
		},
		"anthropic/claude-opus": {
			ID: "claude-opus",
		},
	}}

	svc, err := NewService(newSQLVMStore(t), catalog, true)
	require.NoError(t, err)

	engine := &scriptedEngine{
		strategy:      "intelligent",
		primary:       "openai/gpt-5",
		failovers:     []string{"anthropic/claude-opus", "groq/llama"},
		baseline:      "anthropic/claude-opus",
		costUSD:       0.0002,
		headers:       map[string]string{"X-GoModel-Route-Tier": "standard"},
		trace:         map[string]any{"stage": "heuristic"},
		mutateRawBody: true,
	}
	svc.SetRouteEngines([]ext.RouteEngine{engine})

	vm := VirtualModel{
		Source:         "auto",
		Strategy:       "intelligent",
		StrategyConfig: map[string]any{"quality_target": 0.85},
		Enabled:        true,
		Targets: []Target{
			{Provider: "groq", Model: "llama", Meta: map[string]any{"tier": "trivial"}},
			{Provider: "openai", Model: "gpt-5", Meta: map[string]any{"tier": "standard"}},
			{Provider: "anthropic", Model: "claude-opus", Meta: map[string]any{"tier": "expert"}},
		},
	}
	require.NoError(t, svc.Upsert(context.Background(), vm))

	frame := core.NewRequestSnapshot(
		http.MethodPost,
		"/v1/chat/completions",
		nil,
		nil,
		map[string][]string{"Authorization": {"Bearer secret"}, "X-Test": {"ok"}},
		"application/json",
		[]byte(`{"model":"auto","messages":[{"role":"user","content":"hi"}]}`),
		false,
		"",
		nil,
	)
	ctx := core.WithRequestSnapshot(context.Background(), frame)
	ctx = core.WithRequestID(ctx, "req-42")
	ctx = core.WithSessionID(ctx, "sess-1")

	sel, _, plan, changed, err := svc.ResolveModelPlanForUserPath(ctx, core.NewRequestedModelSelector("auto", ""))
	require.NoError(t, err)
	require.True(t, changed)
	assert.Equal(t, "openai/gpt-5", sel.QualifiedModel())
	require.NotNil(t, plan)
	assert.Equal(t, "intelligent", plan.Strategy)
	assert.Equal(t, "anthropic/claude-opus", plan.BaselineModel)
	assert.InDelta(t, 0.0002, plan.ClassifierCostUSD, 1e-9)
	assert.Equal(t, "standard", plan.ResponseHeaders["X-GoModel-Route-Tier"])
	assert.Equal(t, map[string]any{"stage": "heuristic"}, plan.Trace)
	assert.Equal(t, byte('{'), frame.CapturedBodyView()[0], "RawBody must be defensively copied")
	require.Len(t, plan.Failovers, 2)
	assert.Equal(t, "anthropic/claude-opus", plan.Failovers[0].QualifiedModel())
	assert.Equal(t, "groq/llama", plan.Failovers[1].QualifiedModel())

	// Verify redacted headers and catalog metadata reached engine.
	assert.Equal(t, "[REDACTED]", engine.lastReq.Header.Get("Authorization"))
	assert.Equal(t, "ok", engine.lastReq.Header.Get("X-Test"))
	assert.Equal(t, "/v1/chat/completions", engine.lastReq.Endpoint)
	require.Len(t, engine.lastReq.Candidates, 3)
	assert.Equal(t, "trivial", engine.lastReq.Candidates[0].Meta["tier"])
	require.NotNil(t, engine.lastReq.Candidates[0].Catalog.ContextWindow)
	assert.Equal(t, 128000, *engine.lastReq.Candidates[0].Catalog.ContextWindow)
	require.NotNil(t, engine.lastReq.Candidates[0].Catalog.BenchmarkElo)
	assert.Equal(t, 1350.0, *engine.lastReq.Candidates[0].Catalog.BenchmarkElo)
	assert.Contains(t, engine.lastReq.Candidates[1].Catalog.ModalitiesInput, "image")

	// ResolveFailovers must honor RoutePlan.Failovers order, not declaration order.
	res := &core.RequestModelResolution{
		Requested:        core.NewRequestedModelSelector("auto", ""),
		ResolvedSelector: sel,
		AliasApplied:     true,
		RoutePlan:        plan,
	}
	failovers := svc.ResolveFailovers(res, core.OperationChatCompletions)
	require.Len(t, failovers, 2)
	assert.Equal(t, "anthropic/claude-opus", failovers[0].QualifiedModel())
	assert.Equal(t, "groq/llama", failovers[1].QualifiedModel())
}

func TestRouteEngineValidationAndPanicFailOpen(t *testing.T) {
	t.Parallel()

	svc := newBalancingService(t)
	badEngine := &scriptedEngine{
		strategy:    "intelligent",
		validateErr: errors.New("quality_target out of range"),
	}
	svc.SetRouteEngines([]ext.RouteEngine{badEngine})

	err := svc.Upsert(context.Background(), VirtualModel{
		Source:   "auto",
		Strategy: "intelligent",
		Enabled:  true,
		Targets: []Target{
			{Provider: "groq", Model: "llama"},
			{Provider: "openai", Model: "gpt-4o"},
		},
	})
	require.Error(t, err)
	assert.True(t, IsValidationError(err))

	// Panic fails open to weighted round robin.
	panicking := &scriptedEngine{strategy: "intelligent", panicOnCall: true}
	svc.SetRouteEngines([]ext.RouteEngine{panicking})
	require.NoError(t, svc.Upsert(context.Background(), VirtualModel{
		Source:   "auto",
		Strategy: "intelligent",
		Enabled:  true,
		Targets: []Target{
			{Provider: "groq", Model: "llama"},
			{Provider: "openai", Model: "gpt-4o"},
		},
	}))

	sel, _, plan, changed, err := svc.ResolveModelPlanForUserPath(context.Background(), core.NewRequestedModelSelector("auto", ""))
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Nil(t, plan)
	assert.Contains(t, []string{"groq/llama", "openai/gpt-4o"}, sel.QualifiedModel())
}

func TestRouteEngineStoredRowLoadsUnlicensedFailOpen(t *testing.T) {
	t.Parallel()

	store := newSQLVMStore(t)
	require.NoError(t, store.Upsert(context.Background(), VirtualModel{
		Source:   "auto",
		Strategy: "intelligent",
		Enabled:  true,
		Targets: []Target{
			{Provider: "groq", Model: "llama"},
			{Provider: "openai", Model: "gpt-4o"},
		},
	}))

	catalog := fakeCatalog{
		providers: []string{"groq", "openai", "anthropic"},
		supported: map[string]core.Model{
		"groq/llama":    {ID: "llama"},
		"openai/gpt-4o": {ID: "gpt-4o"},
	}}
	// No route engine registered (simulating unlicensed restart).
	svc, err := NewService(store, catalog, true)
	require.NoError(t, err)
	require.NoError(t, svc.Refresh(context.Background()))

	sel, changed, err := svc.ResolveModel(core.NewRequestedModelSelector("auto", ""))
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Contains(t, []string{"groq/llama", "openai/gpt-4o"}, sel.QualifiedModel())
}

func TestRouteEngineNestedOverridesOuterFailoversAndValidationPanic(t *testing.T) {
	t.Parallel()

	catalog := fakeCatalog{
		providers: []string{"groq", "openai", "anthropic"},
		supported: map[string]core.Model{
			"groq/llama":            {ID: "llama"},
			"openai/gpt-4o":         {ID: "gpt-4o"},
			"anthropic/claude-opus": {ID: "claude-opus"},
		},
	}
	svc, err := NewService(newSQLVMStore(t), catalog, true)
	require.NoError(t, err)

	// 1. ValidateConfig panic is contained as a validation error.
	svc.SetRouteEngines([]ext.RouteEngine{&scriptedEngine{strategy: "intelligent", panicOnValidate: true}})
	err = svc.Upsert(context.Background(), VirtualModel{
		Source:   "panic-vm",
		Strategy: "intelligent",
		Enabled:  true,
		Targets:  []Target{{Provider: "groq", Model: "llama"}},
	})
	require.Error(t, err)
	assert.True(t, IsValidationError(err))

	// 2. Chained redirect inside an intelligent engine preserves nested VirtualModelPath overrides.
	engine := &scriptedEngine{
		strategy:  "intelligent",
		primary:   "openai/gpt-4o",
		failovers: []string{"groq/llama"},
	}
	svc.SetRouteEngines([]ext.RouteEngine{engine})

	require.NoError(t, svc.Upsert(context.Background(), VirtualModel{
		Source:          "inner-thinking",
		Enabled:         true,
		ReasoningEffort: "high",
		Params:          requestparams.Set{"temperature": json.RawMessage("0.2")},
		Targets:         []Target{{Provider: "openai", Model: "gpt-4o"}},
	}))
	require.NoError(t, svc.Upsert(context.Background(), VirtualModel{
		Source:   "smart",
		Strategy: "intelligent",
		Enabled:  true,
		Targets: []Target{
			{Model: "inner-thinking"},
			{Provider: "groq", Model: "llama"},
		},
	}))

	sel, route, plan, changed, err := svc.ResolveModelPlanForUserPath(context.Background(), core.NewRequestedModelSelector("smart", ""))
	require.NoError(t, err)
	require.True(t, changed)
	assert.Equal(t, "openai/gpt-4o", sel.QualifiedModel())
	assert.Equal(t, []string{"smart", "inner-thinking"}, route)
	overrides := svc.ResolveRequestOverrides(context.Background(), &core.RequestModelResolution{
		Requested:        core.NewRequestedModelSelector("smart", ""),
		ResolvedSelector: sel,
		AliasApplied:     true,
		VirtualModelPath: route,
		RoutePlan:        plan,
	}, sel)
	assert.Equal(t, "high", overrides.ReasoningEffort)
	assert.Equal(t, json.RawMessage("0.2"), overrides.Params["temperature"])

	// 3. Outer redirect chaining into an engine redirect + outer sibling keeps outer sibling in failover chain.
	require.NoError(t, svc.Upsert(context.Background(), VirtualModel{
		Source:   "root",
		Strategy: StrategyFailover,
		Enabled:  true,
		Targets: []Target{
			{Model: "smart"},
			{Provider: "anthropic", Model: "claude-opus"},
		},
	}))
	rootSel, rootRoute, rootPlan, rootChanged, err := svc.ResolveModelPlanForUserPath(context.Background(), core.NewRequestedModelSelector("root", ""))
	require.NoError(t, err)
	require.True(t, rootChanged)
	assert.Equal(t, "openai/gpt-4o", rootSel.QualifiedModel())
	assert.Equal(t, []string{"root", "smart", "inner-thinking"}, rootRoute)
	rootFailovers := svc.ResolveFailovers(&core.RequestModelResolution{
		Requested:        core.NewRequestedModelSelector("root", ""),
		ResolvedSelector: rootSel,
		AliasApplied:     true,
		VirtualModelPath: rootRoute,
		RoutePlan:        rootPlan,
	}, core.OperationChatCompletions)
	require.Len(t, rootFailovers, 2)
	assert.Equal(t, "groq/llama", rootFailovers[0].QualifiedModel())
	assert.Equal(t, "anthropic/claude-opus", rootFailovers[1].QualifiedModel())

	// 4. When the nested engine excludes lower-tier targets from Failovers, neither
	// a plain outer alias nor an outer failover redirect restores the excluded targets.
	engine.failovers = nil
	require.NoError(t, svc.Upsert(context.Background(), VirtualModel{
		Source:  "plain-alias",
		Enabled: true,
		Targets: []Target{{Model: "smart"}},
	}))
	aliasSel, aliasRoute, aliasPlan, aliasChanged, err := svc.ResolveModelPlanForUserPath(context.Background(), core.NewRequestedModelSelector("plain-alias", ""))
	require.NoError(t, err)
	require.True(t, aliasChanged)
	aliasFailovers := svc.ResolveFailovers(&core.RequestModelResolution{
		Requested:        core.NewRequestedModelSelector("plain-alias", ""),
		ResolvedSelector: aliasSel,
		AliasApplied:     true,
		VirtualModelPath: aliasRoute,
		RoutePlan:        aliasPlan,
	}, core.OperationChatCompletions)
	assert.Empty(t, aliasFailovers, "plain alias must not restore engine-excluded lower-tier targets")

	rootSel2, rootRoute2, rootPlan2, _, err := svc.ResolveModelPlanForUserPath(context.Background(), core.NewRequestedModelSelector("root", ""))
	require.NoError(t, err)
	rootFailovers2 := svc.ResolveFailovers(&core.RequestModelResolution{
		Requested:        core.NewRequestedModelSelector("root", ""),
		ResolvedSelector: rootSel2,
		AliasApplied:     true,
		VirtualModelPath: rootRoute2,
		RoutePlan:        rootPlan2,
	}, core.OperationChatCompletions)
	require.Len(t, rootFailovers2, 1, "outer sibling remains while nested engine-excluded target stays excluded")
	assert.Equal(t, "anthropic/claude-opus", rootFailovers2[0].QualifiedModel())

	// 5. Concurrent session pin race re-evaluates plan so selector and headers/trace never disagree,
	// while preserving incurred classifier cost if the first call billed a classifier.
	raceEngine := &concurrentPinRaceEngine{
		svc:             svc,
		source:          "smart",
		session:         "sess-race-decline",
		winner:          "groq/llama",
		declineOnReeval: true,
	}
	svc.SetRouteEngines([]ext.RouteEngine{raceEngine})
	raceCtx := core.WithSessionID(context.Background(), "sess-race-decline")
	raceSel, _, racePlan, raceChanged, err := svc.ResolveModelPlanForUserPath(raceCtx, core.NewRequestedModelSelector("smart", ""))
	require.NoError(t, err)
	require.True(t, raceChanged)
	assert.Equal(t, "groq/llama", raceSel.QualifiedModel())
	assert.Nil(t, racePlan, "losing plan headers/trace must be dropped when engine declines on winning pin")

	raceCostEngine := &concurrentPinRaceEngine{
		svc:             svc,
		source:          "smart",
		session:         "sess-race-decline-cost",
		winner:          "groq/llama",
		declineOnReeval: true,
		initialCostUSD:  0.0025,
		baseline:        "openai/gpt-4o",
	}
	svc.SetRouteEngines([]ext.RouteEngine{raceCostEngine})
	raceCostCtx := core.WithSessionID(context.Background(), "sess-race-decline-cost")
	raceCostSel, raceCostRoute, raceCostPlan, _, err := svc.ResolveModelPlanForUserPath(raceCostCtx, core.NewRequestedModelSelector("smart", ""))
	require.NoError(t, err)
	assert.Equal(t, "groq/llama", raceCostSel.QualifiedModel())
	require.NotNil(t, raceCostPlan)
	assert.InDelta(t, 0.0025, raceCostPlan.ClassifierCostUSD, 1e-9)
	assert.Equal(t, "openai/gpt-4o", raceCostPlan.BaselineModel)
	assert.Empty(t, raceCostPlan.ResponseHeaders)
	assert.Nil(t, raceCostPlan.Trace)
	assert.Equal(t, core.ModelSelector{}, raceCostPlan.Primary)
	costFailovers := svc.ResolveFailovers(&core.RequestModelResolution{
		Requested:        core.NewRequestedModelSelector("smart", ""),
		ResolvedSelector: raceCostSel,
		AliasApplied:     true,
		VirtualModelPath: raceCostRoute,
		RoutePlan:        raceCostPlan,
	}, core.OperationChatCompletions)
	require.Len(t, costFailovers, 1, "cost-only residual plan must still allow core failover")
	assert.Equal(t, "openai/gpt-4o", costFailovers[0].QualifiedModel())
}

func TestRouteEngineTimeoutCanonicalRouterAndDeclinedFailoverRepin(t *testing.T) {
	// 1. Stalled engine returns cleanly at caller deadline without blocking request resolution.
	stalled := &blockingOrDecliningEngine{block: make(chan struct{})}
	defer close(stalled.block)

	catalog := fakeCatalog{
		providers: []string{"west", "groq"},
		supported: map[string]core.Model{
			"gpt-4o":      {ID: "gpt-4o"},
			"west/gpt-4o": {ID: "gpt-4o"},
			"groq/llama":  {ID: "llama"},
		},
	}
	svc, err := NewService(newSQLVMStore(t), catalog, true)
	require.NoError(t, err)
	svc.SetRouteEngines([]ext.RouteEngine{stalled})
	// Route bare target "gpt-4o" through canonical target router -> "west/gpt-4o".
	svc.SetTargetRouter(func(req core.RequestedModelSelector) (core.ModelSelector, bool, error) {
		if req == core.NewRequestedModelSelector("gpt-4o", "") {
			return core.ModelSelector{Provider: "west", Model: "gpt-4o"}, true, nil
		}
		return core.ModelSelector{}, false, nil
	})

	require.NoError(t, svc.Upsert(context.Background(), VirtualModel{
		Source:   "auto",
		Strategy: "intelligent",
		Enabled:  true,
		Targets: []Target{
			{Model: "gpt-4o"},
			{Provider: "groq", Model: "llama"},
		},
	}))

	shortCtx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	start := time.Now()
	sel, _, plan, changed, err := svc.ResolveModelPlanForUserPath(shortCtx, core.NewRequestedModelSelector("auto", ""))
	require.NoError(t, err)
	require.True(t, changed)
	assert.Nil(t, plan)
	assert.Less(t, time.Since(start), 500*time.Millisecond)
	assert.Equal(t, "gpt-4o", sel.QualifiedModel(), "timed-out engine falls back cleanly to declared round-robin target")

	// 2. Active engine receives canonicalized RouteCandidate via SetTargetRouter (Provider="west", Qualified="west/gpt-4o"),
	// and SetTargetCapacity probes canonical "west/gpt-4o" rather than bare "gpt-4o".
	var capacityProbed []string
	svc.SetTargetCapacity(func(qualified string) bool {
		capacityProbed = append(capacityProbed, qualified)
		return qualified == "west/gpt-4o" || qualified == "groq/llama"
	})
	active := &blockingOrDecliningEngine{}
	svc.SetRouteEngines([]ext.RouteEngine{active})
	selActive, _, planActive, changedActive, err := svc.ResolveModelPlanForUserPath(context.Background(), core.NewRequestedModelSelector("auto", ""))
	require.NoError(t, err)
	require.True(t, changedActive)
	require.NotNil(t, planActive)
	assert.Contains(t, capacityProbed, "west/gpt-4o")
	require.NotEmpty(t, active.lastCandidates)
	assert.Equal(t, "west", active.lastCandidates[0].Provider)
	assert.Equal(t, "west/gpt-4o", active.lastCandidates[0].Qualified)
	assert.Equal(t, "west/gpt-4o", selActive.QualifiedModel())

	// 3. When a registered engine declines, core RecordFailover still re-pins the session.
	declining := &blockingOrDecliningEngine{decline: true}
	svc.SetRouteEngines([]ext.RouteEngine{declining})

	sessCtx := core.WithSessionID(context.Background(), "sess-declined-failover")
	sel1, path1, plan1, changed1, err := svc.ResolveModelPlanForUserPath(sessCtx, core.NewRequestedModelSelector("auto", ""))
	require.NoError(t, err)
	require.True(t, changed1)
	assert.Nil(t, plan1)
	assert.Equal(t, "groq/llama", sel1.QualifiedModel())

	svc.RecordFailover(sessCtx, &core.RequestModelResolution{
		Requested:        core.NewRequestedModelSelector("auto", ""),
		ResolvedSelector: sel1,
		AliasApplied:     true,
		VirtualModelPath: path1,
		RoutePlan:        plan1,
	}, core.ModelSelector{Model: "gpt-4o", Provider: "west"})

	sel2, _, _, _, err := svc.ResolveModelPlanForUserPath(sessCtx, core.NewRequestedModelSelector("auto", ""))
	require.NoError(t, err)
	assert.Equal(t, "gpt-4o", sel2.QualifiedModel(), "RecordFailover must re-pin session when registered engine declined")
}

type blockingOrDecliningEngine struct {
	block          chan struct{}
	decline        bool
	lastCandidates []ext.RouteCandidate
}

func (e *blockingOrDecliningEngine) Name() string     { return "bounded-engine" }
func (e *blockingOrDecliningEngine) Strategy() string { return "intelligent" }
func (e *blockingOrDecliningEngine) ValidateConfig(_ map[string]any, _ []map[string]any) error {
	return nil
}
func (e *blockingOrDecliningEngine) Route(_ context.Context, req ext.RouteContext) (ext.RoutePlan, bool) {
	e.lastCandidates = req.Candidates
	if e.block != nil {
		<-e.block
	}
	if e.decline {
		return ext.RoutePlan{}, false
	}
	return ext.RoutePlan{Primary: req.Candidates[0].Qualified}, true
}
func (e *blockingOrDecliningEngine) OnAttemptStart(_ ext.RouteTarget)          {}
func (e *blockingOrDecliningEngine) OnAttemptHeader(_ ext.AttemptHeaderOutcome) {}
func (e *blockingOrDecliningEngine) OnStreamClose(_ ext.StreamCloseOutcome)     {}

type concurrentPinRaceEngine struct {
	svc             *Service
	source          string
	session         string
	winner          string
	declineOnReeval bool
	initialCostUSD  float64
	baseline        string
}

func (e *concurrentPinRaceEngine) Name() string     { return "race-engine" }
func (e *concurrentPinRaceEngine) Strategy() string { return "intelligent" }
func (e *concurrentPinRaceEngine) ValidateConfig(_ map[string]any, _ []map[string]any) error {
	return nil
}
func (e *concurrentPinRaceEngine) Route(_ context.Context, req ext.RouteContext) (ext.RoutePlan, bool) {
	if req.SessionTarget == "" {
		// Simulate a concurrent sibling request pinning e.winner before repin runs.
		e.svc.sticky.set(e.source, e.session, e.winner)
		return ext.RoutePlan{
			Primary:           "openai/gpt-4o",
			BaselineModel:     e.baseline,
			ClassifierCostUSD: e.initialCostUSD,
			ResponseHeaders:   map[string]string{"X-Routed": "gpt-4o"},
			Trace:             map[string]any{"chosen": "gpt-4o"},
		}, true
	}
	if e.declineOnReeval {
		return ext.RoutePlan{}, false
	}
	return ext.RoutePlan{
		Primary:         req.SessionTarget,
		ResponseHeaders: map[string]string{"X-Routed": req.SessionTarget},
		Trace:           map[string]any{"chosen": req.SessionTarget},
	}, true
}
func (e *concurrentPinRaceEngine) OnAttemptStart(_ ext.RouteTarget)          {}
func (e *concurrentPinRaceEngine) OnAttemptHeader(_ ext.AttemptHeaderOutcome) {}
func (e *concurrentPinRaceEngine) OnStreamClose(_ ext.StreamCloseOutcome)     {}
