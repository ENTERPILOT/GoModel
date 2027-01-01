package virtualmodels

import (
	"context"
	"slices"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/modelselectors"
	"github.com/enterpilot/gomodel/internal/requestparams"
)

// normalizeReasoningEffort trims and lower-cases an override, rejecting values
// outside requestparams.ReasoningEffortLevels.
func normalizeReasoningEffort(effort string) (string, error) {
	return requestparams.NormalizeReasoningEffort("reasoning_effort", effort)
}

// setsOverrides reports whether the row forces anything onto requests: a
// reasoning effort, on the row or on one of its targets, or request
// parameters.
func (v VirtualModel) setsOverrides() bool {
	return v.ReasoningEffort != "" || len(v.Params) > 0 || len(v.DefaultParams) > 0 || v.setsTargetEffort()
}

// setsTargetEffort reports whether any target forces a reasoning effort.
func (v VirtualModel) setsTargetEffort() bool {
	return slices.ContainsFunc(v.Targets, func(target Target) bool { return target.ReasoningEffort != "" })
}

// overrides returns the row's per-request overrides.
func (v VirtualModel) overrides() requestparams.Overrides {
	return requestparams.Overrides{ReasoningEffort: v.ReasoningEffort, Defaults: v.DefaultParams, Params: v.Params}
}

// ResolveRequestOverrides returns what the operator configures for one
// provider attempt: the forced reasoning effort and parameter sets of the
// models on its route, bounded by the ceilings of the caller's user path. A
// zero value keeps the client's request. The ceilings belong to the caller,
// not to a model, so they are the same on every attempt of a request and
// bound whatever a virtual model forces, on itself or on one of its targets.
func (s *Service) ResolveRequestOverrides(
	ctx context.Context,
	resolution *core.RequestModelResolution,
	attempt core.ModelSelector,
) requestparams.Overrides {
	if s == nil || resolution == nil {
		return requestparams.Overrides{}
	}
	resolved := s.modelOverrides(ctx, resolution, attempt)
	if s.requestPolicy != nil {
		resolved.Ceilings = resolved.Ceilings.Tighten(s.requestPolicy.RequestCeilings(ctx))
	}
	if resolved.Ceilings.OutputTokens > 0 {
		resolved.Ceilings.ModelOutputTokens = s.modelOutputTokens(attempt)
	}
	return resolved
}

// modelOutputTokens returns the most output tokens the catalogue says the
// attempt's model produces, or 0 when it does not say.
func (s *Service) modelOutputTokens(attempt core.ModelSelector) int {
	if s.catalog == nil {
		return 0
	}
	model, ok := s.catalog.LookupModel(attempt.QualifiedModel())
	if !ok || model == nil || model.Metadata == nil || model.Metadata.MaxOutputTokens == nil {
		return 0
	}
	return *model.Metadata.MaxOutputTokens
}

// modelOverrides returns what the virtual models force on one provider
// attempt. Values layer from the outermost redirect to the concrete model,
// the deeper row winning: a policy on the concrete model the attempt goes to
// beats every redirect, and within a chain of redirects the one nearest the
// model beats the ones above it. The effort a redirect sets on one of its
// targets sits in between: it beats that redirect's own effort and loses to
// whatever the target names. Efforts replace; parameter sets merge per key.
// attempt is the concrete model of this attempt, which for a failover leg
// differs from the primary resolution. The primary attempt follows the route
// routing recorded on resolution; a failover leg, which carries only its
// concrete model, follows the first declared path to it.
func (s *Service) modelOverrides(
	ctx context.Context,
	resolution *core.RequestModelResolution,
	attempt core.ModelSelector,
) requestparams.Overrides {
	snap := s.snapshot()
	if !snap.overrides {
		return requestparams.Overrides{}
	}
	userPath := core.UserPathFromContext(ctx)
	var resolved requestparams.Overrides
	if !resolution.Requested.ExplicitProvider {
		resolved = snap.redirectOverridesFor(resolution, attempt, userPath)
	}
	return resolved.Layer(snap.policyOverrides(attempt, userPath))
}

// redirectOverridesFor layers the overrides of every redirect on the path
// from the requested name to attempt, outermost first, each followed by the
// effort it sets on the target the path leaves it by.
func (s *snapshot) redirectOverridesFor(resolution *core.RequestModelResolution, attempt core.ModelSelector, userPath string) requestparams.Overrides {
	var chain []*redirectEntry
	if len(resolution.VirtualModelPath) > 0 && attempt.QualifiedModel() == resolution.ResolvedSelector.QualifiedModel() {
		chain = s.routeChain(resolution.VirtualModelPath)
	} else if redirect, ok := s.findRedirect(resolution.Requested.Model, userPath, true); ok {
		if path, found := s.pathChain(redirect, attempt, userPath, nil); found {
			chain = path
		} else {
			chain = []*redirectEntry{redirect}
		}
	}
	var layered requestparams.Overrides
	for i, entry := range chain {
		layered = layered.Layer(entry.vm.overrides())
		var next *redirectEntry
		if i+1 < len(chain) {
			next = chain[i+1]
		}
		if effort := s.targetEffort(entry, next, attempt); effort != "" {
			layered.ReasoningEffort = effort
		}
	}
	return layered
}

// targetEffort returns the effort entry forces on the target a path leaves it
// by: the one chaining to next, the following redirect on the path, or, for
// the last redirect (next is nil), the concrete one attempt goes to. A target
// naming attempt's provider beats one declared without a provider, which
// matches the model on any provider: in [gpt-4o, azure/gpt-4o] the Azure
// attempt must not take the first target's effort.
func (s *snapshot) targetEffort(entry, next *redirectEntry, attempt core.ModelSelector) string {
	if !entry.targetEfforts {
		return ""
	}
	qualified := attempt.QualifiedModel()
	anyProvider, found := "", false
	for _, target := range entry.targets {
		// Names are compared first; only a match pays for the lookup that
		// tells a chained redirect from a concrete model of the same name.
		exact := target.qualified == qualified
		switch {
		case next != nil:
			if target.qualified != next.vm.Source {
				continue
			}
		case !exact && (found || target.selector.Provider != "" || target.selector.Model != attempt.Model):
			continue
		}
		if inner, _ := s.chained(entry.vm.Source, target); inner != next {
			continue
		}
		if next != nil || exact {
			return target.effort
		}
		anyProvider, found = target.effort, true
	}
	return anyProvider
}

// policyOverrides returns what the model policies force on attempt: the
// model-wide policy layered under the exact one, so the exact policy wins
// per key and an exact policy that sets only parameters does not hide a
// model-wide effort. Only those two scopes carry per-model values.
func (s *snapshot) policyOverrides(attempt core.ModelSelector, userPath string) requestparams.Overrides {
	var resolved requestparams.Overrides
	model := strings.TrimSpace(attempt.Model)
	if model != "" {
		if policy, ok := s.modelWide[model]; ok && userPathAllowed(userPath, policy.UserPaths) {
			resolved = resolved.Layer(policy.overrides())
		}
	}
	if key := modelselectors.ExactMatchKey(strings.TrimSpace(attempt.Provider), model); key != "" {
		if policy, ok := s.exact[key]; ok && userPathAllowed(userPath, policy.UserPaths) {
			resolved = resolved.Layer(policy.overrides())
		}
	}
	return resolved
}

// routeChain returns the redirect entries of a recorded route, outermost
// first, skipping sources that are no longer redirects.
func (s *snapshot) routeChain(path []string) []*redirectEntry {
	chain := make([]*redirectEntry, 0, len(path))
	for _, source := range path {
		if entry, ok := s.redirects[source]; ok {
			chain = append(chain, entry)
		}
	}
	return chain
}

// pathChain walks entry's targets, descending enabled chained redirects, to
// the concrete target matching attempt, and returns the redirects on that
// path outermost first. found is false when no target leads to attempt.
// When several paths lead to the same concrete model, the first declared one
// decides: a failover leg carries only its concrete model, not a path to it.
func (s *snapshot) pathChain(entry *redirectEntry, attempt core.ModelSelector, userPath string, above []*redirectEntry) (chain []*redirectEntry, found bool) {
	here := append(slices.Clone(above), entry)
	for _, target := range entry.targets {
		inner, chained := s.chained(entry.vm.Source, target)
		if !chained {
			if targetMatches(target, attempt) {
				return here, true
			}
			continue
		}
		if !inner.vm.Enabled || !userPathAllowed(userPath, inner.vm.UserPaths) {
			continue
		}
		if chain, found := s.pathChain(inner, attempt, userPath, here); found {
			return chain, true
		}
	}
	return nil, false
}

// targetMatches reports whether a concrete redirect target is the model an
// attempt goes to. A target declared without a provider matches the model on
// whichever provider the router picked for it.
func targetMatches(target resolvedTarget, attempt core.ModelSelector) bool {
	if target.qualified == attempt.QualifiedModel() {
		return true
	}
	return target.selector.Provider == "" && target.selector.Model == attempt.Model
}
