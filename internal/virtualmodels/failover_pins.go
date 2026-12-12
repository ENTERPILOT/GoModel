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
	hasEngine := func(strategy string) bool {
		_, ok := s.lookupRouteEngine(strategy)
		return ok
	}
	for _, hop := range route {
		if hop.entry.followsFailover(hasEngine) {
			s.sticky.set(hop.entry.vm.Source, session, pinCandidate(hop.entry, hop.leg))
		}
	}
}
