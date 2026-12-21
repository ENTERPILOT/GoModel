package nodecode

import (
	"context"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

type modelPricing struct {
	InputPerMillion       *float64 `json:"input_per_million"`
	CachedInputPerMillion *float64 `json:"cached_input_per_million"`
	OutputPerMillion      *float64 `json:"output_per_million"`
	Currency              string   `json:"currency"`
}

type modelInfo struct {
	ID              string        `json:"id"`
	Object          string        `json:"object"`
	OwnedBy         string        `json:"owned_by"`
	Created         int64         `json:"created"`
	Name            string        `json:"name"`
	Kind            string        `json:"kind"`
	ContextLength   int           `json:"context_length"`
	MaxOutputTokens int           `json:"max_output_tokens"`
	Pricing         *modelPricing `json:"pricing"`
}

// ListModels discovers chat models, token limits and pricing. The same catalog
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

func (p *modelPricing) toCore() *core.ModelPricing {
	if p == nil || (p.InputPerMillion == nil && p.CachedInputPerMillion == nil && p.OutputPerMillion == nil) {
		return nil
	}
	currency := strings.ToUpper(strings.TrimSpace(p.Currency))
	if currency == "" {
		currency = "USD"
	}
	return &core.ModelPricing{
		Currency:           currency,
		InputPerMtok:       p.InputPerMillion,
		CachedInputPerMtok: p.CachedInputPerMillion,
		OutputPerMtok:      p.OutputPerMillion,
	}
}

func (m modelInfo) toCore() core.Model {
	id := strings.TrimSpace(m.ID)
	kind := strings.TrimSpace(m.Kind)
	// Decide is listed as "chat" but accepts a classifier-specific request,
	// not a conversation. A plain OpenAI-compatible proxy may omit kind.
	if id == "" || id == "nodecode-decide-v1" || (kind != "" && kind != "chat") {
		return core.Model{}
	}
	model := core.Model{
		ID:      id,
		Object:  providers.ModelObject(m.Object),
		OwnedBy: strings.TrimSpace(m.OwnedBy),
		Created: m.Created,
	}
	displayName := strings.TrimSpace(m.Name)
	pricing := m.Pricing.toCore()
	if kind != "chat" && displayName == "" && m.ContextLength <= 0 && m.MaxOutputTokens <= 0 && pricing == nil {
		return model
	}
	meta := &core.ModelMetadata{
		DisplayName: displayName,
		Pricing:     pricing,
	}
	if kind == "chat" {
		modes := []string{"chat", "responses"}
		meta.Modes = modes
		meta.Categories = core.CategoriesForModes(modes)
	}
	if m.ContextLength > 0 {
		meta.ContextWindow = new(m.ContextLength)
	}
	if m.MaxOutputTokens > 0 {
		meta.MaxOutputTokens = new(m.MaxOutputTokens)
	}
	model.Metadata = meta
	return model
}
