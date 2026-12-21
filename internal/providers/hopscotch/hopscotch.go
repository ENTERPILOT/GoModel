// Package hopscotch provides Hopscotch integration.
//
// Hopscotch is an OpenAI-compatible LLM router: one API key reaches models from
// many providers, named with pinned provider/model IDs such as z-ai/glm-5.3.
package hopscotch

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.hopscotchlabs.ai/v1"

// Registration registers Hopscotch for API key discovery and provider construction.
var Registration = providers.Registration{
	Type: "hopscotch",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses Hopscotch's OpenAI-compatible chat completions and model
// listing endpoints. Responses API requests are translated to chat completions.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates a Hopscotch provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "hopscotch",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// Embeddings fails locally because this adapter serves chat models only.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, core.NewInvalidRequestError("the hopscotch adapter does not route embeddings", nil)
}
