// Package gmicloud provides GMI Cloud integration.
//
// GMI Cloud serves hosted models through an OpenAI-compatible API.
package gmicloud

import (
	"github.com/enterpilot/gomodel/internal/core"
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
