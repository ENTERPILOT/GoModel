package virtualmodels

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
)

// EnabledByDefault reports the process-wide model availability default.
func (s *Service) EnabledByDefault() bool {
	if s == nil {
		return true
	}
	return s.defaultEnabled
}

// EffectiveState resolves the compiled access state for one concrete selector.
func (s *Service) EffectiveState(selector core.ModelSelector) EffectiveState {
	return s.snapshot().effectiveState(selector)
}

// AllowsModel reports whether a request for requested may use selector, the
// model it resolved to or one of its failover targets. requested is the zero
// value when selector is not reached through a request's model name.
func (s *Service) AllowsModel(ctx context.Context, requested core.RequestedModelSelector, selector core.ModelSelector) bool {
	snap := s.snapshot()
	return s.allowsIn(ctx, snap, selector, s.requestedThrough(ctx, snap, requested, selector))
}

// allowsIn is AllowsModel against one snapshot, so a resolution checks every
// target against the same access rows it routes with. virtualModel is the
// virtual model the request names and reaches selector through, or "".
func (s *Service) allowsIn(ctx context.Context, snap *snapshot, selector core.ModelSelector, virtualModel string) bool {
	enabled, userPaths := snap.access(selector)
	if !enabled {
		return false
	}
	if len(userPaths) > 0 && !userPathAllowed(core.UserPathFromContext(ctx), userPaths) {
		return false
	}
	return s.subjectAllows(ctx, selector, virtualModel)
}

// subjectAllows applies the optional subject-side policy (auth key and
// user-path allowlists) after the model-side rows have passed.
func (s *Service) subjectAllows(ctx context.Context, selector core.ModelSelector, virtualModel string) bool {
	if s == nil || s.accessPolicy == nil {
		return true
	}
	return s.accessPolicy.AllowsModel(ctx, selector, virtualModel)
}

// requestedThrough returns the virtual model a request for requested reaches
// selector through, or "" when the request names none that applies to the
// caller or selector is not one of its targets. An allowlist that names the
// virtual model grants exactly those targets, so a name never widens access
// to a model the virtual model does not route to.
func (s *Service) requestedThrough(ctx context.Context, snap *snapshot, requested core.RequestedModelSelector, selector core.ModelSelector) string {
	if requested.ExplicitProvider {
		return ""
	}
	entry, ok := snap.findRedirect(requested.Model, core.UserPathFromContext(ctx), true)
	if !ok || !snap.reaches(entry, selector, s.routed) {
		return ""
	}
	return entry.vm.Source
}

// GrantedByName lists the virtual models a request carrying ctx may use only
// because an allowlist names them: a target is available that the request
// could not use by naming it directly. Sorted by name.
func (s *Service) GrantedByName(ctx context.Context) []string {
	snap := s.snapshot()
	userPath := core.UserPathFromContext(ctx)
	var granted []string
	for _, source := range snap.order {
		entry, ok := snap.findRedirect(source, userPath, true)
		if !ok {
			continue
		}
		for _, leaf := range snap.leafTargets(entry, s.catalog) {
			selector := s.routed(leaf)
			if !s.allowsIn(ctx, snap, selector, "") && s.allowsIn(ctx, snap, selector, source) {
				granted = append(granted, source)
				break
			}
		}
	}
	return granted
}

// ValidateModelAccess returns a typed request error when a request for
// requested may not use selector. See AllowsModel for requested.
func (s *Service) ValidateModelAccess(ctx context.Context, requested core.RequestedModelSelector, selector core.ModelSelector) error {
	snap := s.snapshot()
	enabled, userPaths := snap.access(selector)
	if !enabled {
		return core.NewInvalidRequestErrorWithStatus(
			http.StatusBadRequest,
			"requested model is not available",
			nil,
		).WithCode("model_access_denied")
	}
	if len(userPaths) == 0 || userPathAllowed(core.UserPathFromContext(ctx), userPaths) {
		if s.subjectAllows(ctx, selector, s.requestedThrough(ctx, snap, requested, selector)) {
			return nil
		}
	}
	return core.NewInvalidRequestErrorWithStatus(
		http.StatusBadRequest,
		"requested model is not available for this API key",
		nil,
	).WithCode("model_access_denied")
}

// ValidateProviderAccess checks a request that names a provider but no model,
// such as a passthrough call to a model-less endpoint, which acts on the
// whole provider account. Only the caller's allowlists apply: the key and
// every user-path policy must grant the whole provider ("provider/" or "/").
// Model-side rows describe single models, so they do not apply here.
func (s *Service) ValidateProviderAccess(ctx context.Context, provider string) error {
	provider = strings.TrimSpace(provider)
	if s.subjectAllows(ctx, core.ModelSelector{Provider: provider}, "") {
		return nil
	}
	return core.NewInvalidRequestErrorWithStatus(
		http.StatusBadRequest,
		fmt.Sprintf("this API key needs all of provider %q (%q) to call endpoints that name no model", provider, provider+"/"),
		nil,
	).WithCode("model_access_denied")
}

// FilterPublicModels removes models that are unavailable for the effective request user path.
func (s *Service) FilterPublicModels(ctx context.Context, models []core.Model) []core.Model {
	if s == nil || len(models) == 0 {
		return models
	}
	result := make([]core.Model, 0, len(models))
	for _, model := range models {
		selector, err := core.ParseModelSelector(model.ID, "")
		if err != nil {
			continue
		}
		if !s.AllowsModel(ctx, core.RequestedModelSelector{}, selector) {
			continue
		}
		result = append(result, model)
	}
	return result
}

func userPathAllowed(userPath string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	if _, ok := slices.BinarySearch(allowed, "/"); ok {
		return true
	}
	userPath, err := core.NormalizeUserPath(userPath)
	if err != nil || userPath == "" {
		return false
	}
	ancestors := core.UserPathAncestors(userPath)
	for _, candidate := range ancestors {
		if _, ok := slices.BinarySearch(allowed, candidate); ok {
			return true
		}
	}
	return false
}
