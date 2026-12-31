package sidehop

import (
	"context"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

const chatEndpoint = "/v1/chat/completions"

type modelInfo struct {
	ID            string        `json:"id"`
	Object        string        `json:"object"`
	Created       int64         `json:"created"`
	OwnedBy       string        `json:"owned_by"`
	ContextLength int           `json:"context_length"`
	Pricing       *modelPricing `json:"pricing"`
	Batch         struct {
		Pricing *modelPricing `json:"pricing"`
	} `json:"batch"`
	Endpoint     string `json:"endpoint"`
	Capabilities struct {
		ToolCalls *bool `json:"tool_calls"`
		Streaming *bool `json:"streaming"`
	} `json:"capabilities"`
}

// modelPricing holds USD prices per million tokens.
type modelPricing struct {
	Input       *float64 `json:"input"`
	CachedInput *float64 `json:"cached_input"`
	Output      *float64 `json:"output"`
}

// ListModels keeps the context length, prices and capabilities Sidehop
// publishes, and skips models that another endpoint serves.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var catalog struct {
		Data []modelInfo `json:"data"`
	}
	if err := p.Do(ctx, llmclient.Request{Method: http.MethodGet, Endpoint: "/models"}, &catalog); err != nil {
		return nil, core.MarkModelListingUnsupported(err)
	}
	return providers.ModelList(catalog.Data, modelInfo.toCore), nil
}

func (m modelInfo) toCore() core.Model {
	// Decision models are listed too, but they cannot serve chat requests.
	// Entries without an endpoint are kept for custom base URLs.
	if m.Endpoint != "" && m.Endpoint != chatEndpoint {
		return core.Model{}
	}
	// Responses requests are translated to chat, so only chat is native.
	modes := []string{"chat"}
	meta := &core.ModelMetadata{
		Modes:      modes,
		Categories: core.CategoriesForModes(modes),
		Pricing:    m.Pricing.toCore(m.Batch.Pricing),
	}
	if m.ContextLength > 0 {
		meta.ContextWindow = new(m.ContextLength)
	}
	if supported := m.Capabilities.ToolCalls; supported != nil {
		meta.Capabilities = providers.SetCapability(meta.Capabilities, "tools", *supported)
	}
	if supported := m.Capabilities.Streaming; supported != nil {
		meta.Capabilities = providers.SetCapability(meta.Capabilities, "streaming", *supported)
	}
	return core.Model{
		ID:       strings.TrimSpace(m.ID),
		Object:   providers.ModelObject(m.Object),
		Created:  m.Created,
		OwnedBy:  strings.TrimSpace(m.OwnedBy),
		Metadata: meta,
	}
}

// toCore adds the batch prices when the model can run in a batch.
func (p *modelPricing) toCore(batch *modelPricing) *core.ModelPricing {
	if p == nil || (p.Input == nil && p.Output == nil) {
		return nil
	}
	pricing := &core.ModelPricing{
		Currency:           "USD",
		InputPerMtok:       p.Input,
		CachedInputPerMtok: p.CachedInput,
		OutputPerMtok:      p.Output,
	}
	if batch != nil {
		pricing.BatchInputPerMtok = batch.Input
		pricing.BatchOutputPerMtok = batch.Output
	}
	return pricing
}
