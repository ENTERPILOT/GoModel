package server

import (
	"context"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/usage"
)

// modelCallService is the shared core of the non-ingress-managed model
// endpoints (audio, images): resolve and authorize the model, enforce budget,
// route to the provider, and record usage. Endpoint services embed it and add
// only their own transport handling.
type modelCallService struct {
	provider        core.RoutableProvider
	modelResolver   RequestModelResolver
	modelAuthorizer RequestModelAuthorizer
	budgetChecker   BudgetChecker
	rateLimiter     RateLimiter
	// usageLogger and pricingResolver record per-call usage. These providers
	// return opaque or non-token payloads, so each service derives its own
	// usage entry and hands it to logUsage.
	usageLogger     usage.LoggerInterface
	pricingResolver usage.PricingResolver
}

// modelCallRoute carries the resolved routing identity for a single call,
// used to label its usage entry the same way the inference orchestrator does.
// selector is the fully resolved model, kept so callers can rewrite the outgoing
// request to the concrete provider model rather than the requested alias.
type modelCallRoute struct {
	selector     core.ModelSelector
	model        string
	providerType string
	providerName string
	requestID    string
	slowdown     float64
	routePlan    *core.ResolvedRoutePlan
}

// prepare resolves and authorizes the model, enforces budget, and stamps the
// request id, returning the context to dispatch with and the resolved route.
// Authorization runs on the fully resolved selector so model-override and
// user-path rules see the same concrete provider name as the inference orchestrator.
func (s *modelCallService) prepare(c *echo.Context, model, providerHint string) (context.Context, modelCallRoute, error) {
	selector, vmRoute, plan, err := s.authorizedSelector(c, model, providerHint)
	if err != nil {
		return nil, modelCallRoute{}, err
	}
	if err := enforceBudget(c, s.budgetChecker, rateLimitRoute{provider: selectorProviderName(s.provider, selector)}); err != nil {
		return nil, modelCallRoute{}, err
	}
	requestlog.EnrichEntry(c, selector.Model, "")
	applyRoutePlanResponse(c, plan)

	ctx, requestID := requestContextWithRequestID(c.Request())
	c.SetRequest(c.Request().WithContext(ctx))
	route := s.routeFor(selector, requestID)
	route.routePlan = plan
	// Stamp the executed route so request log rows carry the resolved model and
	// provider, as the inference orchestrator does for chat.
	requestlog.EnrichEntryWithResolvedRoute(c, selector.QualifiedModel(), route.providerType, route.providerName)
	requested := core.NewRequestedModelSelector(model, providerHint)
	route.slowdown = resolveModelSlowdown(ctx, s.modelResolver, requested, selector)
	ctx = withModelTimeouts(ctx, s.modelResolver, requested, selector, vmRoute)
	ctx = withModelRetryRules(ctx, s.modelResolver, requested, selector, vmRoute)
	return ctx, route, nil
}

// authorizedSelector resolves the requested model (aliases, virtual models)
// and checks the caller may use the resolved selector. Resolution failures
// (unknown alias, registry not ready, malformed selector) surface instead of
// authorizing an unresolved selector.
func (s *modelCallService) authorizedSelector(c *echo.Context, model, providerHint string) (core.ModelSelector, []string, *core.ResolvedRoutePlan, error) {
	selector, route, plan, err := resolveServiceModelPlan(c.Request().Context(), s.provider, s.modelResolver, model, providerHint)
	if err != nil {
		return core.ModelSelector{}, nil, nil, err
	}
	if s.modelAuthorizer != nil {
		if err := s.modelAuthorizer.ValidateModelAccess(c.Request().Context(), core.NewRequestedModelSelector(model, providerHint), selector); err != nil {
			return core.ModelSelector{}, nil, nil, err
		}
	}
	return selector, route, plan, nil
}

// routeFor maps a resolved selector to its canonical provider type and concrete
// instance name. The name falls back to the selector's provider when the router
// exposes no name resolver.
func (s *modelCallService) routeFor(selector core.ModelSelector, requestID string) modelCallRoute {
	qualified := selector.QualifiedModel()
	route := modelCallRoute{
		selector:     selector,
		model:        selector.Model,
		providerType: s.provider.GetProviderType(qualified),
		providerName: selectorProviderName(s.provider, selector),
		requestID:    requestID,
	}
	return route
}

// selectorProviderName returns the concrete provider instance name for a
// resolved selector, falling back to the selector's provider when the router
// exposes no name resolver.
func selectorProviderName(provider core.RoutableProvider, selector core.ModelSelector) string {
	if resolver, ok := provider.(core.ProviderNameResolver); ok {
		if name := resolver.GetProviderName(selector.QualifiedModel()); name != "" {
			return name
		}
	}
	return selector.Provider
}

// logUsage records one usage entry for a routed call when usage tracking is on.
// It mirrors the inference orchestrator: resolve pricing, extract the entry, then
// stamp the concrete provider name and user path before the non-blocking write.
func (s *modelCallService) logUsage(ctx context.Context, route modelCallRoute, extract func(*core.ModelPricing) *usage.UsageEntry) {
	if s.usageLogger == nil || !s.usageLogger.Config().Enabled {
		return
	}
	var pricing *core.ModelPricing
	pricingProvider := route.providerName
	if pricingProvider == "" {
		pricingProvider = route.providerType
	}
	if s.pricingResolver != nil {
		pricing = s.pricingResolver.ResolvePricing(route.model, pricingProvider)
	}
	entry := extract(pricing)
	if entry == nil {
		return
	}
	entry.ProviderName = strings.TrimSpace(route.providerName)
	entry.RoutedModel = strings.TrimSpace(route.model)
	entry.Operation = core.GenAIOperationFromContext(ctx).Name()
	entry.UserPath = core.UserPathFromContext(ctx)
	entry.SessionID = core.SessionIDFromContext(ctx)
	entry.AuthKeyID = core.GetAuthKeyID(ctx)
	entry.Labels = core.RequestLabelsFromContext(ctx)
	if route.routePlan != nil {
		if src, strat := strings.TrimSpace(route.routePlan.OwnerSource), strings.TrimSpace(route.routePlan.Strategy); src != "" || strat != "" {
			entry.RouteOrigin = &usage.RouteOrigin{Source: src, Strategy: strat}
		}
	}
	if route.routePlan != nil && route.routePlan.BaselineModel != "" {
		baselinePricing := usage.ResolveRoutingBaselinePricing(s.pricingResolver, route.routePlan.BaselineModel, pricingProvider)
		actualType := strings.TrimSpace(route.providerType)
		if actualType == "" {
			actualType = usage.ResolveCanonicalProviderType(s.pricingResolver, entry.Provider)
		}
		baselineType := usage.ResolveRoutingBaselineProviderType(s.pricingResolver, route.routePlan.BaselineModel, actualType)
		usage.ApplyRoutingSavings(entry, route.routePlan.BaselineModel, baselinePricing, route.routePlan.ClassifierCostUSD, baselineType, actualType)
	}
	usage.ReportCost(ctx, s.usageLogger, entry)
	s.usageLogger.Write(entry)
}
