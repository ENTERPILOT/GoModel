// Package nodecode provides Nodecode's OpenAI-compatible inference API.
package nodecode

import (
	"context"
	"io"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.nodecode.ai/v1"

// Registration enables discovery from NODECODE_API_KEY.
var Registration = providers.Registration{
	Type: "nodecode",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider supports chat completions and native Responses creation, but not
// stored response retrieval, files, batches or audio.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates a Nodecode provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "nodecode",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// ChatCompletion sends a chat completion request to Nodecode, renaming
// Nodecode's "reasoning" member to GoModel's canonical "reasoning_content".
func (p *Provider) ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	resp, err := p.ChatCompatible.ChatCompletion(ctx, req)
	if err != nil {
		return nil, err
	}
	normalizeChatResponse(resp)
	return resp, nil
}

// StreamChatCompletion returns a chat completion SSE stream with reasoning
// deltas renamed from "reasoning" to "reasoning_content".
func (p *Provider) StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	stream, err := p.ChatCompatible.StreamChatCompletion(ctx, req)
	if err != nil {
		return nil, err
	}
	return normalizeChatStream(stream), nil
}

// Responses forwards the request to /responses without translating it to chat.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	return p.Compatible().Responses(ctx, req)
}

// StreamResponses preserves Nodecode's native Responses events.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	return p.Compatible().StreamResponses(ctx, req)
}

// Embeddings fails locally because Nodecode has no embeddings endpoint.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, core.NewInvalidRequestError("nodecode does not support embeddings", nil)
}
