package nodecode

import (
	"context"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

type modelInfo struct {
	ID              string `json:"id"`
	Object          string `json:"object"`
	OwnedBy         string `json:"owned_by"`
	Created         int64  `json:"created"`
	Name            string `json:"name"`
	Kind            string `json:"kind"`
	ContextLength   int    `json:"context_length"`
	MaxOutputTokens int    `json:"max_output_tokens"`
}

// ListModels discovers chat models and their token limits. The same catalog
// also lists image generation and classification models.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var upstream struct {
		Data []modelInfo `json:"data"`
	}
	if err := p.Do(ctx, llmclient.Request{Method: http.MethodGet, Endpoint: "/models"}, &upstream); err != nil {
		return nil, core.MarkModelListingUnsupported(err)
	}
	return providers.ModelList(upstream.Data, modelInfo.toCore), nil
}

func (m modelInfo) toCore() core.Model {
	id := strings.TrimSpace(m.ID)
	kind := strings.TrimSpace(m.Kind)
	// Decide is listed as "chat" but accepts a classifier-specific request,
	// not a conversation. A plain OpenAI-compatible proxy may omit kind.
	if id == "nodecode-decide-v1" || (kind != "" && kind != "chat") {
		return core.Model{}
	}
	model := core.Model{
		ID:      id,
		Object:  providers.ModelObject(m.Object),
		OwnedBy: strings.TrimSpace(m.OwnedBy),
		Created: m.Created,
	}
	if kind == "" {
		return model
	}
	modes := []string{"chat", "responses"}
	model.Metadata = &core.ModelMetadata{
		DisplayName: strings.TrimSpace(m.Name),
		Modes:       modes,
		Categories:  core.CategoriesForModes(modes),
	}
	if m.ContextLength > 0 {
		model.Metadata.ContextWindow = new(m.ContextLength)
	}
	if m.MaxOutputTokens > 0 {
		model.Metadata.MaxOutputTokens = new(m.MaxOutputTokens)
	}
	return model
}
