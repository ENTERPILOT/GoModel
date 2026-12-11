// Package atlara provides Atlara integration.
//
// Atlara is a local-first, OpenAI-compatible AI API: the Atlara desktop app
// runs open models on your own computer, and the same API serves them in the
// cloud.
package atlara

import (
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.atlara.ai/v1"

// Registration registers Atlara for API key discovery and provider construction.
var Registration = providers.Registration{
	Type: "atlara",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses Atlara's OpenAI-compatible chat completions, embeddings and
// model listing endpoints. Responses API requests are translated to chat
// completions.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates an Atlara provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "atlara",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}
