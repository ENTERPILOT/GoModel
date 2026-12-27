package usage

import (
	"bytes"
	"io"
	"maps"
	"path"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/google/uuid"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/streaming"
)

// buildRawUsageFromDetails merges typed token detail fields into a RawUsage map.
// Keys use the same "prompt_" / "completion_" prefix convention as stream_wrapper.go,
// which cost.go providerMappings already consume.
func buildRawUsageFromDetails(ptd *core.PromptTokensDetails, ctd *core.CompletionTokensDetails) map[string]any {
	raw := make(map[string]any)
	if ptd != nil {
		if ptd.CachedTokens > 0 {
			raw["prompt_cached_tokens"] = ptd.CachedTokens
		}
		if ptd.AudioTokens > 0 {
			raw["prompt_audio_tokens"] = ptd.AudioTokens
		}
		if ptd.TextTokens > 0 {
			raw["prompt_text_tokens"] = ptd.TextTokens
		}
		if ptd.ImageTokens > 0 {
			raw["prompt_image_tokens"] = ptd.ImageTokens
		}
		if ptd.CacheWriteTokens > 0 {
			raw["prompt_cache_write_tokens"] = ptd.CacheWriteTokens
		}
	}
	if ctd != nil {
		if ctd.ReasoningTokens > 0 {
			raw["completion_reasoning_tokens"] = ctd.ReasoningTokens
		}
		if ctd.AudioTokens > 0 {
			raw["completion_audio_tokens"] = ctd.AudioTokens
		}
		if ctd.AcceptedPredictionTokens > 0 {
			raw["completion_accepted_prediction_tokens"] = ctd.AcceptedPredictionTokens
		}
		if ctd.RejectedPredictionTokens > 0 {
			raw["completion_rejected_prediction_tokens"] = ctd.RejectedPredictionTokens
		}
	}
	if len(raw) == 0 {
		return nil
	}
	return raw
}

func mergeRawUsageMaps(base map[string]any, overlays ...map[string]any) map[string]any {
	var merged map[string]any
	if len(base) > 0 {
		merged = maps.Clone(base)
	}
	for _, overlay := range overlays {
		if len(overlay) == 0 {
			continue
		}
		if merged == nil {
			merged = make(map[string]any, len(overlay))
		}
		for key, value := range overlay {
			if _, exists := merged[key]; exists {
				continue
			}
			merged[key] = value
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

// ExtractFromChatResponse extracts usage data from a ChatResponse.
// It normalizes the usage data into a UsageEntry and preserves raw extended data.
// If pricing is provided, granular cost fields are calculated.
// For `/v1/batches` endpoints (exact or subpath), batch pricing overrides
// (BatchInputPerMtok/BatchOutputPerMtok) may replace standard input/output rates.
func ExtractFromChatResponse(resp *core.ChatResponse, requestID, provider, endpoint string, pricing ...*core.ModelPricing) *UsageEntry {
	if resp == nil {
		return nil
	}

	entry := &UsageEntry{
		ID:           uuid.New().String(),
		RequestID:    requestID,
		ProviderID:   resp.ID,
		Timestamp:    time.Now().UTC(),
		Model:        resp.Model,
		Provider:     provider,
		Endpoint:     endpoint,
		InputTokens:  resp.Usage.PromptTokens,
		OutputTokens: resp.Usage.CompletionTokens,
		TotalTokens:  resp.Usage.TotalTokens,
	}

	entry.RawData = mergeRawUsageMaps(
		resp.Usage.RawUsage,
		buildRawUsageFromDetails(resp.Usage.PromptTokensDetails, resp.Usage.CompletionTokensDetails),
	)

	applyUsageCosts(entry, provider, endpoint, pricing...)

	return entry
}

// applyUsageCosts prices the entry with the rates in effect at its Timestamp
// (time-of-day pricing windows, e.g. DeepSeek off-peak hours) and endpoint
// (batch rates), so callers must set Timestamp before pricing the entry.
func applyUsageCosts(entry *UsageEntry, provider, endpoint string, pricing ...*core.ModelPricing) {
	if entry == nil {
		return
	}
	var effectivePricing *core.ModelPricing
	if len(pricing) > 0 && pricing[0] != nil {
		effectivePricing = pricingForEndpoint(pricing[0].AtTime(entry.Timestamp), endpoint)
	}
	outputTokens := completeOutputTokens(provider, entry.InputTokens, entry.OutputTokens, entry.TotalTokens, entry.RawData)
	costResult := CalculateUsageCost(entry.InputTokens, outputTokens, entry.RawData, provider, effectivePricing)
	entry.InputCost = costResult.InputCost
	entry.OutputCost = costResult.OutputCost
	entry.TotalCost = costResult.TotalCost
	entry.CostSource = costResult.Source
	entry.CostsCalculationCaveat = costResult.Caveat
}

// ExtractFromResponsesResponse extracts usage data from a ResponsesResponse.
// It normalizes the usage data into a UsageEntry and preserves raw extended data.
// If pricing is provided, cost fields are calculated.
// For `/v1/batches` endpoints (exact or subpath), batch pricing overrides
// (BatchInputPerMtok/BatchOutputPerMtok) may replace standard input/output rates.
func ExtractFromResponsesResponse(resp *core.ResponsesResponse, requestID, provider, endpoint string, pricing ...*core.ModelPricing) *UsageEntry {
	if resp == nil {
		return nil
	}

	entry := &UsageEntry{
		ID:         uuid.New().String(),
		RequestID:  requestID,
		ProviderID: resp.ID,
		Timestamp:  time.Now().UTC(),
		Model:      resp.Model,
		Provider:   provider,
		Endpoint:   endpoint,
	}

	populateResponsesUsage(entry, resp.Usage)
	applyUsageCosts(entry, provider, endpoint, pricing...)

	return entry
}

// ExtractFromResponseCompactResponse extracts usage data from a
// ResponseCompactResponse. Compaction responses omit a top-level model field,
// so callers supply the executed model explicitly.
func ExtractFromResponseCompactResponse(resp *core.ResponseCompactResponse, model, requestID, provider, endpoint string, pricing ...*core.ModelPricing) *UsageEntry {
	if resp == nil {
		return nil
	}

	entry := &UsageEntry{
		ID:         uuid.New().String(),
		RequestID:  requestID,
		ProviderID: resp.ID,
		Timestamp:  time.Now().UTC(),
		Model:      strings.TrimSpace(model),
		Provider:   provider,
		Endpoint:   endpoint,
	}

	populateResponsesUsage(entry, resp.Usage)
	if entry.TotalTokens == 0 {
		entry.TotalTokens = entry.InputTokens + entry.OutputTokens
	}
	applyUsageCosts(entry, provider, endpoint, pricing...)
	if entry.TotalTokens == 0 &&
		!isProviderReportedCostSource(entry.CostSource) &&
		tokenRatesAffectCost(effectiveEndpointPricing(endpoint, entry.Timestamp, pricing...)) &&
		entry.CostsCalculationCaveat == "" {
		entry.CostsCalculationCaveat = caveatEmbeddingMissingUsage
	}

	return entry
}

func populateResponsesUsage(entry *UsageEntry, u *core.ResponsesUsage) {
	if entry == nil || u == nil {
		return
	}
	entry.InputTokens = u.InputTokens
	entry.OutputTokens = u.OutputTokens
	entry.TotalTokens = u.TotalTokens
	entry.RawData = mergeRawUsageMaps(
		u.RawUsage,
		buildRawUsageFromDetails(u.PromptTokensDetails, u.CompletionTokensDetails),
	)
}

// ExtractFromEmbeddingResponse extracts usage data from an EmbeddingResponse.
// Embeddings only have prompt tokens (no output tokens).
// For `/v1/batches` endpoints (exact or subpath), BatchInputPerMtok may replace
// standard InputPerMtok when pricingForEndpoint applies batch overrides.
func ExtractFromEmbeddingResponse(resp *core.EmbeddingResponse, requestID, provider, endpoint string, pricing ...*core.ModelPricing) *UsageEntry {
	if resp == nil {
		return nil
	}

	// Embeddings produce no output tokens, so prompt and total tokens are the
	// same count; providers that report only one of them (e.g. total_tokens
	// alone) still yield a priced input count.
	inputTokens, totalTokens := resp.Usage.PromptTokens, resp.Usage.TotalTokens
	if inputTokens == 0 {
		inputTokens = totalTokens
	}
	if totalTokens == 0 {
		totalTokens = inputTokens
	}

	entry := &UsageEntry{
		ID:          uuid.New().String(),
		RequestID:   requestID,
		Timestamp:   time.Now().UTC(),
		Model:       resp.Model,
		Provider:    provider,
		Endpoint:    endpoint,
		InputTokens: inputTokens,
		TotalTokens: totalTokens,
		// Carry the provider's extra usage members into the cost pipeline, so
		// an embeddings provider that returns an exact per-request charge is
		// costed from that figure rather than from token rates. Nil for
		// providers that report nothing beyond the token counts.
		RawData: maps.Clone(resp.Usage.RawUsage),
	}

	applyUsageCosts(entry, provider, endpoint, pricing...)
	// Some providers report no embedding token usage at all (Gemini does not,
	// on either API surface), so a zero-token row prices at $0 from token
	// rates and understates the real call. Flag that — but not when the
	// configured pricing determines the cost without token counts (a
	// per-request price, or an explicit zero rate), where the recorded cost is
	// correct and calling it uncalculated would be false, and not when the
	// cost came from a figure the provider itself reported, which is
	// authoritative however many tokens it counted.
	if totalTokens == 0 &&
		!isProviderReportedCostSource(entry.CostSource) &&
		tokenRatesAffectCost(effectiveEndpointPricing(endpoint, entry.Timestamp, pricing...)) &&
		entry.CostsCalculationCaveat == "" {
		entry.CostsCalculationCaveat = caveatEmbeddingMissingUsage
	}

	return entry
}

// ExtractFromSSEUsage creates a UsageEntry from SSE-extracted usage data.
// This is used for streaming responses where usage is extracted from the final SSE event.
// If pricing is provided, cost fields are calculated.
// For `/v1/batches` endpoints (exact or subpath), batch pricing overrides
// (BatchInputPerMtok/BatchOutputPerMtok) may replace standard input/output rates.
func ExtractFromSSEUsage(
	providerID string,
	inputTokens, outputTokens, totalTokens int,
	rawData map[string]any,
	requestID, model, provider, endpoint string,
	pricing ...*core.ModelPricing,
) *UsageEntry {
	// Anthropic-style usage (and System One answers) report input and output
	// tokens without a total.
	if totalTokens == 0 {
		totalTokens = inputTokens + outputTokens
	}
	entry := &UsageEntry{
		ID:           uuid.New().String(),
		RequestID:    requestID,
		ProviderID:   providerID,
		Timestamp:    time.Now().UTC(),
		Model:        model,
		Provider:     provider,
		Endpoint:     endpoint,
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		TotalTokens:  totalTokens,
	}

	// Defensive copy to avoid races when original map might be mutated
	if len(rawData) > 0 {
		entry.RawData = maps.Clone(rawData)
	}

	applyUsageCosts(entry, provider, endpoint, pricing...)

	return entry
}

// ExtractFromCachedResponseBody converts a cached OpenAI-compatible response body into
// a synthetic usage entry for a cache hit. If the response body cannot be parsed, it
// still returns a minimal zero-token entry so cache-hit counts remain observable.
func ExtractFromCachedResponseBody(
	body []byte,
	requestID, model, provider, endpoint, cacheType string,
	pricing ...*core.ModelPricing,
) *UsageEntry {
	cacheType = normalizeCacheType(cacheType)
	if cacheType == "" {
		cacheType = CacheTypeExact
	}
	endpoint = normalizeCachedResponseEndpoint(endpoint)

	var entry *UsageEntry
	switch endpoint {
	case "/v1/chat/completions":
		var resp core.ChatResponse
		if err := json.Unmarshal(body, &resp); err == nil {
			entry = ExtractFromChatResponse(&resp, requestID, provider, endpoint, pricing...)
		}
	case "/v1/responses":
		var resp core.ResponsesResponse
		if err := json.Unmarshal(body, &resp); err == nil {
			entry = ExtractFromResponsesResponse(&resp, requestID, provider, endpoint, pricing...)
		}
	case "/v1/embeddings":
		var resp core.EmbeddingResponse
		if err := json.Unmarshal(body, &resp); err == nil {
			entry = ExtractFromEmbeddingResponse(&resp, requestID, provider, endpoint, pricing...)
		}
	}
	if entry == nil {
		entry = extractFromCachedSSEBody(body, requestID, model, provider, endpoint, pricing...)
	}
	if entry == nil {
		entry = extractFromCachedJSONBody(body, requestID, model, provider, endpoint, pricing...)
	}

	if entry == nil {
		entry = &UsageEntry{
			ID:         uuid.New().String(),
			RequestID:  strings.TrimSpace(requestID),
			Timestamp:  time.Now().UTC(),
			Model:      strings.TrimSpace(model),
			Provider:   strings.TrimSpace(provider),
			Endpoint:   endpoint,
			CacheType:  cacheType,
			ProviderID: "",
		}
		return entry
	}

	entry.CacheType = cacheType
	if normalized := strings.TrimSpace(requestID); normalized != "" {
		entry.RequestID = normalized
	}
	if normalized := strings.TrimSpace(model); normalized != "" {
		entry.Model = normalized
	}
	if normalized := strings.TrimSpace(provider); normalized != "" {
		entry.Provider = normalized
	}
	if endpoint != "" {
		entry.Endpoint = endpoint
	}
	return entry
}

type staticPricingResolver struct {
	pricing *core.ModelPricing
}

func (r staticPricingResolver) ResolvePricing(_, _ string) *core.ModelPricing {
	return r.pricing
}

func extractFromCachedSSEBody(
	body []byte,
	requestID, model, provider, endpoint string,
	pricing ...*core.ModelPricing,
) *UsageEntry {
	if len(bytes.TrimSpace(body)) == 0 || !bytes.Contains(body, []byte("data:")) {
		return nil
	}

	observer := &StreamUsageObserver{
		model:     strings.TrimSpace(model),
		provider:  strings.TrimSpace(provider),
		requestID: strings.TrimSpace(requestID),
		endpoint:  endpoint,
	}
	if len(pricing) > 0 && pricing[0] != nil {
		observer.pricingResolver = staticPricingResolver{pricing: pricing[0]}
	}

	stream := streaming.NewObservedSSEStream(io.NopCloser(bytes.NewReader(body)), observer)
	_, _ = io.Copy(io.Discard, stream)
	_ = stream.Close()

	return observer.cachedEntry
}

// extractFromCachedJSONBody reads usage from a cached JSON body of an
// endpoint without a typed response, such as a native /v1/systemone answer,
// the same way a live passthrough response is read.
// ExtractFromJSONBody creates a UsageEntry from a complete JSON response body
// whose usage member the stream observer reads, such as a Decision. It
// returns nil when the body is not a JSON object.
func ExtractFromJSONBody(body []byte, requestID, model, provider, endpoint string, pricing ...*core.ModelPricing) *UsageEntry {
	return extractFromCachedJSONBody(body, requestID, model, provider, endpoint, pricing...)
}

func extractFromCachedJSONBody(
	body []byte,
	requestID, model, provider, endpoint string,
	pricing ...*core.ModelPricing,
) *UsageEntry {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil || payload == nil {
		return nil
	}
	observer := &StreamUsageObserver{
		model:     strings.TrimSpace(model),
		provider:  strings.TrimSpace(provider),
		requestID: strings.TrimSpace(requestID),
		endpoint:  endpoint,
	}
	if len(pricing) > 0 && pricing[0] != nil {
		observer.pricingResolver = staticPricingResolver{pricing: pricing[0]}
	}
	observer.OnJSONEvent(payload)
	return observer.cachedEntry
}

func normalizeCachedResponseEndpoint(endpoint string) string {
	normalized := strings.TrimSpace(endpoint)
	if normalized == "" {
		return ""
	}

	cleaned := path.Clean(normalized)
	if cleaned == "." {
		return ""
	}
	if strings.HasPrefix(normalized, "/") && !strings.HasPrefix(cleaned, "/") {
		return "/" + cleaned
	}
	return cleaned
}

// effectiveEndpointPricing resolves the pricing that applies to endpoint at the
// entry's timestamp, or nil when the caller supplied none. It matches what
// applyUsageCosts priced the entry with, so caveat checks read the same rates
// the cost came from (time-of-day windows included).
func effectiveEndpointPricing(endpoint string, at time.Time, pricing ...*core.ModelPricing) *core.ModelPricing {
	if len(pricing) == 0 {
		return nil
	}
	return pricingForEndpoint(pricing[0].AtTime(at), endpoint)
}

func pricingForEndpoint(pricing *core.ModelPricing, endpoint string) *core.ModelPricing {
	if pricing == nil {
		return nil
	}
	if isImageEndpoint(endpoint) {
		return pricingForImageEndpoint(pricing)
	}
	if endpoint == endpointDecisions {
		return pricingForDecisionsEndpoint(pricing)
	}
	if endpoint != "/v1/batches" && !strings.HasPrefix(endpoint, "/v1/batches/") {
		return pricing
	}

	effective := *pricing
	usesBatchInput := false
	usesBatchOutput := false
	if pricing.BatchInputPerMtok != nil {
		effective.InputPerMtok = pricing.BatchInputPerMtok
		usesBatchInput = true
	}
	if pricing.BatchOutputPerMtok != nil {
		effective.OutputPerMtok = pricing.BatchOutputPerMtok
		usesBatchOutput = true
	}
	if usesBatchInput && usesBatchOutput {
		effective.Tiers = nil
	} else if usesBatchInput || usesBatchOutput {
		effective.Tiers = make([]core.ModelPricingTier, len(pricing.Tiers))
		copy(effective.Tiers, pricing.Tiers)
		for i := range effective.Tiers {
			if usesBatchInput {
				effective.Tiers[i].InputPerMtok = pricing.BatchInputPerMtok
			}
			if usesBatchOutput {
				effective.Tiers[i].OutputPerMtok = pricing.BatchOutputPerMtok
			}
		}
	}
	return &effective
}
