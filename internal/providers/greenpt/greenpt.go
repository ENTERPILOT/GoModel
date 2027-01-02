// Package greenpt connects GoModel to GreenPT's OpenAI-compatible API.
package greenpt

import (
	"context"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.greenpt.ai/v1"

// Registration enables API key discovery and construction of GreenPT instances.
var Registration = providers.Registration{
	Type: "greenpt",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses GreenPT's OpenAI-compatible chat completions, embeddings,
// model listing, and passthrough endpoints. Responses API requests are
// translated to chat completions.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates a GreenPT provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "greenpt",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// ListModels marks each discovered model's mode. GreenPT's /models entries
// carry no type, so the name decides: embedding and rerank models are told
// apart by name, and every other model is served through chat completions.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	list, err := p.ChatCompatible.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list.Data {
		model := &list.Data[i]
		id := strings.ToLower(model.ID)
		modes := []string{"chat"}
		switch {
		case strings.Contains(id, "rerank"):
			modes = []string{"rerank"}
		case strings.Contains(id, "embed"):
			modes = []string{"embedding"}
		}
		if model.Metadata == nil {
			model.Metadata = &core.ModelMetadata{}
		}
		model.Metadata.Modes = modes
		model.Metadata.Categories = core.CategoriesForModes(modes)
	}
	return list, nil
}
