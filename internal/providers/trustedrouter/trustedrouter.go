// Package trustedrouter provides TrustedRouter integration for the LLM gateway.
package trustedrouter

import (
	"context"
	"io"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.trustedrouter.com/v1"

// Registration provides factory registration for the TrustedRouter provider.
var Registration = providers.Registration{
	Type: "trustedrouter",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider implements TrustedRouter's OpenAI-compatible API through the shared
// chat-centric adapter: chat completions and embeddings use the standard OpenAI
// routes, Responses requests go directly to TrustedRouter's stateless
// /responses endpoint, and ListModels decodes TrustedRouter's live catalog
// metadata. No response-lifecycle (retrieve/cancel/delete), batch, file, or
// audio interfaces are claimed, and neither is passthrough: TrustedRouter
// rejects the chunked request bodies the gateway forwards.
type Provider struct {
	*openai.ChatCompatible
}

var _ core.Provider = (*Provider)(nil)

// New creates a new TrustedRouter provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "trustedrouter",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// Passthrough returns an error: TrustedRouter rejects the chunked request
// bodies the gateway forwards on passthrough routes.
func (p *Provider) Passthrough(_ context.Context, _ *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	return nil, core.NewInvalidRequestError("trustedrouter does not support passthrough", nil)
}

// Responses forwards a Responses API request to TrustedRouter's native /responses endpoint.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	return p.Compatible().Responses(ctx, req)
}

// StreamResponses streams a Responses API request from TrustedRouter's native /responses endpoint.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	return p.Compatible().StreamResponses(ctx, req)
}
