// Package kunavo connects GoModel to Kunavo's OpenAI-compatible API.
package kunavo

import (
	"context"
	"io"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.kunavo.com/v1"

// Registration enables API key discovery and construction of Kunavo instances.
var Registration = providers.Registration{
	Type: "kunavo",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses the shared chat transport. Kunavo also accepts Responses
// requests directly, without exposing response lifecycle operations.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates a Kunavo provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "kunavo",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// The adapter cannot retrieve or cancel upstream jobs. Check every occurrence
// because upstream decoders can disagree on which duplicate field wins.
func validateForeground(req *core.ResponsesRequest) error {
	if req == nil {
		return nil // The shared transport handles nil requests.
	}
	for _, raw := range req.ExtraFields.LookupAll("background") {
		if value := string(raw); value != "false" && value != "null" {
			return core.NewInvalidRequestError("Kunavo does not support background responses", nil)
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
