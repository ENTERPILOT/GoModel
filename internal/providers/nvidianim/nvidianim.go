// Package nvidianim provides NVIDIA NIM (build.nvidia.com) integration for the LLM gateway.
package nvidianim

import (
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://integrate.api.nvidia.com/v1"

// Registration provides factory registration for the NVIDIA NIM provider.
// The "nvidia-nim" type derives NVIDIA_NIM_API_KEY, NVIDIA_NIM_BASE_URL, and
// NVIDIA_NIM_MODELS.
var Registration = providers.Registration{
	Type: "nvidia-nim",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider implements NVIDIA NIM's OpenAI-compatible API through the shared
// chat-centric adapter: chat completions, embeddings, model listing, and
// passthrough go upstream unchanged, and Responses requests are translated
// through chat completions because NVIDIA serves no /responses route.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates a new NVIDIA NIM provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName:     "nvidia-nim",
		BaseURL:          providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
		AdaptChatRequest: adaptChatRequest,
	})}
}
