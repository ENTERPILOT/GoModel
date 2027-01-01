package providers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/modeldata"
)

// Initialize fetches models from all registered providers and populates the registry.
// This should be called on application startup.
func (r *ModelRegistry) Initialize(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	release, err := r.acquireRefresh(ctx)
	if err != nil {
		return err
	}
	defer release()
	return r.initialize(ctx)
}

func (r *ModelRegistry) initialize(ctx context.Context) error {
	_, _, err := r.initializeWithStats(ctx)
	return err
}

func (r *ModelRegistry) initializeWithStats(ctx context.Context) (int, int, error) {
	providers, providerTypes, providerNames := r.snapshotProviders()
	configuredProviderModels, configuredProviderModelsModes := r.snapshotConfiguredProviderModels()

	fetched := r.fetchAllProviderModels(
		ctx,
		providers,
		providerTypes,
		providerNames,
		configuredProviderModels,
		configuredProviderModelsModes,
		providerListingTimeout,
	)

	if len(providers) == 0 {
		// Nothing is registered (e.g. the last admin-managed provider was just
		// unregistered or disabled). That is a valid end state, not a failed
		// sweep: apply the now-empty inventory instead of erroring and leaving
		// the removed provider's stale models routable.
		r.applyFetchedInventory(providerTypes, fetched, 0)
		return 0, 0, nil
	}

	if fetched.totalModels == 0 {
		// Deliberately keep the previous inventory fresh (no swap, no stale
		// marking): when the whole sweep failed there is no healthy provider
		// left to route to, so marking everything stale would only turn
		// per-request 502/503s at the providers into 404s from an emptied
		// virtual-model resolution. It also covers control-plane-only
		// outages where /models is unreachable but inference still works.
		// Individual providers are still marked stale by the per-provider
		// recheck path as soon as a healthy alternative reappears.
		r.applyFetchedProviderRuntimeUpdates(&fetched)
		if fetched.failedProviders == len(providers) {
			return len(providers), fetched.failedProviders, fmt.Errorf("failed to fetch models from any provider")
		}
		return len(providers), fetched.failedProviders, fmt.Errorf("no models available: providers returned empty model lists")
	}

	r.applyFetchedInventory(providerTypes, fetched, len(providers))
	return len(providers), fetched.failedProviders, nil
}

// snapshotProviders copies the registry's provider slice and type/name maps
// under a read lock so the rest of initialize can run without contending with
// readers.
func (r *ModelRegistry) snapshotProviders() ([]core.Provider, map[core.Provider]string, map[core.Provider]string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	providers := make([]core.Provider, len(r.providers))
	copy(providers, r.providers)
	providerTypes := make(map[core.Provider]string, len(r.providerTypes))
	providerNames := make(map[core.Provider]string, len(r.providerNames))
	maps.Copy(providerTypes, r.providerTypes)
	maps.Copy(providerNames, r.providerNames)
	return providers, providerTypes, providerNames
}

// fetchedInventory captures the result of one full provider fetch sweep.
// Shared by initial population and full refresh.
type fetchedInventory struct {
	models           map[string]*ModelInfo
	modelsByProvider map[string]map[string]*ModelInfo
	runtimeUpdates   map[string]providerRuntimeState
	sourceProviders  map[string]core.Provider
	totalModels      int
	failedProviders  int
}

// providerListingTimeout bounds one provider's model listing within a full
// sweep, retries included. A provider whose /models never answers would
// otherwise hold the sweep until the caller's deadline, or, for a caller
// without one, for as long as the upstream HTTP timeouts allow. A listing
// that times out is a failed fetch like any other: the provider serves its
// configured models when it has any, and otherwise keeps its previous
// inventory.
const providerListingTimeout = 10 * time.Second

// fetchAllProviderModels runs ListModels (or applies a configured allowlist)
// for every given provider and aggregates the results. Network calls happen
// outside any registry lock so live readers keep serving the previous
// inventory. A positive listingTimeout bounds each provider's listing on its
// own; zero leaves that to ctx.
func (r *ModelRegistry) fetchAllProviderModels(
	ctx context.Context,
	providers []core.Provider,
	providerTypes map[core.Provider]string,
	providerNames map[core.Provider]string,
	configuredProviderModels map[string][]string,
	configuredProviderModelsModes map[string]config.ConfiguredProviderModelsMode,
	listingTimeout time.Duration,
) fetchedInventory {
	out := fetchedInventory{
		models:           make(map[string]*ModelInfo),
		modelsByProvider: make(map[string]map[string]*ModelInfo),
		runtimeUpdates:   make(map[string]providerRuntimeState),
		sourceProviders:  make(map[string]core.Provider),
	}

	names := make([]string, len(providers))
	for i, provider := range providers {
		providerName := providerNames[provider]
		if providerName == "" {
			providerName = providerTypes[provider]
		}
		if providerName == "" {
			providerName = fmt.Sprintf("%p", provider)
		}
		names[i] = providerName
	}

	// Fetch every provider concurrently: the sweep shares one context budget
	// (30s on background refresh), so a sequential loop would let a single
	// slow upstream starve every provider after it — and a starved provider
	// is recorded as failed, dropping its models from the registry.
	// A full sweep also bounds each listing on its own (listingTimeout), so it
	// ends without waiting on the caller's deadline, which an admin-triggered
	// refresh does not have.
	// Aggregation below stays sequential in registration order so
	// first-provider-wins dedup remains deterministic.
	type fetchResult struct {
		resp             *core.ModelsResponse
		configuredReason configuredProviderModelsApplyReason
		fetchAt          time.Time
		err              error
	}
	allowlistMetadata := r.allowlistMetadataEnabled()
	lastListings := r.lastProviderListings(names, configuredProviderModels)
	catalogModels := r.catalogFallbackModels(providers, providerTypes, names, configuredProviderModels)
	results := make([]fetchResult, len(providers))
	var wg sync.WaitGroup
	for i, provider := range providers {
		wg.Add(1)
		go func(i int, provider core.Provider) {
			defer wg.Done()
			fetchCtx := ctx
			if listingTimeout > 0 {
				var cancel context.CancelFunc
				fetchCtx, cancel = context.WithTimeout(ctx, listingTimeout)
				defer cancel()
			}
			resp, configuredReason, fetchAt, err := fetchProviderInventory(fetchCtx, provider, providerInventoryInput{
				name:              names[i],
				providerType:      providerTypes[provider],
				mode:              configuredProviderModelsModes[names[i]],
				configuredModels:  configuredProviderModels[names[i]],
				catalogModels:     catalogModels[names[i]],
				allowlistMetadata: allowlistMetadata,
				lastListing:       lastListings[names[i]],
			})
			results[i] = fetchResult{resp: resp, configuredReason: configuredReason, fetchAt: fetchAt, err: err}
		}(i, provider)
	}
	wg.Wait()

	for i, provider := range providers {
		providerName := names[i]
		out.sourceProviders[providerName] = provider
		configuredModels := configuredProviderModels[providerName]
		resp := results[i].resp
		configuredReason := results[i].configuredReason
		fetchAt := results[i].fetchAt
		err := results[i].err
		var configuredUpstreamError string
		if configuredReason != configuredProviderModelsNotApplied {
			attrs := []any{
				"provider", providerName,
				"reason", string(configuredReason),
				"configured_models", len(configuredModels),
			}
			if configuredReason == configuredProviderModelsUpstreamUnlisted {
				slog.Debug("provider does not list models, using configured provider models", attrs...)
			} else if err != nil && configuredReason == catalogProviderModelsUpstreamError {
				configuredUpstreamError = err.Error()
				attrs = append(attrs, "catalog_models", len(resp.Data), "error", err)
				slog.Warn("upstream ListModels failed, serving the model catalog's list for the provider until it recovers", attrs...)
			} else if err != nil {
				configuredUpstreamError = err.Error()
				attrs = append(attrs, "error", err)
				slog.Warn("upstream ListModels failed, using configured provider models", attrs...)
			} else if configuredReason == configuredProviderModelsAllowlist {
				slog.Debug("using configured provider models", attrs...)
			} else if configuredReason == configuredProviderModelsMerge {
				slog.Debug("merged configured provider models into upstream inventory", attrs...)
			} else {
				slog.Warn("using configured provider models", attrs...)
			}
			err = nil
		}
		if err != nil {
			slog.Warn("failed to fetch models from provider",
				"provider", providerName,
				"error", err,
			)
			out.failedProviders++
			out.runtimeUpdates[providerName] = providerRuntimeState{
				registered:          true,
				lastModelFetchAt:    fetchAt,
				lastModelFetchError: err.Error(),
			}
			continue
		}

		if resp == nil {
			err := errors.New("provider returned nil model list")
			slog.Warn("failed to fetch models from provider",
				"provider", providerName,
				"error", err,
			)
			out.failedProviders++
			out.runtimeUpdates[providerName] = providerRuntimeState{
				registered:          true,
				lastModelFetchAt:    fetchAt,
				lastModelFetchError: err.Error(),
			}
			continue
		}

		if len(resp.Data) == 0 {
			err := errors.New("provider returned empty model list")
			slog.Warn("provider returned empty model list",
				"provider", providerName,
			)
			out.runtimeUpdates[providerName] = providerRuntimeState{
				registered:          true,
				lastModelFetchAt:    fetchAt,
				lastModelFetchError: err.Error(),
			}
			if _, ok := out.modelsByProvider[providerName]; !ok {
				out.modelsByProvider[providerName] = make(map[string]*ModelInfo)
			}
			continue
		}

		runtimeUpdate := providerRuntimeState{
			registered:              true,
			lastModelFetchAt:        fetchAt,
			lastModelFetchError:     configuredUpstreamError,
			modelListingUnsupported: configuredReason == configuredProviderModelsUpstreamUnlisted,
			catalogStandIn:          configuredReason == catalogProviderModelsUpstreamError,
		}
		// Mark the inventory as authoritatively populated when this fetch is the
		// last word on the provider's model list. That covers these cases:
		//  - upstream succeeded (no allowlist, or allowlist overlaid on a real
		//    response) — reason is configuredProviderModelsNotApplied
		//  - allowlist mode intentionally skipped upstream and produced the
		//    inventory from configuration — reason is configuredProviderModelsAllowlist
		//  - merge mode overlaid configured models on a healthy upstream
		//    response — reason is configuredProviderModelsMerge
		//  - the upstream has no /models endpoint, so the configured list is
		//    the whole inventory — reason is configuredProviderModelsUpstreamUnlisted
		// Fallback cases (configured*UpstreamError, *Nil, *Empty) keep
		// lastModelFetchSuccessAt unset so health surfaces "live refresh failed,
		// serving configured fallback".
		if configuredReason == configuredProviderModelsNotApplied ||
			configuredReason == configuredProviderModelsAllowlist ||
			configuredReason == configuredProviderModelsMerge ||
			configuredReason == configuredProviderModelsUpstreamUnlisted {
			runtimeUpdate.lastModelFetchSuccessAt = fetchAt
		}
		// Merge and unlisted keep availability signals too: the upstream
		// answered, unlike the fallback reasons. For unlisted this also clears
		// a startup probe that hit the same missing /models endpoint before
		// configured models were known.
		if configuredReason == configuredProviderModelsNotApplied ||
			configuredReason == configuredProviderModelsMerge ||
			configuredReason == configuredProviderModelsUpstreamUnlisted {
			runtimeUpdate.lastAvailabilityCheckAt = fetchAt
			runtimeUpdate.lastAvailabilityOKAt = fetchAt
		}
		out.runtimeUpdates[providerName] = runtimeUpdate

		if _, ok := out.modelsByProvider[providerName]; !ok {
			out.modelsByProvider[providerName] = make(map[string]*ModelInfo, len(resp.Data))
		}

		for _, model := range resp.Data {
			info := newModelInfo(model, provider, providerName, providerTypes[provider])
			modelID := info.Model.ID
			if _, exists := out.modelsByProvider[providerName][modelID]; exists {
				// IDs are trimmed on entry, so "foo" and " foo " from the same
				// provider collapse to one record. First wins, matching the
				// bare-ID map below.
				slog.Debug("duplicate model in provider response, keeping first",
					"model", modelID,
					"provider", providerName,
				)
				continue
			}
			out.modelsByProvider[providerName][modelID] = info

			if _, exists := out.models[modelID]; exists {
				// First provider wins for unqualified lookups; later duplicates
				// stay reachable via modelsByProvider but lose the bare-id slot.
				slog.Debug("model already registered, skipping",
					"model", modelID,
					"provider", providerName,
					"owner", model.OwnedBy,
				)
				continue
			}

			out.models[modelID] = info
			out.totalModels++
		}
	}

	return out
}

// applyFetchedInventory enriches the freshly fetched maps with metadata,
// atomically swaps them onto the registry, marks initialized, and emits the
// summary log line.
//
// A provider that failed this sweep, or listed no models, keeps its previous
// inventory, marked stale: direct requests still resolve (and fail at the
// provider with an honest 502/503 instead of "model not found"), while
// ModelAvailable reports false so virtual-model load balancing skips it — the
// same routing outcome the old wipe produced, without losing the inventory.
//
// A provider registered or replaced after the sweep started keeps its current
// inventory untouched: the sweep's result for a replaced provider instance is
// discarded, and must not erase what its replacement inherited.
func (r *ModelRegistry) applyFetchedInventory(
	providerTypes map[core.Provider]string,
	fetched fetchedInventory,
	totalProviders int,
) {
	metadataStats := r.enrichFetchedProviderModelMaps(providerTypes, fetched.modelsByProvider)

	r.mu.Lock()
	r.dropUnregisteredFetchedProvidersLocked(&fetched)
	stale := make(map[string]bool, len(fetched.runtimeUpdates))
	carriedForward := 0
	for _, name := range r.providerOrderNamesLocked() {
		if len(fetched.modelsByProvider[name]) > 0 {
			continue // this sweep produced authoritative inventory
		}
		// An empty listing is recorded as a failed fetch, so it carries the
		// previous inventory forward like an error does instead of erasing it.
		previous := r.discoveredByProvider[name]
		if len(previous) == 0 {
			continue // nothing to carry forward
		}
		fetched.modelsByProvider[name] = previous
		if _, swept := fetched.runtimeUpdates[name]; !swept {
			// Registered or replaced after this sweep started, so the sweep
			// says nothing about it: its current inventory stays as it is.
			continue
		}
		stale[name] = true
		carriedForward++
	}
	r.discoveredByProvider = fetched.modelsByProvider
	r.applyProviderRuntimeUpdatesLocked(fetched.runtimeUpdates)
	for name := range fetched.runtimeUpdates {
		state := r.providerRuntime[name]
		state.inventoryStale = stale[name]
		r.providerRuntime[name] = state
	}
	r.publishFilteredInventoryLocked()
	// Count what the catalog actually serves: filters can hide models, and one
	// bare ID served by several providers still resolves to a single entry.
	fetched.totalModels = len(r.models)
	r.invalidateSortedCaches()
	r.mu.Unlock()

	r.initMu.Lock()
	r.initialized = true
	r.initMu.Unlock()

	attrs := []any{
		"total_models", fetched.totalModels,
		"providers", totalProviders,
		"failed_providers", fetched.failedProviders,
	}
	if carriedForward > 0 {
		attrs = append(attrs, "stale_inventory_providers", carriedForward)
	}
	attrs = append(attrs, metadataStats.slogAttrs()...)
	slog.Info("model registry initialized", attrs...)
}

// dropUnregisteredFetchedProvidersLocked prevents an inventory sweep that
// started before a provider was removed or replaced from publishing that
// provider instance's stale result afterward. Caller must hold r.mu for writing.
func (r *ModelRegistry) dropUnregisteredFetchedProvidersLocked(fetched *fetchedInventory) {
	for name := range fetched.modelsByProvider {
		if !r.fetchedProviderStillRegisteredLocked(fetched, name) {
			delete(fetched.modelsByProvider, name)
		}
	}
	for name := range fetched.runtimeUpdates {
		if !r.fetchedProviderStillRegisteredLocked(fetched, name) {
			delete(fetched.runtimeUpdates, name)
		}
	}
}

// fetchedProviderStillRegisteredLocked verifies both the configured name and
// the provider instance. A name-only check is insufficient when dashboard
// credential edits replace a provider while its old model fetch is in flight.
func (r *ModelRegistry) fetchedProviderStillRegisteredLocked(fetched *fetchedInventory, providerName string) bool {
	provider, ok := fetched.sourceProviders[providerName]
	if !ok || !r.providerRuntime[providerName].registered {
		return false
	}
	currentName, ok := r.providerNames[provider]
	return ok && currentName == providerName
}

func (r *ModelRegistry) enrichFetchedProviderModelMaps(
	providerTypes map[core.Provider]string,
	modelsByProvider map[string]map[string]*ModelInfo,
) metadataEnrichmentStats {
	r.mu.RLock()
	list := r.modelList
	r.mu.RUnlock()

	configOverrides := r.snapshotConfigOverrides()
	metadataStats := metadataEnrichmentStats{}
	if list != nil {
		metadataStats = enrichProviderModelMaps(list, providerTypes, modelsByProvider, nil)
	}
	metadataStats.Enriched += applyConfigMetadataOverrides(configOverrides, modelsByProvider, nil)
	metadataStats.Enriched += applyInferredModelMetadata(modelsByProvider, nil)
	return metadataStats
}

// providerInventoryInput is what one provider's inventory fetch needs to
// know besides the provider itself.
type providerInventoryInput struct {
	name             string
	providerType     string
	mode             config.ConfiguredProviderModelsMode
	configuredModels []string
	catalogModels    []string
	// allowlistMetadata enables the metadata-only /models call in allowlist
	// mode; lastListing is what the provider reported last time, used when
	// that call fails so a failed refresh keeps the metadata it had.
	allowlistMetadata bool
	lastListing       *core.ModelsResponse
}

func fetchProviderInventory(ctx context.Context, provider core.Provider, in providerInventoryInput) (*core.ModelsResponse, configuredProviderModelsApplyReason, time.Time, error) {
	fetchAt := time.Now().UTC()
	if in.mode == config.ConfiguredProviderModelsModeAllowlist && len(in.configuredModels) > 0 {
		var upstream *core.ModelsResponse
		if in.allowlistMetadata {
			upstream = fetchAllowlistMetadata(ctx, provider, in.name)
			fetchAt = time.Now().UTC()
			if upstream == nil {
				upstream = in.lastListing
			}
		}
		resp, reason := applyConfiguredProviderModels(in.name, in.providerType, in.mode, in.configuredModels, upstream, nil, fetchAt.Unix())
		return resp, reason, fetchAt, nil
	}

	resp, err := listModels(llmclient.WithoutCircuitBreaker(ctx), provider, in.name)
	fetchAt = time.Now().UTC()
	resp, reason := applyConfiguredProviderModels(in.name, in.providerType, in.mode, in.configuredModels, resp, err, fetchAt.Unix())
	if err != nil && reason == configuredProviderModelsNotApplied && len(in.catalogModels) > 0 {
		resp = configuredProviderModelsResponse(in.name, in.providerType, in.catalogModels, nil, fetchAt.Unix())
		reason = catalogProviderModelsUpstreamError
	}
	return resp, reason, fetchAt, err
}

// listModels calls provider.ListModels and turns a panic into an error, so
// the configured-model and catalog fallbacks apply as for any failed listing.
// Listings run on their own goroutines during startup and refreshes, where no
// request's recover middleware is above them and a panic would end the process.
func listModels(ctx context.Context, provider core.Provider, providerName string) (resp *core.ModelsResponse, err error) {
	defer recoverProviderPanic(&err, "list models", providerName)
	return provider.ListModels(ctx)
}

// catalogFallbackModels returns, per provider name, the model catalog's model
// IDs to serve when that provider's own listing fails: a control-plane outage
// where /models errors while inference still works must not leave a gateway
// with nothing routable. It applies only to a provider with no inventory yet
// (no cache, no earlier fetch) and no configured models, which take
// precedence, that talks to its type's default base URL — a custom endpoint
// may serve other models than the public catalog lists.
func (r *ModelRegistry) catalogFallbackModels(
	providers []core.Provider,
	providerTypes map[core.Provider]string,
	names []string,
	configuredProviderModels map[string][]string,
) map[string][]string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.modelList == nil {
		return nil
	}
	out := make(map[string][]string)
	for i, provider := range providers {
		name, providerType := names[i], providerTypes[provider]
		if len(configuredProviderModels[name]) > 0 || len(r.discoveredByProvider[name]) > 0 {
			continue
		}
		if !usesDefaultBaseURL(provider, r.modelList.ProviderDefaultBaseURL(providerType)) {
			continue
		}
		if ids := r.modelList.ProviderModelIDs(providerType); len(ids) > 0 {
			out[name] = ids
		}
	}
	return out
}

// usesDefaultBaseURL reports whether the provider talks to the given default
// API base URL. Providers that do not expose their base URL never match.
func usesDefaultBaseURL(provider core.Provider, defaultBaseURL string) bool {
	withBaseURL, ok := provider.(interface{ GetBaseURL() string })
	if !ok || defaultBaseURL == "" {
		return false
	}
	normalize := func(url string) string {
		return strings.TrimRight(strings.ToLower(strings.TrimSpace(url)), "/")
	}
	return normalize(withBaseURL.GetBaseURL()) == normalize(defaultBaseURL)
}

func (r *ModelRegistry) applyFetchedProviderRuntimeUpdates(fetched *fetchedInventory) {
	if fetched == nil || len(fetched.runtimeUpdates) == 0 {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.dropUnregisteredFetchedProvidersLocked(fetched)
	r.applyProviderRuntimeUpdatesLocked(fetched.runtimeUpdates)
}

func (r *ModelRegistry) applyProviderRuntimeUpdatesLocked(updates map[string]providerRuntimeState) {
	for providerName, update := range updates {
		current := r.providerRuntime[providerName]
		current.registered = update.registered || current.registered
		if !update.lastModelFetchAt.IsZero() {
			current.lastModelFetchAt = update.lastModelFetchAt
			// A non-zero fetchAt represents a refresh attempt whose outcome
			// is captured authoritatively in lastModelFetchError (empty =
			// success, non-empty = failure). Overwrite unconditionally so an
			// old error doesn't survive a subsequent successful refresh —
			// this matters in particular for allowlist-mode refreshes which
			// don't bump SuccessAt but still produce usable models.
			current.lastModelFetchError = optionalFailureMessage(update.lastModelFetchError)
			current.modelListingUnsupported = update.modelListingUnsupported
			// A catalog stand-in lasts until a fetch produces a real inventory;
			// a failed fetch carries the stand-in forward, still unconfirmed.
			if update.catalogStandIn {
				current.catalogStandIn = true
			} else if update.lastModelFetchError == "" {
				current.catalogStandIn = false
			}
			if update.lastModelFetchError == "" {
				current.inheritedUnlisted = false
			}
		}
		if !update.lastModelFetchSuccessAt.IsZero() {
			current.lastModelFetchSuccessAt = update.lastModelFetchSuccessAt
		}
		if !update.lastAvailabilityCheckAt.IsZero() {
			current.lastAvailabilityCheckAt = update.lastAvailabilityCheckAt
			current.lastAvailabilityError = optionalFailureMessage(update.lastAvailabilityError)
		}
		if !update.lastAvailabilityOKAt.IsZero() {
			current.lastAvailabilityOKAt = update.lastAvailabilityOKAt
			current.lastAvailabilityError = ""
		}
		r.providerRuntime[providerName] = current
	}
}

// Refresh updates the model registry by fetching fresh model lists from providers.
// This can be called periodically to keep the registry up to date.
func (r *ModelRegistry) Refresh(ctx context.Context) error {
	return r.Initialize(ctx)
}

func (r *ModelRegistry) acquireRefresh(ctx context.Context) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, registryRefreshAcquireError(err)
	}
	ch := r.refreshSemaphore()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, registryRefreshAcquireError(ctx.Err())
	}
}

func (r *ModelRegistry) refreshSemaphore() chan struct{} {
	r.refreshOnce.Do(func() {
		if r.refreshCh == nil {
			r.refreshCh = make(chan struct{}, 1)
		}
	})
	return r.refreshCh
}

func registryRefreshAcquireError(err error) *core.GatewayError {
	if errors.Is(err, context.DeadlineExceeded) {
		return core.NewProviderError("model_registry", http.StatusGatewayTimeout, "model registry refresh timed out before start", err)
	}
	return core.NewProviderError("model_registry", http.StatusRequestTimeout, "model registry refresh canceled before start", err)
}

// InitializeAsync starts model fetching in a background goroutine.
// It first loads any cached models for immediate availability, then refreshes from network.
// Returns immediately after loading cache. The background goroutine will update models
// and save to cache when network fetch completes.
func (r *ModelRegistry) InitializeAsync(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	// First, try to load from cache for instant startup
	cached, err := r.LoadFromCache(ctx)
	if err != nil {
		slog.Warn("failed to load models from cache", "error", err)
	} else if cached > 0 {
		slog.Info("serving traffic with cached models while refreshing", "cached_models", cached)
	}

	// Start background initialization. Derive the timeout from the caller's
	// ctx so shutdown cancellation propagates instead of leaving the goroutine
	// running until the 60s timeout fires on its own.
	go func() {
		initCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()

		if err := r.Initialize(initCtx); err != nil {
			slog.Warn("background model initialization failed", "error", err)
			return
		}

		// Save to cache for next startup
		if err := r.SaveToCache(initCtx); err != nil {
			slog.Warn("failed to save models to cache", "error", err)
		}
	}()
}

// IsInitialized returns true if at least one successful network fetch has completed.
// This can be used to check if the registry has fresh data or is only serving from cache.
func (r *ModelRegistry) IsInitialized() bool {
	r.initMu.Lock()
	defer r.initMu.Unlock()
	return r.initialized
}

// HasLoadedInventory reports whether at least one network fetch or cache
// restore has populated the registry, even when model_filter leaves zero
// listed models in the routable catalog.
func (r *ModelRegistry) HasLoadedInventory() bool {
	if r.IsInitialized() {
		return true
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.discoveredByProvider) > 0 || len(r.models) > 0
}

// StartBackgroundRefresh starts a goroutine that periodically refreshes the model registry.
// If modelListURL is non-empty, the model list is also re-fetched on each tick.
// A positive recheckInterval additionally re-probes only the providers whose
// latest refresh failed, so outages and recoveries are detected without
// waiting for the next full refresh.
// The returned stop function is blocking: it cancels the refresh loop and waits
// for the goroutine to exit before returning, so callers should expect it to
// block during shutdown until any in-flight refresh work unwinds.
func (r *ModelRegistry) StartBackgroundRefresh(interval, recheckInterval time.Duration, modelListURL string) func() {
	// Normalize once so a whitespace-only URL disables model list refreshes
	// here just like it does on the direct RefreshModelList path.
	modelListURL = strings.TrimSpace(modelListURL)
	if interval <= 0 {
		// time.NewTicker panics on non-positive durations and a refresh loop
		// with a zero interval would be meaningless. Skip the goroutine and
		// hand back a no-op stop so callers can still defer it safely.
		slog.Debug("model registry background refresh disabled", "interval", interval)
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var stopOnce sync.Once

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		var recheckCh <-chan time.Time
		if recheckInterval > 0 {
			recheckTicker := time.NewTicker(recheckInterval)
			defer recheckTicker.Stop()
			recheckCh = recheckTicker.C
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-recheckCh:
				r.recheckFailedProviders(ctx)
			case <-ticker.C:
				refreshCtx, refreshCancel := context.WithTimeout(ctx, 30*time.Second)
				err := r.Initialize(refreshCtx)
				refreshCancel()
				if err != nil {
					if !isBenignBackgroundRefreshError(ctx, err) {
						slog.Warn("background model refresh failed", "error", err)
					}
				} else {
					func() {
						cacheCtx, cacheCancel := context.WithTimeout(ctx, 10*time.Second)
						defer cacheCancel()
						if err := r.SaveToCache(cacheCtx); err != nil {
							if !isBenignBackgroundRefreshError(ctx, err) {
								slog.Warn("failed to save models to cache after refresh", "error", err)
							}
						}
					}()
				}

				// Also refresh model list if configured
				if modelListURL != "" {
					r.refreshModelList(ctx, modelListURL)
				}
			}
		}
	}()

	return func() {
		stopOnce.Do(func() {
			cancel()
			<-done
		})
	}
}

// recheckFailedProviders re-fetches only the providers whose latest refresh
// failed. Failures are logged at debug level — they are expected while a
// provider stays down; recovery is announced by the "provider models
// refreshed" log from the apply path.
func (r *ModelRegistry) recheckFailedProviders(ctx context.Context) {
	for _, providerName := range r.FailedProviderNames() {
		recheckCtx, recheckCancel := context.WithTimeout(ctx, 30*time.Second)
		_, err := r.RefreshProviderModels(recheckCtx, providerName)
		recheckCancel()
		if err == nil {
			continue
		}
		if isBenignBackgroundRefreshError(ctx, err) {
			return
		}
		slog.Debug("provider recheck still failing", "provider", providerName, "error", err)
	}
}

// RefreshModelList fetches the external model metadata list and re-enriches all
// currently registered models. The fetch is conditional: when upstream reports
// the list unchanged for the stored ETag, the current data is kept and its
// model count returned. It does not persist the model cache; callers that
// want durable startup data should call SaveToCache after this succeeds.
func (r *ModelRegistry) RefreshModelList(ctx context.Context, url string) (int, error) {
	if strings.TrimSpace(url) == "" {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	release, err := r.acquireRefresh(ctx)
	if err != nil {
		return 0, err
	}
	defer release()

	models, _, _, err := r.refreshModelListLocked(ctx, url)
	return models, err
}

// refreshModelListLocked fetches the model list conditionally: when the stored
// ETag still matches upstream, the download, reparse, and re-enrichment are all
// skipped and changed=false is returned with the current model count.
func (r *ModelRegistry) refreshModelListLocked(ctx context.Context, url string) (int, bool, metadataEnrichmentStats, error) {
	result, err := modeldata.FetchIfChanged(ctx, url, r.currentModelListETag(url))
	if err != nil {
		return 0, false, metadataEnrichmentStats{}, err
	}
	if result.NotModified {
		// A 304 may carry a refreshed validator for the unchanged content.
		r.updateModelListValidator(result.ETag, url)
		return r.modelListModelCount(), false, metadataEnrichmentStats{}, nil
	}
	if result.List == nil {
		return 0, false, metadataEnrichmentStats{}, nil
	}

	metadataStats := r.setModelListAndEnrich(result.List, result.Raw, result.ETag, url)
	return len(result.List.Models), true, metadataStats, nil
}

// refreshModelList fetches the model list and re-enriches all models.
func (r *ModelRegistry) refreshModelList(ctx context.Context, url string) {
	fetchCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	release, err := r.acquireRefresh(fetchCtx)
	if err != nil {
		if !isBenignBackgroundRefreshError(ctx, err) {
			slog.Warn("failed to acquire model list refresh", "url", url, "error", err)
		}
		return
	}
	var (
		models        int
		changed       bool
		metadataStats metadataEnrichmentStats
	)
	func() {
		defer release()
		models, changed, metadataStats, err = r.refreshModelListLocked(fetchCtx, url)
	}()
	if err != nil {
		if !isBenignBackgroundRefreshError(ctx, err) {
			slog.Warn("failed to refresh model list", "url", url, "error", err)
		}
		return
	}
	if !changed {
		slog.Debug("model list unchanged", "models", models)
		return
	}
	if models == 0 {
		return
	}

	if err := r.SaveToCache(fetchCtx); err != nil {
		if !isBenignBackgroundRefreshError(ctx, err) {
			slog.Warn("failed to save cache after model list refresh", "error", err)
		}
	}
	attrs := []any{"models", models}
	attrs = append(attrs, metadataStats.slogAttrs()...)
	slog.Debug("model list refreshed", attrs...)
}

func isBenignBackgroundRefreshError(parent context.Context, err error) bool {
	if err == nil {
		return true
	}
	if parent == nil || parent.Err() == nil {
		return false
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}
