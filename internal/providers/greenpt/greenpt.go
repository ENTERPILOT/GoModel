// Package greenpt connects GoModel to GreenPT's OpenAI-compatible API.
package greenpt

import (
	"context"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/modeldata"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
)

const defaultBaseURL = "https://api.greenpt.ai/v1"

// Registration enables API key discovery and construction of GreenPT instances.
var Registration = providers.Registration{
	Type: "greenpt",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL: defaultBaseURL,
	},
}

// Provider uses GreenPT's OpenAI-compatible chat completions, embeddings,
// model listing, and passthrough endpoints. Responses API requests are
// translated to chat completions.
type Provider struct {
	*openai.ChatCompatible
}

var (
	_ core.Provider            = (*Provider)(nil)
	_ core.PassthroughProvider = (*Provider)(nil)
)

// New creates a GreenPT provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return &Provider{openai.NewChatCompatible(cfg.APIKey, opts, openai.CompatibleProviderConfig{
		ProviderName: "greenpt",
		BaseURL:      providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL),
	})}
}

// unroutableModels are GreenPT model IDs the gateway has no route for and
// whose names the generic inference cannot recognize: the green-s speech-to-text
// models (Deepgram behind GreenPT's own audio API) and the Metis decision model,
// which answers with probabilities instead of chat completions.
var unroutableModels = map[string]struct{}{
	"green-s":     {},
	"green-s-pro": {},
	"metis":       {},
}

// ListModels keeps only the models the gateway can route to GreenPT and marks
// each one's mode. GreenPT's /models entries carry no type, so the name
// decides: modeldata.InferModesFromID recognizes embedding families (including
// bge-multilingual-gemma2), and every other remaining model is a chat model.
// Rerank, speech-to-text, and decision models are dropped: GoModel has no
// route that would send them to GreenPT's matching API, so listing them would
// only expose them as chat targets.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	list, err := p.ChatCompatible.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	kept := list.Data[:0]
	for _, model := range list.Data {
		modes := []string{"chat"}
		if inferred := modeldata.InferModesFromID(model.ID); len(inferred) > 0 {
			if inferred[0] != "embedding" {
				continue
			}
			modes = inferred
		}
		if _, ok := unroutableModels[strings.ToLower(strings.TrimSpace(model.ID))]; ok {
			continue
		}
		if model.Metadata == nil {
			model.Metadata = &core.ModelMetadata{}
		}
		model.Metadata.Modes = modes
		model.Metadata.Categories = core.CategoriesForModes(modes)
		kept = append(kept, model)
	}
	list.Data = kept
	return list, nil
}
