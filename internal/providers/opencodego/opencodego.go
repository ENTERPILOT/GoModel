// Package opencodego provides OpenCode Zen (Go subscription) integration for
// the LLM gateway.
package opencodego

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/anthropic"
	"github.com/enterpilot/gomodel/internal/providers/deepseek"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

// defaultBaseURL is the OpenCode Zen "Go" endpoint. Its /chat/completions and
// /models routes are OpenAI-compatible (Bearer auth); its /messages route is
// Anthropic-native (x-api-key auth). Override with OPENCODE_GO_BASE_URL.
const defaultBaseURL = "https://opencode.ai/zen/go/v1"

// messagesModelsEnvVar names a comma-separated override list of model IDs that
// must be routed to the Anthropic-native /messages endpoint. When unset, routing
// is driven by model endpoint metadata ("/v1/messages" in models.json).
const messagesModelsEnvVar = "OPENCODE_GO_MESSAGES_MODELS"

// Registration provides factory registration for the OpenCode Go provider.
// The "opencode_go" type derives OPENCODE_GO_API_KEY, OPENCODE_GO_BASE_URL, and
// OPENCODE_GO_MODELS by convention.
var Registration = providers.Registration{
	Type: "opencode_go",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// messagesProvider is the subset of the Anthropic provider OpenCode Go reuses
// to translate canonical chat requests onto the Anthropic-native /messages
// endpoint.
type messagesProvider interface {
	ChatCompletion(context.Context, *core.ChatRequest) (*core.ChatResponse, error)
	StreamChatCompletion(context.Context, *core.ChatRequest) (io.ReadCloser, error)
}

// Provider implements the core.Provider interface for OpenCode Go.
//
// OpenCode Zen exposes two upstream dialects behind one base URL: OpenAI-style
// /chat/completions (most models) and Anthropic-style /messages (a few models
// rejected by /chat/completions). The embedded ChatCompatible handles the
// former; chat requests for models in messagesModels are delegated to an
// Anthropic provider pinned to the same base URL, mirroring how GoModel already
// serves /v1/messages for native Anthropic. Both paths normalize to the
// canonical OpenAI-shaped response, so callers see one consistent surface.
type Provider struct {
	*openai.ChatCompatible
	messages       messagesProvider
	messagesModels map[string]struct{}
	hasEnvOverride bool
	// headers yields the session/client identification headers (session.go).
	// Typed requests receive them through the ChatCompatible and Anthropic
	// hooks; Passthrough merges them under the caller's opaque headers.
	headers func(context.Context) http.Header
	// defaultEffort is the effort injected into requests that set none.
	defaultEffort string
}

var (
	_ core.Provider                        = (*Provider)(nil)
	_ core.ModelExtraContentVendorResolver = (*Provider)(nil)
)

// New creates a new OpenCode Go provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	baseURL := providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL)
	headers := requestHeaders(loadSessionHeaderEnabled())
	defaultEffort := loadDefaultReasoningEffort()
	chat := openai.NewChatCompatible(cfg.APIKey, opts, compatibleConfig(baseURL, headers, defaultEffort))
	// opts carries the shared keyring, so the /messages client rotates in step
	// with the chat client above rather than pinning the primary key.
	messages := anthropic.New(providers.ProviderConfig{APIKey: cfg.APIKey, APIKeys: cfg.APIKeys, BaseURL: baseURL}, opts)
	if native, ok := messages.(*anthropic.Provider); ok {
		native.SetRequestHeaders(headers)
	}
	messagesModels, hasOverride := loadMessagesModels()
	return &Provider{
		ChatCompatible: chat,
		messages:       messages,
		messagesModels: messagesModels,
		hasEnvOverride: hasOverride,
		headers:        headers,
		defaultEffort:  defaultEffort,
	}
}

// compatibleConfig describes the OpenAI-compatible /chat/completions half of
// the provider. The AdaptChatRequest hook carries OpenCode Zen's reasoning
// quirk (see reasoning.go) plus DeepSeek's rules for DeepSeek models (see
// deepseek.go), and ChatRequestHeaders its session/client identification
// headers (see session.go), so /v1/responses picks them up through
// ResponsesViaChat as well.
func compatibleConfig(baseURL string, headers func(context.Context) http.Header, defaultEffort string) openai.CompatibleProviderConfig {
	return openai.CompatibleProviderConfig{
		ProviderName:            "opencode_go",
		BaseURL:                 baseURL,
		AdaptChatRequestContext: chatRequestAdapter(defaultEffort, deepseek.LoadJSONSchemaMode()),
		ChatRequestHeaders:      chatRequestHeaders(headers),
	}
}

// loadMessagesModels returns the explicit OPENCODE_GO_MESSAGES_MODELS override
// set when configured; otherwise per-model endpoint metadata decides.
func loadMessagesModels() (map[string]struct{}, bool) {
	override := strings.TrimSpace(os.Getenv(messagesModelsEnvVar))
	if override == "" {
		return nil, false
	}
	ids := strings.Split(override, ",")
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			set[id] = struct{}{}
		}
	}
	return set, len(set) > 0
}

// usesMessages reports whether a model must be served through the Anthropic
// /messages endpoint.
func (p *Provider) usesMessages(model string) bool {
	return p.usesMessagesWithContext(context.Background(), model)
}

func (p *Provider) usesMessagesWithContext(ctx context.Context, model string) bool {
	bare := model
	if i := strings.LastIndex(bare, "/"); i >= 0 {
		bare = bare[i+1:]
	}
	if p.hasEnvOverride {
		_, ok := p.messagesModels[model]
		if !ok {
			_, ok = p.messagesModels[bare]
		}
		return ok
	}
	return core.ResolveModelTraits(ctx, "opencode_go", model).Has(core.TraitSupportsMessagesEndpoint)
}

// ExtraContentVendor keeps Anthropic replay state only for /messages models.
func (p *Provider) ExtraContentVendor(model string) string {
	return p.ExtraContentVendorWithContext(context.Background(), model)
}

// ExtraContentVendorWithContext keeps Anthropic replay state using the exact
// same /messages routing decision (including OPENCODE_GO_MESSAGES_MODELS).
func (p *Provider) ExtraContentVendorWithContext(ctx context.Context, model string) string {
	if p.usesMessagesWithContext(ctx, model) {
		return core.ExtraContentVendorAnthropic
	}
	return ""
}

// ChatCompletion routes Anthropic-only models to /messages and everything else
// to /chat/completions.
func (p *Provider) ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	if req != nil && p.usesMessagesWithContext(ctx, req.Model) {
		return p.messages.ChatCompletion(ctx, req)
	}
	return p.ChatCompatible.ChatCompletion(ctx, withinEffortCeiling(ctx, req, p.defaultEffort))
}

// StreamChatCompletion mirrors ChatCompletion's per-model endpoint routing.
func (p *Provider) StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	if req != nil && p.usesMessagesWithContext(ctx, req.Model) {
		return p.messages.StreamChatCompletion(ctx, req)
	}
	return p.ChatCompatible.StreamChatCompletion(ctx, withinEffortCeiling(ctx, req, p.defaultEffort))
}

// Responses dispatches through this provider's ChatCompletion so /v1/responses
// honors the per-model /messages routing.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	return providers.ResponsesViaChat(ctx, p, req, p.ProviderName())
}

// StreamResponses dispatches through this provider's streaming ChatCompletion so
// /v1/responses honors the per-model /messages routing.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	return providers.StreamResponsesViaChat(ctx, p, req, p.ProviderName())
}

// Passthrough forwards an opaque request with the identification headers
// filled in wherever the caller did not send its own. Passthrough is opaque
// by contract, so a caller-provided x-opencode-session, x-opencode-client, or
// User-Agent always wins over the gateway's value.
func (p *Provider) Passthrough(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	if req == nil || p.headers == nil {
		return p.ChatCompatible.Passthrough(ctx, req)
	}
	merged := *req
	merged.Headers = withDefaultHeaders(req.Headers, p.headers(ctx))
	return p.ChatCompatible.Passthrough(ctx, &merged)
}

// withDefaultHeaders returns a copy of headers with every entry of defaults
// added that headers does not already carry. Names are compared
// case-insensitively so a non-canonical caller key still counts as present.
func withDefaultHeaders(headers, defaults http.Header) http.Header {
	merged := headers.Clone()
	if merged == nil {
		merged = make(http.Header, len(defaults))
	}
	for name, values := range defaults {
		if hasHeader(merged, name) {
			continue
		}
		merged[http.CanonicalHeaderKey(name)] = values
	}
	return merged
}

// hasHeader reports whether headers carries a non-empty entry for name under
// any casing of the key.
func hasHeader(headers http.Header, name string) bool {
	for key, values := range headers {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return true
		}
	}
	return false
}

// Embeddings returns an error because OpenCode Go does not expose an embeddings endpoint.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, core.NewInvalidRequestError("opencode_go does not support embeddings", nil)
}
