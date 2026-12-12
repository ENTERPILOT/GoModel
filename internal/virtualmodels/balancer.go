package virtualmodels

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
)

// roundRobin holds a monotonic request counter per redirect source. It lives on
// the Service (not the snapshot) so load-balancing position survives the periodic
// snapshot swaps that reload virtual models from storage.
type roundRobin struct {
	counters sync.Map // source -> *atomic.Uint64
}

// next returns the current counter for source and advances it. The first call for
// a source returns 0.
func (r *roundRobin) next(source string) uint64 {
	value, _ := r.counters.LoadOrStore(source, new(atomic.Uint64))
	return value.(*atomic.Uint64).Add(1) - 1
}

// prune removes counters for redirect sources no longer present in the latest
// snapshot, preventing long-lived processes from retaining deleted aliases.
func (r *roundRobin) prune(active map[string]*redirectEntry) {
	r.counters.Range(func(key, _ any) bool {
		source, ok := key.(string)
		if !ok {
			r.counters.Delete(key)
			return true
		}
		if _, exists := active[source]; !exists {
			r.counters.Delete(key)
		}
		return true
	})
}

// balancedResolution chooses one concrete model for a request through entry,
// applying its load-balancing strategy across the targets currently viable. A
// target that names another virtual model is one leg of the strategy like any
// concrete target; once chosen it resolves through its own strategy, so each
// level of a chain balances independently. When the request carries a session
// id and the redirect keeps session affinity (the default), the target that
// served the session before is preferred while it stays viable; otherwise the
// strategy picks and the choice is re-pinned (the failover strategy pins only
// a fallback, see pinCandidate). Under the adaptive strategy the
// installed route selector owns that judgement — it receives the pin and
// answers with the target to use — because it, and not core, knows whether
// the pinned target is still healthy. The plugin strategy works the same way
// with the virtual model's named routing-strategy plugin. A target model that
// is disabled, or that this request may not use, is skipped like an
// unavailable one. A request carrying images through a redirect with vision
// routing (or through an enclosing one, reported by images) only considers
// targets that accept image input, when any does. It reports false when no
// target is available. requested is the virtual model the request names,
// entry's source or the outermost one of the chain entry is on: an allowlist
// may grant the request by that name. path, when not nil, collects the
// virtual models the chosen route passes through.
func (s *Service) balancedResolution(ctx context.Context, snap *snapshot, requested string, entry *redirectEntry, sessionID string, images bool, path *[]string) (core.ModelSelector, bool) {
	if path != nil {
		*path = append(*path, entry.vm.Source)
	}
	allowed := func(selector core.ModelSelector) bool { return s.allowsIn(ctx, snap, selector, requested) }
	supported := snap.viableTargets(entry, s.catalog, allowed)
	images = images || (entry.vm.VisionRouting && core.RequestHasImageInput(ctx))
	if len(supported) == 0 {
		// Nothing this request may use: resolve to the first available
		// target without touching strategy state, so access validation
		// rejects it with model_access_denied instead of the redirect's own
		// name falling through to "model not found".
		available := snap.viableTargets(entry, s.catalog, nil)
		if len(available) == 0 {
			return core.ModelSelector{}, false
		}
		return s.concreteTarget(ctx, snap, requested, entry, available[0], sessionID, images, path)
	}
	// usable is the test a concrete model behind a target must pass to count
	// for capacity and price. Once image routing narrows the targets it also
	// requires image input: a chained redirect then picks among those models
	// only, so a text-only one with room, or a lower price, says nothing
	// about where the request lands.
	usable := allowed
	if images {
		supported, usable = s.imageTargets(snap, entry, supported, allowed)
	}
	// Prefer targets with live rate-limit capacity. When every live target is
	// saturated, fall back to the first declared one: the request then reaches
	// admission and receives an honest 429 with Retry-After (or defers to
	// failover) instead of the all-targets-down error path.
	pool := s.targetsWithCapacity(snap, entry, supported, usable)
	if len(pool) == 0 {
		// This target is selected only to reach admission and produce the 429.
		// Do not run affinity resolution: a transient capacity burst must not
		// discard or replace the target that actually served the session.
		return s.concreteTarget(ctx, snap, requested, entry, supported[0], sessionID, images, path)
	}

	// selectorChoice consults the route selector, reporting false when there
	// is nothing to consult or the selector had no usable answer. It is kept
	// out of pick so the affinity path can tell a decline from an answer: on
	// a decline core's own pin governs, and the round-robin fallback must not
	// run — and so must not consume a rotation slot — while a viable pin
	// exists. A single viable target needs no strategy at all, so an alias
	// and a one-target-available redirect behave identically with and without
	// a selector installed.
	selectorChoice := func(pinned string) (resolvedTarget, bool) {
		if len(pool) == 1 {
			return resolvedTarget{}, false
		}
		switch normalizeStrategy(entry.strategy) {
		case StrategyAdaptive:
			return s.adaptiveTarget(entry, sessionID, pinned, pool)
		case StrategyPlugin:
			return s.pluginTarget(ctx, entry, sessionID, pinned, pool)
		default:
			return resolvedTarget{}, false
		}
	}

	// pick applies the redirect's strategy to the viable pool. A single viable
	// target needs no strategy and must not advance round-robin state, so an
	// alias and a one-target-available redirect behave identically.
	pick := func() resolvedTarget {
		if len(pool) == 1 {
			return pool[0]
		}
		switch normalizeStrategy(entry.strategy) {
		case StrategyFailover:
			// Declared order is priority order: the first viable leg is the
			// primary; the legs below it are the failover chain.
			return pool[0]
		case StrategyCost:
			return s.cheapestTarget(snap, entry, pool, usable)
		default:
			// Round robin, and adaptive or plugin whose selector had no
			// usable answer.
			return pool[weightedIndex(pool, s.balancer.next(entry.vm.Source))]
		}
	}
	// Affinity is keyed to the redirect's CONFIGURED shape, not the targets
	// currently available: with only one target momentarily supported (provider
	// outage, startup) the session must still pin its serving target, or the
	// strategy could move an active conversation once the others come back.
	affinity := sessionID != "" && entry.sessionAffinity() && len(entry.targets) > 1
	if affinity {
		viable := func(candidate string) bool {
			_, ok := poolTarget(pool, candidate)
			return ok
		}
		pinned, hasPin := s.sticky.lookup(entry.vm.Source, sessionID, viable)

		// Whether a pin still holds is a health question, and under the
		// adaptive strategy the selector is the only party that can answer
		// it: core's own test is candidate membership, which a target that
		// is timing out or serving 429s keeps passing. So the selector is
		// handed the pin and consulted on every request instead of being
		// skipped while one exists. Without this an agent session — one
		// session id, thousands of requests — pins on its first request and
		// then rides a failing target for the pin's whole lifetime, visible
		// only as latency and wasted upstream spend because failover still
		// returns 200s to the client.
		//
		// Selection may read the model catalog, so it stays outside the
		// sticky lock; repin then commits against the pin the selector was
		// shown, so two concurrent requests of one session leave together on
		// one target instead of each committing its own answer.
		if choice, ok := selectorChoice(pinned); ok {
			qualified := s.sticky.repin(entry.vm.Source, sessionID, pinned, choice.qualified)
			if target, found := poolTarget(pool, qualified); found {
				return s.concreteTarget(ctx, snap, requested, entry, target, sessionID, images, path)
			}
			return s.concreteTarget(ctx, snap, requested, entry, choice, sessionID, images, path)
		}

		// No selector answer — a decline, a panic, an answer outside the pool,
		// or simply a non-adaptive strategy — so core's own affinity governs.
		// Returning the pin here rather than below matters: the round-robin
		// fallback inside pick would advance the shared rotation counter for a
		// choice that is about to be discarded, quietly changing which target
		// the next new session receives.
		if hasPin {
			if target, found := poolTarget(pool, pinned); found {
				return s.concreteTarget(ctx, snap, requested, entry, target, sessionID, images, path)
			}
		}

		// resolve rechecks the pin atomically in case another first request
		// selected and pinned a target concurrently.
		choice := pick()
		qualified := s.sticky.resolve(entry.vm.Source, sessionID,
			viable,
			pinCandidate(entry, choice.qualified),
		)
		if target, ok := poolTarget(pool, qualified); ok {
			return s.concreteTarget(ctx, snap, requested, entry, target, sessionID, images, path)
		}
		return s.concreteTarget(ctx, snap, requested, entry, choice, sessionID, images, path)
	}
	if choice, ok := selectorChoice(""); ok {
		return s.concreteTarget(ctx, snap, requested, entry, choice, sessionID, images, path)
	}
	return s.concreteTarget(ctx, snap, requested, entry, pick(), sessionID, images, path)
}

// pinCandidate returns the target a session starting on choice is pinned to.
// The failover strategy does not pin its primary: a session with no pin goes
// to the primary anyway, and a pin would only outlive a configuration change
// that reorders the targets. It pins a fallback — one chosen because the
// primary is unavailable or saturated, or one that served the session after
// the primary failed (see RecordFailover) — so the session stays on the cache
// it warmed there instead of returning to a cold primary once it recovers.
func pinCandidate(entry *redirectEntry, choice string) string {
	if normalizeStrategy(entry.strategy) == StrategyFailover && choice == entry.targets[0].qualified {
		return ""
	}
	return choice
}

// concreteTarget turns a chosen target of entry into the concrete model to
// execute: the target itself, or — when it names another virtual model — that
// redirect's own balanced resolution. Chains are acyclic and bounded by
// construction (see validateChains), so the recursion terminates. images
// carries an image-routing decision down the chain, so a chained redirect
// also picks a target that accepts the request's images.
func (s *Service) concreteTarget(ctx context.Context, snap *snapshot, requested string, entry *redirectEntry, target resolvedTarget, sessionID string, images bool, path *[]string) (core.ModelSelector, bool) {
	inner, ok := snap.chained(entry.vm.Source, target)
	if !ok {
		return target.selector, true
	}
	if !inner.vm.Enabled {
		return core.ModelSelector{}, false
	}
	return s.balancedResolution(ctx, snap, requested, inner, sessionID, images, path)
}

// poolTarget finds a qualified model among the viable targets.
func poolTarget(pool []resolvedTarget, qualified string) (resolvedTarget, bool) {
	for _, target := range pool {
		if target.qualified == qualified {
			return target, true
		}
	}
	return resolvedTarget{}, false
}

// targetsWithCapacity filters targets through the optional rate-limit capacity
// probe. Without a probe every target has capacity. A chained target has
// capacity while any concrete model behind it that allow permits does: a
// disabled or denied leaf with room never serves this request.
func (s *Service) targetsWithCapacity(snap *snapshot, entry *redirectEntry, targets []resolvedTarget, allow func(core.ModelSelector) bool) []resolvedTarget {
	if s.targetCapacity == nil {
		return targets
	}
	out := make([]resolvedTarget, 0, len(targets))
	for _, target := range targets {
		for _, leaf := range snap.leaves(entry, target, s.catalog) {
			if allow(leaf.selector) && s.targetCapacity(leaf.qualified) {
				out = append(out, target)
				break
			}
		}
	}
	return out
}

// imageTargets narrows targets to those that accept image input; a chained
// target does while any concrete model behind it that allow permits does.
// Unknown capability counts as no image input. It also returns the test
// such a model passes: allow, plus accepting images. When no target
// qualifies, targets and allow are returned unchanged: the request keeps its
// images and today's routing, and the provider's own error reaches the
// client.
func (s *Service) imageTargets(snap *snapshot, entry *redirectEntry, targets []resolvedTarget, allow func(core.ModelSelector) bool) ([]resolvedTarget, func(core.ModelSelector) bool) {
	accepts := func(selector core.ModelSelector) bool {
		return allow(selector) && s.acceptsImages(selector.QualifiedModel())
	}
	out := make([]resolvedTarget, 0, len(targets))
	for _, target := range targets {
		for _, leaf := range snap.leaves(entry, target, s.catalog) {
			if accepts(leaf.selector) {
				out = append(out, target)
				break
			}
		}
	}
	if len(out) == 0 {
		return targets, allow
	}
	return out, accepts
}

// acceptsImages reports whether the registry's effective metadata for a
// concrete model reports the vision capability.
func (s *Service) acceptsImages(model string) bool {
	info, ok := s.catalog.LookupModel(model)
	return ok && info != nil && info.Metadata != nil && info.Metadata.Capabilities["vision"]
}

// weightedIndex maps a monotonic counter to a target index, honoring per-target
// weight. When every weight is 1 (or unset) it is a plain rotation; otherwise a
// target with weight w claims w consecutive slots of every sum(weights).
func weightedIndex(targets []resolvedTarget, counter uint64) int {
	total := 0
	weighted := false
	for _, target := range targets {
		weight := normalizeWeight(target.weight)
		total += weight
		if weight != 1 {
			weighted = true
		}
	}
	if !weighted || total <= 0 {
		return int(counter % uint64(len(targets))) //nolint:gosec // G115: the remainder is below len(targets).
	}
	slot := int(counter % uint64(total)) //nolint:gosec // G115: the remainder is below total, an int.
	for i, target := range targets {
		slot -= normalizeWeight(target.weight)
		if slot < 0 {
			return i
		}
	}
	return len(targets) - 1
}

// normalizeWeight rounds a target weight to a positive integer share. A
// non-positive or unset weight counts as 1.
func normalizeWeight(weight float64) int {
	if weight <= 0 {
		return 1
	}
	rounded := int(weight + 0.5)
	if rounded < 1 {
		return 1
	}
	return rounded
}

// cheapestTarget returns the supported target with the lowest per-token price.
// Targets with no registry pricing are skipped while any priced target exists;
// when none are priced it falls back to the first supported target so the cost
// strategy stays deterministic. Ties keep the earlier target in support order.
// A chained target is priced at the cheapest concrete model behind it that
// allow permits.
func (s *Service) cheapestTarget(snap *snapshot, entry *redirectEntry, supported []resolvedTarget, allow func(core.ModelSelector) bool) resolvedTarget {
	// One timestamp per decision so every candidate is priced in the same
	// time-of-day pricing window.
	now := time.Now()
	best := supported[0]
	bestCost, bestPriced := s.legCost(snap, entry, best, now, allow)
	for _, target := range supported[1:] {
		cost, priced := s.legCost(snap, entry, target, now, allow)
		if !priced {
			continue
		}
		if !bestPriced || cost < bestCost {
			best, bestCost, bestPriced = target, cost, true
		}
	}
	return best
}

// legCost prices one leg of a strategy: a concrete target's own price, or the
// lowest price among the available concrete models behind a chained target
// that allow permits.
func (s *Service) legCost(snap *snapshot, entry *redirectEntry, target resolvedTarget, now time.Time, allow func(core.ModelSelector) bool) (float64, bool) {
	if _, ok := snap.chained(entry.vm.Source, target); !ok {
		return s.targetCost(target, now)
	}
	bestCost, priced := 0.0, false
	for _, leaf := range snap.leaves(entry, target, s.catalog) {
		if !allow(leaf.selector) {
			continue
		}
		if cost, ok := s.targetCost(leaf, now); ok && (!priced || cost < bestCost) {
			bestCost, priced = cost, true
		}
	}
	return bestCost, priced
}

// targetCost returns a comparable per-token price for a concrete target at
// now — the sum of its input and output per-million-token rates — and whether
// the registry priced it.
func (s *Service) targetCost(target resolvedTarget, now time.Time) (float64, bool) {
	model, ok := s.catalog.LookupModel(target.qualified)
	if !ok || model == nil || model.Metadata == nil || model.Metadata.Pricing == nil {
		return 0, false
	}
	pricing := model.Metadata.Pricing.AtTime(now)
	if pricing.InputPerMtok == nil && pricing.OutputPerMtok == nil {
		return 0, false
	}
	cost := 0.0
	if pricing.InputPerMtok != nil {
		cost += *pricing.InputPerMtok
	}
	if pricing.OutputPerMtok != nil {
		cost += *pricing.OutputPerMtok
	}
	return cost, true
}
