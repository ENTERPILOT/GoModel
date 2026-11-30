package trustedrouter

import (
	"context"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

type modelsResponse struct {
	Data []modelInfo `json:"data"`
}

type modelInfo struct {
	ID            string `json:"id"`
	Object        string `json:"object"`
	OwnedBy       string `json:"owned_by"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	Created       int64  `json:"created"`
	ContextLength int    `json:"context_length"`
	Architecture  struct {
		InputModalities  []string `json:"input_modalities"`
		OutputModalities []string `json:"output_modalities"`
	} `json:"architecture"`
	TopProvider struct {
		ContextLength       int `json:"context_length"`
		MaxCompletionTokens int `json:"max_completion_tokens"`
	} `json:"top_provider"`
	SupportedParameters []string            `json:"supported_parameters"`
	Pricing             *modelPricing       `json:"pricing"`
	TrustedRouter       *trustedRouterFlags `json:"trustedrouter"`
}

type modelPricing struct {
	Prompt          string `json:"prompt"`
	Completion      string `json:"completion"`
	InputCacheRead  string `json:"input_cache_read"`
	InputCacheWrite string `json:"input_cache_write"`
}

type trustedRouterFlags struct {
	SupportsChat       bool `json:"supports_chat"`
	SupportsResponses  bool `json:"supports_responses"`
	SupportsEmbeddings bool `json:"supports_embeddings"`
}

// ListModels fetches TrustedRouter's live /models catalog and preserves model
// modes, context limits, capabilities, and per-token pricing. Entries that only
// expose surfaces this adapter does not implement (such as video, rerank,
// decision, image-only, or audio-only models) are skipped.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var upstream modelsResponse
	if err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: "/models",
	}, &upstream); err != nil {
		return nil, core.MarkModelListingUnsupported(err)
	}
	return providers.ModelList(upstream.Data, modelInfo.toCore), nil
}

func (m modelInfo) toCore() core.Model {
	id := strings.TrimSpace(m.ID)
	if id == "" {
		return core.Model{}
	}
	metadata, servable := m.metadata()
	if !servable {
		return core.Model{}
	}
	ownedBy := strings.TrimSpace(m.OwnedBy)
	if ownedBy == "" {
		ownedBy = "trustedrouter"
	}
	return core.Model{
		ID:       id,
		Object:   providers.ModelObject(m.Object),
		OwnedBy:  ownedBy,
		Created:  m.Created,
		Metadata: metadata,
	}
}

func (m modelInfo) metadata() (*core.ModelMetadata, bool) {
	modes, servable := m.modes()
	if !servable {
		return nil, false
	}
	meta := &core.ModelMetadata{
		DisplayName:  strings.TrimSpace(m.Name),
		Description:  strings.TrimSpace(m.Description),
		Capabilities: m.capabilities(),
		Pricing:      m.Pricing.toCore(),
	}
	if len(modes) > 0 {
		meta.Modes = modes
		meta.Categories = core.CategoriesForModes(modes)
	}
	contextWindow := m.ContextLength
	if contextWindow <= 0 {
		contextWindow = m.TopProvider.ContextLength
	}
	if contextWindow > 0 {
		meta.ContextWindow = new(contextWindow)
	}
	if m.TopProvider.MaxCompletionTokens > 0 {
		meta.MaxOutputTokens = new(m.TopProvider.MaxCompletionTokens)
	}
	if len(meta.Modes) == 0 && meta.ContextWindow == nil && meta.MaxOutputTokens == nil &&
		meta.Pricing == nil && meta.Capabilities == nil &&
		meta.DisplayName == "" && meta.Description == "" {
		return nil, true
	}
	return meta, true
}

// modes maps TrustedRouter's per-endpoint support flags (or architecture output
// modalities when the trustedrouter block is omitted) onto GoModel modes.
// Returning false drops entries whose endpoints are outside this adapter.
func (m modelInfo) modes() ([]string, bool) {
	if m.TrustedRouter != nil {
		var modes []string
		if m.TrustedRouter.SupportsChat {
			modes = append(modes, "chat")
		}
		if m.TrustedRouter.SupportsResponses {
			modes = append(modes, "responses")
		}
		if m.TrustedRouter.SupportsEmbeddings {
			modes = append(modes, "embedding")
		}
		if len(modes) == 0 {
			return nil, false
		}
		return modes, true
	}
	if len(m.Architecture.OutputModalities) == 0 {
		return nil, true
	}
	var hasText, hasEmbeddings bool
	for _, modality := range m.Architecture.OutputModalities {
		switch strings.ToLower(strings.TrimSpace(modality)) {
		case "text":
			hasText = true
		case "embeddings":
			hasEmbeddings = true
		}
	}
	var modes []string
	if hasText {
		modes = append(modes, "chat", "responses")
	}
	if hasEmbeddings {
		modes = append(modes, "embedding")
	}
	if len(modes) == 0 {
		return nil, false
	}
	return modes, true
}

func (m modelInfo) capabilities() map[string]bool {
	var capabilities map[string]bool
	for _, param := range m.SupportedParameters {
		switch strings.ToLower(strings.TrimSpace(param)) {
		case "tools", "tool_choice", "parallel_tool_calls", "reasoning", "thinking",
			"structured_outputs", "response_format", "web_search_options":
			capabilities = providers.SetCapability(capabilities, param, true)
		case "reasoning_effort":
			capabilities = providers.SetCapability(capabilities, "reasoning", true)
		}
	}
	return providers.CapabilitiesFromInputModalities(capabilities, m.Architecture.InputModalities)
}

func (p *modelPricing) toCore() *core.ModelPricing {
	if p == nil {
		return nil
	}
	input, hasInput := providers.PerTokenRateToMtok(p.Prompt)
	output, hasOutput := providers.PerTokenRateToMtok(p.Completion)
	if !hasInput && !hasOutput {
		return nil
	}
	pricing := &core.ModelPricing{Currency: "USD"}
	if hasInput {
		pricing.InputPerMtok = new(input)
	}
	if hasOutput {
		pricing.OutputPerMtok = new(output)
	}
	if cached, ok := providers.PerTokenRateToMtok(p.InputCacheRead); ok {
		pricing.CachedInputPerMtok = new(cached)
	}
	if write, ok := providers.PerTokenRateToMtok(p.InputCacheWrite); ok {
		pricing.CacheWritePerMtok = new(write)
	}
	return pricing
}
