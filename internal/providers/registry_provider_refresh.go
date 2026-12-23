package providers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
)

type providerRefreshTarget struct {
	provider     core.Provider
	providerName string
	providerType string
}

// RefreshProviderModels refreshes model inventory for a configured provider
// name, or all providers matching a provider type. It is intended for
// request-time recovery when startup discovery failed before a provider was
// reachable.
func (r *ModelRegistry) RefreshProviderModels(ctx context.Context, providerSelector string) (int, error) {
	// Callers bound a targeted refresh themselves (the on-demand refresh and
	// the failed-provider recheck), and it skips a provider whose availability
	// probe fails, so a request does not wait on a provider known to be down.
	return r.refreshProviderModels(ctx, providerSelector, 0, true, nil)
}

// ProviderModelRefreshDelta counts changes in the provider's published model catalog.
type ProviderModelRefreshDelta struct {
	Added   int `json:"added"`
	Removed int `json:"removed"`
}

// AllProvidersModelRefreshResult summarizes a provider-scoped refresh across all
// registered providers.
type AllProvidersModelRefreshResult struct {
	Added           int `json:"added"`
	Removed         int `json:"removed"`
	Providers       int `json:"providers"`
	FailedProviders int `json:"failed_providers"`
}

// RefreshNamedProviderModels refreshes only the configured provider with this name.
func (r *ModelRegistry) RefreshNamedProviderModels(ctx context.Context, providerName string) (ProviderModelRefreshDelta, error) {
	var delta ProviderModelRefreshDelta
	_, err := r.refreshProviderModels(ctx, providerName, providerListingTimeout, false, &delta)
	return delta, err
}

// RefreshAllProviderModels refreshes model inventory across all registered
// providers without triggering non-provider runtime refresh steps.
func (r *ModelRegistry) RefreshAllProviderModels(ctx context.Context) (AllProvidersModelRefreshResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	release, err := r.acquireRefresh(ctx)
	if err != nil {
		return AllProvidersModelRefreshResult{}, err
	}
	defer release()

	before := r.snapshotPublishedProviderModelIDs()
	providerCount, failedProviders, err := r.initializeWithStats(ctx)
	result := AllProvidersModelRefreshResult{
		Providers:       providerCount,
		FailedProviders: failedProviders,
	}
	if err != nil {
		return result, err
	}

	after := r.snapshotPublishedProviderModelIDs()
	for providerName, afterIDs := range after {
		beforeIDs := before[providerName]
		for id := range afterIDs {
			if _, existed := beforeIDs[id]; !existed {
				result.Added++
			}
		}
	}
	for providerName, beforeIDs := range before {
		afterIDs := after[providerName]
		for id := range beforeIDs {
			if _, remains := afterIDs[id]; !remains {
				result.Removed++
			}
		}
	}
	return result, nil
}

func (r *ModelRegistry) snapshotPublishedProviderModelIDs() map[string]map[string]struct{} {
	r.mu.RLock()
	defer r.mu.RUnlock()
	snapshot := make(map[string]map[string]struct{}, len(r.modelsByProvider))
	for providerName, models := range r.modelsByProvider {
		ids := make(map[string]struct{}, len(models))
		for id := range models {
			ids[id] = struct{}{}
		}
		snapshot[providerName] = ids
	}
	return snapshot
}

// refreshSavedProviderModels refreshes the one provider a credential save
// installed, the way a full sweep refreshes it: its listing is bounded by
// providerListingTimeout, and no availability probe gates it, so a provider
// that cannot be probed (a Bedrock key without permission to list models, an
// Ollama server that is down) still serves its configured models.
func (r *ModelRegistry) refreshSavedProviderModels(ctx context.Context, providerName string) (int, error) {
	return r.refreshProviderModels(ctx, providerName, providerListingTimeout, false, nil)
}

// refreshProviderModels is RefreshProviderModels with each provider's listing
// bounded by listingTimeout when it is positive, and the availability gate
// optional.
func (r *ModelRegistry) refreshProviderModels(ctx context.Context, providerSelector string, listingTimeout time.Duration, requireAvailable bool, delta *ProviderModelRefreshDelta) (int, error) {
	providerSelector = strings.TrimSpace(providerSelector)
	if providerSelector == "" {
		return 0, core.NewInvalidRequestError("provider selector is required", nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	release, err := r.acquireRefresh(ctx)
	if err != nil {
		return 0, err
	}
	defer release()

	targets := r.providerRefreshTargets(providerSelector, delta != nil)
	if len(targets) == 0 {
		if delta != nil {
			return 0, core.NewNotFoundError("provider not found: " + providerSelector)
		}
		return 0, core.NewInvalidRequestError(fmt.Sprintf("no provider found for provider: %s", providerSelector), nil)
	}

	if requireAvailable {
		targets, err = r.availableProviderRefreshTargets(ctx, providerSelector, targets)
		if err != nil {
			return 0, err
		}
		if len(targets) == 0 {
			return 0, core.NewProviderError(providerSelector, http.StatusServiceUnavailable, "provider is unavailable", nil)
		}
	}

	configuredProviderModels, configuredProviderModelsModes := r.snapshotConfiguredProviderModels()
	providers := make([]core.Provider, 0, len(targets))
	providerTypes := make(map[core.Provider]string, len(targets))
	providerNames := make(map[core.Provider]string, len(targets))
	for _, target := range targets {
		providers = append(providers, target.provider)
		providerTypes[target.provider] = target.providerType
		providerNames[target.provider] = target.providerName
	}

	fetched := r.fetchAllProviderModels(
		ctx,
		providers,
		providerTypes,
		providerNames,
		configuredProviderModels,
		configuredProviderModelsModes,
		listingTimeout,
	)
	dropEmptyFetchedInventories(&fetched)

	if fetched.totalModels == 0 {
		if delta != nil {
			if err := r.applyFailedNamedProviderRefresh(providerSelector, &fetched); err != nil {
				return 0, err
			}
		}
		if fetched.failedProviders == len(providers) {
			if delta == nil {
				r.applyFetchedProviderRuntimeUpdates(&fetched)
				r.markFailedRefreshProvidersStale(fetched)
			}
			return 0, core.NewProviderError(providerSelector, http.StatusServiceUnavailable, "failed to refresh provider models", fetchedProviderRefreshError(fetched))
		}
		if delta == nil {
			if err := r.applyFetchedProviderInventory(providerTypes, fetched, "", nil); err != nil {
				return 0, err
			}
			r.markFailedRefreshProvidersStale(fetched)
		}
		return 0, core.NewProviderError(providerSelector, http.StatusServiceUnavailable, "provider returned no models", nil)
	}

	if err := r.applyFetchedProviderInventory(providerTypes, fetched, providerSelector, delta); err != nil {
		return 0, err
	}
	r.markFailedRefreshProvidersStale(fetched)
	return fetched.totalModels, nil
}

// dropEmptyFetchedInventories removes the empty inventories that empty
// listings produced. An empty listing is recorded as a failed fetch, so, as
// in a full sweep, the provider keeps its previous inventory, and
// markFailedRefreshProvidersStale marks it stale, instead of the empty result
// erasing its routes.
func dropEmptyFetchedInventories(fetched *fetchedInventory) {
	for providerName, providerModels := range fetched.modelsByProvider {
		if len(providerModels) == 0 {
			delete(fetched.modelsByProvider, providerName)
		}
	}
}

// markFailedRefreshProvidersStale marks the carried inventory of providers
// whose live probe failed this refresh, so the recheck loop retires a down
// provider from load balancing as soon as a healthy alternative exists —
// instead of waiting for the next full sweep. Providers that produced (or
// fell back to) an authoritative inventory this refresh are left alone.
func (r *ModelRegistry) markFailedRefreshProvidersStale(fetched fetchedInventory) {
	for providerName, state := range fetched.runtimeUpdates {
		if strings.TrimSpace(state.lastModelFetchError) == "" {
			continue
		}
		if _, ok := fetched.modelsByProvider[providerName]; ok {
			continue
		}
		r.markProviderInventoryStale(providerName)
	}
}

func (r *ModelRegistry) providerRefreshTargets(providerSelector string, exactOnly bool) []providerRefreshTarget {
	r.mu.RLock()
	defer r.mu.RUnlock()

	providerSelector = strings.TrimSpace(providerSelector)
	if providerSelector == "" {
		return nil
	}

	for _, provider := range r.providers {
		providerName := strings.TrimSpace(r.providerNames[provider])
		if providerName != providerSelector {
			continue
		}
		return []providerRefreshTarget{{
			provider:     provider,
			providerName: providerName,
			providerType: strings.TrimSpace(r.providerTypes[provider]),
		}}
	}

	if exactOnly {
		return nil
	}
	targets := make([]providerRefreshTarget, 0)
	for _, provider := range r.providers {
		providerType := strings.TrimSpace(r.providerTypes[provider])
		if providerType != providerSelector {
			continue
		}
		providerName := strings.TrimSpace(r.providerNames[provider])
		if providerName == "" {
			continue
		}
		targets = append(targets, providerRefreshTarget{
			provider:     provider,
			providerName: providerName,
			providerType: providerType,
		})
	}
	return targets
}

func (r *ModelRegistry) availableProviderRefreshTargets(ctx context.Context, providerSelector string, targets []providerRefreshTarget) ([]providerRefreshTarget, error) {
	available := make([]providerRefreshTarget, 0, len(targets))
	var availabilityErrs []error

	for _, target := range targets {
		err := r.probeAvailability(ctx, target.provider, target.providerName, availabilityProbeTimeout)
		if err != nil {
			r.markProviderInventoryStale(target.providerName)
			availabilityErrs = append(availabilityErrs, fmt.Errorf("%s: %w", target.providerName, err))
			slog.Warn("provider unavailable during request-time refresh",
				"provider", target.providerName,
				"type", target.providerType,
				"error", err,
			)
			continue
		}
		available = append(available, target)
	}

	if len(available) > 0 || len(availabilityErrs) == 0 {
		return available, nil
	}

	err := errors.Join(availabilityErrs...)
	return nil, core.NewProviderError(providerSelector, http.StatusServiceUnavailable, "provider is unavailable", err)
}

func fetchedProviderRefreshError(fetched fetchedInventory) error {
	if len(fetched.runtimeUpdates) == 0 {
		return nil
	}
	errs := make([]error, 0, len(fetched.runtimeUpdates))
	for providerName, state := range fetched.runtimeUpdates {
		errMessage := strings.TrimSpace(state.lastModelFetchError)
		if errMessage == "" {
			continue
		}
		errs = append(errs, fmt.Errorf("%s: %s", providerName, errMessage))
	}
	return errors.Join(errs...)
}

// namedProviderRefreshErrorLocked checks that discovery still belongs to the
// current configuration. Check and publish under the same registry lock.
func (r *ModelRegistry) namedProviderRefreshErrorLocked(providerName string, fetched *fetchedInventory) error {
	if !r.providerRuntime[providerName].registered {
		return core.NewNotFoundError("provider not found: " + providerName)
	}
	if !r.fetchedProviderStillRegisteredLocked(fetched, providerName) {
		return core.NewInvalidRequestErrorWithStatus(http.StatusConflict, "provider changed during model refresh; retry the refresh", nil).
			WithCode("provider_changed")
	}
	return nil
}

func (r *ModelRegistry) applyFailedNamedProviderRefresh(providerName string, fetched *fetchedInventory) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := r.namedProviderRefreshErrorLocked(providerName, fetched); err != nil {
		return err
	}
	r.applyProviderRuntimeUpdatesLocked(fetched.runtimeUpdates)
	if strings.TrimSpace(fetched.runtimeUpdates[providerName].lastModelFetchError) != "" {
		r.markProviderInventoryStaleLocked(providerName)
	}
	return nil
}

func (r *ModelRegistry) applyFetchedProviderInventory(providerTypes map[core.Provider]string, fetched fetchedInventory, providerName string, delta *ProviderModelRefreshDelta) error {
	metadataStats := r.enrichFetchedProviderModelMaps(providerTypes, fetched.modelsByProvider)

	r.mu.Lock()
	var before map[string]*ModelInfo
	if delta != nil {
		if err := r.namedProviderRefreshErrorLocked(providerName, &fetched); err != nil {
			r.mu.Unlock()
			return err
		}
		before = r.modelsByProvider[providerName]
	}
	r.dropUnregisteredFetchedProvidersLocked(&fetched)
	for providerName, providerModels := range fetched.modelsByProvider {
		r.discoveredByProvider[providerName] = providerModels
		// A refresh that produced inventory is authoritative again.
		state := r.providerRuntime[providerName]
		state.inventoryStale = false
		r.providerRuntime[providerName] = state
	}
	r.applyProviderRuntimeUpdatesLocked(fetched.runtimeUpdates)
	r.publishFilteredInventoryLocked()
	if delta != nil {
		after := r.modelsByProvider[providerName]
		for id := range after {
			if _, existed := before[id]; !existed {
				delta.Added++
			}
		}
		for id := range before {
			if _, remains := after[id]; !remains {
				delta.Removed++
			}
		}
	}
	// Report what these providers actually serve after filtering, keeping the
	// count scoped to the refreshed providers rather than the whole catalog.
	fetched.totalModels = r.publishedModelCountLocked(fetched.modelsByProvider)
	r.invalidateSortedCaches()
	r.mu.Unlock()

	r.initMu.Lock()
	r.initialized = true
	r.initMu.Unlock()

	attrs := []any{
		"total_models", fetched.totalModels,
		"providers", len(fetched.modelsByProvider),
		"failed_providers", fetched.failedProviders,
	}
	attrs = append(attrs, metadataStats.slogAttrs()...)
	slog.Info("provider models refreshed", attrs...)
	return nil
}

func (r *ModelRegistry) providerOrderNamesLocked() []string {
	names := make([]string, 0, len(r.providers))
	for _, provider := range r.providers {
		providerName := strings.TrimSpace(r.providerNames[provider])
		if providerName == "" {
			continue
		}
		names = append(names, providerName)
	}
	return names
}

// freshFirstProviderOrderLocked returns provider names in registration order
// with stale-inventory providers moved to the back, so a bare model ID served
// by several providers resolves to a healthy one — matching where the old
// inventory wipe would have sent the request.
func (r *ModelRegistry) freshFirstProviderOrderLocked() []string {
	names := r.providerOrderNamesLocked()
	fresh := make([]string, 0, len(names))
	var staleNames []string
	for _, name := range names {
		if r.providerRuntime[name].inventoryStale {
			staleNames = append(staleNames, name)
			continue
		}
		fresh = append(fresh, name)
	}
	return append(fresh, staleNames...)
}

// publishedModelCountLocked counts the distinct model IDs the named providers
// currently publish, mirroring how the global catalog resolves a bare ID to a
// single provider. Caller must hold r.mu.
func (r *ModelRegistry) publishedModelCountLocked(scope map[string]map[string]*ModelInfo) int {
	seen := make(map[string]struct{})
	for providerName := range scope {
		for modelID := range r.modelsByProvider[providerName] {
			seen[modelID] = struct{}{}
		}
	}
	return len(seen)
}
