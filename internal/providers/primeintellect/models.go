package primeintellect

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

type modelInfo struct {
	ID                  string        `json:"id"`
	Object              string        `json:"object"`
	Created             int64         `json:"created"`
	OwnedBy             string        `json:"owned_by"`
	DisplayName         string        `json:"display_name"`
	Name                string        `json:"name"`
	ContextLength       int           `json:"context_length"`
	ContextWindow       int           `json:"context_window"`
	MaxOutputLength     int           `json:"max_output_length"`
	MaxOutputTokens     int           `json:"max_output_tokens"`
	InputModalities     []string      `json:"input_modalities"`
	OutputModalities    []string      `json:"output_modalities"`
	SupportedParameters []string      `json:"supported_parameters"`
	Pricing             *modelPricing `json:"pricing"`
}

// modelPricing holds Prime Intellect's USD rates per million tokens.
type modelPricing struct {
	InputPerMtok       *float64 `json:"input_usd_per_mtok"`
	OutputPerMtok      *float64 `json:"output_usd_per_mtok"`
	CachedInputPerMtok *float64 `json:"cache_read_usd_per_mtok"`
	CacheWritePerMtok  *float64 `json:"cache_write_usd_per_mtok"`
}

// servableOutputModalities lists Prime Intellect output modalities that
// GoModel can route to: text through chat completions, embeddings through
// /embeddings, and decisions through /v1/decisions -> /evaluations. Models
// listing only rerank or transcription have no working surface on this
// adapter and are skipped.
var servableOutputModalities = map[string]struct{}{
	"text":       {},
	"embeddings": {},
	"decisions":  {},
}

// ListModels fetches Prime Intellect's model catalog while preserving
// modalities, context limits, capabilities, and pricing.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var catalog struct {
		Data []modelInfo `json:"data"`
	}
	if err := p.Do(ctx, llmclient.Request{Method: http.MethodGet, Endpoint: "/models"}, &catalog); err != nil {
		return nil, core.MarkModelListingUnsupported(err)
	}
	return providers.ModelList(catalog.Data, modelInfo.toCore), nil
}

func (m modelInfo) servable() bool {
	if len(m.OutputModalities) == 0 {
		return true
	}
	for _, modality := range m.OutputModalities {
		if _, ok := servableOutputModalities[strings.ToLower(strings.TrimSpace(modality))]; ok {
			return true
		}
	}
	return false
}

func (m modelInfo) toCore() core.Model {
	id := strings.TrimSpace(m.ID)
	if id == "" || !m.servable() {
		return core.Model{}
	}
	ownedBy := strings.TrimSpace(m.OwnedBy)
	if ownedBy == "" {
		ownedBy = "primeintellect"
	}
	return core.Model{
		ID:       id,
		Object:   providers.ModelObject(m.Object),
		Created:  m.Created,
		OwnedBy:  ownedBy,
		Metadata: m.metadata(),
	}
}

func (m modelInfo) metadata() *core.ModelMetadata {
	modes := make([]string, 0, 2)
	decisions := false
	for _, modality := range m.OutputModalities {
		switch strings.ToLower(strings.TrimSpace(modality)) {
		case "text":
			if !slices.Contains(modes, "chat") {
				modes = append(modes, "chat")
			}
		case "embeddings":
			if !slices.Contains(modes, "embedding") {
				modes = append(modes, "embedding")
			}
		case "decisions":
			decisions = true
		}
	}

	displayName := strings.TrimSpace(m.DisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(m.Name)
	}
	capabilities := m.capabilities(decisions)
	pricing := m.Pricing.toCore()

	meta := &core.ModelMetadata{
		DisplayName:  displayName,
		Capabilities: capabilities,
		Pricing:      pricing,
	}
	switch {
	case len(modes) > 0:
		meta.Modes = modes
		meta.Categories = core.CategoriesForModes(modes)
	case decisions:
		// Decision models answer evaluation requests only, with no generation
		// mode, so chat/responses/embeddings never route to them.
		meta.Categories = []core.ModelCategory{core.CategoryUtility}
	}
	contextWindow := max(m.ContextWindow, m.ContextLength)
	if contextWindow > 0 {
		meta.ContextWindow = new(contextWindow)
	}
	maxOutput := max(m.MaxOutputTokens, m.MaxOutputLength)
	if maxOutput > 0 {
		meta.MaxOutputTokens = new(maxOutput)
	}
	if len(meta.Categories) == 0 && meta.ContextWindow == nil && meta.MaxOutputTokens == nil &&
		meta.Pricing == nil && meta.Capabilities == nil && meta.DisplayName == "" {
		return nil
	}
	return meta
}

func (m modelInfo) capabilities(decisions bool) map[string]bool {
	var capabilities map[string]bool
	for _, parameter := range m.SupportedParameters {
		switch strings.ToLower(strings.TrimSpace(parameter)) {
		case "tools", "tool_choice", "parallel_tool_calls", "reasoning", "structured_outputs", "response_format":
			capabilities = providers.SetCapability(capabilities, parameter, true)
		}
	}
	capabilities = providers.CapabilitiesFromInputModalities(capabilities, m.InputModalities)
	// Mark text-only decision models explicitly as non-vision when the catalog
	// declares input modalities without image, so the gateway can skip them or
	// fail over on image requests.
	if decisions && len(m.InputModalities) > 0 && !capabilities["vision"] {
		capabilities = providers.SetCapability(capabilities, "vision", false)
	}
	return capabilities
}

func (p *modelPricing) toCore() *core.ModelPricing {
	if p == nil || (p.InputPerMtok == nil && p.OutputPerMtok == nil) {
		return nil
	}
	return &core.ModelPricing{
		Currency:           "USD",
		InputPerMtok:       p.InputPerMtok,
		OutputPerMtok:      p.OutputPerMtok,
		CachedInputPerMtok: p.CachedInputPerMtok,
		CacheWritePerMtok:  p.CacheWritePerMtok,
	}
}
