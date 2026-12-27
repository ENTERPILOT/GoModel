// Package gmicloud provides GMI Cloud integration.
//
// GMI Cloud serves hosted models through an OpenAI-compatible API.
package gmicloud

import (
	"context"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/modeldata"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.gmi-serving.com/v1"

// Registration registers GMI Cloud for API key discovery and provider
// construction.
var Registration = providers.Registration{
	Type: "gmicloud",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses GMI Cloud's OpenAI-compatible chat completions, embeddings and
// model listing endpoints. Responses API requests are translated to chat
// completions.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates a GMI Cloud provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "gmicloud",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// ListModels marks language models as chat-only, since Responses requests are
// translated to chat completions. GMI Cloud's listing does not report model
// types, so embedding and other non-chat models, recognized by ID, are left
// unmarked.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	list, err := p.ChatCompatible.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	for i := range list.Data {
		model := &list.Data[i]
		// laion/ holds CLIP embedding models, whose IDs do not say so.
		if modeldata.InferModesFromID(model.ID) != nil || strings.HasPrefix(model.ID, "laion/") {
			continue
		}
		if model.Metadata == nil {
			model.Metadata = &core.ModelMetadata{}
		}
		model.Metadata.Modes = []string{"chat"}
		model.Metadata.Categories = core.CategoriesForModes(model.Metadata.Modes)
	}
	return list, nil
}
