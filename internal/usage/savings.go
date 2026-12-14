package usage

import (
	"strings"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
)

// rawKeyRoutingClassifierCost records the USD charge of an internal routing
// classifier call inside UsageEntry.RawData so pricing recalculation preserves
// net routing savings without extra table columns.
const (
	rawKeyRoutingClassifierCost = "routing_classifier_cost"
	rawKeyRoutingInheritedCost  = "routing_inherited_cost"
)

// ResolveRoutingBaselinePricing resolves pricing metadata for a counterfactual
// routing baseline model ("provider/model" or an unqualified model name falling
// back to fallbackPricingProvider).
func ResolveRoutingBaselinePricing(resolver PricingResolver, baselineModel, fallbackPricingProvider string) *core.ModelPricing {
	baselineModel = strings.TrimSpace(baselineModel)
	if resolver == nil || baselineModel == "" {
		return nil
	}
	if prov, model, hasProv := strings.Cut(baselineModel, "/"); hasProv {
		prov = strings.TrimSpace(prov)
		model = strings.TrimSpace(model)
		if prov != "" && model != "" {
			return resolver.ResolvePricing(model, prov)
		}
	}
	return resolver.ResolvePricing(baselineModel, strings.TrimSpace(fallbackPricingProvider))
}

// ResolveRoutingBaselineProviderType resolves the canonical provider type for a
// routing baseline model ("provider/model" or unqualified) so a named provider
// instance such as "anthropic-prod/claude-opus-4-6" keeps its native usage
// pricing schema (e.g. 1-hour cache-write TTL surcharges) when the actual
// provider shares that canonical type.
func ResolveRoutingBaselineProviderType(resolver PricingResolver, baselineModel, fallbackProviderType string) string {
	baselineModel = strings.TrimSpace(baselineModel)
	if prefix, _, hasProv := strings.Cut(baselineModel, "/"); hasProv && strings.TrimSpace(prefix) != "" {
		prov := strings.TrimSpace(prefix)
		if resolver != nil {
			if typed, ok := resolver.(core.ProviderNameTypeResolver); ok {
				if canonical := strings.TrimSpace(typed.GetProviderTypeForName(prov)); canonical != "" {
					return canonical
				}
			}
		}
		return prov
	}
	return strings.TrimSpace(fallbackProviderType)
}

// ResolveCanonicalProviderType maps a configured provider instance name to its
// canonical provider type when resolver implements ProviderNameTypeResolver,
// returning providerOrType unchanged when no mapping matches.
func ResolveCanonicalProviderType(resolver PricingResolver, providerOrType string) string {
	prov := strings.TrimSpace(providerOrType)
	if prov == "" || resolver == nil {
		return prov
	}
	if typed, ok := resolver.(core.ProviderNameTypeResolver); ok {
		if canonical := strings.TrimSpace(typed.GetProviderTypeForName(prov)); canonical != "" {
			return canonical
		}
	}
	return prov
}

// ApplyRoutingSavings computes the counterfactual savings of routing a request
// to entry.Model instead of baselineModel: max(0, baselineTotalCost - actualTotalCost - classifierCostUSD).
// It normalizes the actual provider's token segments before pricing them against
// baselinePricing so cross-provider prompt-cache and reasoning token schemas
// never inflate or undercount savings. Optional providerTypes may supply
// [baselineProviderType] or [baselineProviderType, actualProviderType] so
// configured provider instances compare canonical types on both sides.
func ApplyRoutingSavings(entry *UsageEntry, baselineModel string, baselinePricing *core.ModelPricing, classifierCostUSD float64, providerTypes ...string) {
	baselineModel = strings.TrimSpace(baselineModel)
	if entry == nil || baselineModel == "" {
		return
	}
	if classifierCostUSD < 0 || !isFiniteCost(classifierCostUSD) {
		classifierCostUSD = 0
	}
	entry.RoutingBaselineModel = baselineModel
	if classifierCostUSD > 0 {
		if entry.RawData == nil {
			entry.RawData = make(map[string]any, 1)
		}
		entry.RawData[rawKeyRoutingClassifierCost] = classifierCostUSD
	} else if len(entry.RawData) > 0 {
		delete(entry.RawData, rawKeyRoutingClassifierCost)
	}
	resolvedBaselineType := ""
	if len(providerTypes) > 0 {
		resolvedBaselineType = strings.TrimSpace(providerTypes[0])
	}
	actualProviderType := strings.TrimSpace(entry.Provider)
	if len(providerTypes) > 1 && strings.TrimSpace(providerTypes[1]) != "" {
		actualProviderType = strings.TrimSpace(providerTypes[1])
	}
	completedOutput := completeOutputTokens(actualProviderType, entry.InputTokens, entry.OutputTokens, entry.TotalTokens, entry.RawData)
	entry.RoutingCostSaved = routingCostSaved(
		entry.Timestamp,
		entry.Endpoint,
		actualProviderType,
		entry.InputTokens,
		completedOutput,
		entry.RawData,
		entry.TotalCost,
		baselineModel,
		resolvedBaselineType,
		baselinePricing,
		classifierCostUSD,
	)
}

func routingCostSaved(
	timestamp time.Time,
	endpoint string,
	actualProvider string,
	inputTokens, completedOutputTokens int,
	rawData map[string]any,
	actualTotalCost *float64,
	baselineModel string,
	baselineProviderType string,
	baselinePricing *core.ModelPricing,
	classifierCostUSD float64,
) *float64 {
	baselineModel = strings.TrimSpace(baselineModel)
	if baselineModel == "" || baselinePricing == nil || actualTotalCost == nil || !isFiniteCost(*actualTotalCost) {
		return nil
	}
	if classifierCostUSD < 0 || !isFiniteCost(classifierCostUSD) {
		classifierCostUSD = 0
	}
	baselineProvider := strings.TrimSpace(baselineProviderType)
	if baselineProvider == "" {
		baselineProvider = actualProvider
		if prov, _, ok := strings.Cut(baselineModel, "/"); ok && strings.TrimSpace(prov) != "" {
			baselineProvider = strings.TrimSpace(prov)
		}
	}
	effective := pricingForEndpoint(baselinePricing.AtTime(timestamp), endpoint)
	if effective == nil {
		return nil
	}

	var baseline CostResult
	if strings.EqualFold(strings.TrimSpace(baselineProvider), strings.TrimSpace(actualProvider)) {
		baseline = CalculateGranularCost(inputTokens, completedOutputTokens, rawData, actualProvider, effective)
	} else {
		normInput, normRaw := normalizeBaselineUsageSegments(actualProvider, inputTokens, rawData)
		baseline = CalculateGranularCost(normInput, completedOutputTokens, normRaw, "openai", effective)
		if isXAIProvider(actualProvider) {
			if images := extractInt(rawData, "image_tokens"); images > 0 && effective.InputPerImage != nil && isFiniteCost(*effective.InputPerImage) {
				imageCost := float64(images) * *effective.InputPerImage
				if baseline.TotalCost != nil {
					total := *baseline.TotalCost + imageCost
					baseline.TotalCost = &total
				} else {
					baseline.TotalCost = &imageCost
				}
			}
		}
	}
	if baseline.TotalCost == nil || !isFiniteCost(*baseline.TotalCost) {
		return nil
	}
	saved := *baseline.TotalCost - *actualTotalCost - classifierCostUSD
	if saved < 0 {
		saved = 0
	}
	return &saved
}

// normalizeBaselineUsageSegments translates actualProvider's token segments into
// the canonical OpenAI-compatible usage shape (where cached reads and cache
// writes are subsets of total input tokens) so cross-provider baseline pricing
// neither double-counts OpenAI cached tokens on an Anthropic baseline nor drops
// Anthropic split cache tokens on an OpenAI baseline.
func normalizeBaselineUsageSegments(actualProvider string, inputTokens int, rawData map[string]any) (int, map[string]any) {
	uncached, cached, cacheWrite := EntryInputSegments(UsageLogEntry{
		InputTokens: inputTokens,
		Provider:    actualProvider,
		RawData:     rawData,
	})
	totalInput := int(uncached + cached + cacheWrite)
	var norm map[string]any
	putInt := func(key string, v int) {
		if v <= 0 {
			return
		}
		if norm == nil {
			norm = make(map[string]any, 4)
		}
		norm[key] = v
	}
	putInt("prompt_cached_tokens", int(cached))
	putInt("prompt_cache_write_tokens", int(cacheWrite))
	if reasoning := max(
		extractInt(rawData, "reasoning_tokens"),
		extractInt(rawData, "completion_reasoning_tokens"),
		extractInt(rawData, "completion_thinking_tokens"),
		extractInt(rawData, "thought_tokens"),
		extractInt(rawData, "thoughts_token_count"),
	); reasoning > 0 {
		putInt("completion_reasoning_tokens", reasoning)
	}
	putInt("prompt_audio_tokens", extractInt(rawData, "prompt_audio_tokens"))
	putInt("completion_audio_tokens", extractInt(rawData, "completion_audio_tokens"))
	for _, mediaKey := range []string{
		rawKeyImages,
		rawKeyInputCharacters,
		rawKeyAudioSeconds,
		rawKeyAudioOutputSeconds,
		rawKeyAudioOutputFormat,
	} {
		if val, ok := rawData[mediaKey]; ok {
			if norm == nil {
				norm = make(map[string]any, 4)
			}
			norm[mediaKey] = val
		}
	}
	return totalInput, norm
}

// ApplyRewriteSavings folds a request-rewrite savings estimate into a usage
// entry: RewriteTokensSaved always, and RewriteCostSaved when the request's
// observed input cost or model pricing allows costing the removed tokens.
func ApplyRewriteSavings(entry *UsageEntry, tokensSaved int, pricing *core.ModelPricing) {
	if entry == nil || tokensSaved <= 0 {
		return
	}
	entry.RewriteTokensSaved = tokensSaved
	effective := pricingForEndpoint(pricing.AtTime(entry.Timestamp), entry.Endpoint)
	entry.RewriteCostSaved = rewriteCostSaved(
		entry.InputTokens,
		entry.OutputTokens,
		entry.RawData,
		entry.Provider,
		entry.InputCost,
		effective,
		tokensSaved,
	)
}

// rewriteCostSaved estimates the gross input cost avoided by a rewrite.
//
// Prefer the request's observed blended input rate: its token-attributable
// input cost divided by the provider's full input parts (uncached + cache
// reads + cache writes).
// This makes cache-heavy traffic value removed tokens at the rate mix the
// request actually experienced instead of assuming every removed token was
// uncached. Fixed input charges retained by the rewrite are excluded. It
// remains a gross estimate: cache hits or misses caused by the rewrite itself
// are not modeled.
//
// When the observed rate is unavailable, fall back to the static-pricing
// counterfactual used by older entries. The counterfactual also takes
// precedence when the hypothetical uncompressed request crosses an input
// pricing tier, preserving the tier's non-linear re-rating. Returns nil when
// neither source can cost the input side.
func rewriteCostSaved(
	inputTokens, outputTokens int,
	rawData map[string]any,
	provider string,
	requestInputCost *float64,
	effectivePricing *core.ModelPricing,
	tokensSaved int,
) *float64 {
	if tokensSaved <= 0 {
		return nil
	}

	if rewriteCrossesInputPricingTier(effectivePricing, inputTokens, tokensSaved) {
		return rewriteCostSavedFromPricing(inputTokens, outputTokens, rawData, provider, effectivePricing, tokensSaved)
	}

	uncached, cached, cacheWrite := EntryInputSegments(UsageLogEntry{
		InputTokens: inputTokens,
		Provider:    provider,
		RawData:     rawData,
	})
	inputParts := uncached + cached + cacheWrite
	if requestInputCost != nil && isFiniteCost(*requestInputCost) && *requestInputCost >= 0 && inputParts > 0 {
		if tokenInputCost, ok := rewriteTokenInputCost(*requestInputCost, rawData, provider, effectivePricing); ok {
			saved := tokenInputCost * float64(tokensSaved) / float64(inputParts)
			return &saved
		}
	}

	return rewriteCostSavedFromPricing(inputTokens, outputTokens, rawData, provider, effectivePricing, tokensSaved)
}

// rewriteTokenInputCost removes unchanged non-token input charges before an
// observed request cost is spread across prompt-token parts. If raw usage
// identifies such a charge but its rate is unavailable, the split cannot be
// made safely and the caller must use another costing method.
func rewriteTokenInputCost(requestInputCost float64, rawData map[string]any, provider string, pricing *core.ModelPricing) (float64, bool) {
	fixedCost := 0.0

	if isXAIProvider(provider) {
		if images := extractInt(rawData, "image_tokens"); images > 0 {
			if pricing == nil || pricing.InputPerImage == nil {
				return 0, false
			}
			fixedCost += float64(images) * *pricing.InputPerImage
		}
	}

	if chars := extractInt(rawData, rawKeyInputCharacters); chars > 0 {
		if pricing == nil || pricing.PerCharacterInput == nil {
			return 0, false
		}
	}

	if seconds, ok := extractFloat(rawData, rawKeyAudioSeconds); ok && seconds > 0 {
		if pricing == nil || pricing.PerSecondInput == nil {
			return 0, false
		}
	}
	if pricing != nil {
		// Reuse the canonical calculator for both per-character and
		// per-second input charges so savings cannot drift from usage costs.
		audioInputCost, _, _ := applyAudioUnitCosts(rawData, pricing)
		fixedCost += audioInputCost
	}

	tokenInputCost := requestInputCost - fixedCost
	if !isFiniteCost(tokenInputCost) || tokenInputCost < -1e-12 {
		return 0, false
	}
	if tokenInputCost < 0 {
		tokenInputCost = 0
	}
	return tokenInputCost, true
}

func rewriteCrossesInputPricingTier(pricing *core.ModelPricing, inputTokens, tokensSaved int) bool {
	if pricing == nil || tokensSaved <= 0 || len(pricing.Tiers) == 0 {
		return false
	}
	forwarded := pricingForTokenCount(pricing, inputTokens)
	asSent := pricingForTokenCount(pricing, inputTokens+tokensSaved)
	return !samePrice(forwarded.InputPerMtok, asSent.InputPerMtok)
}

func samePrice(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func rewriteCostSavedFromPricing(
	inputTokens, outputTokens int,
	rawData map[string]any,
	provider string,
	effectivePricing *core.ModelPricing,
	tokensSaved int,
) *float64 {
	if effectivePricing == nil {
		return nil
	}

	asSent := CalculateGranularCost(inputTokens+tokensSaved, outputTokens, rawData, provider, effectivePricing)
	asForwarded := CalculateGranularCost(inputTokens, outputTokens, rawData, provider, effectivePricing)
	if asSent.InputCost == nil || asForwarded.InputCost == nil {
		return nil
	}
	saved := *asSent.InputCost - *asForwarded.InputCost
	if saved < 0 {
		saved = 0
	}
	return &saved
}
