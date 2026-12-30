// Package opencodego provides OpenCode Zen (Go subscription) integration.
package opencodego

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/anthropic"
	"github.com/enterpilot/gomodel/internal/providers/deepseek"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

// defaultBaseURL is the Zen endpoint: chat and /models use Bearer auth,
// /messages uses x-api-key, override via OPENCODE_GO_BASE_URL.
const defaultBaseURL = "https://opencode.ai/zen/go/v1"

// messagesModelsEnvVar names the override list of IDs routed to /messages.
const messagesModelsEnvVar = "OPENCODE_GO_MESSAGES_MODELS"

// defaultMessagesModels routes qwen3.7-max (chat-rejected) and claude-*
// (native Messages dialect) to /messages until upstream exposes metadata.
var defaultMessagesModels = []string{"qwen3.7-max", "claude-*"}

// Registration registers the "opencode_go" factory (env by convention).
var Registration = providers.Registration{
	Type: "opencode_go",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// messagesProvider is the Anthropic subset reused for /messages; New
// asserts to it so a missing method fails at construction.
type messagesProvider interface {
	ChatCompletion(context.Context, *core.ChatRequest) (*core.ChatResponse, error)
	StreamChatCompletion(context.Context, *core.ChatRequest) (io.ReadCloser, error)
	Passthrough(context.Context, *core.PassthroughRequest) (*core.PassthroughResponse, error)
	SetBaseURL(string)
	SetRequestHeaders(func(context.Context) http.Header)
}

// Provider serves most models via /chat/completions and messagesRoutes
// models via an Anthropic provider on the same base URL.
type Provider struct {
	*openai.ChatCompatible
	messages       messagesProvider
	messagesRoutes messagesRouting
	// headers yields the session/client headers (session.go).
	headers func(context.Context) http.Header
	// defaultEffort is the effort injected into requests that set none.
	defaultEffort string
	// adaptChatRequest applies provider-specific request translation once,
	// before the shared OpenAI-compatible transport dispatches the request.
	adaptChatRequest func(*core.ChatRequest) (*core.ChatRequest, error)
}

// messagesRouting resolves /messages routes: exact dict, prefixes, then globs.
type messagesRouting struct {
	exact    map[string]struct{}
	prefixes []string
	globs    []string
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
	messagesRoutes := loadMessagesModels()
	adaptChatRequest := chatRequestAdapter(defaultEffort, deepseek.LoadJSONSchemaMode())
	chat := openai.NewChatCompatible(cfg.APIKey, opts, compatibleConfig(baseURL, headers))
	// opts carries the shared keyring, so /messages rotates with chat.
	nativeOpts := opts
	if strings.TrimSpace(nativeOpts.Name) == "" {
		nativeOpts.Name = "opencode_go"
	}
	messages := anthropic.New(
		providers.ProviderConfig{APIKey: cfg.APIKey, APIKeys: cfg.APIKeys, BaseURL: baseURL},
		nativeOpts,
	).(messagesProvider)
	messages.SetRequestHeaders(headers)
	return &Provider{
		ChatCompatible:   chat,
		messages:         messages,
		messagesRoutes:   messagesRoutes,
		headers:          headers,
		defaultEffort:    defaultEffort,
		adaptChatRequest: adaptChatRequest,
	}
}

// compatibleConfig is the transport config for the /chat/completions half.
func compatibleConfig(baseURL string, headers func(context.Context) http.Header) openai.CompatibleProviderConfig {
	return openai.CompatibleProviderConfig{
		ProviderName:       "opencode_go",
		BaseURL:            baseURL,
		ChatRequestHeaders: chatRequestHeaders(headers),
	}
}

// SetBaseURL keeps both upstream dialect clients pointed at the same endpoint.
func (p *Provider) SetBaseURL(url string) {
	p.ChatCompatible.SetBaseURL(url)
	p.messages.SetBaseURL(url)
}

// loadMessagesModels resolves routes from OPENCODE_GO_MESSAGES_MODELS;
// empty or all-invalid overrides keep defaults (never disable routing).
func loadMessagesModels() messagesRouting {
	ids := defaultMessagesModels
	usingOverride := false
	if override := strings.TrimSpace(os.Getenv(messagesModelsEnvVar)); override != "" {
		parsed := strings.Split(override, ",")
		hasEntry := false
		for _, id := range parsed {
			if strings.TrimSpace(id) != "" {
				hasEntry = true
				break
			}
		}
		if hasEntry {
			ids = parsed
			usingOverride = true
		}
	}
	routing := splitMessagesPatterns(ids)
	if usingOverride && len(routing.exact) == 0 && len(routing.prefixes) == 0 && len(routing.globs) == 0 {
		slog.Warn("messages model override left no valid patterns; keeping defaults")
		return splitMessagesPatterns(defaultMessagesModels)
	}
	return routing
}

// ExtraContentVendor keeps Anthropic replay state only for /messages models.
func (p *Provider) ExtraContentVendor(model string) string {
	if p.usesMessages(model) {
		return core.ExtraContentVendorAnthropic
	}
	return ""
}

// splitMessagesPatterns partitions exact ids, prefixes, and complex globs.
func splitMessagesPatterns(patterns []string) messagesRouting {
	routing := messagesRouting{
		exact:    make(map[string]struct{}, len(patterns)),
		prefixes: make([]string, 0, len(patterns)),
		globs:    make([]string, 0, len(patterns)),
	}
	for _, id := range patterns {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, err := path.Match(id, ""); err != nil {
			slog.Warn("ignoring invalid messages model pattern", "pattern", id)
			continue
		}
		// Check for simple prefix
		if prefix, ok := simplePrefixPattern(id); ok {
			routing.prefixes = append(routing.prefixes, prefix)

			// Glob patterns stay globs.
		} else if isGlobPattern(id) {
			routing.globs = append(routing.globs, id)

			// Everything else is an exact match.
		} else {
			routing.exact[id] = struct{}{}
		}
	}
	return routing
}

// usesMessages checks the full id, the opencode_go/-stripped id, then the
// bare id, so namespaced entries like vendor/model-x match in full.
func (p *Provider) usesMessages(model string) bool {
	candidates := [3]string{model}
	count := 1
	// Strip only opencode_go/, never every segment, or vendor/model-x breaks.
	if stripped, ok := strings.CutPrefix(model, "opencode_go/"); ok {
		candidates[count] = stripped
		count++
	}
	// Bare id last, for entries written without any namespace.
	if i := strings.LastIndex(model, "/"); i >= 0 {
		bare := model[i+1:]
		if bare != candidates[count-1] {
			candidates[count] = bare
			count++
		}
	}

	// Exact matches first.
	for i := range count {
		if _, hit := p.messagesRoutes.exact[candidates[i]]; hit {
			return true
		}
	}

	// Prefix matches next.
	for i := range count {
		for _, prefix := range p.messagesRoutes.prefixes {
			candidate := candidates[i]
			if strings.HasPrefix(candidate, prefix) && !strings.Contains(candidate[len(prefix):], "/") {
				return true
			}
		}
	}

	// Glob matches last.
	for i := range count {
		for _, pattern := range p.messagesRoutes.globs {
			if matched, _ := path.Match(pattern, candidates[i]); matched {
				return true
			}
		}
	}
	return false
}

// simplePrefixPattern returns the prefix of a literal-plus-one-star pattern.
func simplePrefixPattern(pattern string) (string, bool) {
	if !strings.HasSuffix(pattern, "*") {
		return "", false
	}
	prefix := strings.TrimSuffix(pattern, "*")
	if strings.ContainsAny(prefix, `*?[\`) {
		return "", false
	}
	return prefix, true
}

// isGlobPattern reports whether pattern contains a path.Match metachar.
func isGlobPattern(pattern string) bool {
	return strings.ContainsAny(pattern, "*?[")
}

// ChatCompletion routes Anthropic-only models to /messages and everything else
// to /chat/completions.
func (p *Provider) ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	if req != nil && p.usesMessages(req.Model) {
		return p.messages.ChatCompletion(ctx, p.prepareMessagesRequest(ctx, req))
	}
	adapted, err := p.prepareChatRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	return p.ChatCompatible.ChatCompletion(ctx, adapted)
}

// StreamChatCompletion mirrors ChatCompletion's per-model endpoint routing.
func (p *Provider) StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	if req != nil && p.usesMessages(req.Model) {
		return p.messages.StreamChatCompletion(ctx, p.prepareMessagesRequest(ctx, req))
	}
	adapted, err := p.prepareChatRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	return p.ChatCompatible.StreamChatCompletion(ctx, adapted)
}

func (p *Provider) prepareChatRequest(ctx context.Context, req *core.ChatRequest) (*core.ChatRequest, error) {
	prepared := withinEffortCeiling(ctx, req, p.defaultEffort)
	if p.adaptChatRequest == nil {
		return prepared, nil
	}
	adapted, err := p.adaptChatRequest(prepared)
	if err != nil {
		return nil, err
	}
	// Re-clamp the adapted form: normalization can resurrect a level
	// the pre-adapt clamp already lowered (e.g. minimal under minimal).
	// The re-clamp reads the flat form the adapter produced.
	if second := withinEffortCeiling(ctx, adapted, ""); second != adapted {
		// Keep the wire form flat: re-adapt the lowered nested form.
		lowered, err := p.adaptChatRequest(second)
		if err == nil {
			return lowered, nil
		}
		return second, nil
	}
	return adapted, nil
}

// gatewayModelID strips only this gateway's own opencode_go/ prefix
// from a model id, for the model field sent upstream on /messages.
// A vendor segment inside the id (vendor/model-x) is part of the
// canonical upstream id and stays.
func gatewayModelID(model string) string {
	if stripped, ok := strings.CutPrefix(model, "opencode_go/"); ok {
		return stripped
	}
	return model
}

// bareModelID returns the model id without any provider or vendor
// prefix, for capability checks that match bare prefixes
// (anthropic.AlwaysThinks).
func bareModelID(model string) string {
	model = gatewayModelID(model)
	if i := strings.LastIndex(model, "/"); i >= 0 {
		return model[i+1:]
	}
	return model
}

// prepareMessagesRequest applies the ceiling without injecting the chat-route default.
func (p *Provider) prepareMessagesRequest(ctx context.Context, req *core.ChatRequest) *core.ChatRequest {
	// Send the gateway-stripped id upstream; vendor segments stay.
	bare := gatewayModelID(req.Model)
	if bare != req.Model {
		adapted := *req
		adapted.Model = bare
		req = &adapted
	}
	sent := strings.ToLower(strings.TrimSpace(providers.SentEffort(req)))
	if sent == "" {
		return req
	}
	if sent == "off" {
		req = chatRequestWithEffort(req, "none")
	}
	return withinEffortCeiling(ctx, req, "")
}

// Responses goes via ChatCompletion so /v1/responses honors routing.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	return providers.ResponsesViaChat(ctx, p, req, p.ProviderName())
}

// StreamResponses goes via streaming ChatCompletion for the same routing.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	return providers.StreamResponsesViaChat(ctx, p, req, p.ProviderName())
}

// Passthrough is opaque: caller identification headers always win.
func (p *Provider) Passthrough(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	if req == nil {
		return p.ChatCompatible.Passthrough(ctx, req)
	}
	merged := *req
	merged.Headers = sanitizedPassthroughHeaders(ctx, req.Headers)
	if p.headers != nil {
		merged.Headers = sanitizedPassthroughHeaders(ctx, withDefaultHeaders(merged.Headers, p.headers(ctx)))
	}
	if usesMessagesEndpoint(req.Endpoint) {
		return p.messages.Passthrough(ctx, &merged)
	}
	return p.ChatCompatible.Passthrough(ctx, &merged)
}

func usesMessagesEndpoint(endpoint string) bool {
	endpoint, _, _ = strings.Cut(strings.TrimLeft(strings.TrimSpace(endpoint), "/"), "?")
	segment, _, _ := strings.Cut(endpoint, "/")
	return segment == "messages"
}

// sanitizedPassthroughHeaders strips do-not-pass and caller credential headers at the provider boundary.
func sanitizedPassthroughHeaders(ctx context.Context, headers http.Header) http.Header {
	out := headers.Clone()
	if out == nil {
		return nil
	}
	strip := core.TaggingStripHeadersFromContext(ctx)
	for key := range out {
		if _, blocked := strip[http.CanonicalHeaderKey(key)]; blocked {
			delete(out, key)
			continue
		}
		if core.IsCredentialHeader(key) {
			delete(out, key)
		}
	}
	return out
}

// withDefaultHeaders adds missing defaults (case-insensitive presence).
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

// hasHeader reports a non-empty entry for name under any casing.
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
