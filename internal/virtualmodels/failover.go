package virtualmodels

import (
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
	// When an extension RouteEngine produced an ordered failover plan for this
	// request, honor that plan directly when the engine owns the outer redirect;
	// when a nested redirect produced the plan, keep its ordered failovers first
	// and append any remaining outer sibling leaves behind them.
	if resolution.RoutePlan != nil && resolution.RoutePlan.Primary != (core.ModelSelector{}) {
		if resolution.RoutePlan.OwnerSource == "" || resolution.RoutePlan.OwnerSource == entry.vm.Source {
			if len(resolution.RoutePlan.Failovers) == 0 {
				return nil
			}
			out := make([]core.ModelSelector, len(resolution.RoutePlan.Failovers))
			copy(out, resolution.RoutePlan.Failovers)
			return out
		}
		seen := map[string]struct{}{resolution.ResolvedQualifiedModel(): {}}
		chain := make([]core.ModelSelector, 0, len(resolution.RoutePlan.Failovers)+len(entry.targets))
		for _, sel := range resolution.RoutePlan.Failovers {
			q := sel.QualifiedModel()
			if _, dup := seen[q]; dup {
				continue
			}
			seen[q] = struct{}{}
			chain = append(chain, sel)
		}
		for _, leaf := range snap.leafTargetsExcluding(entry, s.catalog, resolution.RoutePlan.OwnerSource) {
			execSel := s.routed(leaf)
			execQualified := execSel.QualifiedModel()
			if execSel == (core.ModelSelector{}) || execQualified == "" {
				execSel = leaf.selector
				execQualified = leaf.qualified
			}
			if _, dup := seen[execQualified]; dup {
				continue
			}
			seen[execQualified] = struct{}{}
			chain = append(chain, execSel)
		}
		if len(chain) == 0 {
			return nil
		}
		return chain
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
