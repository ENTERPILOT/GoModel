// Package xai provides xAI (Grok) API integration for the LLM gateway.
package xai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

// Registration provides factory registration for the xAI provider.
var Registration = providers.Registration{
	Type: "xai",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

const (
	defaultBaseURL   = "https://api.x.ai/v1"
	grokConvIDHeader = "X-Grok-Conv-Id"
)

// Provider implements the core.Provider interface for xAI. The API is
// OpenAI-compatible, so transport goes through the shared compatible
// provider; xAI's only chat quirk is the conversation affinity header
// (X-Grok-Conv-Id), injected via the ChatRequestHeaders hook. Methods are
// delegated explicitly (and batch/files via facet surfaces) rather than
// embedding the full compatible provider, because xAI's upstream lacks
// parts of the full OpenAI surface (audio, passthrough, response
// lifecycle management) and embedding cannot subtract methods.
type Provider struct {
	*openai.BatchSurface
	*openai.FileSurface
	compat *openai.CompatibleProvider
	keys   *providers.Keyring // retained to inject auth on the realtime websocket target
}

// New creates a new xAI provider.
func New(providerCfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	compat := openai.NewCompatibleProvider(providerCfg.APIKey, opts, compatibleConfig(providers.ResolveBaseURL(providerCfg.BaseURL, defaultBaseURL)))
	return newProvider(compat, opts.Keyring(providerCfg.APIKey))
}

func newProvider(compat *openai.CompatibleProvider, keys *providers.Keyring) *Provider {
	return &Provider{
		BatchSurface: openai.NewBatchSurface(compat),
		FileSurface:  openai.NewFileSurface(compat),
		compat:       compat,
		keys:         keys,
	}
}

func compatibleConfig(baseURL string) openai.CompatibleProviderConfig {
	return openai.CompatibleProviderConfig{
		ProviderName:            "xai",
		BaseURL:                 baseURL,
		SetHeaders:              setHeaders,
		AdaptChatRequestContext: adaptChatRequestWithContext,
		ChatRequestHeaders:      xGrokConversationHeaders,
	}
}

func adaptChatRequestWithContext(ctx context.Context, req *core.ChatRequest) (*core.ChatRequest, error) {
	adapted, _, err := providers.AdaptChatEffortFromTraits(ctx, req, "xai")
	return adapted, err
}

func normalizeReasoningEffort(model, effort string) string {
	mapped, keep := core.CompileModelRuntimeTraits("xai", model, nil).ClampEffort(effort)
	if !keep {
		return ""
	}
	return mapped
}

// SetBaseURL allows configuring a custom base URL for the provider
func (p *Provider) SetBaseURL(url string) {
	p.compat.SetBaseURL(url)
}

// setHeaders sets the required headers for xAI API requests
func setHeaders(req *http.Request, apiKey string) {
	providers.SetAuthHeaders(req, apiKey, providers.AuthHeaderConfig{
		AuthScheme:      "Bearer ",
		RequestIDHeader: "X-Request-ID",
	})
}

type grokConversationAnchor struct {
	Model             string           `json:"model,omitempty"`
	Messages          []core.Message   `json:"messages,omitempty"`
	Tools             []map[string]any `json:"tools,omitempty"`
	ToolChoice        any              `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool            `json:"parallel_tool_calls,omitempty"`
	Reasoning         *core.Reasoning  `json:"reasoning,omitempty"`
	RequestID         string           `json:"request_id,omitempty"`
}

func xGrokConversationHeaders(ctx context.Context, req *core.ChatRequest) http.Header {
	convID := xGrokConversationID(ctx, req)
	if convID == "" {
		return nil
	}
	headers := make(http.Header, 1)
	headers.Set(grokConvIDHeader, convID)
	return headers
}

func xGrokConversationID(ctx context.Context, req *core.ChatRequest) string {
	if convID := xGrokConversationIDFromSnapshot(ctx); convID != "" {
		return convID
	}
	return generatedXGrokConversationID(ctx, req)
}

func xGrokConversationIDFromSnapshot(ctx context.Context) string {
	snapshot := core.GetRequestSnapshot(ctx)
	if snapshot == nil {
		return ""
	}
	for key, values := range snapshot.HeadersView() {
		if !strings.EqualFold(key, grokConvIDHeader) {
			continue
		}
		for _, value := range values {
			if convID := cleanXGrokConversationID(value); convID != "" {
				return convID
			}
		}
	}
	return ""
}

func generatedXGrokConversationID(ctx context.Context, req *core.ChatRequest) string {
	anchor := grokConversationAnchor{
		RequestID: strings.TrimSpace(core.GetRequestID(ctx)),
	}
	if req != nil {
		anchor.Model = req.Model
		anchor.Messages = xGrokAnchorMessages(req.Messages)
		anchor.Tools = req.Tools
		anchor.ToolChoice = req.ToolChoice
		anchor.ParallelToolCalls = req.ParallelToolCalls
		anchor.Reasoning = req.Reasoning
		anchor.RequestID = ""
	}
	if anchor.Model == "" && len(anchor.Messages) == 0 && anchor.RequestID == "" {
		return ""
	}
	body, err := json.Marshal(anchor)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(body)
	return "gomodel-" + hex.EncodeToString(sum[:16])
}

func xGrokAnchorMessages(messages []core.Message) []core.Message {
	if len(messages) == 0 {
		return nil
	}
	limit := min(len(messages), 2)
	anchor := make([]core.Message, limit)
	copy(anchor, messages[:limit])
	return anchor
}

func cleanXGrokConversationID(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return ""
	}
	return value
}

// ChatCompletion sends a chat completion request to xAI
func (p *Provider) ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	return p.compat.ChatCompletion(ctx, req)
}

// StreamChatCompletion returns a raw response body for streaming (caller must close)
func (p *Provider) StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	return p.compat.StreamChatCompletion(ctx, req)
}

// adaptResponsesRequest drops Responses members xAI's native /responses
// endpoint refuses. xAI answers a request carrying "metadata" with
// 400 "Argument not supported: metadata", even though it is a standard
// OpenAI Responses member; it is a caller-side label that does not affect
// generation, so dropping it is preferable to relaying an error the client
// cannot act on. The caller's request is left untouched so the gateway can
// still echo the member back to the client.
func adaptResponsesRequestWithContext(ctx context.Context, req *core.ResponsesRequest) *core.ResponsesRequest {
	if req == nil {
		return nil
	}
	adapted := req
	cloned := false
	clone := func() *core.ResponsesRequest {
		if !cloned {
			cp := *adapted
			adapted = &cp
			cloned = true
		}
		return adapted
	}
	if len(req.Metadata) > 0 {
		slog.Warn("dropping metadata; xai rejects the member on /responses",
			"model", req.Model, "keys", len(req.Metadata))
		clone().Metadata = nil
	}
	traits := core.ResolveModelTraits(ctx, "xai", req.Model)
	if traits.ThinkingMode == core.ThinkingUnsupported {
		if req.Reasoning != nil {
			clone().Reasoning = nil
		}
		return adapted
	}
	ceilings := core.RequestCeilingsFromContext(ctx)
	effort := ""
	if req.Reasoning != nil {
		effort = strings.TrimSpace(req.Reasoning.Effort)
	}
	if effort != "" {
		if mapped, keep := traits.ClampEffortWithinCeiling(effort, ceilings.ReasoningEffort); !keep {
			if req.Reasoning.Summary != "" {
				clone().Reasoning = &core.Reasoning{Summary: req.Reasoning.Summary}
			} else {
				clone().Reasoning = nil
			}
		} else if mapped != req.Reasoning.Effort {
			r := *req.Reasoning
			r.Effort = mapped
			clone().Reasoning = &r
		}
		return adapted
	}
	if ceilings.CapDefaultReasoningEffort && ceilings.ReasoningEffort != "" &&
		(traits.ThinkingMode == core.ThinkingDefaultOn || traits.ThinkingMode == core.ThinkingAlwaysOn) {
		ceilingRank := core.EffortRankIndex(ceilings.ReasoningEffort)
		if ceilingRank >= 0 && (traits.DefaultEffortRank < 0 || int(traits.DefaultEffortRank) > ceilingRank) {
			if mapped, keep := traits.ClampEffortWithinCeiling(ceilings.ReasoningEffort, ceilings.ReasoningEffort); keep {
				var r core.Reasoning
				if req.Reasoning != nil {
					r = *req.Reasoning
				}
				r.Effort = mapped
				clone().Reasoning = &r
				return adapted
			}
		}
	}
	if req.Reasoning != nil && req.Reasoning.Summary == "" {
		clone().Reasoning = nil
	}
	return adapted
}

// Responses sends a Responses API request to xAI's native /responses endpoint.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	return p.compat.Responses(ctx, adaptResponsesRequestWithContext(ctx, req))
}

// StreamResponses returns a normalized streaming Responses API body.
// The returned io.ReadCloser is wrapped by providers.EnsureResponsesDone, so
// callers must not assume it contains verbatim upstream bytes; the wrapper may
// synthesize a terminal `data: [DONE]` marker on completed streams. Callers
// remain responsible for closing the returned stream.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	return p.compat.StreamResponses(ctx, adaptResponsesRequestWithContext(ctx, req))
}

// Embeddings sends an embeddings request to xAI
func (p *Provider) Embeddings(ctx context.Context, req *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return p.compat.Embeddings(ctx, req)
}

// CreateImage sends an image generation request to xAI's OpenAI-compatible
// /images/generations endpoint (grok-2-image and successors).
func (p *Provider) CreateImage(ctx context.Context, req *core.ImageGenerationRequest) (*core.ImageGenerationResponse, error) {
	return p.compat.CreateImage(ctx, req)
}
