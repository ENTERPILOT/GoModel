package imagineart

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

// modelsResponse mirrors ImagineArt's GET /models payload: an envelope whose
// data entries describe each generation model and the inputs it accepts. The
// catalog is cursor-paginated (20 per page by default), with the continuation
// in pagination.next_cursor while pagination.has_more is true.
type modelsResponse struct {
	Data       []modelInfo `json:"data"`
	Pagination struct {
		HasMore    bool   `json:"has_more"`
		NextCursor string `json:"next_cursor"`
	} `json:"pagination"`
}

type modelInfo struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Name        string `json:"name"`
	Maker       string `json:"maker"`
	Description string `json:"description"`
}

// maxModelPages bounds cursor pagination so a faulty upstream that keeps
// returning fresh cursors cannot stall discovery or accumulate models
// without limit. At 20 models a page it covers 400 models, far beyond the
// current catalog; a listing still going past it is an error rather than a
// silently partial catalog.
const maxModelPages = 20

// ListModels returns ImagineArt's live model catalog. Image models carry the
// image_generation mode the gateway routes; video models stay listed without
// a mode, since the gateway has no video endpoint and they are reached
// through native passthrough instead.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var models []modelInfo
	endpoint := "/models"
	seen := map[string]bool{}
	for page := range maxModelPages {
		var upstream modelsResponse
		if err := p.client.Do(ctx, llmclient.Request{
			Method:   http.MethodGet,
			Endpoint: endpoint,
		}, &upstream); err != nil {
			return nil, err
		}
		models = append(models, upstream.Data...)
		cursor := strings.TrimSpace(upstream.Pagination.NextCursor)
		if !upstream.Pagination.HasMore {
			break
		}
		if cursor == "" || seen[cursor] {
			return nil, core.NewProviderError("imagineart", http.StatusBadGateway,
				"ImagineArt models listing returned an unusable continuation cursor", nil)
		}
		if page == maxModelPages-1 {
			return nil, core.NewProviderError("imagineart", http.StatusBadGateway,
				fmt.Sprintf("ImagineArt models listing did not end within %d pages", maxModelPages), nil)
		}
		seen[cursor] = true
		endpoint = "/models?cursor=" + url.QueryEscape(cursor)
	}
	return providers.ModelList(models, modelInfo.toCore), nil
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
