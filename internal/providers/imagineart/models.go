package imagineart

import (
	"context"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

// modelsResponse mirrors ImagineArt's GET /models payload: an envelope whose
// data entries describe each generation model and the inputs it accepts.
type modelsResponse struct {
	Data []modelInfo `json:"data"`
}

type modelInfo struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Name        string `json:"name"`
	Maker       string `json:"maker"`
	Description string `json:"description"`
}

// ListModels returns ImagineArt's live model catalog. Image models carry the
// image_generation mode the gateway routes; video models stay listed without
// a mode, since the gateway has no video endpoint and they are reached
// through native passthrough instead.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var upstream modelsResponse
	if err := p.client.Do(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: "/models",
	}, &upstream); err != nil {
		return nil, err
	}
	return providers.ModelList(upstream.Data, modelInfo.toCore), nil
}

func (m modelInfo) toCore() core.Model {
	id := strings.TrimSpace(m.ID)
	if id == "" {
		return core.Model{}
	}
	metadata := &core.ModelMetadata{
		DisplayName: strings.TrimSpace(m.Name),
		Description: strings.TrimSpace(m.Description),
	}
	switch strings.ToLower(strings.TrimSpace(m.Type)) {
	case "image":
		metadata.Modes = []string{"image_generation"}
		metadata.Categories = []core.ModelCategory{core.CategoryImage}
	case "video":
		metadata.Categories = []core.ModelCategory{core.CategoryVideo}
	}
	ownedBy := strings.TrimSpace(m.Maker)
	if ownedBy == "" {
		ownedBy = "imagineart"
	}
	return core.Model{
		ID:       id,
		Object:   "model",
		OwnedBy:  ownedBy,
		Metadata: metadata,
	}
}
