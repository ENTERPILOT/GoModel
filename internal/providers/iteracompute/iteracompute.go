// Package iteracompute provides IteraCompute integration for GoModel.
//
// IteraCompute is an OpenAI- and Anthropic-compatible LLM API gateway serving
// frontier, reasoning, vision, audio, and video models under a single API key.
package iteracompute

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.iteracompute.com/v1"

// Registration registers IteraCompute for API key discovery and provider construction.
var Registration = providers.Registration{
	Type:                        "iteracompute",
	New:                         New,
	PassthroughSemanticEnricher: passthroughSemanticEnricher,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider implements core.Provider for IteraCompute using OpenAI-compatible
// chat completions, streaming, tool calling, model listing, and passthrough.
// Responses API requests are translated through chat completions.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates an IteraCompute provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "iteracompute",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// Embeddings returns an error because IteraCompute does not expose an embeddings endpoint.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, core.NewInvalidRequestError("iteracompute does not support embeddings", nil)
}
