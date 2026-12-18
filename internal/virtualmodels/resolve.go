package virtualmodels

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
)

// resolveRequested resolves one requested selector through the redirect
// table. ctx is the request context when there is one: routing-strategy
// plugins read request metadata from it and are bounded by it.
func (s *Service) resolveRequested(ctx context.Context, requested core.RequestedModelSelector, userPath string, enforceUserPaths bool, sessionID string) (Resolution, bool, error) {
	selector, err := requested.Normalize()
	if err != nil {
		return Resolution{}, false, err
	}
	if requested.ExplicitProvider {
		return Resolution{Requested: selector, Resolved: selector}, false, nil
	}
	snap := s.snapshot()
	if entry, ok := snap.findRedirect(requested.Model, userPath, enforceUserPaths); ok {
		// The route is recorded only when a redirect sets a value that
		// follows it: a reasoning effort, request parameters or timeouts.
		var path *[]string
		if snap.recordRoute {
			path = new([]string)
		}
		if resolved, plan, ok := s.balancedResolution(ctx, snap, entry.vm.Source, entry, sessionID, path); ok {
			resolution := Resolution{Requested: selector, Resolved: resolved, Source: entry.vm.Source, RoutePlan: plan}
			if path != nil {
				resolution.Path = *path
			}
			return resolution, true, nil
		}
	}
	return Resolution{Requested: selector, Resolved: selector}, false, nil
}

// ResolveModel resolves a requested selector and returns the concrete selector
// chosen for execution. It does not consult user_paths; scoped redirects are
// applied by ResolveModelForUserPath on the request path.
func (s *Service) ResolveModel(requested core.RequestedModelSelector) (core.ModelSelector, bool, error) {
	resolution, changed, err := s.resolveRequested(context.Background(), requested, "", false, "")
	if err != nil {
		return core.ModelSelector{}, false, err
	}
	return resolution.Resolved, changed, nil
}

// ResolveModelForUserPath resolves a requested selector honoring per-redirect
// user_paths against the effective request user path. A redirect scoped to
// user_paths the caller does not match falls through to the literal model name.
func (s *Service) ResolveModelForUserPath(ctx context.Context, requested core.RequestedModelSelector) (core.ModelSelector, bool, error) {
	selector, _, changed, err := s.ResolveModelRouteForUserPath(ctx, requested)
	return selector, changed, err
}

// ResolveModelRouteForUserPath is ResolveModelForUserPath that also returns
// the virtual models the chosen route passed through, outermost first. The
// route is nil when no redirect applied or none forces an override.
func (s *Service) ResolveModelRouteForUserPath(ctx context.Context, requested core.RequestedModelSelector) (core.ModelSelector, []string, bool, error) {
	resolution, changed, err := s.resolveRequested(ctx, requested, core.UserPathFromContext(ctx), true, core.SessionIDFromContext(ctx))
	if err != nil {
		return core.ModelSelector{}, nil, false, err
	}
	return resolution.Resolved, resolution.Path, changed, nil
}

// ResolveModelPlanForUserPath resolves a requested selector and also returns
// the ResolvedRoutePlan produced by an ext.RouteEngine, when one handled it.
func (s *Service) ResolveModelPlanForUserPath(ctx context.Context, requested core.RequestedModelSelector) (core.ModelSelector, []string, *core.ResolvedRoutePlan, bool, error) {
	resolution, changed, err := s.resolveRequested(ctx, requested, core.UserPathFromContext(ctx), true, core.SessionIDFromContext(ctx))
	if err != nil {
		return core.ModelSelector{}, nil, nil, false, err
	}
	return resolution.Resolved, resolution.Path, resolution.RoutePlan, changed, nil
}

// ResolveRefreshTarget returns a redirect target without consulting the current
// catalog so callers can refresh an unavailable target provider before normal
// resolution is retried.
func (s *Service) ResolveRefreshTarget(requested core.RequestedModelSelector) (core.ModelSelector, bool, error) {
	if s == nil || requested.ExplicitProvider {
		return core.ModelSelector{}, false, nil
	}
	name := strings.TrimSpace(requested.Model)
	if name == "" {
		return core.ModelSelector{}, false, nil
	}
	snap := s.snapshot()
	entry, ok := snap.redirects[name]
	if !ok || !entry.vm.Enabled {
		return core.ModelSelector{}, false, nil
	}
	// Any target's provider serves to refresh an unavailable upstream before the
	// balanced resolution retries, so the first declared concrete model is
	// sufficient.
	representative, ok := snap.representativeLeaf(entry)
	if !ok {
		return core.ModelSelector{}, false, nil
	}
	return representative.selector, true, nil
}

// ResolveStaticSelector resolves an unambiguous single-target redirect without
// advancing load-balancing counters or invoking request-time route engines.
// Multi-target redirects return an error so non-inference callers (such as
// admin pricing recalculation) never silently sample one target out of a pool.
func (s *Service) ResolveStaticSelector(requested core.RequestedModelSelector) (core.ModelSelector, bool, error) {
	selector, err := requested.Normalize()
	if err != nil {
		return core.ModelSelector{}, false, err
	}
	if s == nil || requested.ExplicitProvider {
		return selector, false, nil
	}
	snap := s.snapshot()
	entry, ok := snap.findRedirect(requested.Model, "", false)
	if !ok {
		return selector, false, nil
	}
	leaves := snap.declaredLeaves(entry)
	if len(leaves) == 0 {
		return selector, false, nil
	}
	var resolved core.ModelSelector
	var resolvedQualified string
	for _, leaf := range leaves {
		candidate := s.routed(leaf)
		q := candidate.QualifiedModel()
		if candidate == (core.ModelSelector{}) || q == "" {
			candidate = leaf.selector
			q = leaf.qualified
		}
		if resolvedQualified == "" {
			resolved = candidate
			resolvedQualified = q
			continue
		}
		if q != resolvedQualified {
			return core.ModelSelector{}, false, fmt.Errorf("virtual model %q routes across multiple targets; specify provider/model", entry.vm.Source)
		}
	}
	return resolved, true, nil
}

func (s *Service) redirectTreeUsesEngine(requested core.RequestedModelSelector, userPath string) bool {
	if s == nil || len(s.routeEngines) == 0 || requested.ExplicitProvider {
		return false
	}
	snap := s.snapshot()
	entry, ok := snap.findRedirect(requested.Model, userPath, true)
	if !ok {
		return false
	}
	visited := make(map[string]struct{}, 4)
	var walk func(cur *redirectEntry) bool
	walk = func(cur *redirectEntry) bool {
		if cur == nil || !cur.vm.Enabled {
			return false
		}
		if _, seen := visited[cur.vm.Source]; seen {
			return false
		}
		visited[cur.vm.Source] = struct{}{}
		if _, ok := s.lookupRouteEngine(cur.strategy); ok {
			return true
		}
		for _, target := range cur.targets {
			if inner, ok := snap.chained(cur.vm.Source, target); ok && walk(inner) {
				return true
			}
		}
		return false
	}
	return walk(entry)
}

// TargetModels returns the concrete models the virtual model named source
// routes to, descending chained virtual models, whether or not they are
// available right now. ok is false when source names no redirecting virtual
// model.
func (s *Service) TargetModels(source string) (models []string, ok bool) {
	snap := s.snapshot()
	entry, ok := snap.redirects[strings.TrimSpace(source)]
	if !ok {
		return nil, false
	}
	for _, target := range snap.declaredLeaves(entry) {
		models = append(models, target.qualified)
	}
	return models, true
}

// IsVirtualModel reports whether name is the source of a redirecting virtual
// model, enabled or not.
func (s *Service) IsVirtualModel(name string) bool {
	_, ok := s.snapshot().redirects[strings.TrimSpace(name)]
	return ok
}

// ExposedModels returns enabled redirects projected as model-list entries.
func (s *Service) ExposedModels() []core.Model {
	return s.exposedModels("", false, nil)
}

// ExposedModelsFiltered returns enabled redirects projected as model-list
// entries, filtered by allow. It is asked about a redirect's source with each
// concrete target behind it, as the provider router names the target, until
// one is permitted.
func (s *Service) ExposedModelsFiltered(allow func(source string, target core.ModelSelector) bool) []core.Model {
	return s.exposedModels("", false, allow)
}

// ExposedModelsForUserPath is ExposedModelsFiltered plus per-redirect user_path
// scoping: a redirect carrying user_paths is hidden from callers it would not
// apply to, so a scoped alias is not listed (its name exposed) to callers
// outside its scope even though resolution would fall through for them.
func (s *Service) ExposedModelsForUserPath(userPath string, allow func(source string, target core.ModelSelector) bool) []core.Model {
	return s.exposedModels(userPath, true, allow)
}

func (s *Service) exposedModels(userPath string, enforceUserPaths bool, allow func(source string, target core.ModelSelector) bool) []core.Model {
	snap := s.snapshot()
	result := make([]core.Model, 0, len(snap.order))
	for _, source := range snap.order {
		entry := snap.redirects[source]
		if !entry.vm.Enabled {
			continue
		}
		if enforceUserPaths && len(entry.vm.UserPaths) > 0 && !userPathAllowed(userPath, entry.vm.UserPaths) {
			continue
		}
		// Expose a load-balanced redirect when at least one concrete model behind
		// it (descending chains) is both catalog-supported and permitted, listing
		// it with that model's metadata and the redirect's own token limits.
		chosen, ok := s.representativeExposedTarget(entry.vm.Source, snap.leafTargets(entry, s.catalog), allow)
		if !ok {
			continue
		}
		model, ok := s.catalog.LookupModel(chosen.qualified)
		if !ok || model == nil {
			continue
		}
		cloned := *model
		cloned.ID = entry.vm.Source
		applyTokenLimits(&cloned, snap.tokenLimits(entry, s.catalog))
		result = append(result, cloned)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

// representativeExposedTarget returns the first supported target the allow filter
// permits, used to project a redirect into a single model-list entry.
func (s *Service) representativeExposedTarget(source string, supported []resolvedTarget, allow func(source string, target core.ModelSelector) bool) (resolvedTarget, bool) {
	for _, target := range supported {
		if allow == nil || allow(source, s.routed(target)) {
			return target, true
		}
	}
	return resolvedTarget{}, false
}
