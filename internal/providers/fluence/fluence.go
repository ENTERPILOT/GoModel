// Package fluence provides Fluence Inference integration.
//
// Fluence Inference is an OpenAI-compatible API for open and proprietary
// models, with model IDs in vendor/model form.
package fluence

import (
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.fluence.cloud/v1"

// Registration registers Fluence for API key discovery and provider construction.
var Registration = providers.Registration{
	Type: "fluence",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses Fluence's OpenAI-compatible chat completions, embeddings and
// model listing endpoints. Responses API requests are translated to chat
// completions.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates a Fluence provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "fluence",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}
