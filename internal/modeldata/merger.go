package modeldata

import (
	"maps"
	"regexp"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
)

// terminalReleaseDateSuffixPatterns are intentionally broad because provider
// response IDs use mixed release suffixes: YYYYMMDD, YYYY-MM-DD, and four-digit
// tokens that may be either YYYY or MMDD. These are only used after exact,
// reverse-provider-model, and explicit alias lookup all fail.
var terminalReleaseDateSuffixPatterns = []*regexp.Regexp{
	regexp.MustCompile(`[-_.]\d{8}$`),
	regexp.MustCompile(`[-_.]\d{4}-\d{2}-\d{2}$`),
	regexp.MustCompile(`[-_.]\d{4}$`),
}

// Resolve performs the three-layer merge to produce ModelMetadata for a given
// provider type and model ID. It looks up provider_models[providerType/modelID]
// first, then falls back to models[modelID]. Provider-model fields override
// base model fields where set.
// Returns nil if no match is found in the registry.
func Resolve(list *ModelList, providerType string, modelID string) *core.ModelMetadata {
	if list == nil {
		return nil
	}

	model, pm := resolveEntries(list, providerType, modelID)
	if model == nil && pm == nil {
		return nil
	}

	return buildMetadata(model, pm)
}

func resolveEntries(list *ModelList, providerType string, modelID string) (*ModelEntry, *ProviderModelEntry) {
	if model, pm := resolveDirect(list, providerType, modelID); model != nil || pm != nil {
		return model, pm
	}
	if model, pm := resolveReverseProviderModelID(list, providerType, modelID); model != nil || pm != nil {
		return model, pm
	}
	if model, pm := resolveAlias(list, providerType, modelID); model != nil || pm != nil {
		return model, pm
	}
	if model, pm := resolveReleaseDateAlias(list, providerType, modelID); model != nil || pm != nil {
		return model, pm
	}
	return resolveRoutingSuffixAlias(list, providerType, modelID)
}

// routingSuffixes are the known routing/pricing variants a model ID may carry
// after a colon. The set is closed on purpose: an arbitrary ":tail" can be
// provider syntax with a different meaning — Bedrock encodes a model version
// as "...-v1:0" — and stripping it would attach a neighbouring entry's
// metadata to a distinct model.
var routingSuffixes = map[string]struct{}{
	"floor": {},
	"free":  {},
	"nitro": {},
}

// resolveRoutingSuffixAlias retries the lookup without a trailing routing
// suffix such as ":floor", ":free" or ":nitro". The suffix picks how a request
// is routed or billed, not which model answers it, and the registry carries an
// entry for the base ID only. Without this step such a model is published with
// no metadata at all — no display name, no context window, no capabilities —
// even though the identical unsuffixed ID right next to it is fully described.
//
// Runs last so an explicit entry for the suffixed ID always wins. The base ID
// gets the release-date fallback too: an ID like "glm-5.1-20260406:free"
// carries both a variant and a release date, and each layer strips its own.
func resolveRoutingSuffixAlias(list *ModelList, providerType string, modelID string) (*ModelEntry, *ProviderModelEntry) {
	baseID, ok := stripRoutingSuffix(modelID)
	if !ok {
		return nil, nil
	}
	if model, pm := resolveDirect(list, providerType, baseID); model != nil || pm != nil {
		return model, pm
	}
	if model, pm := resolveReverseProviderModelID(list, providerType, baseID); model != nil || pm != nil {
		return model, pm
	}
	if model, pm := resolveAlias(list, providerType, baseID); model != nil || pm != nil {
		return model, pm
	}
	return resolveReleaseDateAlias(list, providerType, baseID)
}

// stripRoutingSuffix removes one terminal ":variant" segment, and only for
// the known routing variants: an unrecognized tail is left alone rather than
// guessed at, so provider version syntax like Bedrock's ":0" never matches.
//
// The separator only carries this meaning in the last path element, so an ID
// whose colon sits before a slash is left alone: provider-qualified IDs like
// "openrouter/openai/gpt-5.6-luna-pro:floor" keep their slashes, and a leading
// or trailing colon yields no usable base ID.
func stripRoutingSuffix(modelID string) (string, bool) {
	idx := strings.LastIndex(modelID, ":")
	if idx <= 0 || idx == len(modelID)-1 {
		return "", false
	}
	if _, known := routingSuffixes[modelID[idx+1:]]; !known {
		return "", false
	}
	return modelID[:idx], true
}

func resolveReleaseDateAlias(list *ModelList, providerType string, modelID string) (*ModelEntry, *ProviderModelEntry) {
	stableID, ok := stripTerminalReleaseDateSuffix(modelID)
	if !ok {
		return nil, nil
	}
	if model, pm := resolveDirect(list, providerType, stableID); model != nil || pm != nil {
		return model, pm
	}
	if model, pm := resolveReverseProviderModelID(list, providerType, stableID); model != nil || pm != nil {
		return model, pm
	}
	return resolveAlias(list, providerType, stableID)
}

func stripTerminalReleaseDateSuffix(modelID string) (string, bool) {
	// Strip one terminal release segment only. Repeated stripping could turn
	// legitimate model names with date-like components into unrelated base IDs.
	for _, pattern := range terminalReleaseDateSuffixPatterns {
		loc := pattern.FindStringIndex(modelID)
		if loc == nil || loc[0] == 0 {
			continue
		}
		return modelID[:loc[0]], true
	}
	return "", false
}

func resolveDirect(list *ModelList, providerType string, modelID string) (*ModelEntry, *ProviderModelEntry) {
	if providerType != "" {
		if entry, ok := list.ProviderModels[providerType+"/"+modelID]; ok && entry.Enabled {
			pm := entry
			return resolveModelRef(list, providerType, pm.ModelRef, &pm)
		}
	}
	if entry, ok := list.Models[modelID]; ok {
		model := entry
		return &model, nil
	}
	return nil, nil
}

func resolveReverseProviderModelID(list *ModelList, providerType string, modelID string) (*ModelEntry, *ProviderModelEntry) {
	if providerType == "" || list.providerModelByActualID == nil {
		return nil, nil
	}
	compositeKey, ok := list.providerModelByActualID[providerType+"/"+modelID]
	if !ok {
		return nil, nil
	}
	pmEntry, ok := list.ProviderModels[compositeKey]
	if !ok || !pmEntry.Enabled {
		return nil, nil
	}
	pm := pmEntry
	return resolveModelRef(list, providerType, pm.ModelRef, &pm)
}

func resolveAlias(list *ModelList, providerType string, modelID string) (*ModelEntry, *ProviderModelEntry) {
	if list.aliasTargetsByID == nil {
		return nil, nil
	}
	targets := list.aliasTargetsByID[modelID]
	if len(targets) == 0 {
		return nil, nil
	}
	modelRef, ok := selectAliasModelRef(list, providerType, targets)
	if !ok {
		return nil, nil
	}
	return resolveModelRef(list, providerType, modelRef, nil)
}

func selectAliasModelRef(list *ModelList, providerType string, targets []aliasTarget) (string, bool) {
	if len(targets) == 0 {
		return "", false
	}

	bestScoreByModelRef := make(map[string]int, len(targets))
	for _, target := range targets {
		score := aliasTargetScore(providerType, target)
		if score == 0 {
			continue
		}
		if score > bestScoreByModelRef[target.ModelRef] {
			bestScoreByModelRef[target.ModelRef] = score
		}
	}
	if len(bestScoreByModelRef) == 0 {
		return "", false
	}

	bestScore := 0
	bestRefs := make([]string, 0, len(bestScoreByModelRef))
	for modelRef, score := range bestScoreByModelRef {
		switch {
		case score > bestScore:
			bestScore = score
			bestRefs = []string{modelRef}
		case score == bestScore:
			bestRefs = append(bestRefs, modelRef)
		}
	}
	if len(bestRefs) == 1 {
		return bestRefs[0], true
	}

	if providerType != "" {
		withProviderOverride := make([]string, 0, len(bestRefs))
		for _, modelRef := range bestRefs {
			if entry, ok := list.ProviderModels[providerType+"/"+modelRef]; ok && entry.Enabled {
				withProviderOverride = append(withProviderOverride, modelRef)
			}
		}
		if len(withProviderOverride) == 1 {
			return withProviderOverride[0], true
		}
	}

	return "", false
}

func aliasTargetScore(providerType string, target aliasTarget) int {
	switch {
	case target.ProviderType == "":
		return 1
	case providerType != "" && target.ProviderType == providerType:
		return 2
	default:
		return 0
	}
}

func resolveModelRef(list *ModelList, providerType, modelRef string, pm *ProviderModelEntry) (*ModelEntry, *ProviderModelEntry) {
	if pm == nil && providerType != "" {
		if entry, ok := list.ProviderModels[providerType+"/"+modelRef]; ok && entry.Enabled {
			providerModel := entry
			pm = &providerModel
		}
	}
	if entry, ok := list.Models[modelRef]; ok {
		model := entry
		return &model, pm
	}
	return nil, pm
}

// buildMetadata merges base model fields with provider-model overrides into ModelMetadata.
func buildMetadata(model *ModelEntry, pm *ProviderModelEntry) *core.ModelMetadata {
	meta := &core.ModelMetadata{}

	// Apply base model fields
	if model != nil {
		meta.DisplayName = model.DisplayName
		if model.Description != nil {
			meta.Description = *model.Description
		}
		if model.OwnedBy != nil {
			meta.OwnedBy = *model.OwnedBy
		}
		if model.Family != nil {
			meta.Family = *model.Family
		}
		if len(model.Modes) > 0 {
			meta.Modes = append([]string(nil), model.Modes...)
		}
		meta.Categories = core.CategoriesForModes(model.Modes)
		if len(model.Tags) > 0 {
			meta.Tags = append([]string(nil), model.Tags...)
		}
		if model.ContextWindow != nil {
			v := *model.ContextWindow
			meta.ContextWindow = &v
		}
		if model.MaxOutputTokens != nil {
			v := *model.MaxOutputTokens
			meta.MaxOutputTokens = &v
		}
		if len(model.Capabilities) > 0 {
			meta.Capabilities = maps.Clone(model.Capabilities)
		}
		meta.Behavior = model.Behavior.Clone()
		meta.Rankings = buildRankings(model.Rankings)
		meta.Pricing = model.Pricing.Clone()
		meta.PricingSources = model.Pricing.FieldSources(core.ModelPricingSourceModelRegistry)
	}

	// Apply provider_model overrides (non-nil fields win)
	if pm != nil {
		if pm.ContextWindow != nil {
			v := *pm.ContextWindow
			meta.ContextWindow = &v
		}
		if pm.MaxOutputTokens != nil {
			v := *pm.MaxOutputTokens
			meta.MaxOutputTokens = &v
		}
		if len(pm.Endpoints) > 0 {
			meta.Endpoints = append([]string(nil), pm.Endpoints...)
		}
		if pm.Pricing != nil {
			meta.Pricing = pm.Pricing.Clone()
			meta.PricingSources = pm.Pricing.FieldSources(core.ModelPricingSourceModelRegistry)
		}
		if pm.Capabilities != nil {
			meta.Capabilities = maps.Clone(pm.Capabilities)
		}
		if pm.Behavior != nil {
			meta.Behavior = core.MergeBehavior(meta.Behavior, pm.Behavior)
		}
	}

	// Input modalities describe a text-generation model's multimodal inputs,
	// so they also fill gaps in a provider_model capabilities override.
	if model != nil && (len(model.Modes) == 0 || hasTextGenerationMode(model.Modes)) {
		meta.Capabilities = withModalityCapabilities(meta.Capabilities, model.Capabilities, model.Modalities)
	}

	return meta
}

func hasTextGenerationMode(modes []string) bool {
	for _, mode := range modes {
		switch mode {
		case "chat", "responses", "completion":
			return true
		}
	}
	return false
}

// withModalityCapabilities adds the capabilities a catalog entry expresses
// only through modalities.input. A key set in capabilities or in the model's
// own explicit map wins, including false, even when a provider_model
// override replaced the model's map. The input map is copied, not modified,
// because it belongs to the shared catalog.
func withModalityCapabilities(capabilities, explicit map[string]bool, modalities *Modalities) map[string]bool {
	if modalities == nil {
		return capabilities
	}
	var out map[string]bool
	for _, modality := range modalities.Input {
		key, ok := InputModalityCapability(modality)
		if !ok {
			continue
		}
		if _, set := capabilities[key]; set {
			continue
		}
		if _, set := explicit[key]; set {
			continue
		}
		if out == nil {
			out = make(map[string]bool, len(capabilities)+len(modalities.Input))
			maps.Copy(out, capabilities)
		}
		out[key] = true
	}
	if out == nil {
		return capabilities
	}
	return out
}

func buildRankings(rankings map[string]RankingEntry) map[string]core.ModelRanking {
	if len(rankings) == 0 {
		return nil
	}

	result := make(map[string]core.ModelRanking, len(rankings))
	for name, ranking := range rankings {
		entry := core.ModelRanking{}
		if ranking.Rank != nil {
			v := *ranking.Rank
			entry.Rank = &v
		}
		if ranking.Score != nil {
			v := *ranking.Score
			entry.Score = &v
		}
		if ranking.Elo != nil {
			v := *ranking.Elo
			entry.Elo = &v
		}
		if ranking.AsOf != nil {
			entry.AsOf = *ranking.AsOf
		}
		result[name] = entry
	}
	return result
}
