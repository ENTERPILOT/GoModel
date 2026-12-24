package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

// RequestModelResolver resolves raw request selectors into concrete model
// selectors before provider execution.
type RequestModelResolver = gateway.ModelResolver

// RequestFailoverResolver resolves alternate concrete model selectors for a
// translated request after the primary selector has already been resolved.
type RequestFailoverResolver = gateway.FailoverResolver

func workflowProviderNameForType(provider core.RoutableProvider, providerType string) string {
	return gateway.WorkflowProviderNameForType(provider, providerType)
}

func resolveRequestModelWithAuthorizer(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver RequestModelResolver,
	authorizer RequestModelAuthorizer,
	requested core.RequestedModelSelector,
) (*core.RequestModelResolution, error) {
	return gateway.ResolveRequestModelWithAuthorizer(ctx, provider, resolver, authorizer, requested)
}

// resolveServiceModel maps a requested model to the concrete provider selector:
// virtual-model (alias) resolution first, then the provider registry. It is the
// same two-step gateway.ResolveExecutionSelector performs for chat, responses,
// and embeddings.
//
// The audio and realtime endpoints do not run the workflow middleware — their
// operations are absent from resolveWorkflow — so ensureRequestModelResolution
// never runs for them and they must resolve here instead. Resolving against the
// provider alone (the Router) only canonicalizes concrete registry ids and
// leaves an alias untouched, which then fails the downstream provider lookup.
//
// ctx must carry the effective request user path so user_path-scoped redirects
// apply. A nil resolver degrades to provider-only resolution.
func resolveServiceModel(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver RequestModelResolver,
	model, providerHint string,
) (core.ModelSelector, error) {
	selector, _, err := resolveServiceModelRoute(ctx, provider, resolver, model, providerHint)
	return selector, err
}

// resolveServiceModelRoute is resolveServiceModel that also returns the
// virtual-model route routing took, outermost first.
func resolveServiceModelRoute(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver RequestModelResolver,
	model, providerHint string,
) (core.ModelSelector, []string, error) {
	selector, route, _, err := resolveServiceModelPlan(ctx, provider, resolver, model, providerHint)
	return selector, route, err
}

// resolveServiceModelPlan is resolveServiceModelRoute that also returns the
// optional ResolvedRoutePlan produced by a registered ext.RouteEngine.
func resolveServiceModelPlan(
	ctx context.Context,
	provider core.RoutableProvider,
	resolver RequestModelResolver,
	model, providerHint string,
) (core.ModelSelector, []string, *core.ResolvedRoutePlan, error) {
	// Parse first so a malformed selector is a 400 rather than whatever the
	// resolver chain reports for it.
	if _, err := core.ParseModelSelector(model, providerHint); err != nil {
		return core.ModelSelector{}, nil, nil, core.NewInvalidRequestError(err.Error(), err)
	}
	return gateway.ResolveExecutionPlan(ctx, provider, resolver, core.NewRequestedModelSelector(model, providerHint))
}

func isValidHTTPHeaderToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
			continue
		}
		switch b {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func applyRouteResponseHeaders(dst http.Header, headers map[string]string) {
	if dst == nil || len(headers) == 0 {
		return
	}
	for k, v := range headers {
		trimmedKey := strings.TrimSpace(k)
		if !isValidHTTPHeaderToken(trimmedKey) || strings.ContainsAny(v, "\r\n\x00") {
			continue
		}
		canonical := http.CanonicalHeaderKey(trimmedKey)
		if skipPassthroughHeader(canonical) {
			continue
		}
		switch canonical {
		case "Content-Type", "Content-Encoding", "Cache-Control", "Location":
			continue
		}
		dst.Set(canonical, v)
	}
}

func applyRoutePlanResponse(c *echo.Context, plan *core.ResolvedRoutePlan) {
	if c == nil || plan == nil {
		return
	}
	applyRouteResponseHeaders(c.Response().Header(), plan.ResponseHeaders)
	requestlog.EnrichEntryWithRoutePlan(c, plan)
}

func storeRequestModelResolution(c *echo.Context, resolution *core.RequestModelResolution) {
	if c == nil || resolution == nil {
		return
	}

	ctx := c.Request().Context()
	if workflow := core.GetWorkflow(ctx); workflow != nil {
		cloned := *workflow
		cloned.ProviderType = resolution.ProviderType
		cloned.Resolution = resolution
		ctx = core.WithWorkflow(ctx, &cloned)
		c.SetRequest(c.Request().WithContext(ctx))
		requestlog.EnrichEntryWithWorkflow(c, &cloned)
	}
	if resolution.RoutePlan != nil && len(resolution.RoutePlan.ResponseHeaders) > 0 {
		applyRouteResponseHeaders(c.Response().Header(), resolution.RoutePlan.ResponseHeaders)
	}
	if core.GetWorkflow(ctx) == nil && resolution.RoutePlan != nil {
		requestlog.EnrichEntryWithRoutePlan(c, resolution.RoutePlan)
	}
	if env := core.GetWhiteBoxPrompt(ctx); env != nil {
		env.RouteHints.Model = resolution.ResolvedSelector.Model
		env.RouteHints.Provider = resolution.ResolvedSelector.Provider
	}
}

func ensureRequestModelResolution(c *echo.Context, provider core.RoutableProvider, resolver RequestModelResolver) (*core.RequestModelResolution, bool, error) {
	if c == nil {
		return nil, false, nil
	}
	if resolution := currentRequestModelResolution(c); resolution != nil {
		return resolution, true, nil
	}

	model, providerHint, parsed, err := selectorHintsForValidation(c)
	if err != nil || !parsed {
		return nil, parsed, err
	}
	model = modelOrPathDefault(c, resolver, model, providerHint)
	resolution, err := resolveAndStoreRequestModelResolution(c, provider, resolver, nil, model, providerHint)
	return resolution, true, err
}

func currentRequestModelResolution(c *echo.Context) *core.RequestModelResolution {
	if c == nil {
		return nil
	}
	if workflow := core.GetWorkflow(c.Request().Context()); workflow != nil {
		return workflow.Resolution
	}
	return nil
}

func resolveAndStoreRequestModelResolution(
	c *echo.Context,
	provider core.RoutableProvider,
	resolver RequestModelResolver,
	authorizer RequestModelAuthorizer,
	model, providerHint string,
) (*core.RequestModelResolution, error) {
	return resolveAndStoreRequestModelResolutionWithOptions(
		c, provider, resolver, authorizer, model, providerHint,
		gateway.ResolveRequestModelOptions{},
	)
}

func resolveAndStoreRequestModelResolutionWithOptions(
	c *echo.Context,
	provider core.RoutableProvider,
	resolver RequestModelResolver,
	authorizer RequestModelAuthorizer,
	model, providerHint string,
	opts gateway.ResolveRequestModelOptions,
) (*core.RequestModelResolution, error) {
	requested := core.NewRequestedModelSelector(model, providerHint)
	enrichRequestLogEntryWithRequestedModel(c, requested)

	resolution, err := gateway.ResolveRequestModelWithOptions(c.Request().Context(), provider, resolver, authorizer, requested, opts)
	if err != nil {
		return nil, err
	}
	storeRequestModelResolution(c, resolution)
	return resolution, nil
}

func enrichRequestLogEntryWithRequestedModel(c *echo.Context, requested core.RequestedModelSelector) {
	if c == nil {
		return
	}
	requested = core.NewRequestedModelSelector(requested.Model, requested.ProviderHint)
	if requested.Model == "" {
		return
	}
	if existing := core.GetWorkflow(c.Request().Context()); existing != nil {
		cloned := *existing
		cloned.Resolution = &core.RequestModelResolution{
			Requested: requested,
		}
		requestlog.EnrichEntryWithWorkflow(c, &cloned)
		return
	}
	requestlog.EnrichEntryWithRequestedModel(c, requested.RequestedQualifiedModel())
}
