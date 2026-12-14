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

// Responses forwards the original Responses request to /responses.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	return p.Compatible().Responses(ctx, req)
}

// StreamResponses preserves the upstream Responses event stream.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	return p.Compatible().StreamResponses(ctx, req)
}
