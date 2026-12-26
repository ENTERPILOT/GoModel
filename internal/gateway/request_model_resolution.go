package gateway

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
)

type modelCountProvider interface {
	ModelCount() int
}

type inventoryLoadedProvider interface {
	HasLoadedInventory() bool
}

type providerModelRefresher interface {
	RefreshProviderModels(ctx context.Context, providerSelector string) (int, error)
}

type modelRefreshTargetResolver interface {
	ResolveRefreshTarget(requested core.RequestedModelSelector) (core.ModelSelector, bool, error)
}

type unlistedModelResolver interface {
	ResolveUnlistedModel(selector core.ModelSelector) (core.ModelSelector, string, bool)
}

type modelPolicyDenier interface {
	ModelExcludedByPolicy(selector core.ModelSelector) bool
}

// ResolveRequestModelOptions configures optional behavior of request model
// resolution. The zero value enforces strict catalog-only resolution, as used
// by chat, responses, and embeddings.
type ResolveRequestModelOptions struct {
	// AllowUnlisted permits a selector absent from the catalog to resolve
	// through the provider's unlisted-model policy without triggering an
	// on-demand catalog refresh. Callers opt in only on endpoints whose
	// providers serve unlisted IDs (e.g. System One / Decisions).
	AllowUnlisted bool
}

// ResolvedProviderName returns the configured provider instance name for a selector.
func ResolvedProviderName(provider core.RoutableProvider, selector core.ModelSelector, fallback string) string {
	fallback = strings.TrimSpace(fallback)
	if provider == nil {
		return fallback
	}
	if named, ok := provider.(core.ProviderNameResolver); ok {
		if providerName := strings.TrimSpace(named.GetProviderName(selector.QualifiedModel())); providerName != "" {
			return providerName
		}
	}
	// A model the catalog does not list (a pinned jev version) still belongs to
	// the provider its selector names, not to the fallback's.
	if providerName, providerType := configuredSelectorProvider(provider, selector); providerType != "" {
		return providerName
	}
	return fallback
}

// configuredSelectorProvider returns the provider a selector names explicitly
// and that provider's type, or empty strings when the selector names no
// configured provider.
func configuredSelectorProvider(provider core.RoutableProvider, selector core.ModelSelector) (string, string) {
	providerName := strings.TrimSpace(selector.Provider)
	named, ok := provider.(core.ProviderNameTypeResolver)
	if providerName == "" || !ok {
		return "", ""
	}
	providerType := strings.TrimSpace(named.GetProviderTypeForName(providerName))
	if providerType == "" {
		return "", ""
	}
	return providerName, providerType
}

// ResolvedWorkflowProviderName returns the configured provider name recorded in a resolution.
func ResolvedWorkflowProviderName(resolution *core.RequestModelResolution) string {
	if resolution == nil {
		return ""
	}
	if providerName := strings.TrimSpace(resolution.ProviderName); providerName != "" {
		return providerName
	}
	return strings.TrimSpace(resolution.ResolvedSelector.Provider)
}

// WorkflowProviderNameForType maps a provider type to its configured provider name when available.
func WorkflowProviderNameForType(provider core.RoutableProvider, providerType string) string {
	providerType = strings.TrimSpace(providerType)
	if providerType == "" || provider == nil {
		return ""
	}
	if named, ok := provider.(core.ProviderTypeNameResolver); ok {
		return strings.TrimSpace(named.GetProviderNameForType(providerType))
	}
	return ""
}

// ResolveRequestModelWithAuthorizer resolves and validates a requested selector
// against the routable model catalog.
func ResolveRequestModelWithAuthorizer(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver ModelResolver,
	authorizer ModelAuthorizer,
	requested core.RequestedModelSelector,
) (*core.RequestModelResolution, error) {
	return ResolveRequestModelWithOptions(ctx, provider, resolver, authorizer, requested, ResolveRequestModelOptions{})
}

// ResolveRequestModelWithOptions resolves and validates a requested selector
// with at most one on-demand catalog refresh and retry, optionally allowing
// unlisted model resolution according to opts.
func ResolveRequestModelWithOptions(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver ModelResolver,
	authorizer ModelAuthorizer,
	requested core.RequestedModelSelector,
	opts ResolveRequestModelOptions,
) (*core.RequestModelResolution, error) {
	requested = core.NewRequestedModelSelector(requested.Model, requested.ProviderHint)

	resolvedSelector, route, routePlan, aliasApplied, err := resolveExecutionRoute(ctx, provider, resolver, requested)
	refreshed := false
	refreshAndRetry := func() (bool, error) {
		if policyErr := policyExcludedError(provider, requested, resolvedSelector); policyErr != nil {
			return false, policyErr
		}
		if refreshed {
			return false, nil
		}
		var refreshErr error
		refreshed, refreshErr = refreshProviderModelsForResolution(ctx, provider, resolver, requested, resolvedSelector)
		if refreshErr != nil || !refreshed {
			return false, refreshErr
		}
		priorPlan := routePlan
		resolvedSelector, route, routePlan, aliasApplied, err = resolveExecutionRoute(ctx, provider, resolver, requested)
		if err != nil && !isLoadedEmptyCatalogErr(err, provider, opts) {
			return false, resolutionError(err)
		}
		routePlan = mergeRetriedPlanCost(priorPlan, routePlan)
		return true, nil
	}

	if err != nil && !isLoadedEmptyCatalogErr(err, provider, opts) {
		if ok, retryErr := refreshAndRetry(); retryErr != nil {
			return nil, retryErr
		} else if !ok {
			return nil, resolutionError(err)
		}
	}
	if resolvedSelector == (core.ModelSelector{}) {
		resolvedSelector, err = requested.Normalize()
		if err != nil {
			return nil, core.NewInvalidRequestError(err.Error(), err)
		}
	}

	if counted, ok := provider.(modelCountProvider); ok && counted.ModelCount() == 0 && !canResolveUnlistedOnEmpty(provider, opts) {
		if _, retryErr := refreshAndRetry(); retryErr != nil {
			return nil, retryErr
		}
		if counted.ModelCount() == 0 && !canResolveUnlistedOnEmpty(provider, opts) {
			return nil, core.NewProviderError("", http.StatusServiceUnavailable, "model registry not initialized: no models have been loaded yet, retry shortly", nil)
		}
	}

	resolvedSelector, unlistedProviderType, unlistedResolved := resolveUnlistedSelector(provider, resolvedSelector, opts)
	if !unlistedResolved && !provider.Supports(resolvedSelector.QualifiedModel()) {
		if ok, retryErr := refreshAndRetry(); retryErr != nil {
			return nil, retryErr
		} else if ok {
			resolvedSelector, unlistedProviderType, unlistedResolved = resolveUnlistedSelector(provider, resolvedSelector, opts)
		}
	}
	if !unlistedResolved && !provider.Supports(resolvedSelector.QualifiedModel()) {
		return nil, core.NewModelNotFoundError(resolvedSelector.QualifiedModel())
	}
	if authorizer != nil {
		if err := authorizer.ValidateModelAccess(ctx, requested, resolvedSelector); err != nil {
			return nil, err
		}
	}

	resolution := NewRequestModelResolution(ctx, provider, resolver, requested, resolvedSelector, route, routePlan, aliasApplied)
	if unlistedResolved {
		resolution.ProviderType = unlistedProviderType
		resolution.ProviderName = resolvedSelector.Provider
		resolution.CacheDerivedSelectors()
	}
	return resolution, nil
}

func policyExcludedError(provider core.RoutableProvider, requested core.RequestedModelSelector, sel core.ModelSelector) error {
	if sel == (core.ModelSelector{}) {
		norm, err := requested.Normalize()
		if err != nil {
			return nil
		}
		sel = norm
	}
	if denier, ok := provider.(modelPolicyDenier); ok && denier.ModelExcludedByPolicy(sel) {
		return core.NewModelNotFoundError(sel.QualifiedModel())
	}
	return nil
}

func canResolveUnlistedOnEmpty(provider core.RoutableProvider, opts ResolveRequestModelOptions) bool {
	loaded, ok := provider.(inventoryLoadedProvider)
	return opts.AllowUnlisted && ok && loaded.HasLoadedInventory()
}

func isLoadedEmptyCatalogErr(err error, provider core.RoutableProvider, opts ResolveRequestModelOptions) bool {
	gwErr, ok := errors.AsType[*core.GatewayError](err)
	return ok && gwErr.HTTPStatusCode() == http.StatusServiceUnavailable && canResolveUnlistedOnEmpty(provider, opts)
}

func resolveUnlistedSelector(provider core.RoutableProvider, sel core.ModelSelector, opts ResolveRequestModelOptions) (core.ModelSelector, string, bool) {
	if !opts.AllowUnlisted || provider.Supports(sel.QualifiedModel()) {
		return sel, "", false
	}
	unlisted, ok := provider.(unlistedModelResolver)
	if !ok {
		return sel, "", false
	}
	if candidate, providerType, ok := unlisted.ResolveUnlistedModel(sel); ok {
		return candidate, providerType, true
	}
	return sel, "", false
}

func mergeRetriedPlanCost(prior, next *core.ResolvedRoutePlan) *core.ResolvedRoutePlan {
	if prior == nil || prior.ClassifierCostUSD <= 0 {
		return next
	}
	if next == nil {
		return &core.ResolvedRoutePlan{
			BaselineModel:     prior.BaselineModel,
			ClassifierCostUSD: prior.ClassifierCostUSD,
		}
	}
	cloned := *next
	cloned.ClassifierCostUSD += prior.ClassifierCostUSD
	return &cloned
}

// NewRequestModelResolution populates a RequestModelResolution from an already
// resolved execution selector, virtual-model route, and optional RoutePlan.
func NewRequestModelResolution(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver ModelResolver,
	requested core.RequestedModelSelector,
	resolvedSelector core.ModelSelector,
	route []string,
	routePlan *core.ResolvedRoutePlan,
	aliasApplied bool,
) *core.RequestModelResolution {
	resolvedModel := resolvedSelector.QualifiedModel()
	providerType := ""
	if provider != nil && resolvedModel != "" {
		providerType = strings.TrimSpace(provider.GetProviderType(resolvedModel))
	}
	resolution := &core.RequestModelResolution{
		Requested:        requested,
		ResolvedSelector: resolvedSelector,
		ProviderType:     providerType,
		ProviderName:     ResolvedProviderName(provider, resolvedSelector, ""),
		AliasApplied:     aliasApplied,
		VirtualModelPath: route,
		RoutePlan:        routePlan,
	}
	if slowdownResolver, ok := resolver.(ModelSlowdownResolver); ok {
		resolution.Slowdown = slowdownResolver.ResolveSlowdown(ctx, requested, resolvedSelector)
	}
	if timeoutsResolver, ok := resolver.(ModelTimeoutsResolver); ok {
		resolution.Timeouts = timeoutsResolver.ResolveTimeouts(ctx, requested, resolvedSelector, route)
	}
	if retryResolver, ok := resolver.(ModelRetryRulesResolver); ok {
		resolution.RetryRules = retryResolver.ResolveRetryRules(ctx, requested, resolvedSelector, route)
	}
	resolution.CacheDerivedSelectors()
	return resolution
}

// resolutionError reports a failed model resolution. A typed gateway error
// keeps its status (the router answers 503 while the model registry is still
// empty, so clients retry); anything else is a selector the caller got wrong.
func resolutionError(err error) error {
	if gatewayErr, ok := errors.AsType[*core.GatewayError](err); ok {
		return gatewayErr
	}
	return core.NewInvalidRequestError(err.Error(), err)
}

func refreshProviderModelsForResolution(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver ModelResolver,
	requested core.RequestedModelSelector,
	resolvedSelector core.ModelSelector,
) (bool, error) {
	refresher, ok := provider.(providerModelRefresher)
	if !ok {
		return false, nil
	}

	providerSelector := strings.TrimSpace(resolvedSelector.Provider)
	if providerSelector == "" {
		if targetResolver, ok := resolver.(modelRefreshTargetResolver); ok {
			selector, ok, err := targetResolver.ResolveRefreshTarget(requested)
			if err != nil {
				return false, err
			}
			if ok {
				providerSelector = strings.TrimSpace(selector.Provider)
			}
		}
	}
	if providerSelector == "" {
		selector, err := requested.Normalize()
		if err != nil {
			return false, nil
		}
		providerSelector = strings.TrimSpace(selector.Provider)
	}
	if providerSelector == "" {
		return false, nil
	}

	_, err := refresher.RefreshProviderModels(ctx, providerSelector)
	return true, err
}

// ResolveExecutionSelector applies explicit and provider-owned selector
// resolution. ctx carries the effective request user path so a resolver that
// implements UserPathModelResolver can apply user_path-scoped redirects.
func ResolveExecutionSelector(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver ModelResolver,
	requested core.RequestedModelSelector,
) (core.ModelSelector, bool, error) {
	selector, _, _, aliasApplied, err := resolveExecutionRoute(ctx, provider, resolver, requested)
	return selector, aliasApplied, err
}

// ResolveExecutionRoute is ResolveExecutionSelector that also returns the
// virtual-model route routing took, outermost first, so per-route settings
// such as upstream timeouts follow the target that was actually chosen.
func ResolveExecutionRoute(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver ModelResolver,
	requested core.RequestedModelSelector,
) (core.ModelSelector, []string, error) {
	selector, route, _, _, err := resolveExecutionRoute(ctx, provider, resolver, requested)
	return selector, route, err
}

// ResolveExecutionPlan is ResolveExecutionRoute that also returns the optional
// ResolvedRoutePlan produced by a registered ext.RouteEngine.
func ResolveExecutionPlan(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver ModelResolver,
	requested core.RequestedModelSelector,
) (core.ModelSelector, []string, *core.ResolvedRoutePlan, error) {
	selector, route, routePlan, _, err := resolveExecutionRoute(ctx, provider, resolver, requested)
	return selector, route, routePlan, err
}

// resolveExecutionRoute is ResolveExecutionSelector that also returns the
// virtual-model route and optional RoutePlan a resolver reports.
func resolveExecutionRoute(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver ModelResolver,
	requested core.RequestedModelSelector,
) (core.ModelSelector, []string, *core.ResolvedRoutePlan, bool, error) {
	requested = core.NewRequestedModelSelector(requested.Model, requested.ProviderHint)

	var (
		resolvedSelector core.ModelSelector
		route            []string
		routePlan        *core.ResolvedRoutePlan
		aliasApplied     bool
		err              error
	)

	if resolver != nil {
		resolvedSelector, route, routePlan, aliasApplied, err = resolveRequestedModel(ctx, resolver, requested)
		if err != nil {
			return core.ModelSelector{}, nil, nil, false, err
		}
		requested = core.NewRequestedModelSelector(resolvedSelector.QualifiedModel(), "")
	}

	if providerResolver, ok := provider.(ModelResolver); ok {
		providerSelector, providerChanged, err := providerResolver.ResolveModel(requested)
		if err != nil {
			if resolvedSelector != (core.ModelSelector{}) {
				// Preserve alias targets so callers can refresh the concrete provider before retrying.
				return resolvedSelector, route, routePlan, aliasApplied, err
			}
			return core.ModelSelector{}, nil, nil, false, err
		}
		return providerSelector, route, routePlan, aliasApplied || providerChanged, nil
	}

	if resolvedSelector != (core.ModelSelector{}) {
		return resolvedSelector, route, routePlan, aliasApplied, nil
	}

	resolvedSelector, err = requested.Normalize()
	return resolvedSelector, route, routePlan, aliasApplied, err
}

// resolveRequestedModel resolves through a PlannedModelResolver,
// RoutedModelResolver, or UserPathModelResolver when implemented, falling back
// to the unscoped ModelResolver otherwise.
func resolveRequestedModel(ctx context.Context, resolver ModelResolver, requested core.RequestedModelSelector) (core.ModelSelector, []string, *core.ResolvedRoutePlan, bool, error) {
	if planned, ok := resolver.(PlannedModelResolver); ok {
		return planned.ResolveModelPlanForUserPath(ctx, requested)
	}
	if routed, ok := resolver.(RoutedModelResolver); ok {
		selector, route, changed, err := routed.ResolveModelRouteForUserPath(ctx, requested)
		return selector, route, nil, changed, err
	}
	if scoped, ok := resolver.(UserPathModelResolver); ok {
		selector, changed, err := scoped.ResolveModelForUserPath(ctx, requested)
		return selector, nil, nil, changed, err
	}
	selector, changed, err := resolver.ResolveModel(requested)
	return selector, nil, nil, changed, err
}
