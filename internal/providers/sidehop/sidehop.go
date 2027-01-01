// Package sidehop connects GoModel to Sidehop's OpenAI-compatible API.
package sidehop

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.sidehop.com/v1"

// Registration enables API key discovery and construction of Sidehop instances.
var Registration = providers.Registration{
	Type: "sidehop",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses the shared chat transport for chat completions and
// passthrough. Responses requests are translated to chat completions. Files
// and batches use the matching OpenAI routes. Model listing is overridden to
// keep the details Sidehop publishes.
type Provider struct {
	*openai.ChatCompatible
	*openai.BatchSurface
	*openai.FileSurface
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
	_ core.NativeBatchProvider = (*Provider)(nil)
	_ core.NativeFileProvider  = (*Provider)(nil)
)

// New creates a Sidehop provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	chat := openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "sidehop",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})
	return &Provider{
		ChatCompatible: chat,
		BatchSurface:   openai.NewBatchSurface(chat.Compatible()),
		FileSurface:    openai.NewFileSurface(chat.Compatible()),
	}
}

// Embeddings returns an error because Sidehop has no embeddings endpoint.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, core.NewInvalidRequestError("sidehop does not support embeddings", nil)
}
