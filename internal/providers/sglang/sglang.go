// Package sglang provides SGLang OpenAI-compatible API integration for the LLM gateway.
package sglang

import (
	"context"
	"io"
	"net/http"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "http://localhost:30000/v1"

// Registration provides factory registration for the SGLang provider.
var Registration = providers.Registration{
	Type:                        "sglang",
	New:                         New,
	PassthroughSemanticEnricher: passthroughSemanticEnricher,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL:  defaultBaseURL,
		AllowAPIKeyless: true,
		CredentialFields: []providers.CredentialField{
			{Name: providers.CredentialFieldAPIKeys},
			{Name: providers.CredentialFieldBaseURL},
			{Name: providers.CredentialFieldAPIMode, Advanced: true, Options: []string{apiModeAuto, apiModeNative, apiModeChatCompatible}},
		},
	},
}

// Provider implements the OpenAI-compatible SGLang surface explicitly and
// keeps a root client for SGLang-native endpoints such as /generate.
type Provider struct {
	compatible *openai.CompatibleProvider
	// RootPassthrough serves SetBaseURL and the routing behind Passthrough.
	*openai.RootPassthrough
	apiMode   string
	configErr error
}

var _ core.Provider = (*Provider)(nil)
var _ core.PassthroughProvider = (*Provider)(nil)

// New creates a new SGLang provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	apiMode, err := parseAPIMode(cfg.APIMode)
	if err != nil {
		err = configError(err)
	}
	compatible := openai.NewCompatibleProvider(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "sglang",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
		SetHeaders:   setHeaders,
	})
	return &Provider{
		apiMode:         apiMode,
		configErr:       err,
		compatible:      compatible,
		RootPassthrough: openai.NewRootPassthrough(compatible, opts, setHeaders, v1PassthroughPrefixes),
	}
}

func setHeaders(req *http.Request, apiKey string) {
	providers.SetAuthHeaders(req, apiKey, providers.AuthHeaderConfig{
		AuthScheme:      "Bearer ",
		RequestIDHeader: "X-Request-Id",
		OptionalAPIKey:  true,
	})
}

// ChatCompletion sends a chat completion request to SGLang.
func (p *Provider) ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	if p.configErr != nil {
		return nil, p.configErr
	}
	return p.compatible.ChatCompletion(ctx, req)
}

// StreamChatCompletion streams a chat completion request from SGLang.
func (p *Provider) StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	if p.configErr != nil {
		return nil, p.configErr
	}
	return p.compatible.StreamChatCompletion(ctx, req)
}

// ListModels retrieves the models served by SGLang.
// ListModels lists the served models, keeping the max_model_len SGLang
// reports per entry as the context window.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	if p.configErr != nil {
		return nil, p.configErr
	}
	return p.compatible.ListModelsWithMaxModelLen(ctx)
}

// Responses sends an OpenAI Responses API request to SGLang, through
// /v1/responses or translated to chat completions as api_mode selects.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	if p.configErr != nil {
		return nil, p.configErr
	}
	if p.responsesViaChat(req) {
		return providers.ResponsesViaChat(ctx, p, req, "sglang")
	}
	return p.compatible.Responses(ctx, req)
}

// StreamResponses streams an OpenAI Responses API request from SGLang,
// through /v1/responses or translated to chat completions as api_mode selects.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	if p.configErr != nil {
		return nil, p.configErr
	}
	if p.responsesViaChat(req) {
		return providers.StreamResponsesViaChat(ctx, p, req, "sglang")
	}
	return p.compatible.StreamResponses(ctx, req)
}

// Embeddings sends an embeddings request to SGLang.
func (p *Provider) Embeddings(ctx context.Context, req *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	if p.configErr != nil {
		return nil, p.configErr
	}
	return p.compatible.Embeddings(ctx, req)
}

// Passthrough routes opaque requests to either SGLang's /v1 API or its native root API.
func (p *Provider) Passthrough(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	if p.configErr != nil {
		return nil, p.configErr
	}
	return p.RootPassthrough.Passthrough(ctx, req)
}

// v1PassthroughPrefixes are the paths sglang serves from its
// OpenAI-compatible /v1 surface; everything else goes to its root paths.
var v1PassthroughPrefixes = []string{
	"/models",
	"/chat/completions",
	"/responses",
	"/completions",
	"/embeddings",
	"/rerank",
	"/tokenize",
	"/audio",
	"/files",
	"/batches",
}
