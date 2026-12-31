// Package server provides HTTP handlers and server setup for the LLM gateway.
package server

import (
	"context"
	"net/http"
	"sync"

	batchstore "github.com/enterpilot/gomodel/internal/batch"
	"github.com/enterpilot/gomodel/internal/conversationstore"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/filestore"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/enterpilot/gomodel/internal/mcpgateway"
	"github.com/enterpilot/gomodel/internal/mediastore"
	"github.com/enterpilot/gomodel/internal/realtime"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/responsecache"
	"github.com/enterpilot/gomodel/internal/responsestore"
	"github.com/enterpilot/gomodel/internal/usage"
	"github.com/enterpilot/gomodel/internal/versioncheck"
)

// Handler holds the HTTP handlers
type Handler struct {
	provider                        core.RoutableProvider
	modelResolver                   RequestModelResolver
	modelAuthorizer                 RequestModelAuthorizer
	failoverResolver                RequestFailoverResolver
	failoverPolicy                  *gateway.FailoverPolicy
	workflowPolicyResolver          RequestWorkflowPolicyResolver
	translatedRequestPatcher        TranslatedRequestPatcher
	pluginChains                    PluginChainsResolver
	batchRequestPreparer            BatchRequestPreparer
	exposedModelLister              ExposedModelLister
	keepOnlyAliasesAtModelsEndpoint bool
	vllmDiscoveryCompat             bool
	logger                          requestlog.LoggerInterface
	usageLogger                     usage.LoggerInterface
	budgetChecker                   BudgetChecker
	rateLimiter                     RateLimiter
	usageSummarizer                 UsageSummarizer
	userPathHeaderName              string
	pricingResolver                 usage.PricingResolver
	batchStore                      batchstore.Store
	fileStore                       filestore.Store
	// mediaCapturer stores logged audio and image payloads outside the
	// request log document; nil records placeholders only.
	mediaCapturer *requestlog.MediaCapturer
	responseStore responsestore.Store
	// storesMu guards responseStore, conversationStore, and translatedSvc wiring.
	storesMu                     sync.RWMutex
	conversationStore            conversationstore.Store
	normalizePassthroughV1Prefix bool
	enabledPassthroughProviders  map[string]struct{}
	realtimeEnabled              bool
	mcpEnabled                   bool
	mcpGateway                   *mcpgateway.Service
	realtimeCalls                *realtime.CallRegistry
	realtimeHTTPClient           *http.Client
	responseCache                *responsecache.ResponseCacheMiddleware
	guardrailsHash               string
	storageProbe                 ReadinessProbe
	cacheProbe                   ReadinessProbe
	modelInventory               ModelInventory
	healthCheckers               []*namedHealthChecker
	versionChecker               *versioncheck.Checker
	// masterKey mirrors Config.MasterKey so GET /v1/auth/verify can confirm a
	// master-key caller from the request itself instead of inferring it. It is
	// only ever compared against, never logged or returned.
	masterKey string

	translatedSvc     *translatedInferenceService // snapshot of handler fields at first use; server.New sets cache/hash before traffic
	translatedSvcOnce sync.Once
}

// newHandlerWithAuthorizer creates a new handler with the given routable
// provider (typically the Router) and optional resolvers.
func newHandlerWithAuthorizer(
	provider core.RoutableProvider,
	logger requestlog.LoggerInterface,
	usageLogger usage.LoggerInterface,
	pricingResolver usage.PricingResolver,
	modelResolver RequestModelResolver,
	modelAuthorizer RequestModelAuthorizer,
	workflowPolicyResolver RequestWorkflowPolicyResolver,
	failoverResolver RequestFailoverResolver,
	translatedRequestPatcher TranslatedRequestPatcher,
) *Handler {
	return &Handler{
		provider:                 provider,
		modelResolver:            modelResolver,
		modelAuthorizer:          modelAuthorizer,
		failoverResolver:         failoverResolver,
		workflowPolicyResolver:   workflowPolicyResolver,
		translatedRequestPatcher: translatedRequestPatcher,
		logger:                   logger,
		usageLogger:              usageLogger,
		pricingResolver:          pricingResolver,
		batchStore:               batchstore.NewMemoryStore(),
		fileStore:                filestore.NewMemoryStore(),
		// Fallback stores with default bounded retention (TTL plus entry and
		// byte caps); app wiring replaces them with storage-backed stores.
		responseStore:                responsestore.NewMemoryStore(),
		conversationStore:            conversationstore.NewMemoryStore(),
		normalizePassthroughV1Prefix: true,
		enabledPassthroughProviders:  normalizeEnabledPassthroughProviders(defaultEnabledPassthroughProviders),
		realtimeCalls:                realtime.NewCallRegistry(),
		realtimeHTTPClient:           httpclient.NewDefaultHTTPClient(),
	}
}

// SetBatchStore replaces the batch store used by lifecycle endpoints.
// nil is ignored to keep an always-available fallback memory store.
func (h *Handler) SetBatchStore(store batchstore.Store) {
	if store == nil {
		return
	}
	h.batchStore = store
}

// SetFileStore replaces the file provider mapping store.
// nil is ignored to keep an always-available fallback memory store.
func (h *Handler) SetFileStore(store filestore.Store) {
	if store == nil {
		return
	}
	h.storesMu.Lock()
	defer h.storesMu.Unlock()
	h.fileStore = store
	if h.translatedSvc != nil {
		h.translatedSvc.setFileStore(store)
	}
}

// SetMediaStore routes logged audio and image payloads into the media store,
// retained as long as the request log entries that reference them. nil is ignored.
func (h *Handler) SetMediaStore(store *mediastore.Service) {
	if store == nil {
		return
	}
	retentionDays := 0
	if h.logger != nil {
		retentionDays = h.logger.Config().RetentionDays
	}
	h.mediaCapturer = requestlog.NewMediaCapturer(store, retentionDays)
}

// SetResponseStore replaces the response snapshot store used by lifecycle endpoints.
// nil is ignored to keep an always-available fallback memory store.
func (h *Handler) SetResponseStore(store responsestore.Store) {
	if store == nil {
		return
	}
	h.storesMu.Lock()
	defer h.storesMu.Unlock()
	h.responseStore = store
	if h.translatedSvc != nil {
		h.translatedSvc.setResponseStore(store)
	}
}

// SetConversationStore replaces the conversation store used by the
// Conversations lifecycle endpoints and by /v1/responses conversation turns.
// nil is ignored to keep an always-available fallback memory store.
func (h *Handler) SetConversationStore(store conversationstore.Store) {
	if store == nil {
		return
	}
	h.storesMu.Lock()
	defer h.storesMu.Unlock()
	h.conversationStore = store
	if h.translatedSvc != nil {
		h.translatedSvc.setConversationStore(store)
	}
}

func (h *Handler) translatedInference() *translatedInferenceService {
	h.translatedSvcOnce.Do(func() {
		s := &translatedInferenceService{
			provider:                 h.provider,
			modelResolver:            h.modelResolver,
			modelAuthorizer:          h.modelAuthorizer,
			workflowPolicyResolver:   h.workflowPolicyResolver,
			failoverResolver:         h.failoverResolver,
			failoverPolicy:           h.failoverPolicy,
			translatedRequestPatcher: h.translatedRequestPatcher,
			pluginChains:             h.pluginChains,
			logger:                   h.logger,
			usageLogger:              h.usageLogger,
			budgetChecker:            h.budgetChecker,
			rateLimiter:              h.rateLimiter,
			pricingResolver:          h.pricingResolver,
			fileStore:                h.currentFileStore(),
			responseCache:            h.responseCache,
			guardrailsHash:           h.guardrailsHash,
			responseStore:            h.currentResponseStore(),
		}
		s.initHandlers()
		h.storesMu.Lock()
		s.setFileStore(h.fileStore)
		s.setResponseStore(h.responseStore)
		s.setConversationStore(h.conversationStore)
		h.translatedSvc = s
		h.storesMu.Unlock()
	})
	h.storesMu.RLock()
	defer h.storesMu.RUnlock()
	return h.translatedSvc
}

func (h *Handler) nativeBatch() *nativeBatchService {
	fileStore := h.currentFileStore()
	return &nativeBatchService{
		provider:                             h.provider,
		modelResolver:                        h.modelResolver,
		modelAuthorizer:                      h.modelAuthorizer,
		inputFileProviderResolver:            newBatchInputFileProviderResolver(h.provider, fileStore),
		workflowPolicyResolver:               h.workflowPolicyResolver,
		batchRequestPreparer:                 &fileReferenceBatchPreparer{next: h.batchRequestPreparer, provider: h.provider, fileStore: fileStore},
		batchStore:                           h.batchStore,
		cleanupPreparedBatchInputFile:        h.cleanupPreparedBatchInputFile,
		cleanupStoredBatchRewrittenInputFile: h.cleanupStoredBatchRewrittenInputFile,
		usageLogger:                          h.usageLogger,
		budgetChecker:                        h.budgetChecker,
		rateLimiter:                          h.rateLimiter,
		pricingResolver:                      h.pricingResolver,
	}
}

func (h *Handler) nativeFiles() *nativeFileService {
	return &nativeFileService{
		provider:           h.provider,
		fileStore:          h.currentFileStore(),
		modelAuthorizer:    h.modelAuthorizer,
		exposedModelLister: h.exposedModelLister,
		budgetChecker:      h.budgetChecker,
		rateLimiter:        h.rateLimiter,
	}
}

func (h *Handler) modelCalls() modelCallService {
	return modelCallService{
		provider:        h.provider,
		modelResolver:   h.modelResolver,
		modelAuthorizer: h.modelAuthorizer,
		budgetChecker:   h.budgetChecker,
		rateLimiter:     h.rateLimiter,
		usageLogger:     h.usageLogger,
		pricingResolver: h.pricingResolver,
	}
}

func (h *Handler) audio() *audioService {
	svc := &audioService{modelCallService: h.modelCalls(), media: h.mediaCapturer}
	if h.logger != nil {
		cfg := h.logger.Config()
		svc.logBodies = cfg.LogBodies
		svc.logAudioBodies = cfg.LogAudioBodies
	}
	return svc
}

func (h *Handler) images() *imageService {
	svc := &imageService{modelCallService: h.modelCalls(), media: h.mediaCapturer}
	if h.logger != nil {
		cfg := h.logger.Config()
		svc.logBodies = cfg.LogBodies
		svc.logImageInputs = cfg.LogImageInputs
		svc.logImageOutputs = cfg.LogImageOutputs
	}
	return svc
}

func (h *Handler) moderations() *moderationService {
	svc := &moderationService{modelCallService: h.modelCalls()}
	if h.logger != nil {
		svc.logBodies = h.logger.Config().LogBodies
	}
	return svc
}

func (h *Handler) nativeResponses() *nativeResponseService {
	return &nativeResponseService{
		provider:             h.provider,
		responseStore:        h.currentResponseStore(),
		awaitPendingSnapshot: h.awaitPendingSnapshot,
	}
}

func (h *Handler) awaitPendingSnapshot(ctx context.Context, id string) {
	h.storesMu.RLock()
	svc := h.translatedSvc
	h.storesMu.RUnlock()
	if svc != nil {
		svc.awaitPendingSnapshot(ctx, id)
	}
}

// previousResponseSession is the session.PreviousSession of this handler's
// response store.
func (h *Handler) previousResponseSession(ctx context.Context, id string) string {
	return h.translatedInference().previousResponseSession(ctx, id)
}

func (h *Handler) conversations() *conversationService {
	h.storesMu.RLock()
	defer h.storesMu.RUnlock()
	return &conversationService{conversationStore: h.conversationStore}
}

func (h *Handler) currentResponseStore() responsestore.Store {
	h.storesMu.RLock()
	defer h.storesMu.RUnlock()
	return h.responseStore
}

func (h *Handler) currentFileStore() filestore.Store {
	h.storesMu.RLock()
	defer h.storesMu.RUnlock()
	return h.fileStore
}

// drainSnapshotWrites stops new background response snapshot writes and waits
// for in-flight ones. Called during server shutdown before the response store
// closes. It creates the (lazily initialized) inference service if needed so
// the drain gate is set even when a request races shutdown into first use.
func (h *Handler) drainSnapshotWrites() {
	h.translatedInference().drainSnapshotWrites()
}

func (h *Handler) realtime() *realtimeService {
	return &realtimeService{
		provider:        h.provider,
		modelResolver:   h.modelResolver,
		modelAuthorizer: h.modelAuthorizer,
		budgetChecker:   h.budgetChecker,
		rateLimiter:     h.rateLimiter,
		usageLogger:     h.usageLogger,
		pricingResolver: h.pricingResolver,
		calls:           h.realtimeCalls,
		httpClient:      h.realtimeHTTPClient,
		enabled:         h.realtimeEnabled,
	}
}

func (h *Handler) mcp() *mcpService {
	var logBodies bool
	if h.logger != nil {
		logBodies = h.logger.Config().LogBodies
	}
	return &mcpService{
		gateway:       h.mcpGateway,
		budgetChecker: h.budgetChecker,
		rateLimiter:   h.rateLimiter,
		enabled:       h.mcpEnabled && h.mcpGateway != nil,
		logBodies:     logBodies,
	}
}

func (h *Handler) passthrough() *passthroughService {
	return &passthroughService{
		provider:                     h.provider,
		modelAuthorizer:              h.modelAuthorizer,
		logger:                       h.logger,
		usageLogger:                  h.usageLogger,
		budgetChecker:                h.budgetChecker,
		rateLimiter:                  h.rateLimiter,
		pricingResolver:              h.pricingResolver,
		normalizePassthroughV1Prefix: h.normalizePassthroughV1Prefix,
		enabledPassthroughProviders:  h.enabledPassthroughProviders,
	}
}
