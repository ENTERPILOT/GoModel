package virtualmodels

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
)

// RecordFailover moves the session a request belongs to onto the failover
// target that served it, after the target the request was routed to failed.
// The session's next requests then go there first and stay there, even once
// the original target recovers: a session that bounced back would find a
// cold prompt cache and abandon the one it just warmed. Every redirect on the
// route to served is pinned to the leg leading there, so a chain keeps the
// session on the subtree that answered; a failover-strategy redirect whose
// leg is its primary releases the pin instead, as pinCandidate never pins the
// primary. A redirect without session affinity, or whose route selector owns
// affinity (adaptive, plugin), is left alone.
//
// The pins are written unconditionally, one redirect at a time: the target
// that most recently rescued the session wins. Two requests of one session
// failing over at once to different targets leave it on one of them — each
// redirect keeps the leg written last — which costs at most one more
// failover if that target is the weaker choice.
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
	// When several branches reach served, the first declared one is taken:
	// that is the branch ResolveFailovers listed it under.
	// The target as declared is preferred over a providerless target of the
	// same model name, which stands for whichever provider the router picks.
	qualified := served.QualifiedModel()
	route := snap.routeTo(entry, func(target resolvedTarget) bool { return target.qualified == qualified })
	if route == nil {
		route = snap.routeTo(entry, func(target resolvedTarget) bool { return targetMatches(target, served) })
	}
	for _, hop := range route {
		engineOwnedForHop := func(strategy string) bool {
			if _, ok := s.lookupRouteEngine(strategy); !ok {
				return false
			}
			// Only suppress core failover re-pinning when the registered engine
			// actually produced the active RoutePlan for this redirect; when the
			// engine declined, core handled affinity and retains failover pinning.
			return resolution.RoutePlan != nil &&
				resolution.RoutePlan.Primary != (core.ModelSelector{}) &&
				(resolution.RoutePlan.OwnerSource == "" || resolution.RoutePlan.OwnerSource == hop.entry.vm.Source)
		}
		if _, hasRegEngine := s.lookupRouteEngine(hop.entry.strategy); hasRegEngine {
			if !engineOwnedForHop(hop.entry.strategy) &&
				hop.entry.sessionAffinity() &&
				(len(hop.entry.targets) > 1 || len(snap.declaredLeaves(hop.entry)) > 1) {
				s.sticky.set(hop.entry.vm.Source, session, pinCandidate(hop.entry, qualified))
			}
			continue
		}
		if hop.entry.followsFailover(engineOwnedForHop) {
			s.sticky.set(hop.entry.vm.Source, session, pinCandidate(hop.entry, hop.leg))
		}
	}
}
