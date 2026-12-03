package virtualmodels

import (
	"context"
	"log/slog"
	"sort"
	"strings"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
)

// ResolveFailovers returns the failover chain for a request that resolved
// through a redirect: the concrete models behind the redirect's remaining
// available targets, in declared order and descending chained virtual models,
// minus the model the request was sent to first. The redirect's strategy only
// chooses that first target; every other available target is a failover leg,
// so a load balancer and a priority list fail over the same way. A redirect
// with failover switched off, and requests that did not go through a redirect,
// have no chain; a redirect whose single target is a chained redirect keeps
// that subtree's leaves as its chain — except a request that named its
// provider explicitly for a model shadowed by a redirect listing that model
// among its targets (see snapshot.failoverEntry).
func (s *Service) ResolveFailovers(resolution *core.RequestModelResolution, _ core.Operation) []core.ModelSelector {
	if s == nil || resolution == nil {
		return nil
	}
	snap := s.snapshot()
	entry, ok := snap.failoverEntry(resolution)
	if !ok || !entry.failover() {
		return nil
	}
	seen := map[string]struct{}{resolution.ResolvedQualifiedModel(): {}}
	chain := make([]core.ModelSelector, 0, len(entry.targets))
	for _, leaf := range snap.leafTargets(entry, s.catalog) {
		if _, dup := seen[leaf.qualified]; dup {
			continue
		}
		seen[leaf.qualified] = struct{}{}
		chain = append(chain, leaf.selector)
	}
	return chain
}

// RecordFailover moves the session a request belongs to onto the failover
// target that served it, after the target the request was routed to failed.
// The session's next requests then go there first and stay there, even once
// the original target recovers: a session that bounced back would find a
// cold prompt cache and abandon the one it just warmed. Every redirect on the
// route to served is re-pinned to the leg leading there, so a chain keeps the
// session on the subtree that answered. A redirect without session affinity,
// or whose route selector owns affinity (adaptive, plugin), is left alone.
//
// Each pin is committed against the leg the request was routed through: a
// session that another request re-pinned meanwhile keeps that pin, so two
// concurrent requests failing over to different targets do not split it.
func (s *Service) RecordFailover(ctx context.Context, resolution *core.RequestModelResolution, served core.ModelSelector) {
	if s == nil || resolution == nil || !resolution.AliasApplied || resolution.Requested.ExplicitProvider {
		return
	}
	session := core.SessionIDFromContext(ctx)
	if session == "" {
		return
	}
	snap := s.snapshot()
	entry, ok := snap.failoverEntry(resolution)
	if !ok {
		return
	}
	servedModel := served.QualifiedModel()
	route := snap.routeTo(entry, func(target resolvedTarget) bool { return target.qualified == servedModel })
	if route == nil {
		return
	}
	primary := resolution.ResolvedSelector
	routed := snap.routeTo(entry, func(target resolvedTarget) bool {
		return targetMatches(target, primary) || s.routed(target) == primary
	})
	for i, hop := range route {
		if !hop.entry.followsFailover() {
			continue
		}
		// observed is the leg this request took at this level. A level off
		// the routed path was not consulted, so it is pinned only when it
		// holds no live pin.
		observed := ""
		if i < len(routed) && routed[i].entry == hop.entry {
			observed = routed[i].leg
		}
		if observed == hop.leg {
			continue
		}
		s.sticky.repin(hop.entry.vm.Source, session, observed, hop.leg)
	}
}

// failoverEntry returns the enabled redirect whose targets back a request's
// failover chain. Normally that is the redirect the request resolved through.
// A request that names its provider explicitly bypasses redirects and reaches
// the concrete model directly; when a redirect shadows exactly that model and
// keeps it among its targets, the redirect adds failover to the model rather
// than replacing it, so the explicit request keeps the chain — which is what
// a legacy failover rule on a provider model promised. A redirect that
// replaces the model (no self target) is deliberately bypassed by such a
// request and contributes nothing.
func (s *snapshot) failoverEntry(resolution *core.RequestModelResolution) (*redirectEntry, bool) {
	if resolution.Requested.ExplicitProvider {
		entry, ok := s.redirects[resolution.RequestedQualifiedModel()]
		return entry, ok && entry.vm.Enabled && entry.shadowsSource()
	}
	if !resolution.AliasApplied {
		return nil, false
	}
	entry, ok := s.redirects[strings.TrimSpace(resolution.Requested.Model)]
	return entry, ok && entry.vm.Enabled
}

// FailoverConfigModels translates the deprecated `failover` rules block
// (failover.rules, manual_rules_path, FAILOVER_RULES_JSON) into managed
// failover-strategy virtual models, so a configuration written for the
// standalone failover feature keeps routing the same way. Each rule becomes a
// redirect that shadows its primary model: the primary is the first target
// and the fallbacks follow in order. A primary listed in disabled_models is
// skipped. Sources already declared under virtual_models are left to that
// declaration, and sources that exist in the store are left to the stored
// virtual model, with a warning that names it, so the rule's fallbacks can be
// moved into it by hand.
func FailoverConfigModels(cfg config.FailoverConfig, declared, stored []VirtualModel) []VirtualModel {
	return failoverConfigModels(cfg, declared, stored, true)
}

// failoverConfigModels is FailoverConfigModels with the warnings switchable
// off, for the legacy migration's candidate validation — that runs per rule,
// and the startup translation warns once already.
func failoverConfigModels(cfg config.FailoverConfig, declared, stored []VirtualModel, warn bool) []VirtualModel {
	if len(cfg.Manual) == 0 {
		return nil
	}
	taken := make(map[string]struct{}, len(declared))
	for _, model := range declared {
		taken[strings.TrimSpace(model.Source)] = struct{}{}
	}
	inStore := make(map[string]struct{}, len(stored))
	for _, model := range stored {
		inStore[strings.TrimSpace(model.Source)] = struct{}{}
	}
	sources := make([]string, 0, len(cfg.Manual))
	for source := range cfg.Manual {
		sources = append(sources, source)
	}
	sort.Strings(sources)

	models := make([]VirtualModel, 0, len(sources))
	for _, rawSource := range sources {
		source := strings.TrimSpace(rawSource)
		if source == "" || cfg.Disabled[source] {
			continue
		}
		if _, ok := taken[source]; ok {
			continue
		}
		if _, ok := inStore[source]; ok {
			if warn {
				slog.Warn("deprecated failover rule skipped: a stored virtual model with the same source exists; add the fallbacks as targets of that virtual model with the failover strategy",
					"source", source, "fallbacks", cfg.Manual[rawSource])
			}
			continue
		}
		if model, ok := failoverModel(source, cfg.Manual[rawSource], true); ok {
			models = append(models, model)
			taken[source] = struct{}{}
		}
	}
	if warn && len(models) > 0 {
		slog.Warn("the failover rules configuration is deprecated; declare a virtual model with strategy \"failover\" under virtual_models instead",
			"migrated", len(models))
	}
	return models
}

// migratedFailoverDescription marks a virtual model converted from a legacy
// failover rule, so a later start can tell its own conversion from a collision.
const migratedFailoverDescription = "Migrated from failover rules"

// failoverModel builds the failover-strategy redirect equivalent to a legacy
// failover rule: source shadows the primary model, listed first, followed by
// its ordered fallbacks. It reports false when no fallback distinct from the
// source remains, since a redirect made only of itself is invalid.
func failoverModel(source string, fallbacks []string, managed bool) (VirtualModel, bool) {
	targets := make([]Target, 0, len(fallbacks)+1)
	targets = append(targets, Target{Model: source})
	for _, fallback := range fallbacks {
		if fallback = strings.TrimSpace(fallback); fallback != "" && fallback != source {
			targets = append(targets, Target{Model: fallback})
		}
	}
	if len(targets) == 1 {
		return VirtualModel{}, false
	}
	return VirtualModel{
		Source:      source,
		Strategy:    StrategyFailover,
		Targets:     targets,
		Description: migratedFailoverDescription,
		Enabled:     true,
		Managed:     managed,
	}, true
}
