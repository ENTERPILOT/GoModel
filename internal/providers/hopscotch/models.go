package hopscotch

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

type modelsResponse struct {
	Data []modelInfo `json:"data"`
}

type modelInfo struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
	Created int64  `json:"created"`
	// Details is Hopscotch's listing extension; endpoint_families names the
	// API surfaces (chat_completions, embeddings, image_generations, ...)
	// that serve the model.
	Details *struct {
		EndpointFamilies []string `json:"endpoint_families"`
	} `json:"uniblock"`
}

// ListModels returns the models Hopscotch serves through chat completions,
// the only surface this adapter forwards, and marks them as chat models.
// Models whose endpoint families exclude chat completions (embeddings, image,
// audio and video models) are skipped so the catalog never advertises a model
// that can only fail. An entry without endpoint families gives no signal and
// is kept as a chat model.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var upstream modelsResponse
	if err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: "/models",
	}, &upstream); err != nil {
		return nil, err
	}
	return providers.ModelList(upstream.Data, modelInfo.toCore), nil
}

func (m modelInfo) toCore() core.Model {
	if m.Details != nil && len(m.Details.EndpointFamilies) > 0 &&
		!slices.Contains(m.Details.EndpointFamilies, "chat_completions") {
		return core.Model{}
	}
	modes := []string{"chat"}
	return core.Model{
		ID:      strings.TrimSpace(m.ID),
		Object:  providers.ModelObject(m.Object),
		OwnedBy: strings.TrimSpace(m.OwnedBy),
		Created: m.Created,
		Metadata: &core.ModelMetadata{
			Modes:      modes,
			Categories: core.CategoriesForModes(modes),
		},
	}
}
