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
	Type:                        "trustedrouter",
	New:                         New,
	PassthroughSemanticEnricher: providers.NewOpenAICompatibleSemanticEnricher("trustedrouter"),
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider implements TrustedRouter's OpenAI-compatible API through the shared
// chat-centric adapter: chat completions, embeddings, and passthrough use the
// standard OpenAI routes, Responses requests go directly to TrustedRouter's
// stateless /responses endpoint, and ListModels decodes TrustedRouter's live
// catalog metadata. No response-lifecycle (retrieve/cancel/delete), batch,
// file, or audio interfaces are claimed.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates a new TrustedRouter provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "trustedrouter",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// Responses forwards a Responses API request to TrustedRouter's native /responses endpoint.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	return p.Compatible().Responses(ctx, req)
}

// StreamResponses streams a Responses API request from TrustedRouter's native /responses endpoint.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	return p.Compatible().StreamResponses(ctx, req)
}
