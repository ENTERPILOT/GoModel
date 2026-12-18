package virtualmodels

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
)

// defaultRouteEngineTimeout bounds how long an ext.RouteEngine.Route call may
// run on the request path before failing open to weighted round-robin.
const (
	defaultRouteEngineTimeout     = 10 * time.Second
	maxConcurrentRouteEngineCalls = 256
)

type flattenedEngineLeaf struct {
	target            resolvedTarget
	declaredQualified string
	// hops lists inner chained redirect sources beneath the owning redirect.
	hops []string
}

func isNilRouteEngine(engine ext.RouteEngine) bool {
	if engine == nil {
		return true
	}
	rv := reflect.ValueOf(engine)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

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
		s.routeEngineSem = nil
		return
	}
	byStrategy := make(map[string]registeredRouteEngine, len(engines))
	for _, engine := range engines {
		if isNilRouteEngine(engine) {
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
	if len(byStrategy) > 0 && s.routeEngineSem == nil {
		s.routeEngineSem = make(chan struct{}, maxConcurrentRouteEngineCalls)
	}
}

// engineStrategy reads Strategy() with panic containment.
func engineStrategy(engine ext.RouteEngine) (strategy string) {
	if isNilRouteEngine(engine) {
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
	if isNilRouteEngine(engine) {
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

func sanitizeLogValue(value string) string {
	cleaned := strings.ReplaceAll(value, "\n", "")
	return strings.ReplaceAll(cleaned, "\r", "")
}

func (s *Service) validateEngineStrategy(vm VirtualModel, allowUnregistered bool) (err error) {
	strategy := normalizeStrategy(vm.Strategy)
	if isBuiltinStrategy(strategy) {
		return nil
	}
	reg, ok := s.lookupRouteEngine(strategy)
	if !ok {
		if allowUnregistered {
			return nil
		}
		return newValidationError(fmt.Sprintf("unknown load-balancing strategy %q", vm.Strategy), nil)
	}
	metas := make([]map[string]any, len(vm.Targets))
	for i, t := range vm.Targets {
		metas[i] = cloneStrategyConfig(t.Meta)
	}
	defer func() {
		if r := recover(); r != nil {
			slog.Error("route engine panicked during config validation",
				"engine", sanitizeLogValue(reg.name),
				"strategy", sanitizeLogValue(reg.strategy),
				"source", sanitizeLogValue(vm.Source))
			err = newValidationError(fmt.Sprintf("strategy %q validation failed", strategy), nil)
		}
	}()
	if validateErr := reg.engine.ValidateConfig(cloneStrategyConfig(vm.StrategyConfig), metas); validateErr != nil {
		return newValidationError(fmt.Sprintf("strategy %q: %v", strategy, validateErr), validateErr)
	}
	return nil
}

func (s *Service) engineDecisionTimeout() time.Duration {
	if s != nil && s.routeEngineTimeout > 0 {
		return s.routeEngineTimeout
	}
	return defaultRouteEngineTimeout
}

// engineRoute delegates target and failover selection to the registered
// ext.RouteEngine matching entry.strategy. It flattens chained virtual-model
// targets into concrete leaves so the engine evaluates real catalog metadata
// and live target health. Panics, timeouts, or declined answers fail open to
// core weighted round-robin.
func (s *Service) engineRoute(
	ctx context.Context,
	snap *snapshot,
	entry *redirectEntry,
	sessionID, pinned string,
	pool []resolvedTarget,
	allowed func(core.ModelSelector) bool,
) (leaf flattenedEngineLeaf, plan *core.ResolvedRoutePlan, ok bool) {
	reg, found := s.lookupRouteEngine(entry.strategy)
	if !found {
		return flattenedEngineLeaf{}, nil, false
	}

	leaves := s.flattenEngineLeaves(snap, entry, pool, allowed)
	if len(leaves) == 0 {
		return flattenedEngineLeaf{}, nil, false
	}

	defer func() {
		if recover() != nil {
			slog.Error("route engine panicked; falling back to round robin",
				"engine", sanitizeLogValue(reg.name),
				"strategy", sanitizeLogValue(reg.strategy),
				"source", sanitizeLogValue(entry.vm.Source))
			leaf, plan, ok = flattenedEngineLeaf{}, nil, false
		}
	}()

	now := time.Now()
	candidates := make([]ext.RouteCandidate, len(leaves))
	byQualified := make(map[string]flattenedEngineLeaf, len(leaves))
	for i, item := range leaves {
		byQualified[item.target.qualified] = item
		meta := s.candidateMetadata(item.target.qualified, now)
		if item.declaredQualified != "" && item.declaredQualified != item.target.qualified && isEmptyCandidateMetadata(meta) {
			meta = s.candidateMetadata(item.declaredQualified, now)
		}
		candidates[i] = ext.RouteCandidate{
			Provider:  item.target.selector.Provider,
			Model:     item.target.selector.Model,
			Qualified: item.target.qualified,
			Weight:    item.target.weight,
			Meta:      cloneStrategyConfig(item.target.meta),
			Catalog:   meta,
		}
	}

	sessionTarget := ""
	if pinned != "" {
		if _, ok := byQualified[pinned]; ok {
			sessionTarget = pinned
		}
	}

	req := ext.RouteContext{
		Source:         entry.vm.Source,
		UserPath:       core.UserPathFromContext(ctx),
		RequestID:      core.GetRequestID(ctx),
		SessionID:      sessionID,
		SessionTarget:  sessionTarget,
		StrategyConfig: cloneStrategyConfig(entry.vm.StrategyConfig),
		Candidates:     candidates,
	}
	if snapshot := core.GetRequestSnapshot(ctx); snapshot != nil {
		req.Endpoint = snapshot.Path
		req.RawBody = bytes.Clone(snapshot.CapturedBodyView())
		req.Header = redactHeadersForRoute(snapshot.HeadersView())
		if desc := core.DescribeEndpoint(snapshot.Method, snapshot.Path); desc.Operation != "" {
			req.Operation = string(desc.Operation)
		}
	}
	if wf := core.GetWorkflow(ctx); wf != nil && wf.Endpoint.Operation != "" {
		req.Operation = string(wf.Endpoint.Operation)
	}

	enginePlan, answered := s.invokeRouteEngineBounded(ctx, reg, entry.vm.Source, req)
	if !answered {
		return flattenedEngineLeaf{}, nil, false
	}
	primary, valid := byQualified[strings.TrimSpace(enginePlan.Primary)]
	if !valid {
		return flattenedEngineLeaf{}, nil, false
	}

	failovers := make([]core.ModelSelector, 0, len(enginePlan.Failovers))
	seen := map[string]struct{}{primary.target.qualified: {}}
	for _, fq := range enginePlan.Failovers {
		fq = strings.TrimSpace(fq)
		if _, dup := seen[fq]; dup {
			continue
		}
		if candidateLeaf, exists := byQualified[fq]; exists {
			seen[fq] = struct{}{}
			failovers = append(failovers, candidateLeaf.target.selector)
		}
	}

	var headers map[string]string
	if len(enginePlan.ResponseHeaders) > 0 {
		headers = make(map[string]string, len(enginePlan.ResponseHeaders))
		maps.Copy(headers, enginePlan.ResponseHeaders)
	}

	resolvedPlan := &core.ResolvedRoutePlan{
		OwnerSource:       entry.vm.Source,
		Strategy:          reg.strategy,
		Primary:           primary.target.selector,
		Failovers:         failovers,
		BaselineModel:     strings.TrimSpace(enginePlan.BaselineModel),
		ClassifierCostUSD: enginePlan.ClassifierCostUSD,
		ResponseHeaders:   headers,
		Trace:             enginePlan.Trace,
	}
	return primary, resolvedPlan, true
}

type routeEngineCallResult struct {
	plan     ext.RoutePlan
	answered bool
}

func (s *Service) invokeRouteEngineBounded(ctx context.Context, reg registeredRouteEngine, source string, req ext.RouteContext) (ext.RoutePlan, bool) {
	sem := s.routeEngineSem
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			slog.Warn("route engine concurrency cap reached; falling back to round robin",
				"engine", sanitizeLogValue(reg.name),
				"strategy", sanitizeLogValue(reg.strategy),
				"source", sanitizeLogValue(source))
			return ext.RoutePlan{}, false
		}
	}

	routeCtx, cancel := context.WithTimeout(ctx, s.engineDecisionTimeout())
	defer cancel()

	ch := make(chan routeEngineCallResult, 1)
	go func() {
		if sem != nil {
			defer func() { <-sem }()
		}
		defer func() {
			if recover() != nil {
				slog.Error("route engine panicked; falling back to round robin",
					"engine", sanitizeLogValue(reg.name),
					"strategy", sanitizeLogValue(reg.strategy),
					"source", sanitizeLogValue(source))
				ch <- routeEngineCallResult{}
			}
		}()
		p, ok := reg.engine.Route(routeCtx, req)
		ch <- routeEngineCallResult{plan: p, answered: ok}
	}()

	select {
	case res := <-ch:
		if routeCtx.Err() != nil {
			return ext.RoutePlan{}, false
		}
		return res.plan, res.answered
	case <-routeCtx.Done():
		return ext.RoutePlan{}, false
	}
}

// flattenEngineLeaves expands chained virtual-model legs into concrete leaves,
// recording intermediate redirect hops and inheriting outer weight and metadata
// when the leaf does not specify its own.
func (s *Service) flattenEngineLeaves(
	snap *snapshot,
	entry *redirectEntry,
	pool []resolvedTarget,
	allowed func(core.ModelSelector) bool,
) []flattenedEngineLeaf {
	out := make([]flattenedEngineLeaf, 0, len(pool))
	seen := make(map[string]struct{}, len(pool))
	s.collectFlattenedLeaves(snap, entry, pool, allowed, nil, seen, &out)
	return out
}

func (s *Service) collectFlattenedLeaves(
	snap *snapshot,
	owner *redirectEntry,
	targets []resolvedTarget,
	allowed func(core.ModelSelector) bool,
	hops []string,
	seen map[string]struct{},
	out *[]flattenedEngineLeaf,
) {
	for _, t := range targets {
		inner, chained := snap.chained(owner.vm.Source, t)
		if !chained {
			if !modelServable(s.catalog, t.qualified) {
				continue
			}
			declaredQualified := t.qualified
			execSel := s.routed(t)
			execQualified := execSel.QualifiedModel()
			if execSel != (core.ModelSelector{}) && execQualified != "" {
				t.selector = execSel
				t.qualified = execQualified
			}
			if allowed != nil && !allowed(t.selector) {
				continue
			}
			if s.targetCapacity != nil && !s.targetCapacity(t.qualified) {
				continue
			}
			if _, dup := seen[t.qualified]; dup {
				continue
			}
			seen[t.qualified] = struct{}{}
			*out = append(*out, flattenedEngineLeaf{
				target:            t,
				declaredQualified: declaredQualified,
				hops:              slices.Clone(hops),
			})
			continue
		}
		if !inner.vm.Enabled {
			continue
		}
		nextTargets := make([]resolvedTarget, len(inner.targets))
		for i, child := range inner.targets {
			if len(child.meta) == 0 && len(t.meta) > 0 {
				child.meta = t.meta
			}
			if child.weight <= 0 && t.weight > 0 {
				child.weight = t.weight
			}
			nextTargets[i] = child
		}
		nextHops := append(slices.Clone(hops), inner.vm.Source)
		s.collectFlattenedLeaves(snap, inner, nextTargets, allowed, nextHops, seen, out)
	}
}

func findFlattenedEngineLeaf(leaves []flattenedEngineLeaf, qualified string) (flattenedEngineLeaf, bool) {
	for _, leaf := range leaves {
		if leaf.target.qualified == qualified {
			return leaf, true
		}
	}
	return flattenedEngineLeaf{}, false
}

func isEmptyCandidateMetadata(meta ext.CandidateMetadata) bool {
	return meta.InputPerMtok == nil &&
		meta.CachedInputPerMtok == nil &&
		meta.OutputPerMtok == nil &&
		meta.ContextWindow == nil &&
		meta.MaxOutputTokens == nil &&
		len(meta.ModalitiesInput) == 0 &&
		len(meta.Capabilities) == 0 &&
		meta.BenchmarkElo == nil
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
