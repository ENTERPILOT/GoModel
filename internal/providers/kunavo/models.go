package kunavo

import (
	"context"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

type modelInfo struct {
	ID            string `json:"id"`
	Object        string `json:"object"`
	Created       int64  `json:"created"`
	OwnedBy       string `json:"owned_by"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	ContextLength int    `json:"context_length"`
	Kunavo        *struct {
		Endpoint        string   `json:"endpoint"`
		Capabilities    []string `json:"capabilities"`
		ContextWindow   int      `json:"context_window"`
		MaxOutputTokens int      `json:"max_output_tokens"`
	} `json:"kunavo"`
}

// ListModels filters the mixed /models catalog by the endpoint each ID
// accepts. Media models use separate APIs and cannot serve chat requests.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var catalog struct {
		Data []modelInfo `json:"data"`
	}
	if err := p.Do(ctx, llmclient.Request{Method: http.MethodGet, Endpoint: "/models"}, &catalog); err != nil {
		return nil, err
	}
	return providers.ModelList(catalog.Data, modelInfo.toCore), nil
}

func (m modelInfo) toCore() core.Model {
	id := strings.TrimSpace(m.ID)
	if id == "" {
		return core.Model{}
	}
	meta := &core.ModelMetadata{
		DisplayName: strings.TrimSpace(m.Name),
		Description: strings.TrimSpace(m.Description),
	}
	// A custom base URL may return plain OpenAI records. Keep those IDs
	// without guessing their modes, but skip unknown Kunavo endpoints.
	if k := m.Kunavo; k != nil {
		switch strings.TrimSpace(k.Endpoint) {
		case "chat":
			meta.Modes = []string{"chat", "responses"}
		case "embedding":
			meta.Modes = []string{"embedding"}
		default:
			return core.Model{}
		}
		meta.Categories = core.CategoriesForModes(meta.Modes)
		if m.ContextLength <= 0 {
			m.ContextLength = k.ContextWindow
		}
		if k.MaxOutputTokens > 0 {
			meta.MaxOutputTokens = new(k.MaxOutputTokens)
		}
		for _, feature := range k.Capabilities {
			if feature == "function" {
				feature = "function_calling"
			}
			meta.Capabilities = providers.SetCapability(meta.Capabilities, feature, true)
		}
	}
	if m.ContextLength > 0 {
		meta.ContextWindow = new(m.ContextLength)
	}
	owner := strings.TrimSpace(m.OwnedBy)
	if owner == "" {
		owner = "kunavo"
	}
	return core.Model{
		ID:       id,
		Object:   providers.ModelObject(m.Object),
		Created:  m.Created,
		OwnedBy:  owner,
		Metadata: meta,
	}
}
