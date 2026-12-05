package openai

import (
	"context"
	"net/http"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

// RootPassthrough is an embeddable facet for local servers that serve their
// OpenAI-compatible API under /v1 and their own endpoints (/health,
// /tokenize, ...) at the server root. It keeps a second client at the root
// next to compat's /v1 client and sends each passthrough request to whichever
// one serves its endpoint.
type RootPassthrough struct {
	compat     *CompatibleProvider
	root       *llmclient.Client
	v1Prefixes []string
}

// NewRootPassthrough builds the root client beside compat. The two share
// compat's keyring, name, and resilience settings, so root endpoints rotate
// keys and report errors exactly like the /v1 routes. v1Prefixes lists the
// endpoints the server serves under /v1; everything else goes to the root.
func NewRootPassthrough(compat *CompatibleProvider, opts providers.ProviderOptions, setHeaders func(*http.Request, string), v1Prefixes []string) *RootPassthrough {
	return &RootPassthrough{
		compat: compat,
		root: llmclient.NewWithOptionalHTTPClient(opts.HTTPClient, llmclient.Config{
			ProviderName:   compat.providerName,
			BaseURL:        providers.PassthroughBaseURL(compat.GetBaseURL()),
			Retry:          opts.Resilience.Retry,
			Hooks:          opts.Hooks,
			CircuitBreaker: opts.Resilience.CircuitBreaker,
		}, func(req *http.Request) {
			setHeaders(req, compat.keys.NextForContext(req.Context()))
		}),
		v1Prefixes: v1Prefixes,
	}
}

var _ core.PassthroughProvider = (*RootPassthrough)(nil)

// SetBaseURL points both the /v1 client and the root client at url.
func (s *RootPassthrough) SetBaseURL(url string) {
	s.compat.SetBaseURL(url)
	s.root.SetBaseURL(providers.PassthroughBaseURL(url))
}

// Passthrough routes an opaque request to the /v1 surface or the server root.
func (s *RootPassthrough) Passthrough(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("passthrough request is required", nil)
	}
	endpoint := providers.PassthroughEndpoint(req.Endpoint)
	if providers.UsesV1PassthroughBase(endpoint, s.v1Prefixes) {
		return s.compat.Passthrough(ctx, req)
	}
	return providers.ForwardPassthrough(ctx, s.root, endpoint, req)
}
