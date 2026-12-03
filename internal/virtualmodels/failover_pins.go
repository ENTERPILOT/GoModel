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
// route to served is re-pinned to the leg leading there, so a chain keeps the
// session on the subtree that answered; a failover-strategy redirect whose
// leg is its primary releases the pin instead, as pinCandidate never pins the
// primary. A redirect without session affinity, or whose route selector owns
// affinity (adaptive, plugin), is left alone.
//
// A redirect the request was routed through is committed against the leg it
// took there (resolution.VirtualModelPath records the route), so a pin that
// another request moved meanwhile wins and concurrent failovers do not split
// the session. A redirect below a leg this request moved the session onto
// was not on the route, so whatever pin it holds predates the move and is
// replaced. Without a recorded route a redirect is pinned only when it holds
// no live pin.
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
	route := snap.routeTo(entry, func(target resolvedTarget) bool { return targetMatches(target, served) })
	routed := s.routedHops(snap, entry, resolution)
	onRoute, moved := true, false
	for i, hop := range route {
		onRoute = onRoute && i < len(routed) && routed[i].entry == hop.entry
		if onRoute && routed[i].leg == hop.leg {
			// The session already takes this leg; the change is deeper.
			continue
		}
		observed, force := "", false
		switch {
		case onRoute:
			observed = routed[i].leg
		case moved:
			force = true
		}
		onRoute = false
		if !hop.entry.followsFailover() {
			moved = false
			continue
		}
		moved = s.sticky.follow(hop.entry.vm.Source, session, observed, pinCandidate(hop.entry, hop.leg), force)
	}
}

// routedHops returns the legs the request took through entry, from the route
// resolution recorded; nil when none was recorded or it no longer matches
// the redirects.
func (s *Service) routedHops(snap *snapshot, entry *redirectEntry, resolution *core.RequestModelResolution) []routeHop {
	path := resolution.VirtualModelPath
	if len(path) == 0 || path[0] != entry.vm.Source {
		return nil
	}
	hops := make([]routeHop, 0, len(path))
	for i, source := range path {
		hop, ok := snap.redirects[source]
		if !ok {
			return nil
		}
		if i+1 < len(path) {
			hops = append(hops, routeHop{entry: hop, leg: path[i+1]})
			continue
		}
		primary := resolution.ResolvedSelector
		for _, target := range hop.targets {
			if _, chained := snap.chained(source, target); chained {
				continue
			}
			if targetMatches(target, primary) || s.routed(target) == primary {
				return append(hops, routeHop{entry: hop, leg: target.qualified})
			}
		}
	}
	return nil
}
