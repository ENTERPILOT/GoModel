package providers

import "strings"

// modelOwner names a provider instance that advertises a model.
type modelOwner struct {
	providerName string
	providerType string
}

// slashModelIndex answers what the router asks about a raw model ID that
// itself contains a slash (e.g. "meta-llama/Llama-3.3-70B-Instruct") sent
// without a provider prefix. It is immutable once built.
type slashModelIndex struct {
	// owners lists, for every advertised model ID containing a slash, the
	// providers advertising it, in the order a scan of ListModelsWithProvider
	// meets them.
	owners map[string][]modelOwner
	// providerTypes holds the provider type each advertised model routes to:
	// the types Router.providerByType finds by scanning ListModels.
	providerTypes map[string]struct{}
}

// slashModels returns the current slash-model index, building it first when
// the catalog changed since the last call.
//
// It exists so a slash-shaped model ID sent without a provider prefix, or an
// unknown "a/b" model, does not copy and scan the entire model catalog on
// every request.
func (r *ModelRegistry) slashModels() *slashModelIndex {
	r.mu.RLock()
	index := r.slashModelIndex
	r.mu.RUnlock()
	if index != nil {
		return index
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.slashModelIndex == nil {
		r.slashModelIndex = r.buildSlashModelIndexLocked()
	}
	return r.slashModelIndex
}

// buildSlashModelIndexLocked derives the index from the sorted catalog, so
// each model's owners keep the catalog's order and its exclusion of providers
// with stale inventory. Caller must hold the write lock.
func (r *ModelRegistry) buildSlashModelIndexLocked() *slashModelIndex {
	index := &slashModelIndex{
		owners:        make(map[string][]modelOwner),
		providerTypes: make(map[string]struct{}),
	}
	for _, entry := range r.sortedModelsWithProviderLocked() {
		id := entry.Model.ID
		if !strings.Contains(id, "/") {
			continue
		}
		index.owners[id] = append(index.owners[id], modelOwner{
			providerName: entry.ProviderName,
			providerType: entry.ProviderType,
		})
	}
	for _, info := range r.models {
		if !r.providerAdvertisedLocked(info.ProviderName) {
			continue
		}
		if routed, ok := r.lookupLocked(info.Model.ID); ok && routed.Provider != nil {
			index.providerTypes[routed.ProviderType] = struct{}{}
		}
	}
	return index
}
