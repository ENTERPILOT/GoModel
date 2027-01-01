// Package deepseek provides DeepSeek API integration for the LLM gateway.
package deepseek

import (
	"context"
	"net/http"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.deepseek.com"

// Registration provides factory registration for the DeepSeek provider.
var Registration = providers.Registration{
	Type:                        "deepseek",
	New:                         New,
	PassthroughSemanticEnricher: passthroughSemanticEnricher,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider implements the core.Provider interface for DeepSeek. DeepSeek's
// API is OpenAI-compatible, so all transport goes through the shared
// chat-centric adapter. Its request hook handles reasoning-effort mapping and
// the DeepSeek compatibility rules in compat.go; DeepSeek does not expose an
// embeddings endpoint.
type Provider struct {
	*openai.ChatCompatible
}

var _ core.Provider = (*Provider)(nil)

// New creates a new DeepSeek provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{
		ChatCompatible: openai.NewChatCompatible(cfg.APIKey, opts, compatibleConfig(providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL))),
	}
}

func compatibleConfig(baseURL string) openai.CompatibleProviderConfig {
	return openai.CompatibleProviderConfig{
		ProviderName:            "deepseek",
		BaseURL:                 baseURL,
		SetHeaders:              setHeaders,
		AdaptChatRequestContext: adaptChatRequestWithContext(LoadJSONSchemaMode()),
	}
}

func setHeaders(req *http.Request, apiKey string) {
	providers.SetAuthHeaders(req, apiKey, providers.AuthHeaderConfig{
		AuthScheme:      "Bearer ",
		RequestIDHeader: "X-Request-Id",
	})
}

func adaptChatRequest(jsonSchemaMode JSONSchemaMode) func(*core.ChatRequest) (*core.ChatRequest, error) {
	withCtx := adaptChatRequestWithContext(jsonSchemaMode)
	return func(req *core.ChatRequest) (*core.ChatRequest, error) {
		return withCtx(context.Background(), req)
	}
}

// adaptChatRequestWithContext applies DeepSeek's reasoning-effort mapping
// (driven by ModelRuntimeTraits across both nested and flat spellings) and
// capability-gated compatibility adaptations.
func adaptChatRequestWithContext(jsonSchemaMode JSONSchemaMode) func(context.Context, *core.ChatRequest) (*core.ChatRequest, error) {
	return func(ctx context.Context, req *core.ChatRequest) (*core.ChatRequest, error) {
		if req == nil {
			return req, nil
		}
		adapted, _, err := providers.AdaptChatEffortFromTraits(ctx, req, "deepseek")
		if err != nil {
			return nil, err
		}
		return AdaptCompatibilityWithContext(ctx, adapted, "deepseek", jsonSchemaMode)
	}
}

func normalizeReasoningEffort(effort string) string {
	mapped, _ := core.CompileModelRuntimeTraits("deepseek", "deepseek-v4", nil).ClampEffort(effort)
	return mapped
}

// Embeddings returns an error because DeepSeek does not expose an embeddings endpoint.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, core.NewInvalidRequestError("deepseek does not support embeddings", nil)
}
