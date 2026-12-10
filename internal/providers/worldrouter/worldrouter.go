// Package worldrouter provides WorldRouter integration.
package worldrouter

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://inference-api.worldrouter.ai/v1"

// Registration registers WorldRouter for API key discovery and provider construction.
var Registration = providers.Registration{
	Type: "worldrouter",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses WorldRouter's OpenAI-compatible chat and model listing endpoints.
type Provider struct {
	*openai.ChatCompatible
}

// New creates a WorldRouter provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "worldrouter",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// ListModels marks the models served by WorldRouter's chat completions endpoint.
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

// Embeddings fails locally because WorldRouter does not serve an embeddings endpoint.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, core.NewInvalidRequestError("worldrouter does not support embeddings", nil)
}
