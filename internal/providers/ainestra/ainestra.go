// Package ainestra connects GoModel to Ainestra Cloud's OpenAI-compatible API.
package ainestra

import (
	"context"
	"io"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.ainestracloud.com/v1"

// Registration enables API key discovery and construction of Ainestra Cloud instances.
var Registration = providers.Registration{
	Type: "ainestra",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses the shared chat transport and forwards foreground Responses
// requests directly to /responses without exposing response lifecycle operations.
type Provider struct {
	*openai.ChatCompatible
}

var _ core.Provider = (*Provider)(nil)

// New creates an Ainestra Cloud provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "ainestra",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// Embeddings returns an error because the Ainestra Cloud adapter does not
// expose an embeddings endpoint.
func (p *Provider) Embeddings(_ context.Context, _ *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, core.NewInvalidRequestError("ainestra does not support embeddings", nil)
}

// Passthrough stays disabled until the gateway can check model access
// against the same provider instance that serves the request.
func (p *Provider) Passthrough(_ context.Context, _ *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	return nil, core.NewInvalidRequestError("Ainestra Cloud does not support passthrough", nil)
}

// The adapter cannot retrieve or cancel upstream jobs. Reject duplicate or
// differently cased background fields because upstream decoders can disagree
// on which duplicate member wins.
func validateForeground(req *core.ResponsesRequest) error {
	if req == nil {
		return nil // The shared transport handles nil requests.
	}
	if len(req.ExtraFields.Respelled("background")) > 0 {
		return core.NewInvalidRequestError("use the exact field name background", nil)
	}
	values := req.ExtraFields.LookupAll("background")
	if len(values) > 1 {
		return core.NewInvalidRequestError("duplicate background fields are not allowed", nil)
	}
	for _, raw := range values {
		if value := string(raw); value != "false" && value != "null" {
			return core.NewInvalidRequestError("Ainestra Cloud does not support background responses", nil)
		}
	}
	return nil
}

// Responses forwards foreground requests to /responses.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	if err := validateForeground(req); err != nil {
		return nil, err
	}
	return p.Compatible().Responses(ctx, req)
}

// StreamResponses preserves the upstream Responses event stream.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	if err := validateForeground(req); err != nil {
		return nil, err
	}
	return p.Compatible().StreamResponses(ctx, req)
}
