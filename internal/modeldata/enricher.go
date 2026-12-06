package modeldata

import (
	"github.com/enterpilot/gomodel/internal/core"
)

// ModelInfoAccessor provides the minimal interface needed by Enrich to access
// and update model information. This avoids a circular dependency on the
// providers package.
type ModelInfoAccessor interface {
	// ModelIDs returns all registered model IDs.
	ModelIDs() []string
	// GetProviderType returns the provider type for a model ID.
	GetProviderType(modelID string) string
	// SetMetadata sets the metadata for a model ID.
	SetMetadata(modelID string, meta *core.ModelMetadata)
	// DiscoveredMetadata returns the metadata the provider itself reported for
	// a model, or nil when it reported none. It must keep returning the same
	// value across enrichment passes: Enrich merges onto it rather than onto
	// its own previous result, which is what keeps repeated passes idempotent.
	DiscoveredMetadata(modelID string) *core.ModelMetadata
}

// EnrichStats summarizes one metadata enrichment pass.
type EnrichStats struct {
	Enriched int
	Total    int
}

// Enrich iterates all models accessible via the accessor and merges resolved
// catalog metadata into each one. Models the catalog does not know are left
// unchanged.
//
// The catalog is the base and the provider's own report the override, field by
// field: a running provider describes its actual deployment (a local server's
// real context window, an API's live capability flags) better than a static
// registry can, while the catalog still supplies everything the provider never
// reports — display names, pricing, rankings. The one field the catalog may
// lose is its modes, for a model the provider lists as having none; see
// hasNoGenerationMode.
func Enrich(accessor ModelInfoAccessor, list *ModelList) EnrichStats {
	if list == nil || accessor == nil {
		return EnrichStats{}
	}

	var enriched int
	ids := accessor.ModelIDs()

	for _, modelID := range ids {
		providerType := accessor.GetProviderType(modelID)
		discovered := accessor.DiscoveredMetadata(modelID)
		catalog := Resolve(list, providerType, modelID)
		if catalog == nil {
			// The catalog does not know this model. Fall back to the provider's
			// own report rather than leaving whatever a previous pass merged in:
			// a refresh that drops an entry must drop its fields too.
			accessor.SetMetadata(modelID, discovered.Clone())
			continue
		}
		merged := MergeMetadata(catalog, discovered)
		if hasNoGenerationMode(discovered) {
			merged.Modes = nil
		}
		accessor.SetMetadata(modelID, merged)
		enriched++
	}

	return EnrichStats{
		Enriched: enriched,
		Total:    len(ids),
	}
}

// hasNoGenerationMode reports whether the provider listed the model as a
// utility model with no mode, as decision models are: they answer the
// decision APIs only. That report has no mode to override the catalog's with,
// and a catalog that files such a model under chat would route chat requests
// to it and keep the decision endpoints from recognising it, so the catalog's
// modes are dropped instead.
func hasNoGenerationMode(discovered *core.ModelMetadata) bool {
	return discovered != nil && len(discovered.Modes) == 0 &&
		len(discovered.Categories) == 1 && discovered.Categories[0] == core.CategoryUtility
}
