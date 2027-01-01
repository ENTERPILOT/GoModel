package virtualmodels

import (
	"fmt"
	"sort"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/modelselectors"
)

// resolvedTarget is one redirect destination with its selector parsed at build
// time so resolution avoids re-parsing on every request.
type resolvedTarget struct {
	selector  core.ModelSelector
	qualified string
	weight    float64
	// effort is the reasoning effort the redirect forces on this target.
	effort string
	// meta carries optional per-target extension metadata.
	meta map[string]any
	// explicitProvider records that the declaration named a provider. A
	// bare "a/b" model may be a slash-shaped model id or a slash-named virtual
	// model, so only an explicit provider pins the target to a concrete model.
	explicitProvider bool
}

// redirectEntry is a redirect row plus its parsed targets and strategy,
// precomputed at build time so resolution avoids re-parsing on every request.
type redirectEntry struct {
	vm       VirtualModel
	targets  []resolvedTarget
	strategy string
	// route caches the validated strategy_config handed to a routing-strategy
	// plugin; nil for entries built outside buildSnapshot.
	route *routeConfigCache
	// targetEfforts reports whether any target forces a reasoning effort, so
	// override resolution scans the targets only of redirects that set one.
	targetEfforts bool
}

// sessionAffinity reports whether this redirect keeps sessions pinned to the
// target that served them. Enabled unless explicitly disabled.
func (e redirectEntry) sessionAffinity() bool {
	return e.vm.SessionAffinity == nil || *e.vm.SessionAffinity
}

// followsFailover reports whether a session that a failover target served is
// re-pinned to it: core keeps the redirect's session pins (session affinity
// on, more than one target) and no active route plugin or registered route
// engine owns them. Unregistered extension strategies fall back to round-robin,
// so core retains failover re-pinning for them.
func (e *redirectEntry) followsFailover(hasEngine func(string) bool) bool {
	if !e.sessionAffinity() || len(e.targets) < 2 {
		return false
	}
	switch normalizeStrategy(e.strategy) {
	case StrategyRoundRobin, StrategyCost, StrategyFailover:
		return true
	case StrategyPlugin:
		return false
	default:
		if hasEngine != nil && hasEngine(e.strategy) {
			return false
		}
		return true
	}
}

// failover reports whether a request that fails on the chosen target is
// retried on the redirect's other targets. Enabled unless explicitly disabled;
// the failover strategy is a priority list and always fails over.
func (e redirectEntry) failover() bool {
	return e.vm.Failover == nil || *e.vm.Failover || normalizeStrategy(e.strategy) == StrategyFailover
}

// shadowsSource reports whether the redirect lists its own source among its
// targets: it then covers the concrete model of that name (adding failover or
// balancing to it) instead of replacing it.
func (e *redirectEntry) shadowsSource() bool {
	for _, target := range e.targets {
		if target.qualified == e.vm.Source {
			return true
		}
	}
	return false
}

// snapshot is the immutable in-memory projection of all virtual models. It
// indexes redirect rows by source and policy rows by scope, and keeps every row
// in bySource for Get and admin listing.
type snapshot struct {
	// redirects holds redirect rows keyed by trimmed Source, plus sorted order.
	redirects map[string]*redirectEntry
	order     []string

	// bySource holds every row (redirect and policy) keyed by Source.
	bySource map[string]VirtualModel

	// Policy scope indexes (policy rows only).
	global        VirtualModel
	hasGlobal     bool
	exact         map[string]VirtualModel
	providerWide  map[string]VirtualModel
	modelWide     map[string]VirtualModel
	defaultEnable bool

	// overrides reports whether any row forces a reasoning effort or request
	// parameters, and recordRoute whether any redirect sets a per-request
	// value (overrides, upstream timeouts, or retry rules) that follows the
	// route. Without the first, override resolution has nothing to find;
	// without the second, routing need not record the route it takes.
	overrides   bool
	recordRoute bool
}

func emptySnapshot(defaultEnable bool) snapshot {
	return snapshot{
		redirects:     map[string]*redirectEntry{},
		order:         []string{},
		bySource:      map[string]VirtualModel{},
		exact:         map[string]VirtualModel{},
		providerWide:  map[string]VirtualModel{},
		modelWide:     map[string]VirtualModel{},
		defaultEnable: defaultEnable,
	}
}

// buildSnapshot normalizes and indexes all rows. It returns an error when a row
// fails normalization, which lets Upsert/Delete validate a candidate set before
// committing it.
func buildSnapshot(rows []VirtualModel, defaultEnable bool, allowedRowStrategy func(VirtualModel) bool) (snapshot, error) {
	next := emptySnapshot(defaultEnable)
	next.redirects = make(map[string]*redirectEntry, len(rows))
	next.order = make([]string, 0, len(rows))
	next.bySource = make(map[string]VirtualModel, len(rows))

	for _, row := range rows {
		if row.IsRedirect() {
			var allowed func(string) bool
			if allowedRowStrategy != nil {
				rowCopy := row
				allowed = func(string) bool { return allowedRowStrategy(rowCopy) }
			}
			normalized, selectors, err := normalizeRedirect(row, allowed)
			if err != nil {
				return snapshot{}, fmt.Errorf("load virtual model %q: %w", row.Source, err)
			}
			targets := make([]resolvedTarget, len(selectors))
			for i, selector := range selectors {
				targets[i] = resolvedTarget{
					selector:         selector,
					qualified:        selector.QualifiedModel(),
					weight:           normalized.Targets[i].Weight,
					effort:           normalized.Targets[i].ReasoningEffort,
					meta:             cloneStrategyConfig(normalized.Targets[i].Meta),
					explicitProvider: normalized.Targets[i].Provider != "",
				}
			}
			next.redirects[normalized.Source] = &redirectEntry{
				vm:            normalized,
				targets:       targets,
				strategy:      normalized.Strategy,
				route:         &routeConfigCache{},
				targetEfforts: normalized.setsTargetEffort(),
			}
			next.order = append(next.order, normalized.Source)
			next.bySource[normalized.Source] = normalized
			if normalized.setsOverrides() {
				next.overrides = true
				next.recordRoute = true
			}
			if normalized.setsTimeouts() || normalized.setsRetryRules() {
				next.recordRoute = true
			}
			continue
		}

		normalized, err := normalizeStoredPolicy(row)
		if err != nil {
			return snapshot{}, fmt.Errorf("load virtual model %q: %w", row.Source, err)
		}
		next.bySource[normalized.Source] = normalized
		if normalized.setsOverrides() {
			next.overrides = true
		}
		switch scopeKindFor(normalized.Source, normalized.ProviderName, normalized.Model) {
		case modelselectors.ScopeGlobal:
			next.global = normalized
			next.hasGlobal = true
		case modelselectors.ScopeProviderModel:
			next.exact[modelselectors.ExactMatchKey(normalized.ProviderName, normalized.Model)] = normalized
		case modelselectors.ScopeProvider:
			next.providerWide[normalized.ProviderName] = normalized
		default:
			next.modelWide[normalized.Model] = normalized
		}
	}
	sort.Strings(next.order)
	if err := validateChains(&next); err != nil {
		return snapshot{}, err
	}
	return next, nil
}

// rows returns a deep copy of every stored row, sorted by source. It is the
// basis for the candidate-snapshot validation in Upsert/Delete.
func (s *snapshot) rows() []VirtualModel {
	sources := make([]string, 0, len(s.bySource))
	for source := range s.bySource {
		sources = append(sources, source)
	}
	sort.Strings(sources)
	result := make([]VirtualModel, 0, len(sources))
	for _, source := range sources {
		result = append(result, s.bySource[source].clone())
	}
	return result
}

// lookupCanonicalSource finds a row by source, accepting an unnormalized policy
// selector (e.g. a raw model ID) by normalizing before giving up. It returns the
// row, its canonical source key, and whether it was found.
func (s *snapshot) lookupCanonicalSource(source string) (VirtualModel, string, bool) {
	source = strings.TrimSpace(source)
	if vm, ok := s.bySource[source]; ok {
		return vm, source, true
	}
	if parts, err := normalizeStoredPolicy(VirtualModel{Source: source}); err == nil {
		if vm, ok := s.bySource[parts.Source]; ok {
			return vm, parts.Source, true
		}
	}
	return VirtualModel{}, "", false
}

// findRedirect returns the redirect entry for a requested model name when it is
// enabled and, when enforced, the caller's user path is in scope. It performs no
// catalog lookup or target selection, so it never advances load-balancing state.
func (s *snapshot) findRedirect(name, userPath string, enforceUserPaths bool) (*redirectEntry, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, false
	}
	entry, ok := s.redirects[name]
	if !ok || !entry.vm.Enabled {
		return nil, false
	}
	if enforceUserPaths && len(entry.vm.UserPaths) > 0 && !userPathAllowed(userPath, entry.vm.UserPaths) {
		return nil, false
	}
	return entry, true
}

// effectiveState resolves the compiled access state for one concrete selector.
func (s *snapshot) effectiveState(selector core.ModelSelector) EffectiveState {
	model := strings.TrimSpace(selector.Model)
	providerName := strings.TrimSpace(selector.Provider)
	enabled, userPaths := s.access(selector)
	return EffectiveState{
		Selector:       selectorString(providerName, model),
		ProviderName:   providerName,
		Model:          model,
		DefaultEnabled: s.defaultEnable,
		Enabled:        enabled,
		UserPaths:      append([]string(nil), userPaths...),
	}
}

// access returns whether selector is enabled and the user paths restricting
// it: effectiveState without building the reported view, for the per-request
// path. The returned slice is the snapshot's own and must not be modified.
func (s *snapshot) access(selector core.ModelSelector) (bool, []string) {
	model := strings.TrimSpace(selector.Model)
	providerName := strings.TrimSpace(selector.Provider)
	if model == "" && providerName == "" {
		return s.defaultEnable, nil
	}
	if rule, ok := s.matchingPolicy(providerName, model); ok {
		// Native Enabled: a disabled policy row turns the model OFF; an enabled
		// row with user_paths restricts; an enabled row with no paths allows.
		return rule.Enabled, rule.UserPaths
	}
	return s.defaultEnable, nil
}

// matchingPolicy returns the most specific policy row matching providerName and
// model: exact > providerWide > modelWide > global.
func (s *snapshot) matchingPolicy(providerName, model string) (VirtualModel, bool) {
	if key := modelselectors.ExactMatchKey(providerName, model); key != "" {
		if exact, ok := s.exact[key]; ok {
			return exact, true
		}
	}
	if providerName != "" {
		if providerWide, ok := s.providerWide[providerName]; ok {
			return providerWide, true
		}
	}
	if model != "" {
		if modelWide, ok := s.modelWide[model]; ok {
			return modelWide, true
		}
	}
	if s.hasGlobal {
		return s.global, true
	}
	return VirtualModel{}, false
}

// modelPolicy returns the most specific exact or model-wide policy for
// providerName and model that sets a per-model value, as reported by sets, and
// applies to userPath. Only those two scopes carry per-model values such as
// slowdown and reasoning effort. Unlike matchingPolicy, it passes over a more
// specific policy that does not set the value, so a provider-wide access rule
// or an exact policy for another setting does not hide a model-wide value.
func (s *snapshot) modelPolicy(providerName, model, userPath string, sets func(VirtualModel) bool) (VirtualModel, bool) {
	if key := modelselectors.ExactMatchKey(providerName, model); key != "" {
		if policy, ok := s.exact[key]; ok && sets(policy) && userPathAllowed(userPath, policy.UserPaths) {
			return policy, true
		}
	}
	if model != "" {
		if policy, ok := s.modelWide[model]; ok && sets(policy) && userPathAllowed(userPath, policy.UserPaths) {
			return policy, true
		}
	}
	return VirtualModel{}, false
}
