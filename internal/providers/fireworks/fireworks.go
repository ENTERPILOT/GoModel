// Package fireworks provides Fireworks AI API integration for the LLM gateway.
package fireworks

import (
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.fireworks.ai/inference/v1"

// Registration provides factory registration for the Fireworks AI provider.
var Registration = providers.Registration{
	Type: "fireworks",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider implements the core.Provider interface for Fireworks AI.
// Fireworks' inference API is OpenAI-compatible (chat completions, model
// listing, embeddings); model IDs are account-scoped paths such as
// "accounts/fireworks/models/llama-v3p1-8b-instruct" and pass through
// unchanged.
type Provider struct {
	*openai.ChatCompatible
}

var _ core.Provider = (*Provider)(nil)

// New creates a new Fireworks AI provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName:       "fireworks",
		BaseURL:            providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
		AdaptChatRequest:   adaptChatRequest,
		ChatRequestHeaders: chatRequestHeaders,
		// Fireworks documents the allowed_tools tool_choice on chat completions.
		ForwardAllowedTools: true,
	})}
}

// rejectedAssistantMembers are members OpenAI returns on an assistant message
// that Fireworks' message schema does not define. Replaying such a message
// fails with 400 "Extra inputs are not permitted" (verified November 2026).
// refusal, name and reasoning_content are accepted and stay.
var rejectedAssistantMembers = []string{"annotations", "audio", "function_call"}

// adaptChatRequest drops the members of a replayed assistant message that
// Fireworks rejects, and maps GoModel's nested reasoning shape (set by the
// Messages API's thinking and by clients sending reasoning.effort) onto the
// flat reasoning_effort field: Fireworks rejects "reasoning" but accepts
// reasoning_effort on its chat models.
func adaptChatRequest(req *core.ChatRequest) (*core.ChatRequest, error) {
	req = providers.DropMessageMembers(req, "assistant", rejectedAssistantMembers...)
	if req == nil || req.Reasoning == nil {
		return req, nil
	}
	effort := strings.TrimSpace(req.Reasoning.Effort)
	if effort == "" {
		return providers.DropReasoning(req), nil
	}
	return providers.AdaptReasoningEffortRequest(req, effort)
}
