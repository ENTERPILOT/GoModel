package entrim

import (
	"context"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

type modelsResponse struct {
	Object string      `json:"object"`
	Data   []modelInfo `json:"data"`
}

type modelInfo struct {
	ID              string        `json:"id"`
	Object          string        `json:"object"`
	OwnedBy         string        `json:"owned_by"`
	Created         int64         `json:"created"`
	MaxInputTokens  int           `json:"max_input_tokens"`
	MaxOutputTokens int           `json:"max_output_tokens"`
	Status          string        `json:"status"`
	Pricing         *modelPricing `json:"pricing"`
}

type modelPricing struct {
	Prompt         string `json:"prompt"`
	Completion     string `json:"completion"`
	InputCacheRead string `json:"input_cache_read"`
}

// ListModels returns Entrim's model listing while keeping the context limits
// and per-token pricing each entry reports. Retired models are omitted because
// Entrim rejects requests for them.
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
	if strings.EqualFold(strings.TrimSpace(m.Status), "retired") {
		return core.Model{}
	}
	id := strings.TrimSpace(m.ID)
	modes := entrimModes(id)
	metadata := &core.ModelMetadata{
		Modes:      modes,
		Categories: core.CategoriesForModes(modes),
		Pricing:    m.Pricing.toCore(),
	}
	if m.MaxInputTokens > 0 {
		metadata.ContextWindow = new(m.MaxInputTokens)
	}
	if m.MaxOutputTokens > 0 {
		metadata.MaxOutputTokens = new(m.MaxOutputTokens)
	}
	return core.Model{
		ID:       id,
		Object:   providers.ModelObject(m.Object),
		OwnedBy:  strings.TrimSpace(m.OwnedBy),
		Created:  m.Created,
		Metadata: metadata,
	}
}

// entrimModes classifies the embedding entry Entrim lists alongside its chat
// models. Entrim serves chat completions and, through translation, the
// Responses API for the remaining models.
func entrimModes(id string) []string {
	name := strings.ToLower(strings.TrimSpace(id))
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	if strings.Contains(name, "embed") {
		return []string{"embedding"}
	}
	return []string{"chat", "responses"}
}

// toCore converts Entrim's per-token USD rates to per-million-token pricing.
func (p *modelPricing) toCore() *core.ModelPricing {
	if p == nil {
		return nil
	}
	pricing := &core.ModelPricing{Currency: "USD"}
	priced := false
	if rate, ok := providers.PerTokenRateToMtok(p.Prompt); ok {
		pricing.InputPerMtok = &rate
		priced = true
	}
	if rate, ok := providers.PerTokenRateToMtok(p.Completion); ok {
		pricing.OutputPerMtok = &rate
		priced = true
	}
	if rate, ok := providers.PerTokenRateToMtok(p.InputCacheRead); ok {
		pricing.CachedInputPerMtok = &rate
		priced = true
	}
	if !priced {
		return nil
	}
	return pricing
}
