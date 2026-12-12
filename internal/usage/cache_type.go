package usage

import (
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
)

const (
	CacheTypeExact    = "exact"
	CacheTypeSemantic = "semantic"

	CacheModeUncached = "uncached"
	CacheModeCached   = "cached"
	CacheModeAll      = "all"
)

func normalizeCacheType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case CacheTypeExact:
		return CacheTypeExact
	case CacheTypeSemantic:
		return CacheTypeSemantic
	default:
		return ""
	}
}

func normalizeCacheMode(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case CacheModeCached:
		return CacheModeCached
	case CacheModeAll:
		return CacheModeAll
	default:
		return CacheModeUncached
	}
}

func cacheTypeValue(value string) any {
	if normalized := normalizeCacheType(value); normalized != "" {
		return normalized
	}
	return nil
}

func normalizedUsageEntryForStorage(entry *UsageEntry) *UsageEntry {
	if entry == nil {
		return nil
	}

	normalized := normalizeCacheType(entry.CacheType)
	providerName := strings.TrimSpace(entry.ProviderName)
	costSource := strings.TrimSpace(entry.CostSource)
	userPath := normalizeUsageEntryUserPath(entry.UserPath)
	sessionID := strings.TrimSpace(entry.SessionID)
	authKeyID := strings.TrimSpace(entry.AuthKeyID)
	resolvedModel := DistinctResolvedModel(entry.ResolvedModel, entry.Model)
	if normalized == entry.CacheType && providerName == entry.ProviderName && costSource == entry.CostSource && userPath == entry.UserPath && sessionID == entry.SessionID && authKeyID == entry.AuthKeyID && resolvedModel == entry.ResolvedModel {
		return entry
	}

	cloned := *entry
	cloned.CacheType = normalized
	cloned.ProviderName = providerName
	cloned.CostSource = costSource
	cloned.UserPath = userPath
	cloned.SessionID = sessionID
	cloned.AuthKeyID = authKeyID
	cloned.ResolvedModel = resolvedModel
	return &cloned
}

// DistinctResolvedModel returns the resolved model a usage row carries: empty
// when it only repeats the answering model, so most rows carry one name.
func DistinctResolvedModel(resolvedModel, model string) string {
	resolvedModel = strings.TrimSpace(resolvedModel)
	if resolvedModel == strings.TrimSpace(model) {
		return ""
	}
	return resolvedModel
}

func normalizeUsageEntryUserPath(value string) string {
	normalized, err := core.NormalizeUserPath(value)
	if err != nil || normalized == "" {
		return "/"
	}
	return normalized
}
