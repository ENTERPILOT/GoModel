// Package entrim provides Entrim (https://entrim.ai) integration for the LLM
// gateway. Entrim is an EU-owned inference provider serving open models through
// an OpenAI-compatible API.
//
// Chat completions, streaming, embeddings, model listing, and passthrough use
// the shared OpenAI-compatible adapter. Entrim documents no native Responses
// endpoint, so Responses API requests are translated through chat completions.
package entrim

import (
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.entrim.ai/v1"

// Registration registers Entrim for API key discovery and provider construction.
var Registration = providers.Registration{
	Type: "entrim",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider implements Entrim's OpenAI-compatible API.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates an Entrim provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName:     "entrim",
		BaseURL:          providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
		AdaptChatRequest: adaptChatRequest,
	})}
}
