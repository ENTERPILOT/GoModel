package pricingoverrides

import (
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
)

// GetProviderTypeForName forwards provider-instance-to-type lookup to the base
// model registry when available, so cross-provider usage savings can compare
// canonical provider types across named provider instances.
func (s *Service) GetProviderTypeForName(providerName string) string {
	if s == nil || s.base == nil {
		return ""
	}
	if typed, ok := s.base.(core.ProviderNameTypeResolver); ok {
		return typed.GetProviderTypeForName(providerName)
	}
	return ""
}

// ResolvePricing resolves base pricing and applies the most specific DB override.
func (s *Service) ResolvePricing(model, providerName string) *core.ModelPricing {
	if s == nil {
		return nil
	}
	providerName = strings.TrimSpace(providerName)
	rawModel := strings.TrimSpace(model)
	model = modelIDFromSelector(rawModel, providerName)

	var basePricing *core.ModelPricing
	if s.base != nil {
		basePricing = s.base.ResolvePricing(model, providerName)
		if basePricing == nil && rawModel != "" && rawModel != model {
			basePricing = s.base.ResolvePricing(rawModel, providerName)
		}
	}

	if snap := s.snapshot(); len(snap.order) > 0 {
		if rule, ok := snap.matchingOverride(providerName, model); ok {
			return mergePricing(basePricing, rule.override.Pricing)
		}
	}
	return ensurePricingCurrency(basePricing)
}

// HasModelPricing reports whether pricing is declared for exactly this model:
// catalog pricing, or an override scoped to the model rather than to its
// provider or to every model.
func (s *Service) HasModelPricing(model, providerName string) bool {
	if s == nil {
		return false
	}
	providerName = strings.TrimSpace(providerName)
	rawModel := strings.TrimSpace(model)
	model = modelIDFromSelector(rawModel, providerName)
	if model == "" {
		return false
	}
	if s.snapshot().hasModelScopedOverride(providerName, model) {
		return true
	}
	if s.base == nil {
		return false
	}
	return s.base.ResolvePricing(model, providerName) != nil ||
		(rawModel != model && s.base.ResolvePricing(rawModel, providerName) != nil)
}

// ensurePricingCurrency returns base directly (zero allocations) when its
// currency is already populated, cloning only when an empty currency needs
// normalization.
func ensurePricingCurrency(base *core.ModelPricing) *core.ModelPricing {
	if base == nil {
		return nil
	}
	if strings.TrimSpace(base.Currency) != "" {
		return base
	}
	cloned := base.Clone()
	if cloned != nil {
		cloned.Currency = CurrencyUSD
	}
	return cloned
}

func modelIDFromSelector(model, providerName string) string {
	model = strings.TrimSpace(model)
	providerName = strings.TrimSpace(providerName)
	if providerName != "" && strings.HasPrefix(model, providerName+"/") {
		return strings.TrimSpace(strings.TrimPrefix(model, providerName+"/"))
	}
	return model
}
