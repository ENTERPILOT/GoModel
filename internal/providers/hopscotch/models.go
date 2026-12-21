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
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	OwnedBy string       `json:"owned_by"`
	Created int64        `json:"created"`
	Details *modelDetail `json:"uniblock"`
}

// modelDetail is Hopscotch's listing extension. endpoint_families names the
// API surfaces (chat_completions, embeddings, image_generations, ...) that
// serve the model. Rates are thousandths of a currency unit per million
// tokens: 1400 is 1.40 per million.
type modelDetail struct {
	DisplayName               string            `json:"display_name"`
	EndpointFamilies          []string          `json:"endpoint_families"`
	ContextWindowTokens       int               `json:"context_window_tokens"`
	MaxOutputTokens           int               `json:"max_output_tokens"`
	CurrencyCode              string            `json:"currency_code"`
	InputRateThousandths      *float64          `json:"input_rate_thousandths"`
	OutputRateThousandths     *float64          `json:"output_rate_thousandths"`
	CacheReadRateThousandths  *float64          `json:"cache_read_rate_thousandths"`
	CacheWriteRateThousandths *float64          `json:"cache_write_rate_thousandths"`
	ReasoningRateThousandths  *float64          `json:"reasoning_rate_thousandths"`
	Capabilities              map[string]string `json:"capabilities"`
}

// ListModels returns the models Hopscotch serves through chat completions,
// the only surface this adapter forwards, and marks them as chat models.
// Models whose endpoint families exclude chat completions (embeddings, image,
// audio and video models) are skipped so the catalog never advertises a model
// that can only fail. An entry without endpoint families gives no signal and
// is kept as a chat model. The listing's display name, context and output
// limits, rates and known capabilities are kept as model metadata.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var upstream modelsResponse
	if err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: "/models",
	}, &upstream); err != nil {
		return nil, core.MarkModelListingUnsupported(err)
	}
	return providers.ModelList(upstream.Data, modelInfo.toCore), nil
}

func (m modelInfo) toCore() core.Model {
	if m.Details != nil && len(m.Details.EndpointFamilies) > 0 &&
		!slices.Contains(m.Details.EndpointFamilies, "chat_completions") {
		return core.Model{}
	}
	modes := []string{"chat"}
	metadata := &core.ModelMetadata{
		Modes:      modes,
		Categories: core.CategoriesForModes(modes),
	}
	if d := m.Details; d != nil {
		metadata.DisplayName = strings.TrimSpace(d.DisplayName)
		if d.ContextWindowTokens > 0 {
			metadata.ContextWindow = new(d.ContextWindowTokens)
		}
		if d.MaxOutputTokens > 0 {
			metadata.MaxOutputTokens = new(d.MaxOutputTokens)
		}
		metadata.Pricing = d.pricing()
		metadata.Capabilities = d.capabilities()
	}
	return core.Model{
		ID:       strings.TrimSpace(m.ID),
		Object:   providers.ModelObject(m.Object),
		OwnedBy:  strings.TrimSpace(m.OwnedBy),
		Created:  m.Created,
		Metadata: metadata,
	}
}

// pricing converts the listed rates to per-million-token prices. A model
// with neither an input nor an output rate reports no pricing.
func (d *modelDetail) pricing() *core.ModelPricing {
	if d.InputRateThousandths == nil && d.OutputRateThousandths == nil {
		return nil
	}
	currency := strings.TrimSpace(d.CurrencyCode)
	if currency == "" {
		currency = "USD"
	}
	return &core.ModelPricing{
		Currency:               currency,
		InputPerMtok:           perMtok(d.InputRateThousandths),
		OutputPerMtok:          perMtok(d.OutputRateThousandths),
		CachedInputPerMtok:     perMtok(d.CacheReadRateThousandths),
		CacheWritePerMtok:      perMtok(d.CacheWriteRateThousandths),
		ReasoningOutputPerMtok: perMtok(d.ReasoningRateThousandths),
	}
}

func perMtok(thousandths *float64) *float64 {
	if thousandths == nil || *thousandths < 0 {
		return nil
	}
	return new(*thousandths / 1000)
}

// capabilities keeps the capabilities the listing states as "yes" or "no";
// "unknown" is left out so it does not read as unsupported.
func (d *modelDetail) capabilities() map[string]bool {
	var capabilities map[string]bool
	for _, name := range []string{"tools", "json_mode", "vision"} {
		switch d.Capabilities[name] {
		case "yes":
			capabilities = providers.SetCapability(capabilities, name, true)
		case "no":
			capabilities = providers.SetCapability(capabilities, name, false)
		}
	}
	return capabilities
}
