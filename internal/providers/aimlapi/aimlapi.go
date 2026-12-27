// Package aimlapi provides AI/ML API integration for the LLM gateway.
package aimlapi

import (
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.aimlapi.com/v1"

// Registration provides factory registration for the AI/ML API provider.
var Registration = providers.Registration{
	Type: "aimlapi",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
	MCPServers: mcpServers,
}

// Provider implements AI/ML API's OpenAI-compatible API through the shared
// chat-centric adapter: chat completions, embeddings and passthrough use the
// standard OpenAI routes, Responses requests are translated through chat
// completions, and ListModels keeps only the chat and embedding entries of
// AI/ML API's mixed model catalog.
type Provider struct {
	*openai.ChatCompatible
}

var _ core.Provider = (*Provider)(nil)

// New creates a new AI/ML API provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "aimlapi",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}
