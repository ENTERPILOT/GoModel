package providers

import (
	"slices"
	"strings"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
)

// ResolveProviderSelector resolves a qualified "<segment>/<modelID>" selector,
// where segment is a provider instance name or a provider type, to the concrete
// provider-name-qualified selector. Provider-name matches take precedence over
// provider-type matches, mirroring catalog-scan resolution. Returns ok=false
// when the segment+model pair is not a direct name/type match so callers can
// fall back to slower resolution for raw slash-shaped IDs and other edge cases.
//
// This is O(1) and exists so the per-request routing path does not copy and
// linearly scan the entire model catalog.
func (r *ModelRegistry) ResolveProviderSelector(segment, modelID string) (core.ModelSelector, bool) {
	segment = strings.TrimSpace(segment)
	modelID = strings.TrimSpace(modelID)
	if segment == "" || modelID == "" {
		return core.ModelSelector{}, false
	}
	key := segment + "/" + modelID

	if snap := r.readSnap.Load(); snap != nil && snap.qualifiedByName != nil {
		return lookupSelectorIndex(snap.qualifiedByName, snap.qualifiedByType, key)
	}

	r.mu.RLock()
	if r.qualifiedByName != nil {
		sel, ok := lookupSelectorIndex(r.qualifiedByName, r.qualifiedByType, key)
		r.mu.RUnlock()
		return sel, ok
	}
	r.mu.RUnlock()

	r.mu.Lock()
	r.buildSelectorIndexLocked()
	sel, ok := lookupSelectorIndex(r.qualifiedByName, r.qualifiedByType, key)
	r.mu.Unlock()
	return sel, ok
}

func lookupSelectorIndex(byName, byType map[string]core.ModelSelector, key string) (core.ModelSelector, bool) {
	if sel, ok := byName[key]; ok {
		return sel, true
	}
	if sel, ok := byType[key]; ok {
		return sel, true
	}
	return core.ModelSelector{}, false
}

// buildSelectorIndexLocked populates the qualified selector index from the
// current catalog. Caller must hold the write lock. On provider-type collisions
// it keeps the lexicographically smallest provider name so resolution is
// deterministic and matches the previous sorted-scan behavior.
func (r *ModelRegistry) buildSelectorIndexLocked() {
	if r.qualifiedByName != nil {
		return
	}
	total := 0
	for _, providerModels := range r.modelsByProvider {
		total += len(providerModels)
	}
	byName := make(map[string]core.ModelSelector, total)
	byType := make(map[string]core.ModelSelector, total)
	for providerName, providerModels := range r.modelsByProvider {
		for _, info := range providerModels {
			publicName := providerName
			if info.ProviderName != "" {
				publicName = info.ProviderName
			}
			id := info.Model.ID
			if publicName == "" || id == "" {
				continue
			}
			sel := core.ModelSelector{Provider: publicName, Model: id}
			byName[publicName+"/"+id] = sel
			if info.ProviderType != "" {
				typeKey := info.ProviderType + "/" + id
				if existing, ok := byType[typeKey]; !ok || sel.Provider < existing.Provider {
					byType[typeKey] = sel
				}
			}
		}
	}
	r.qualifiedByName = byName
	r.qualifiedByType = byType
}

// lookupLocked resolves a model selector to its registry entry. Qualified
// selectors ("<provider>/<model>") are looked up under the configured provider
// name first; a qualified selector naming a configured provider that does not
// serve the model is a definitive miss. Otherwise the slash may be part of the
// model ID itself (e.g. "meta-llama/Meta-Llama-3-70B"), so the raw selector is
// tried against the global map. Callers must hold r.mu.
func (r *ModelRegistry) lookupLocked(model string) (*ModelInfo, bool) {
	model = strings.TrimSpace(model)
	providerName, modelID := splitModelSelector(model)
	if providerName != "" {
		if providerModels, ok := r.modelsByProvider[providerName]; ok {
			if info, exists := providerModelInfo(providerModels, modelID, model); exists {
				return info, true
			}
		}
		if r.hasConfiguredProviderNameLocked(providerName) {
			return nil, false
		}
	}

	info, ok := r.models[model]
	return info, ok
}

// lookupSelectorLocked is lookupLocked for an already-parsed selector. It
// finds the same entry the qualified string would, but builds
// "<provider>/<model>" only on the rare second-chance paths, so the
// per-request lookup does not allocate. Callers must hold r.mu.
func (r *ModelRegistry) lookupSelectorLocked(selector core.ModelSelector) (*ModelInfo, bool) {
	providerName := strings.TrimSpace(selector.Provider)
	modelID := strings.TrimSpace(selector.Model)
	if providerName == "" || modelID == "" || strings.Contains(providerName, "/") {
		return r.lookupLocked(selector.QualifiedModel())
	}
	if providerModels, ok := r.modelsByProvider[providerName]; ok {
		if info, exists := providerModels[modelID]; exists {
			return info, true
		}
		if info, exists := providerModels[providerName+"/"+modelID]; exists {
			return info, true
		}
	}
	if r.hasConfiguredProviderNameLocked(providerName) {
		return nil, false
	}
	info, ok := r.models[providerName+"/"+modelID]
	return info, ok
}

// GetModelForSelector is GetModel for an already-parsed selector.
// Callers must treat the returned data as read-only.
func (r *ModelRegistry) GetModelForSelector(selector core.ModelSelector) *ModelInfo {
	if snap := r.readSnap.Load(); snap != nil {
		if info, ok := snap.lookupSelector(selector); ok {
			return info
		}
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	if info, ok := r.lookupSelectorLocked(selector); ok {
		return info
	}
	return nil
}

// GetProvider returns the provider for the given model, or nil if not found
func (r *ModelRegistry) GetProvider(model string) core.Provider {
	if snap := r.readSnap.Load(); snap != nil {
		if info, ok := snap.lookup(model); ok {
			return info.Provider
		}
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	if info, ok := r.lookupLocked(model); ok {
		return info.Provider
	}
	return nil
}

// GetModel returns the registry-backed model info for the given model, or nil if not found.
// Callers must treat the returned data as read-only.
func (r *ModelRegistry) GetModel(model string) *ModelInfo {
	if snap := r.readSnap.Load(); snap != nil {
		if info, ok := snap.lookup(model); ok {
			return info
		}
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	if info, ok := r.lookupLocked(model); ok {
		return info
	}
	return nil
}

// LookupModel returns a shallow copy of the concrete model for the given selector.
// Qualified selectors use the configured provider name prefix when present.
func (r *ModelRegistry) LookupModel(model string) (*core.Model, bool) {
	if snap := r.readSnap.Load(); snap != nil {
		if info, ok := snap.lookup(model); ok {
			cloned := info.Model
			return &cloned, true
		}
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	if info, ok := r.lookupLocked(model); ok {
		cloned := info.Model
		return &cloned, true
	}
	return nil, false
}

// Supports returns true if the registry has a provider for the given model
func (r *ModelRegistry) Supports(model string) bool {
	if snap := r.readSnap.Load(); snap != nil {
		_, ok := snap.lookup(model)
		return ok
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	_, ok := r.lookupLocked(model)
	return ok
}

// ModelAvailable reports whether the model is registered AND its provider's
// inventory is fresh (latest refresh succeeded). Virtual-model load balancing
// uses this to skip providers whose upstream is failing, while Supports keeps
// resolving stale models so direct requests still reach the provider and fail
// with an honest 502/503 instead of "model not found".
func (r *ModelRegistry) ModelAvailable(model string) bool {
	if snap := r.readSnap.Load(); snap != nil {
		info, ok := snap.lookup(model)
		if !ok {
			return false
		}
		return !snap.staleProviders[info.ProviderName]
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	info, ok := r.lookupLocked(model)
	if !ok {
		return false
	}
	return !r.providerRuntime[info.ProviderName].inventoryStale
}

func acceptsUnlisted(provider core.Provider) bool {
	acceptor, ok := provider.(core.UnlistedModelAcceptor)
	return ok && acceptor.AcceptsUnlistedModels()
}

// providerAcceptsUnlistedModelLocked reports whether provider may serve
// modelID when the routable catalog does not list it, honoring
// core.UnlistedModelAcceptor, models_mode allowlist, and model_filter.
// Caller must hold r.mu.
func (r *ModelRegistry) providerAcceptsUnlistedModelLocked(provider core.Provider, providerName, modelID string) bool {
	if !acceptsUnlisted(provider) || providerName == "" || modelID == "" {
		return false
	}
	if len(r.configuredProviderModels[providerName]) > 0 &&
		r.providerModelsModeLocked(providerName) == config.ConfiguredProviderModelsModeAllowlist {
		return false
	}
	if filter, filtered := r.providerModelFilters[providerName]; filtered {
		if _, discovered := r.discoveredByProvider[providerName][modelID]; discovered {
			_, published := r.modelsByProvider[providerName][modelID]
			return published
		}
		return filter.keep(core.Model{ID: modelID})
	}
	return true
}

// unlistedTargetLocked finds the unique candidate provider for providerSegment:
// an exact instance name, else the first provider of that type, else (when
// empty) the sole registered core.UnlistedModelAcceptor. Multiple acceptors
// stay ambiguous for bare names so a model dropped from one allowlist never
// silently routes to another. Caller must hold r.mu.
func (r *ModelRegistry) unlistedTargetLocked(providerSegment string) core.Provider {
	if providerSegment == "" {
		return r.soleUnlistedAcceptor
	}
	if p, ok := r.providersByName[providerSegment]; ok {
		return p
	}
	return r.providersByType[providerSegment]
}

// AcceptsUnlistedModel reports whether a provider-qualified model the catalog
// does not list can still be served under the provider's inventory policy and
// fresh inventory. A bare name never qualifies.
func (r *ModelRegistry) AcceptsUnlistedModel(model string) bool {
	providerName, modelID := splitModelSelector(strings.TrimSpace(model))
	if providerName == "" || modelID == "" {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	return !r.providerRuntime[providerName].inventoryStale &&
		r.providerAcceptsUnlistedModelLocked(r.providersByName[providerName], providerName, modelID)
}

// ResolveUnlistedModel maps an unlisted model selector to the concrete
// provider instance and provider type that accepts it under its configured
// inventory policy (models_mode allowlist and model_filter).
func (r *ModelRegistry) ResolveUnlistedModel(selector core.ModelSelector) (core.ModelSelector, string, bool) {
	providerSegment := strings.TrimSpace(selector.Provider)
	modelID := strings.TrimSpace(selector.Model)
	if modelID == "" {
		return core.ModelSelector{}, "", false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	provider := r.unlistedTargetLocked(providerSegment)
	providerName := r.providerNames[provider]
	if !r.providerAcceptsUnlistedModelLocked(provider, providerName, modelID) {
		return core.ModelSelector{}, "", false
	}
	return core.ModelSelector{Provider: providerName, Model: modelID}, r.providerTypes[provider], true
}

// ModelExcludedByPolicy reports whether a provider-qualified selector is
// deterministically excluded by the target provider's static inventory policy
// (an active allowlist or include/exclude model_filter patterns), so no
// upstream /models refresh can admit it.
func (r *ModelRegistry) ModelExcludedByPolicy(selector core.ModelSelector) bool {
	providerSegment := strings.TrimSpace(selector.Provider)
	modelID := strings.TrimSpace(selector.Model)
	if providerSegment == "" || modelID == "" {
		return false
	}
	rawModel := providerSegment + "/" + modelID
	r.mu.RLock()
	defer r.mu.RUnlock()

	if _, ok := r.providersByName[providerSegment]; ok {
		return r.providerForbidsModelByStaticPolicyLocked(providerSegment, modelID, rawModel)
	}
	if _, ok := r.providersByType[providerSegment]; !ok {
		return false
	}
	for _, provider := range r.providers {
		if r.providerTypes[provider] == providerSegment &&
			!r.providerForbidsModelByStaticPolicyLocked(r.providerNames[provider], modelID, rawModel) {
			return false
		}
	}
	return true
}

// providerForbidsModelByStaticPolicyLocked reports whether providerName's
// allowlist or include/exclude glob patterns unconditionally reject a selector
// whose parsed model ID is modelID and whose qualified form is rawModel
// ("<provider>/<model>"). Providers such as OpenRouter publish upstream model
// IDs that contain their own prefix (e.g. "openrouter/auto"), so exact
// allowlist entries and slash-bearing include patterns are checked against
// both forms before treating the rejection as final.
// Price-cap filters are intentionally excluded because a refresh may update
// pricing metadata. Caller must hold r.mu.
func (r *ModelRegistry) providerForbidsModelByStaticPolicyLocked(providerName, modelID, rawModel string) bool {
	allowlistedRaw := false
	if configured := r.configuredProviderModels[providerName]; len(configured) > 0 &&
		r.providerModelsModeLocked(providerName) == config.ConfiguredProviderModelsModeAllowlist {
		allowlistedRaw = slices.Contains(configured, rawModel)
		if !slices.Contains(configured, modelID) && !allowlistedRaw {
			return true
		}
	}
	if filter, filtered := r.providerModelFilters[providerName]; filtered {
		if allowlistedRaw && filter.keepID(rawModel) {
			return false
		}
		return !filter.keepSelectorID(modelID, rawModel)
	}
	return false
}

// GetProviderType returns the provider type string for the given model.
// Returns empty string if the model is not found.
func (r *ModelRegistry) GetProviderType(model string) string {
	if snap := r.readSnap.Load(); snap != nil {
		if info, ok := snap.lookup(model); ok {
			return info.ProviderType
		}
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	if info, ok := r.lookupLocked(model); ok {
		return info.ProviderType
	}
	return ""
}

// GetProviderName returns the concrete configured provider instance name for
// the given model selector. Returns empty string if the model is not found.
func (r *ModelRegistry) GetProviderName(model string) string {
	if snap := r.readSnap.Load(); snap != nil {
		if info, ok := snap.lookup(model); ok {
			return info.ProviderName
		}
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()

	if info, ok := r.lookupLocked(model); ok {
		return info.ProviderName
	}
	return ""
}

// GetProviderNameForType returns the first registered configured provider name
// for the given provider type. This follows the same first-registered behavior
// used when provider-typed routes resolve a concrete provider instance.
func (r *ModelRegistry) GetProviderNameForType(providerType string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.providerNames[r.providersByType[strings.TrimSpace(providerType)]]
}

// ProviderInstanceName returns the configured name of a registered provider
// instance, or "" when it is not registered.
func (r *ModelRegistry) ProviderInstanceName(provider core.Provider) string {
	if provider == nil {
		return ""
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.providerNames[provider]
}

// GetProviderTypeForName returns the provider type for the given concrete
// configured provider instance name.
func (r *ModelRegistry) GetProviderTypeForName(providerName string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.providerTypes[r.providersByName[strings.TrimSpace(providerName)]]
}

// ProviderByType returns the first registered provider for the given provider type.
// This lookup is independent of discovered models so provider-typed routes keep
// working even when a provider currently exposes zero models.
func (r *ModelRegistry) ProviderByType(providerType string) core.Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.providersByType[strings.TrimSpace(providerType)]
}

// ProviderByName returns the registered provider for a configured provider
// instance name.
func (r *ModelRegistry) ProviderByName(providerName string) core.Provider {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.providersByName[strings.TrimSpace(providerName)]
}

// splitModelSelector splits an already-trimmed selector into its provider and
// model segments. Whitespace around the slash is tolerated.
func splitModelSelector(model string) (providerName, modelID string) {
	if model == "" {
		return "", ""
	}
	before, after, found := strings.Cut(model, "/")
	if !found {
		return "", model
	}
	providerName = strings.TrimSpace(before)
	modelID = strings.TrimSpace(after)
	if providerName == "" || modelID == "" {
		return "", model
	}
	return providerName, modelID
}

func providerModelInfo(providerModels map[string]*ModelInfo, modelID, rawModel string) (*ModelInfo, bool) {
	if info, exists := providerModels[modelID]; exists {
		return info, true
	}
	if rawModel != "" && rawModel != modelID {
		if info, exists := providerModels[rawModel]; exists {
			return info, true
		}
	}
	return nil, false
}

func (r *ModelRegistry) hasConfiguredProviderNameLocked(providerName string) bool {
	_, ok := r.providersByName[providerName]
	return ok
}
