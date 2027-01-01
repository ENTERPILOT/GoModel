// Package commandcode provides Command Code Provider API integration for
// the LLM gateway.
package commandcode

import (
	"context"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/anthropic"
	"github.com/enterpilot/gomodel/internal/providers/deepseek"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

// defaultBaseURL is the Command Code Provider API endpoint. Its
// /chat/completions and /responses routes are OpenAI-compatible (Bearer
// auth); its /messages route is Anthropic-native (x-api-key auth). Override
// with COMMANDCODE_BASE_URL.
const defaultBaseURL = "https://api.commandcode.ai/provider/v1"

// messagesModelsEnvVar names a comma-separated override list of model IDs
// that must be routed to the Anthropic-native /messages endpoint.
const messagesModelsEnvVar = "COMMANDCODE_MESSAGES_MODELS"

// defaultMessagesPrefixes lists the bare-model-id prefixes Command Code
// serves ONLY on its Anthropic-native /messages endpoint. Per the Provider
// API docs, Claude models answer on /messages only: /chat/completions and
// /responses reject them with 400 unsupported_model ("must be called via
// /provider/v1/messages"). The prefix rule covers every Claude generation
// (haiku, sonnet, opus, fable, …) and every plan — GOAT, Pro, Max, Team,
// and pay-as-you-go credits alike; plan access is enforced upstream per
// model, never by endpoint. The three open models that also answer on
// /messages (GLM-5.3 Flash, Kimi K3, DeepSeek V4.1 Flash) stay on
// /chat/completions here: both shapes serve them, so this adapter keeps
// the shape its clients already speak. Override the whole rule with
// COMMANDCODE_MESSAGES_MODELS (an explicit comma-separated model list).
var defaultMessagesPrefixes = []string{"claude-"}

// Registration provides factory registration for the Command Code provider.
// The "commandcode" type derives COMMANDCODE_API_KEY,
// COMMANDCODE_BASE_URL, and COMMANDCODE_MODELS by convention.
var Registration = providers.Registration{
	Type: "commandcode",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// messagesProvider is the subset of the Anthropic provider Command Code
// reuses to translate canonical chat requests onto the Anthropic-native
// /messages endpoint.
type messagesProvider interface {
	ChatCompletion(context.Context, *core.ChatRequest) (*core.ChatResponse, error)
	StreamChatCompletion(context.Context, *core.ChatRequest) (io.ReadCloser, error)
	Passthrough(context.Context, *core.PassthroughRequest) (*core.PassthroughResponse, error)
	SetBaseURL(string)
	SetRequestHeaders(func(context.Context) http.Header)
}

// Provider implements the core.Provider interface for Command Code.
//
// Command Code exposes two upstream dialects behind one base URL:
// OpenAI-style /chat/completions (most models) and Anthropic-style
// /messages (Claude models). The embedded ChatCompatible handles the
// former; chat requests for models usesMessages matches (the claude-
// prefix rule, or the COMMANDCODE_MESSAGES_MODELS override) are delegated
// to an Anthropic provider pinned to the same base URL, mirroring how
// GoModel already serves /v1/messages for native Anthropic. Both paths
// normalize to the canonical OpenAI-shaped response, so callers see one
// consistent surface.
type Provider struct {
	*openai.ChatCompatible
	messages       messagesProvider
	messagesModels map[string]struct{}
	messagesPrefix []string
	// headers yields the session/ZDR headers (session.go). Typed requests
	// receive them through the ChatCompatible and Anthropic hooks;
	// Passthrough merges them under the caller's opaque headers.
	headers func(context.Context) http.Header
	// zdrEnabled is the instance COMMANDCODE_ZDR toggle. Passthrough
	// normalises x-cmd-zdr from the toggle itself, because the
	// per-request default set omits the header exactly on an opt-out.
	zdrEnabled bool
	// defaultEffort is the effort injected into requests that set none.
	defaultEffort string
	// adaptChatRequest applies provider-specific request translation once.
	adaptChatRequest func(*core.ChatRequest) (*core.ChatRequest, error)
}

var (
	_ core.Provider                        = (*Provider)(nil)
	_ core.ModelExtraContentVendorResolver = (*Provider)(nil)
)

// New creates a new Command Code provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	baseURL := providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL)
	zdrEnabled := loadZDREnabled()
	headers := requestHeaders(loadSessionHeaderEnabled(), zdrEnabled)
	defaultEffort := loadDefaultReasoningEffort()
	messagesModels := loadMessagesModels()
	adaptChatRequest := chatRequestAdapter(defaultEffort, deepseek.LoadJSONSchemaMode())
	chat := openai.NewChatCompatible(cfg.APIKey, opts, compatibleConfig(baseURL, headers))
	// opts carries the shared keyring, so the /messages client rotates in
	// step with the chat client above rather than pinning the primary key.
	messages := anthropic.New(providers.ProviderConfig{APIKey: cfg.APIKey, APIKeys: cfg.APIKeys, BaseURL: baseURL}, nativeOpts(opts)).(messagesProvider)
	messages.SetRequestHeaders(headers)
	return &Provider{
		ChatCompatible:   chat,
		messages:         messages,
		messagesModels:   messagesModels,
		messagesPrefix:   messagesPrefixes(messagesModels),
		headers:          headers,
		zdrEnabled:       zdrEnabled,
		defaultEffort:    defaultEffort,
		adaptChatRequest: adaptChatRequest,
	}
}

// nativeOpts returns opts for the embedded Anthropic client, defaulting an
// unnamed instance to this provider's type so /messages responses report
// "commandcode" instead of the Anthropic default.
func nativeOpts(opts providers.ProviderOptions) providers.ProviderOptions {
	if strings.TrimSpace(opts.Name) == "" {
		opts.Name = "commandcode"
	}
	return opts
}

// compatibleConfig configures the OpenAI-compatible transport.
func compatibleConfig(baseURL string, headers func(context.Context) http.Header) openai.CompatibleProviderConfig {
	return openai.CompatibleProviderConfig{
		ProviderName:       "commandcode",
		BaseURL:            baseURL,
		ChatRequestHeaders: chatRequestHeaders(headers),
	}
}

// loadMessagesModels returns the explicit model-ID set routed to
// /messages, from the COMMANDCODE_MESSAGES_MODELS override when present
// (empty otherwise: the prefix rule in usesMessages then decides alone).
func loadMessagesModels() map[string]struct{} {
	set := make(map[string]struct{})
	override := strings.TrimSpace(os.Getenv(messagesModelsEnvVar))
	if override == "" {
		return set
	}
	for _, id := range strings.Split(override, ",") {
		if id = strings.TrimSpace(id); id != "" {
			set[id] = struct{}{}
		}
	}
	return set
}

// messagesPrefixes returns the bare-model-id prefixes routed to /messages
// by default. A non-empty explicit override list replaces the prefix rule
// entirely (an operator who lists models wants exactly those, nothing
// more); an empty override — unset, blank, or entries that are all empty
// such as "," — leaves the prefix rule in place, so a malformed env value
// can never silently disable Claude routing. The default slice is copied
// so no caller can mutate the package-level rule.
func messagesPrefixes(override map[string]struct{}) []string {
	if len(override) > 0 {
		return nil
	}
	return append([]string(nil), defaultMessagesPrefixes...)
}

// usesMessages reports whether a model must use the Anthropic endpoint.
func (p *Provider) usesMessages(model string) bool {
	if _, ok := p.messagesModels[model]; ok {
		return true
	}
	if stripped, ok := strings.CutPrefix(model, "commandcode/"); ok {
		if _, ok := p.messagesModels[stripped]; ok {
			return true
		}
	}
	bare := model
	if i := strings.LastIndex(bare, "/"); i >= 0 {
		bare = bare[i+1:]
	}
	if _, ok := p.messagesModels[bare]; ok {
		return true
	}
	for _, prefix := range p.messagesPrefix {
		if strings.HasPrefix(bare, prefix) {
			return true
		}
	}
	return false
}

// ExtraContentVendor keeps Anthropic replay state only for /messages models.
func (p *Provider) ExtraContentVendor(model string) string {
	if p.usesMessages(model) {
		return core.ExtraContentVendorAnthropic
	}
	return ""
}

// ChatCompletion routes Anthropic-only models to /messages and everything
// else to /chat/completions.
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

// prepareChatRequest clamps and translates a chat request once.
func (p *Provider) prepareChatRequest(ctx context.Context, req *core.ChatRequest) (*core.ChatRequest, error) {
	prepared := withinEffortCeiling(ctx, req, p.defaultEffort)
	if p.adaptChatRequest == nil {
		return prepared, nil
	}
	return p.adaptChatRequest(prepared)
}

// gatewayModelID strips only this gateway's own commandcode/ prefix
// from a model id, for the model field sent upstream on /messages.
// A vendor segment inside the id (z-ai/glm-5.3-flash) is part of the
// canonical upstream id and stays.
func gatewayModelID(model string) string {
	if stripped, ok := strings.CutPrefix(model, "commandcode/"); ok {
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
	// Under a none ceiling, models that can stop thinking keep none;
	// withinEffortCeiling would floor them to low. AlwaysThinks models
	// fall through and floor there, as the translator upgrades them anyway.
	// Capability checks match bare model ids, so a provider-prefixed id
	// (commandcode/claude-fable-5) must be stripped first, exactly like
	// the routing match in usesMessages.
	if strings.EqualFold(strings.TrimSpace(core.RequestCeilingsFromContext(ctx).ReasoningEffort), "none") && !anthropic.AlwaysThinks(bareModelID(req.Model)) {
		return chatRequestWithEffort(req, "none")
	}
	return withinEffortCeiling(ctx, req, "")
}

// Responses dispatches through this provider's ChatCompletion so
// /v1/responses honors the per-model /messages routing.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	return providers.ResponsesViaChat(ctx, p, req, p.ProviderName())
}

// StreamResponses dispatches through this provider's streaming
// ChatCompletion so /v1/responses honors the per-model /messages routing.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	return providers.StreamResponsesViaChat(ctx, p, req, p.ProviderName())
}

// Passthrough forwards an opaque request with the session/ZDR headers
// filled in wherever the caller did not send its own. Passthrough is
// opaque by contract, so a caller-provided CommandCode-Session-Id
// always wins over the gateway's value. For x-cmd-zdr the merge is
// semantic, not presence-based: only an explicit falsey value counts
// as the caller's opt-out; any other caller value (empty, "1", junk)
// is replaced by the configured default, mirroring the typed path in
// session.go (see zdrIsFalsey). The normalisation runs whenever the
// instance ZDR toggle is on — driven by the toggle, not by whether
// the per-request default set happens to carry the header (with an
// inbound opt-out that set omits it by design).
func (p *Provider) Passthrough(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	if req == nil {
		return p.ChatCompatible.Passthrough(ctx, req)
	}
	merged := *req
	merged.Headers = sanitizedPassthroughHeaders(ctx, req.Headers)
	if p.headers != nil {
		merged.Headers = withDefaultHeaders(merged.Headers, p.headers(ctx), p.zdrEnabled)
	}
	if usesMessagesEndpoint(req.Endpoint) {
		return p.messages.Passthrough(ctx, &merged)
	}
	return p.ChatCompatible.Passthrough(ctx, &merged)
}

// usesMessagesEndpoint reports whether an opaque passthrough endpoint
// targets the Anthropic-native /messages route.
func usesMessagesEndpoint(endpoint string) bool {
	endpoint, _, _ = strings.Cut(strings.TrimLeft(strings.TrimSpace(endpoint), "/"), "?")
	segment, _, _ := strings.Cut(endpoint, "/")
	return segment == "messages"
}

// SetBaseURL keeps both upstream dialect clients pointed at the same endpoint.
func (p *Provider) SetBaseURL(url string) {
	p.ChatCompatible.SetBaseURL(url)
	p.messages.SetBaseURL(url)
}

// sanitizedPassthroughHeaders drops do-not-pass and caller credential headers at the provider boundary.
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
			continue
		}
		if strings.EqualFold(key, sessionHeader) {
			// Keep only usable values, mirroring the typed path: a
			// later unsafe value must not ride along behind a good
			// first one. No usable value left -> drop the header so
			// the gateway default stands in.
			var usable []string
			for _, value := range out[key] {
				value = strings.TrimSpace(value)
				if value != "" && !strings.ContainsAny(value, "\r\n") && usableSessionID(value) != "" {
					usable = append(usable, value)
				}
			}
			if len(usable) == 0 {
				delete(out, key)
			} else {
				out[key] = usable
			}
		}
	}
	return out
}

// withDefaultHeaders returns a copy of headers with every entry of
// defaults added that headers does not already carry. Names are compared
// case-insensitively so a non-canonical caller key still counts as present.
// x-cmd-zdr is the exception: when zdrEnabled is set, its normalisation
// runs off the toggle alone — the per-request default set omits the
// header exactly when the caller opted out, so gating on its presence
// there would skip normalisation on precisely that path.
func withDefaultHeaders(headers, defaults http.Header, zdrEnabled bool) http.Header {
	merged := headers.Clone()
	if merged == nil {
		merged = make(http.Header, len(defaults))
	}
	if zdrEnabled {
		normalizeZDRHeader(merged)
	}
	for name, values := range defaults {
		if strings.EqualFold(name, zdrHeader) {
			// With the toggle on this was normalised above. With
			// it off, a ZDR default in this set is dropped rather
			// than applied — requestHeaders only puts one here
			// when the toggle is on, so this is unreachable in
			// production and keeps the helper's contract simple.
			continue
		}
		if hasHeader(merged, name) {
			continue
		}
		// No nonblank caller value: drop any blank case-variant
		// keys first, so the wire carries the default exactly once.
		for key := range merged {
			if strings.EqualFold(key, name) {
				delete(merged, key)
			}
		}
		merged[http.CanonicalHeaderKey(name)] = values
	}
	return merged
}

// normalizeZDRHeader collapses every caller x-cmd-zdr entry (any casing)
// into the single canonical header: only explicit falsey values survive
// (sorted, so the wire order never depends on map iteration), otherwise
// the enforced "1" replaces whatever the caller sent.
func normalizeZDRHeader(merged http.Header) {
	var falsey []string
	for key, vals := range merged {
		if !strings.EqualFold(key, zdrHeader) {
			continue
		}
		for _, v := range vals {
			if zdrIsFalsey(v) {
				falsey = append(falsey, v)
			}
		}
	}
	sort.Strings(falsey)
	for key := range merged {
		if strings.EqualFold(key, zdrHeader) {
			delete(merged, key)
		}
	}
	if len(falsey) > 0 {
		merged[http.CanonicalHeaderKey(zdrHeader)] = falsey
	} else {
		merged[http.CanonicalHeaderKey(zdrHeader)] = []string{"1"}
	}
}

// zdrIsFalsey reports whether a single x-cmd-zdr value reads as off:
// "0", "false", "no", or "off", ignoring spacing and case.
func zdrIsFalsey(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

// hasHeader reports whether headers carries a nonblank entry for name
// under any casing of the key. A blank value ("" or whitespace only)
// counts as absent, so a default is never suppressed by an empty slot.
func hasHeader(headers http.Header, name string) bool {
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				return true
			}
		}
	}
	return false
}

// Embeddings returns an error because Command Code does not expose an
// embeddings endpoint.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, core.NewInvalidRequestError("commandcode does not support embeddings", nil)
}
