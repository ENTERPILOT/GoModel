// Package primeintellect connects GoModel to Prime Intellect's Prime
// Inference API. Chat completions, embeddings, model listing, and passthrough
// follow the OpenAI-compatible surface, while OpenAI Decisions requests
// (POST /v1/decisions) are translated to Prime Intellect's Evaluations API
// (POST /api/v1/evaluations) and back.
package primeintellect

import (
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.pinference.ai/api/v1"

// Registration enables API key discovery and construction of Prime Intellect
// provider instances.
var Registration = providers.Registration{
	Type: "primeintellect",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses the shared chat-compatible transport for chat completions,
// embeddings, and passthrough. Responses requests are translated to chat
// completions, model listing preserves Prime Intellect's catalog metadata,
// and Decisions requests are translated to /evaluations and back.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
	_ core.DecisionsProvider   = (*Provider)(nil)
)

// New creates a Prime Intellect provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "primeintellect",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}
