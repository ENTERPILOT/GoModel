package virtualmodels

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
)

type registeredRouteEngine struct {
	engine   ext.RouteEngine
	strategy string
	name     string
}

// SetRouteEngines installs the extension routing strategy engines consulted by
// redirects using their Strategy(). Must be called before the service starts
// resolving requests.
func (s *Service) SetRouteEngines(engines []ext.RouteEngine) {
	if s == nil {
		return
	}
	if len(engines) == 0 {
		s.routeEngines = nil
		return
	}
	byStrategy := make(map[string]registeredRouteEngine, len(engines))
	for _, engine := range engines {
		if engine == nil {
			continue
		}
		strategy := normalizeStrategy(engineStrategy(engine))
		if strategy == "" || isBuiltinStrategy(strategy) {
			continue
		}
		byStrategy[strategy] = registeredRouteEngine{
			engine:   engine,
			strategy: strategy,
			name:     engineLabel(engine),
		}
	}
	s.routeEngines = byStrategy
}

// engineStrategy reads Strategy() with panic containment.
func engineStrategy(engine ext.RouteEngine) (strategy string) {
	if engine == nil {
		return ""
	}
	defer func() {
		if recover() != nil {
			strategy = ""
		}
	}()
	return strings.ToLower(strings.TrimSpace(engine.Strategy()))
}

// engineLabel returns the engine's name for logs, tolerating a panicking Name().
func engineLabel(engine ext.RouteEngine) (name string) {
	if engine == nil {
		return ""
	}
	defer func() {
		if recover() != nil {
			name = "unknown"
		}
	}()
	return engine.Name()
}

func (s *Service) lookupRouteEngine(strategy string) (registeredRouteEngine, bool) {
	if s == nil || len(s.routeEngines) == 0 {
		return registeredRouteEngine{}, false
	}
	reg, ok := s.routeEngines[normalizeStrategy(strategy)]
	return reg, ok
}

func (s *Service) allowedStrategy(strategy string) bool {
	if isBuiltinStrategy(strategy) {
		return true
	}
	_, ok := s.lookupRouteEngine(strategy)
	return ok
}

func (s *Service) validateEngineStrategy(vm VirtualModel) error {
	strategy := normalizeStrategy(vm.Strategy)
	if isBuiltinStrategy(strategy) {
		return nil
	}
	reg, ok := s.lookupRouteEngine(strategy)
	if !ok {
		return newValidationError(fmt.Sprintf("unknown load-balancing strategy %q", vm.Strategy), nil)
	}
	metas := make([]map[string]any, len(vm.Targets))
	for i, t := range vm.Targets {
		metas[i] = cloneStrategyConfig(t.Meta)
	}
	if err := reg.engine.ValidateConfig(cloneStrategyConfig(vm.StrategyConfig), metas); err != nil {
		return newValidationError(fmt.Sprintf("strategy %q: %v", strategy, err), err)
	}
	return nil
}

// engineRoute delegates target and failover selection to the registered
// ext.RouteEngine matching entry.strategy. It flattens chained virtual-model
// targets into concrete leaves so the engine evaluates real catalog metadata
// and live target health. Panics or declined answers fail open to core
// weighted round-robin.
func (s *Service) engineRoute(
	ctx context.Context,
	snap *snapshot,
	entry *redirectEntry,
	sessionID, pinned string,
	pool []resolvedTarget,
	allowed func(core.ModelSelector) bool,
) (target resolvedTarget, plan *core.ResolvedRoutePlan, ok bool) {
	reg, found := s.lookupRouteEngine(entry.strategy)
	if !found {
		return resolvedTarget{}, nil, false
	}

	leaves := s.flattenEngineLeaves(snap, entry, pool, allowed)
	if len(leaves) == 0 {
		return resolvedTarget{}, nil, false
	}

	defer func() {
		if recover() != nil {
			slog.Error("route engine panicked; falling back to round robin",
				"engine", reg.name, "strategy", reg.strategy, "source", entry.vm.Source)
			target, plan, ok = resolvedTarget{}, nil, false
		}
	}()

	now := time.Now()
	candidates := make([]ext.RouteCandidate, len(leaves))
	byQualified := make(map[string]resolvedTarget, len(leaves))
	for i, leaf := range leaves {
		byQualified[leaf.qualified] = leaf
		candidates[i] = ext.RouteCandidate{
			Provider:  leaf.selector.Provider,
			Model:     leaf.selector.Model,
			Qualified: leaf.qualified,
			Weight:    leaf.weight,
			Meta:      cloneStrategyConfig(leaf.meta),
			Catalog:   s.candidateMetadata(leaf.qualified, now),
		}
	}

	req := ext.RouteContext{
		Source:         entry.vm.Source,
		UserPath:       core.UserPathFromContext(ctx),
		RequestID:      core.GetRequestID(ctx),
		SessionID:      sessionID,
		SessionTarget:  pinned,
		StrategyConfig: cloneStrategyConfig(entry.vm.StrategyConfig),
		Candidates:     candidates,
	}
	if snapshot := core.GetRequestSnapshot(ctx); snapshot != nil {
		req.Endpoint = snapshot.Path
		req.RawBody = snapshot.CapturedBodyView()
		req.Header = redactHeadersForRoute(snapshot.HeadersView())
	}
	if wf := core.GetWorkflow(ctx); wf != nil {
		req.Operation = string(wf.Endpoint.Operation)
	}

	enginePlan, answered := reg.engine.Route(ctx, req)
	if !answered {
		return resolvedTarget{}, nil, false
	}
	primary, valid := byQualified[strings.TrimSpace(enginePlan.Primary)]
	if !valid {
		return resolvedTarget{}, nil, false
	}

	failovers := make([]core.ModelSelector, 0, len(enginePlan.Failovers))
	seen := map[string]struct{}{primary.qualified: {}}
	for _, fq := range enginePlan.Failovers {
		fq = strings.TrimSpace(fq)
		if _, dup := seen[fq]; dup {
			continue
		}
		if leaf, exists := byQualified[fq]; exists {
			seen[fq] = struct{}{}
			failovers = append(failovers, leaf.selector)
		}
	}

	var headers map[string]string
	if len(enginePlan.ResponseHeaders) > 0 {
		headers = make(map[string]string, len(enginePlan.ResponseHeaders))
		maps.Copy(headers, enginePlan.ResponseHeaders)
	}

	resolvedPlan := &core.ResolvedRoutePlan{
		Strategy:          reg.strategy,
		Primary:           primary.selector,
		Failovers:         failovers,
		BaselineModel:     strings.TrimSpace(enginePlan.BaselineModel),
		ClassifierCostUSD: enginePlan.ClassifierCostUSD,
		ResponseHeaders:   headers,
		Trace:             enginePlan.Trace,
	}
	return primary, resolvedPlan, true
}

// flattenEngineLeaves expands chained virtual-model legs into concrete leaves,
// inheriting outer weight and metadata when the leaf does not specify its own.
func (s *Service) flattenEngineLeaves(
	snap *snapshot,
	entry *redirectEntry,
	pool []resolvedTarget,
	allowed func(core.ModelSelector) bool,
) []resolvedTarget {
	out := make([]resolvedTarget, 0, len(pool))
	seen := make(map[string]struct{}, len(pool))
	for _, t := range pool {
		if _, chained := snap.chained(entry.vm.Source, t); !chained {
			if _, dup := seen[t.qualified]; dup {
				continue
			}
			seen[t.qualified] = struct{}{}
			out = append(out, t)
			continue
		}
		for _, leaf := range snap.leaves(entry, t, s.catalog) {
			if allowed != nil && !allowed(leaf.selector) {
				continue
			}
			if s.targetCapacity != nil && !s.targetCapacity(leaf.qualified) {
				continue
			}
			if _, dup := seen[leaf.qualified]; dup {
				continue
			}
			seen[leaf.qualified] = struct{}{}
			if len(leaf.meta) == 0 && len(t.meta) > 0 {
				leaf.meta = t.meta
			}
			if leaf.weight <= 0 && t.weight > 0 {
				leaf.weight = t.weight
			}
			out = append(out, leaf)
		}
	}
	return out
}

func (s *Service) candidateMetadata(qualified string, now time.Time) ext.CandidateMetadata {
	var meta ext.CandidateMetadata
	model, found := s.catalog.LookupModel(qualified)
	if !found || model == nil || model.Metadata == nil {
		return meta
	}
	m := model.Metadata
	if m.Pricing != nil {
		pricing := m.Pricing.AtTime(now)
		meta.InputPerMtok = copyPrice(pricing.InputPerMtok)
		meta.CachedInputPerMtok = copyPrice(pricing.CachedInputPerMtok)
		meta.OutputPerMtok = copyPrice(pricing.OutputPerMtok)
	}
	if m.ContextWindow != nil {
		v := *m.ContextWindow
		meta.ContextWindow = &v
	}
	if m.MaxOutputTokens != nil {
		v := *m.MaxOutputTokens
		meta.MaxOutputTokens = &v
	}
	if len(m.Capabilities) > 0 {
		caps := make(map[string]bool, len(m.Capabilities))
		maps.Copy(caps, m.Capabilities)
		meta.Capabilities = caps
		meta.ModalitiesInput = inputModalitiesFromCapabilities(caps)
	}
	if len(m.Rankings) > 0 {
		var bestElo *float64
		for _, r := range m.Rankings {
			if r.Elo == nil {
				continue
			}
			if bestElo == nil || *r.Elo > *bestElo {
				v := *r.Elo
				bestElo = &v
			}
		}
		meta.BenchmarkElo = bestElo
	}
	return meta
}

func inputModalitiesFromCapabilities(caps map[string]bool) []string {
	modalities := []string{"text"}
	if caps["vision"] {
		modalities = append(modalities, "image")
	}
	if caps["pdf_input"] {
		modalities = append(modalities, "pdf")
	}
	if caps["audio_input"] {
		modalities = append(modalities, "audio")
	}
	if caps["video_input"] {
		modalities = append(modalities, "video")
	}
	return modalities
}

func redactHeadersForRoute(headers map[string][]string) http.Header {
	if len(headers) == 0 {
		return nil
	}
	out := make(http.Header, len(headers))
	for k, vals := range headers {
		if core.IsCredentialHeader(k) {
			out[k] = []string{"[REDACTED]"}
			continue
		}
		copied := make([]string, len(vals))
		copy(copied, vals)
		out[k] = copied
	}
	return out
}

// copyPrice clones an optional per-Mtok price.
func copyPrice(price *float64) *float64 {
	if price == nil {
		return nil
	}
	v := *price
	return &v
}
