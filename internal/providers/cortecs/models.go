package cortecs

import (
	"context"
	"math"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

// Cortecs /models returns only Instruct models by default. The other tag
// queries below collect the model kinds the gateway can serve; models whose
// only tags are OCR, rerank, or decisions are not included because the gateway
// has no matching typed route for them.
var modelListTags = []string{
	"",
	"Embedding",
	"Image-Gen",
	"Image-Edit",
	"Speech",
	"Transcription",
}

type modelsResponse struct {
	Object string      `json:"object"`
	Data   []modelInfo `json:"data"`
}

type modelInfo struct {
	ID                string        `json:"id"`
	Object            string        `json:"object"`
	OwnedBy           string        `json:"owned_by"`
	Created           int64         `json:"created"`
	Description       string        `json:"description"`
	Pricing           *modelPricing `json:"pricing"`
	ContextSize       int           `json:"context_size"`
	MaxOutputTokens   int           `json:"max_output_tokens"`
	Tags              []string      `json:"tags"`
	InputModalities   []string      `json:"input_modalities"`
	SupportedFeatures []string      `json:"supported_features"`
}

type modelPricing struct {
	Currency           string   `json:"currency"`
	InputToken         *float64 `json:"input_token"`
	OutputToken        *float64 `json:"output_token"`
	CacheReadCost      *float64 `json:"cache_read_cost"`
	CacheWriteCost     *float64 `json:"cache_write_cost"`
	CacheWrite1hCost   *float64 `json:"cache_write_1h_cost"`
	AudioCost          *float64 `json:"audio_cost"`
	SpeechCost         *float64 `json:"speech_cost"`
	OCRCost            *float64 `json:"ocr_cost"`
	OutputCostPerImage *float64 `json:"output_cost_per_image"`
	// OutputCostPerAdditionalMegapixel has no gateway pricing field.
	OutputCostPerAdditionalMegapixel *float64 `json:"output_cost_per_additional_megapixel"`
}

// ListModels returns Cortecs' model catalog, keeping context limits,
// capabilities, modalities, and pricing. Because the Models API defaults to
// Instruct models and separates embeddings, images, speech, and transcription
// behind tag filters, every served kind is listed and merged by model ID.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	merged := make(map[string]*modelInfo)
	order := make([]string, 0)
	for _, tag := range modelListTags {
		endpoint := "/models?currency=USD"
		if tag != "" {
			endpoint += "&tag=" + tag
		}
		var page modelsResponse
		if err := p.Do(ctx, llmclient.Request{
			Method:   http.MethodGet,
			Endpoint: endpoint,
		}, &page); err != nil {
			return nil, err
		}
		for _, model := range page.Data {
			id := strings.TrimSpace(model.ID)
			if id == "" {
				continue
			}
			model.ID = id
			requestedTag := tag
			if requestedTag == "" {
				requestedTag = "Instruct"
			}
			if !hasTag(model.Tags, requestedTag) {
				model.Tags = append(model.Tags, requestedTag)
			}
			existing, ok := merged[id]
			if !ok {
				copied := model
				merged[id] = &copied
				order = append(order, id)
				continue
			}
			mergeModel(existing, model)
		}
	}
	entries := make([]modelInfo, 0, len(order))
	for _, id := range order {
		entries = append(entries, *merged[id])
	}
	return providers.ModelList(entries, modelInfo.toCore), nil
}

func hasTag(tags []string, want string) bool {
	for _, tag := range tags {
		if strings.EqualFold(strings.TrimSpace(tag), want) {
			return true
		}
	}
	return false
}

func mergeModel(dst *modelInfo, src modelInfo) {
	if dst.Object == "" {
		dst.Object = src.Object
	}
	if dst.OwnedBy == "" {
		dst.OwnedBy = src.OwnedBy
	}
	if dst.Created == 0 {
		dst.Created = src.Created
	}
	if dst.Description == "" {
		dst.Description = src.Description
	}
	if dst.Pricing == nil {
		dst.Pricing = src.Pricing
	} else {
		mergePricing(dst.Pricing, src.Pricing)
	}
	if dst.ContextSize == 0 {
		dst.ContextSize = src.ContextSize
	}
	if dst.MaxOutputTokens == 0 {
		dst.MaxOutputTokens = src.MaxOutputTokens
	}
	for _, tag := range src.Tags {
		if !hasTag(dst.Tags, tag) {
			dst.Tags = append(dst.Tags, tag)
		}
	}
	for _, modality := range src.InputModalities {
		dst.InputModalities = appendUniqueFold(dst.InputModalities, modality)
	}
	for _, feature := range src.SupportedFeatures {
		dst.SupportedFeatures = appendUniqueFold(dst.SupportedFeatures, feature)
	}
}

func mergePricing(dst, src *modelPricing) {
	if dst == nil || src == nil {
		return
	}
	if dst.Currency == "" {
		dst.Currency = src.Currency
	}
	fillPricingField(&dst.InputToken, src.InputToken)
	fillPricingField(&dst.OutputToken, src.OutputToken)
	fillPricingField(&dst.CacheReadCost, src.CacheReadCost)
	fillPricingField(&dst.CacheWriteCost, src.CacheWriteCost)
	fillPricingField(&dst.CacheWrite1hCost, src.CacheWrite1hCost)
	fillPricingField(&dst.AudioCost, src.AudioCost)
	fillPricingField(&dst.SpeechCost, src.SpeechCost)
	fillPricingField(&dst.OCRCost, src.OCRCost)
	fillPricingField(&dst.OutputCostPerImage, src.OutputCostPerImage)
	fillPricingField(&dst.OutputCostPerAdditionalMegapixel, src.OutputCostPerAdditionalMegapixel)
}

func fillPricingField(dst **float64, src *float64) {
	if *dst == nil && src != nil {
		*dst = src
	}
}

func appendUniqueFold(values []string, value string) []string {
	for _, existing := range values {
		if strings.EqualFold(strings.TrimSpace(existing), strings.TrimSpace(value)) {
			return values
		}
	}
	return append(values, value)
}

func (m modelInfo) toCore() core.Model {
	modes := modesFromTags(m.Tags)
	capabilities := providers.CapabilitiesFromFeatures(nil, m.SupportedFeatures)
	capabilities = providers.CapabilitiesFromInputModalities(capabilities, m.InputModalities)
	metadata := &core.ModelMetadata{
		Description:  strings.TrimSpace(m.Description),
		Capabilities: capabilities,
		Pricing:      m.Pricing.toCore(),
	}
	if len(modes) > 0 {
		metadata.Modes = modes
		metadata.Categories = core.CategoriesForModes(modes)
	}
	if m.ContextSize > 0 {
		metadata.ContextWindow = new(m.ContextSize)
	}
	if m.MaxOutputTokens > 0 {
		metadata.MaxOutputTokens = new(m.MaxOutputTokens)
	}
	if metadata.Description == "" && len(metadata.Capabilities) == 0 && metadata.Pricing == nil &&
		len(metadata.Modes) == 0 && metadata.ContextWindow == nil && metadata.MaxOutputTokens == nil {
		metadata = nil
	}
	return core.Model{
		ID:       strings.TrimSpace(m.ID),
		Object:   providers.ModelObject(m.Object),
		OwnedBy:  strings.TrimSpace(m.OwnedBy),
		Created:  m.Created,
		Metadata: metadata,
	}
}

func modesFromTags(tags []string) []string {
	modes := make([]string, 0, 4)
	add := func(mode string) {
		for _, existing := range modes {
			if existing == mode {
				return
			}
		}
		modes = append(modes, mode)
	}
	for _, tag := range tags {
		switch strings.ToLower(strings.TrimSpace(tag)) {
		case "instruct":
			add("chat")
			add("responses")
		case "embedding":
			add("embedding")
		case "image-gen":
			add("image_generation")
		case "image-edit":
			add("image_edit")
		case "speech":
			add("audio_speech")
		case "transcription":
			add("audio_transcription")
		}
	}
	return modes
}

// toCore converts Cortecs' rates to gateway pricing metadata. Cortecs quotes
// token rates already per million tokens, audio per second, speech per million
// characters, OCR per thousand pages, and images per image.
func (p *modelPricing) toCore() *core.ModelPricing {
	if p == nil {
		return nil
	}
	pricing := &core.ModelPricing{
		Currency:            strings.ToUpper(strings.TrimSpace(p.Currency)),
		InputPerMtok:        validRate(p.InputToken),
		OutputPerMtok:       validRate(p.OutputToken),
		CachedInputPerMtok:  validRate(p.CacheReadCost),
		CacheWritePerMtok:   validRate(p.CacheWriteCost),
		CacheWrite1hPerMtok: validRate(p.CacheWrite1hCost),
		PerSecondInput:      validRate(p.AudioCost),
		PerImage:            validRate(p.OutputCostPerImage),
	}
	if pricing.Currency == "" {
		pricing.Currency = "USD"
	}
	if rate := validRate(p.SpeechCost); rate != nil {
		scaled := *rate / 1_000_000
		pricing.PerCharacterInput = &scaled
	}
	if rate := validRate(p.OCRCost); rate != nil {
		scaled := *rate / 1_000
		pricing.PerPage = &scaled
	}
	if pricing.InputPerMtok == nil && pricing.OutputPerMtok == nil && pricing.CachedInputPerMtok == nil &&
		pricing.CacheWritePerMtok == nil && pricing.CacheWrite1hPerMtok == nil &&
		pricing.PerSecondInput == nil && pricing.PerCharacterInput == nil &&
		pricing.PerPage == nil && pricing.PerImage == nil {
		return nil
	}
	return pricing
}

func validRate(rate *float64) *float64 {
	if rate == nil {
		return nil
	}
	value := *rate
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil
	}
	return &value
}
