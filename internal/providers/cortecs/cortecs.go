// Package cortecs provides Cortecs (https://cortecs.ai) integration for the
// LLM gateway. Cortecs is a European AI gateway that routes one API key across
// multiple model providers.
//
// Chat completions, embeddings, model listing, and passthrough use the shared
// OpenAI-compatible adapter. Responses API requests go to Cortecs' native
// /responses endpoint. Image generation and edits, speech synthesis, and audio
// transcription use the matching OpenAI-compatible routes. Cortecs does not
// document files or batches endpoints, so those surfaces are not exposed.
package cortecs

import (
	"context"
	"io"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.cortecs.ai/v1"

// Registration registers Cortecs for API key discovery and provider construction.
var Registration = providers.Registration{
	Type: "cortecs",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider implements Cortecs' OpenAI-compatible API.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
	_ core.ImageProvider       = (*Provider)(nil)
	_ core.ImageEditProvider   = (*Provider)(nil)
	_ core.AudioProvider       = (*Provider)(nil)
)

// New creates a Cortecs provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName:     "cortecs",
		BaseURL:          providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
		AdaptChatRequest: adaptChatRequest,
	})}
}

// adaptChatRequest maps GoModel's nested reasoning shape onto Cortecs' flat
// reasoning_effort member. Cortecs accepts reasoning_effort on chat
// completions and maps levels to whatever the selected model supports.
func adaptChatRequest(req *core.ChatRequest) (*core.ChatRequest, error) {
	if req == nil || req.Reasoning == nil {
		return req, nil
	}
	effort := strings.ToLower(strings.TrimSpace(req.Reasoning.Effort))
	if effort == "" {
		return providers.DropReasoning(req), nil
	}
	return providers.AdaptReasoningEffortRequest(req, effort)
}

// Responses forwards a Responses API request to Cortecs' native endpoint.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	if err := rejectBackgroundResponse(req); err != nil {
		return nil, err
	}
	return p.Compatible().Responses(ctx, req)
}

// StreamResponses streams a Responses API request from Cortecs' native endpoint.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	if err := rejectBackgroundResponse(req); err != nil {
		return nil, err
	}
	return p.Compatible().StreamResponses(ctx, req)
}

// rejectBackgroundResponse fails a background create locally. Cortecs does
// not document native response lifecycle lookup, so GoModel could not poll a
// queued response afterwards and would keep serving the non-final snapshot.
func rejectBackgroundResponse(req *core.ResponsesRequest) error {
	if req == nil {
		return nil
	}
	raw := req.ExtraFields.Lookup("background")
	if raw == nil {
		return nil
	}
	var background bool
	if err := json.Unmarshal(raw, &background); err != nil || !background {
		return nil
	}
	return core.NewInvalidRequestError("cortecs does not support background responses", nil)
}

// CreateImage generates images through Cortecs' /images/generations endpoint.
func (p *Provider) CreateImage(ctx context.Context, req *core.ImageGenerationRequest) (*core.ImageGenerationResponse, error) {
	return p.Compatible().CreateImage(ctx, req)
}

// CreateImageEdit edits images through Cortecs' /images/edits endpoint.
func (p *Provider) CreateImageEdit(ctx context.Context, req *core.ImageEditRequest) (*core.ImageGenerationResponse, error) {
	return p.Compatible().CreateImageEdit(ctx, req)
}

// CreateSpeech synthesizes speech through Cortecs' /audio/speech endpoint.
func (p *Provider) CreateSpeech(ctx context.Context, req *core.AudioSpeechRequest) (*core.AudioResponse, error) {
	return p.Compatible().CreateSpeech(ctx, req)
}

// CreateTranscription transcribes audio through Cortecs' /audio/transcriptions endpoint.
func (p *Provider) CreateTranscription(ctx context.Context, req *core.AudioTranscriptionRequest) (*core.AudioResponse, error) {
	return p.Compatible().CreateTranscription(ctx, req)
}
