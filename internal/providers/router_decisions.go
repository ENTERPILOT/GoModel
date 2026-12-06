package providers

import (
	"context"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
)

// Decisions routes an OpenAI Decisions request by provider type. If
// req.ProviderName is set, routing prefers the named provider instance over
// the first registered provider of the given type.
func (r *Router) Decisions(ctx context.Context, providerType string, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	dp, err := decisionsProvider[core.DecisionsProvider](r, providerType, req, "does not support the decisions API")
	if err != nil {
		return nil, err
	}
	return dp.Decisions(ctx, req)
}

// GeminiDecisions routes a Gemini Decisions request, or a System One request
// a Gemini decision model answers, by provider type, preferring the provider
// instance req.ProviderName names as Decisions does.
func (r *Router) GeminiDecisions(ctx context.Context, providerType string, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	dp, err := decisionsProvider[core.GeminiDecisionsProvider](r, providerType, req, "does not serve Gemini's Decisions API")
	if err != nil {
		return nil, err
	}
	return dp.GeminiDecisions(ctx, req)
}

// decisionsProvider returns the provider a decision request goes to: the
// instance req.ProviderName names when it has capability P, and otherwise
// the first registered provider of the type, which is refused with
// unsupported when it lacks P.
func decisionsProvider[P any](r *Router, providerType string, req *core.PassthroughRequest, unsupported string) (P, error) {
	if providerName := requestedProviderName(req); providerName != "" {
		if dp, ok := r.providerByNameRegistry(providerName).(P); ok {
			return dp, nil
		}
	}
	provider, err := r.resolveProviderType(providerType)
	return assertProviderCapability[P](provider, err, func() error {
		return core.NewInvalidRequestError(providerType+" "+unsupported, nil)
	})
}

// DecisionsReadImages reports whether the named provider instance can answer
// a Decisions request with images. known is false when the provider does not
// say, which callers treat as reading them.
func (r *Router) DecisionsReadImages(providerName string) (readsImages, known bool) {
	reader, ok := r.providerByNameRegistry(strings.TrimSpace(providerName)).(core.DecisionImageReader)
	if !ok {
		return false, false
	}
	return reader.DecisionsReadImages(), true
}

// DecisionsProviderTypes returns the registered provider types that answer
// OpenAI Decisions requests.
func (r *Router) DecisionsProviderTypes() []string {
	return r.providerTypesSupporting(func(p core.Provider) bool {
		_, ok := p.(core.DecisionsProvider)
		return ok
	})
}
