// Package straitly provides Straitly integration.
//
// Straitly is an OpenAI-compatible AI gateway: one API key covers Claude, GPT,
// Gemini, DeepSeek, Qwen and other models.
package straitly

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.straitly.ai/v1"

// Registration registers Straitly for API key discovery and provider construction.
var Registration = providers.Registration{
	Type: "straitly",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses Straitly's OpenAI-compatible chat completions and model
// listing endpoints. Responses API requests are translated to chat
// completions.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates a Straitly provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "straitly",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// ListModels marks the models served by Straitly's chat completions endpoint.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	list, err := p.ChatCompatible.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list.Data {
		model := &list.Data[i]
		if model.Metadata == nil {
			model.Metadata = &core.ModelMetadata{}
		}
		model.Metadata.Modes = []string{"chat"}
		model.Metadata.Categories = core.CategoriesForModes(model.Metadata.Modes)
	}
	return list, nil
}

// Embeddings fails locally because Straitly has no embeddings endpoint.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, core.NewInvalidRequestError("straitly does not support embeddings", nil)
}
