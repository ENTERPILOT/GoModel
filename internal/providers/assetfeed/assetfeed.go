// Package assetfeed provides AssetFeed models API integration.
package assetfeed

import (
	"context"
	"io"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.assetfeed.com/api/v1/models"

// Registration registers AssetFeed for API key discovery and provider construction.
var Registration = providers.Registration{
	Type: "assetfeed",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses AssetFeed's OpenAI-compatible embeddings, chat (OCR) and model listing endpoints.
type Provider struct {
	*openai.ChatCompatible
}

// New creates an AssetFeed provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "assetfeed",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// StreamChatCompletion fails locally because AssetFeed chat (OCR) is non-streaming only.
func (p *Provider) StreamChatCompletion(_ context.Context, _ *core.ChatRequest) (io.ReadCloser, error) {
	return nil, core.NewInvalidRequestError("assetfeed does not support streaming chat completions; send stream=false", nil)
}

// StreamResponses fails locally for the same reason: Responses are translated to streaming chat.
func (p *Provider) StreamResponses(_ context.Context, _ *core.ResponsesRequest) (io.ReadCloser, error) {
	return nil, core.NewInvalidRequestError("assetfeed does not support streaming responses; send stream=false", nil)
}

// ListModels sets each model's mode and drops the reranker: GoModel has no rerank route.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	list, err := p.ChatCompatible.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	kept := list.Data[:0]
	for _, model := range list.Data {
		var modes []string
		switch {
		case strings.Contains(model.ID, "rerank"):
			continue
		case strings.Contains(model.ID, "embed"):
			modes = []string{"embedding"}
		default:
			modes = []string{"chat"}
		}
		if model.Metadata == nil {
			model.Metadata = &core.ModelMetadata{}
		}
		model.Metadata.Modes = modes
		model.Metadata.Categories = core.CategoriesForModes(modes)
		kept = append(kept, model)
	}
	list.Data = kept
	return list, nil
}
