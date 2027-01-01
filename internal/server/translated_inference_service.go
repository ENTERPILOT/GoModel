package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/goccy/go-json"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/conversationstore"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/filestore"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/observability"
	"github.com/enterpilot/gomodel/internal/plugins"
	"github.com/enterpilot/gomodel/internal/plugins/exchange"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/responsecache"
	"github.com/enterpilot/gomodel/internal/responsestore"
	"github.com/enterpilot/gomodel/internal/streaming"
	"github.com/enterpilot/gomodel/internal/usage"
	"github.com/enterpilot/gomodel/pluginapi"
)

// translatedInferenceService adapts Echo requests to the transport-independent
// translated inference orchestrator.
type translatedInferenceService struct {
	provider                 core.RoutableProvider
	modelResolver            RequestModelResolver
	modelAuthorizer          RequestModelAuthorizer
	workflowPolicyResolver   RequestWorkflowPolicyResolver
	failoverResolver         RequestFailoverResolver
	failoverPolicy           *gateway.FailoverPolicy
	translatedRequestPatcher TranslatedRequestPatcher
	pluginChains             PluginChainsResolver
	logger                   requestlog.LoggerInterface
	usageLogger              usage.LoggerInterface
	budgetChecker            BudgetChecker
	rateLimiter              RateLimiter
	pricingResolver          usage.PricingResolver
	fileStore                filestore.Store
	fileStoreMu              sync.RWMutex
	responseCache            *responsecache.ResponseCacheMiddleware
	guardrailsHash           string
	responseStore            responsestore.Store
	responseStoreMu          sync.RWMutex
	conversationStore        conversationstore.Store
	conversationStoreMu      sync.RWMutex
	// snapshotWrites tracks background response snapshot writes so shutdown
	// can drain them before closing the response store. snapshotMu gates new
	// writes against the drain: a handler that outlives the HTTP drain window
	// must not register a write after drainSnapshotWrites has begun waiting.
	snapshotWrites   sync.WaitGroup
	snapshotMu       sync.RWMutex
	snapshotDraining bool
	// pendingSnapshots holds the in-flight snapshot write per response id, so
	// a request chained on a just-returned response can wait for its snapshot.
	pendingSnapshots  map[string]pendingSnapshot
	pendingSnapshotMu sync.Mutex

	orchestrator *gateway.InferenceOrchestrator

	chatCompletionHandler echo.HandlerFunc
	responsesHandler      echo.HandlerFunc
}

func (s *translatedInferenceService) initHandlers() {
	s.orchestrator = s.newInferenceOrchestrator()
	s.chatCompletionHandler = s.handleChatCompletion
	s.responsesHandler = s.handleResponses
}

func (s *translatedInferenceService) inference() *gateway.InferenceOrchestrator {
	return s.orchestrator
}

func (s *translatedInferenceService) newInferenceOrchestrator() *gateway.InferenceOrchestrator {
	cfg := gateway.InferenceConfig{
		Provider:                 s.provider,
		ModelResolver:            s.modelResolver,
		ModelAuthorizer:          s.modelAuthorizer,
		WorkflowPolicyResolver:   s.workflowPolicyResolver,
		FailoverResolver:         s.failoverResolver,
		FailoverPolicy:           s.failoverPolicy,
		TranslatedRequestPatcher: s.translatedRequestPatcher,
		// Conversations and previous_response_id are expanded before the
		// prompt phase; an id left for a native primary is resolved per
		// attempt for a failover target that cannot resolve it itself.
		ResponsesHistoryResolver: s,
		ResponsesAttemptPatcher:  s,
		UsageLogger:              s.usageLogger,
		PricingResolver:          s.pricingResolver,
		GuardrailsHash:           s.guardrailsHash,
	}
	// Guarded assignment keeps the gate nil when rate limits are off (a nil
	// RateLimiter assigned unconditionally would arrive as a typed non-nil
	// RouteGate).
	if s.rateLimiter != nil {
		cfg.RouteGate = s.rateLimiter
	}
	if gate, ok := s.budgetChecker.(gateway.BudgetGate); ok {
		cfg.BudgetGate = gate
	}
	return gateway.NewInferenceOrchestrator(cfg)
}

func (s *translatedInferenceService) ChatCompletion(c *echo.Context) error {
	return s.chatCompletionHandler(c)
}

func (s *translatedInferenceService) handleChatCompletion(c *echo.Context) error {
	return handleTranslatedJSON(s, c, core.DecodeChatRequest, prepareChatCompletionRequest, s.dispatchChatCompletion)
}

func (s *translatedInferenceService) dispatchChatCompletion(c *echo.Context, req *core.ChatRequest, workflow *core.Workflow) error {
	// Response feedback reports the stream's usage, so the provider is asked
	// for it even when the client did not ask.
	if req.Stream && hasResponseFeedbackObservers(c) {
		req = gateway.CloneChatRequestForStreamUsage(req)
		if req.StreamOptions == nil {
			req.StreamOptions = &core.StreamOptions{}
		}
		req.StreamOptions.IncludeUsage = true
	}
	return s.dispatchTranslatedChat(c, req, workflow, translatedChatDialect{
		endpoint:      "/v1/chat/completions",
		pluginStream:  func(gateway.ExecutionMeta) streamDialect { return chatStreamDialect(includeStreamUsage(req)) },
		convertStream: func(stream io.ReadCloser, _ string) io.ReadCloser { return stream },
		render:        chatJSON,
	})
}

func (s *translatedInferenceService) Responses(c *echo.Context) error {
	return s.responsesHandler(c)
}

func (s *translatedInferenceService) handleResponses(c *echo.Context) error {
	return handleTranslatedJSON(s, c, core.DecodeResponsesRequest, prepareResponsesRequest, s.dispatchResponses)
}

func handleTranslatedJSON[Req any](
	s *translatedInferenceService,
	c *echo.Context,
	decode func([]byte, *core.WhiteBoxPrompt) (Req, error),
	prepare func(*translatedInferenceService, context.Context, Req, gateway.RequestMeta) (context.Context, Req, *core.Workflow, error),
	dispatch func(*echo.Context, Req, *core.Workflow) error,
) error {
	req, err := canonicalJSONRequestFromSemantics[Req](c, decode)
	if err != nil {
		return handleError(c, invalidRequestBodyError(c, err))
	}

	ctx, preparedReq, workflow, err := prepare(s, promptEditCaptureContext(c, s.logger), req, translatedRequestMeta(c))
	s.recordPrepareOutcome(c, ctx, workflow, req, preparedReq, err)
	if err != nil {
		if short := shortCircuitOf(err); short != nil {
			return shortCircuit(s, c, workflow, req, short)
		}
		return handleError(c, err)
	}
	applyPluginRequestHeaders(c)

	return handleWithCache(s, c, preparedReq, workflow, dispatch)
}

// shortCircuit renders a prompt-phase respond decision for the request type.
func shortCircuit[Req any](s *translatedInferenceService, c *echo.Context, workflow *core.Workflow, req Req, short *plugins.ShortCircuit) error {
	switch typed := any(req).(type) {
	case *core.ChatRequest:
		return s.writeChatShortCircuit(c, workflow, typed, short, chatJSON, nil)
	case *core.ResponsesRequest:
		return s.writeResponsesShortCircuit(c, workflow, typed, short)
	default:
		return handleError(c, core.NewInvalidRequestError("plugin short-circuit is not supported for this request", nil))
	}
}

func includeStreamUsage(req *core.ChatRequest) bool {
	return req != nil && req.StreamOptions != nil && req.StreamOptions.IncludeUsage
}

// promptOf drops the mapping error: the prompt is a read-only view for
// response-phase plugins and may be absent.
func promptOf(prompt *pluginapi.Prompt, err error) *pluginapi.Prompt {
	if err != nil {
		return nil
	}
	return prompt
}

// chatPromptOf defers the request mapping until a stream wrapper needs it.
func chatPromptOf(req *core.ChatRequest) func() *pluginapi.Prompt {
	return func() *pluginapi.Prompt { return promptOf(exchange.FromChatRequest(req)) }
}

func prepareChatCompletionRequest(
	s *translatedInferenceService,
	ctx context.Context,
	req *core.ChatRequest,
	meta gateway.RequestMeta,
) (context.Context, *core.ChatRequest, *core.Workflow, error) {
	prepared, err := s.inference().PrepareChatRequest(ctx, req, meta)
	return unpackPrepared(ctx, prepared, err, chatPreparedFields)
}

func prepareResponsesRequest(
	s *translatedInferenceService,
	ctx context.Context,
	req *core.ResponsesRequest,
	meta gateway.RequestMeta,
) (context.Context, *core.ResponsesRequest, *core.Workflow, error) {
	// The orchestrator expands conversations and previous_response_id
	// (ResolveResponsesHistory) before the prompt phase, so guardrails,
	// the cache key, and the provider all see the merged history.
	prepared, err := s.inference().PrepareResponsesRequest(ctx, req, meta)
	return unpackPrepared(ctx, prepared, err, responsesPreparedFields)
}

func unpackPrepared[Prepared any, Req any](
	fallback context.Context,
	prepared Prepared,
	err error,
	fields func(Prepared) (context.Context, Req, *core.Workflow),
) (context.Context, Req, *core.Workflow, error) {
	ctx, req, workflow := fields(prepared)
	if err != nil {
		// A patch-phase error still reports the resolved workflow (and its
		// context) so the caller can render a plugin outcome with it.
		var zero Req
		if ctx == nil {
			ctx = fallback
		}
		return ctx, zero, workflow, err
	}
	return ctx, req, workflow, nil
}

func chatPreparedFields(prepared *gateway.PreparedChatRequest) (context.Context, *core.ChatRequest, *core.Workflow) {
	if prepared == nil {
		return nil, nil, nil
	}
	return prepared.Context, prepared.Request, prepared.Workflow
}

func responsesPreparedFields(prepared *gateway.PreparedResponsesRequest) (context.Context, *core.ResponsesRequest, *core.Workflow) {
	if prepared == nil {
		return nil, nil, nil
	}
	return prepared.Context, prepared.Request, prepared.Workflow
}

// handleWithCache routes translated requests through the response cache when
// enabled. The request has already been resolved and patched by the orchestrator.
// Cache hits return before dispatch and provider-cost budget enforcement because
// they do not incur provider spend; billed budgets are checked first, since a
// billed hit still adds billed cost. Cache misses still run dispatch, where
// dispatchChatCompletion and dispatchResponses call enforceBudget before any
// provider request.
func handleWithCache[R any](
	s *translatedInferenceService,
	c *echo.Context,
	req R,
	workflow *core.Workflow,
	dispatch func(*echo.Context, R, *core.Workflow) error,
) error {
	// Conversation turns are stateful: the same input means something different
	// as the conversation grows, and a cache hit would skip the history append.
	if conversationTurnFromContext(c.Request().Context()) != nil {
		return dispatch(c, req, workflow)
	}

	if s.responseCache != nil && (workflow == nil || workflow.CacheEnabled()) {
		if err := enforceCacheHitBudget(c, s.budgetChecker, workflow); err != nil {
			return handleError(c, err)
		}
		body, marshalErr := marshalRequestBody(req)
		if marshalErr != nil {
			slog.Debug("marshalRequestBody failed", "err", marshalErr)
		} else {
			err := s.responseCache.HandleRequest(c, body, func() error {
				return dispatch(c, req, workflow)
			})
			if replayErr, ok := errors.AsType[*responsecache.ReplayError](err); ok {
				recordStreamFailure(c, nil, "cached stream terminated abnormally", replayErr.Err)
				return nil
			}
			return err
		}
	}

	return dispatch(c, req, workflow)
}

func (s *translatedInferenceService) dispatchResponses(c *echo.Context, req *core.ResponsesRequest, workflow *core.Workflow) error {
	failovers := len(s.inference().FailoverSelectors(workflow))
	s.observeLiveProviderAttempts(c, failovers)
	ctx := c.Request().Context()
	requestID := requestIDFromContextOrHeader(c.Request())

	adm, err := enforceAdmission(c, s.rateLimiter, s.budgetChecker,
		rateLimitRouteFromWorkflow(workflow).withFailovers(failovers))
	if err != nil {
		return handleError(c, err)
	}
	defer adm.release()
	ctx = adm.dispatchContext(ctx)

	if req.Stream {
		if hasResponseFeedbackObservers(c) {
			ctx = core.WithEnforceReturningUsageData(ctx, true)
		}
		ctx, release := s.outliveClient(ctx, workflow)
		defer release()
		result, err := s.inference().StreamResponses(ctx, workflow, req)
		adm.applyHeaders(c)
		if err != nil {
			return handleStreamingDispatchError(c, err)
		}
		if result.Meta.UsedFailover {
			markRequestFailoverUsed(c)
		}
		stream := s.wrapPluginStream(ctx, workflow, responsesStreamDialect(), func() *pluginapi.Prompt { return promptOf(exchange.FromResponsesRequest(req)) }, result.Stream)
		stream = withPreviousResponseID(stream, chainedFrom(ctx, req))
		if turn := conversationTurnFromContext(ctx); turn != nil {
			stream = turn.persistingStream(ctx, stream)
		}
		snapshot := s.snapshotObserver(ctx, workflow, req, result.Meta.ProviderType, result.Meta.ProviderName, requestID)
		return s.handleStreamingReadCloser(c, workflow, result.Meta, stream, result.GenerationObserver(), func(stream io.ReadCloser) io.ReadCloser {
			return result.WrapDeliveryStream(ctx, stream)
		}, snapshot)
	}

	result, err := s.inference().ExecuteResponses(ctx, workflow, req, requestID, "/v1/responses")
	adm.applyHeaders(c)
	if err != nil {
		return handleError(c, err)
	}
	enrichRequestLogEntryWithProviderAttempts(c)
	result.Response, err = responsesResponsePhase.run(s, c, workflow, req, result.Response)
	if err != nil {
		return handleError(c, err)
	}
	if result.Meta.UsedFailover {
		markRequestFailoverUsed(c)
		requestlog.EnrichEntryWithFailover(c, result.Meta.FailoverModel)
	}
	requestlog.EnrichEntryWithResolvedRoute(
		c,
		qualifyExecutedModel(workflow, result.Response.Model, result.Meta.ProviderName),
		result.Meta.ProviderType,
		result.Meta.ProviderName,
	)
	notifyResponsesResponseFeedback(
		c,
		ext.Endpoint(c.Request().URL.Path),
		result.Response,
		result.Meta.Model,
		result.Meta.ProviderType,
		result.Meta.ProviderName,
	)

	if turn := conversationTurnFromContext(ctx); turn != nil {
		// Detach cancellation so a client disconnect after provider success
		// cannot lose the completed turn, mirroring the streaming observer.
		if err := turn.appendResponse(context.WithoutCancel(ctx), result.Response); err != nil {
			return handleError(c, core.NewProviderError(
				"conversation_store", http.StatusInternalServerError, "failed to append conversation turn", err,
			))
		}
	}
	// A chained response names its predecessor, as OpenAI's does: the client
	// sees the link, and a later chained turn walks it to rebuild the history.
	result.Response.PreviousResponseID = chainedFrom(ctx, req)
	s.storeResponseSnapshotAsync(ctx, workflow, req, result.Response, result.Meta.ProviderType, result.Meta.ProviderName, requestID)

	applyPluginResponseHeaders(c)
	return c.JSON(http.StatusOK, result.Response)
}

// snapshotWriteTimeout bounds one background snapshot write. It covers the
// Create plus the Update fallback, each of which can wait up to SQLite's 5s
// busy timeout on the shared connection.
const snapshotWriteTimeout = 15 * time.Second

// storeResponseSnapshotAsync persists the response snapshot off the request
// path so the client never waits on storage. A failed write is already
// non-fatal on the synchronous path (metric plus warning), so deferring it
// only changes when the failure is observed. The snapshot is detached
// (serialized) before the goroutine starts: the background write must not
// share memory with the response the handler is concurrently serializing to
// the client. The write context is detached from request cancellation, which
// ends the moment the response is sent. drainSnapshotWrites waits for
// in-flight writes at shutdown.
func (s *translatedInferenceService) storeResponseSnapshotAsync(ctx context.Context, workflow *core.Workflow, req *core.ResponsesRequest, resp *core.ResponsesResponse, providerType, providerName, requestID string) {
	store := s.currentResponseStore()
	if store == nil || resp == nil || resp.ID == "" {
		return
	}
	if req != nil && req.Store != nil && !*req.Store {
		return
	}

	failure := snapshotFailureRecord{
		providerType:      providerType,
		providerName:      providerName,
		requestID:         requestID,
		workflowVersionID: workflow.WorkflowVersionID(),
		responseID:        resp.ID,
	}
	snapshot, err := responsestore.Detach(&responsestore.StoredResponse{
		Response:           resp,
		InputItems:         normalizedResponseInputItems(resp.ID, clientInput(ctx, req)),
		Provider:           strings.TrimSpace(providerType),
		ProviderName:       strings.TrimSpace(providerName),
		ProviderResponseID: resp.ID,
		RequestID:          requestID,
		UserPath:           core.UserPathFromContext(ctx),
		SessionID:          core.SessionIDFromContext(ctx),
		WorkflowVersionID:  workflow.WorkflowVersionID(),
	})
	if err != nil {
		s.recordResponseSnapshotStoreFailure(failure, err)
		return
	}

	writeCtx := context.WithoutCancel(ctx)
	pending := s.trackPendingSnapshot(resp.ID, core.UserPathFromContext(ctx))
	scheduled := s.goSnapshotWrite(func() {
		defer s.finishPendingSnapshot(resp.ID, pending)
		writeCtx, cancel := context.WithTimeout(writeCtx, snapshotWriteTimeout)
		defer cancel()
		if err := snapshot.Persist(writeCtx, store); err != nil {
			s.recordResponseSnapshotStoreFailure(failure, err)
		}
	})
	if !scheduled {
		s.finishPendingSnapshot(resp.ID, pending)
		s.recordResponseSnapshotStoreFailure(failure, errors.New("server shutting down, snapshot write skipped"))
	}
}

// goSnapshotWrite runs fn as a tracked background snapshot write. It reports
// false without running fn when draining has begun: registering a write after
// drainSnapshotWrites starts waiting would race the WaitGroup and could touch
// a store that shutdown already closed. The read lock is held across the
// WaitGroup registration so the drain cannot observe it as untracked.
func (s *translatedInferenceService) goSnapshotWrite(fn func()) bool {
	s.snapshotMu.RLock()
	defer s.snapshotMu.RUnlock()
	if s.snapshotDraining {
		return false
	}
	s.snapshotWrites.Go(fn)
	return true
}

// drainSnapshotWrites stops accepting new background snapshot writes and
// blocks until every in-flight one finishes. The server calls it during
// shutdown, before the response store closes; writes attempted afterwards are
// skipped and recorded as store failures.
func (s *translatedInferenceService) drainSnapshotWrites() {
	s.snapshotMu.Lock()
	s.snapshotDraining = true
	s.snapshotMu.Unlock()
	s.snapshotWrites.Wait()
}

func (s *translatedInferenceService) currentResponseStore() responsestore.Store {
	s.responseStoreMu.RLock()
	defer s.responseStoreMu.RUnlock()
	return s.responseStore
}

func (s *translatedInferenceService) setResponseStore(store responsestore.Store) {
	s.responseStoreMu.Lock()
	defer s.responseStoreMu.Unlock()
	s.responseStore = store
}

func (s *translatedInferenceService) currentConversationStore() conversationstore.Store {
	s.conversationStoreMu.RLock()
	defer s.conversationStoreMu.RUnlock()
	return s.conversationStore
}

func (s *translatedInferenceService) setConversationStore(store conversationstore.Store) {
	s.conversationStoreMu.Lock()
	defer s.conversationStoreMu.Unlock()
	s.conversationStore = store
}

func (s *translatedInferenceService) currentFileStore() filestore.Store {
	s.fileStoreMu.RLock()
	defer s.fileStoreMu.RUnlock()
	return s.fileStore
}

func (s *translatedInferenceService) setFileStore(store filestore.Store) {
	s.fileStoreMu.Lock()
	defer s.fileStoreMu.Unlock()
	s.fileStore = store
}

// snapshotFailureRecord carries the identifiers a snapshot-write failure is
// reported with. All fields are plain strings captured on the request path so
// the background goroutine never touches request-owned structs.
type snapshotFailureRecord struct {
	providerType      string
	providerName      string
	requestID         string
	workflowVersionID string
	responseID        string
}

func (s *translatedInferenceService) recordResponseSnapshotStoreFailure(rec snapshotFailureRecord, err error) {
	observability.ResponseSnapshotStoreFailures.WithLabelValues(
		strings.TrimSpace(rec.providerType),
		strings.TrimSpace(rec.providerName),
		"store",
	).Inc()

	slog.Warn("response snapshot store failed",
		"request_id", rec.requestID,
		"provider_type", rec.providerType,
		"provider_name", rec.providerName,
		"workflow_version_id", rec.workflowVersionID,
		"response_id", strings.TrimSpace(rec.responseID),
		"error", err,
	)
}

func (s *translatedInferenceService) Embeddings(c *echo.Context) error {
	req, err := canonicalJSONRequestFromSemantics[*core.EmbeddingRequest](c, core.DecodeEmbeddingRequest)
	if err != nil {
		return handleError(c, invalidRequestBodyError(c, err))
	}

	prepared, err := s.inference().PrepareEmbeddingRequest(c.Request().Context(), req, translatedRequestMeta(c))
	if err != nil {
		return handleError(c, err)
	}
	attachPreparedWorkflow(c, prepared.Context, prepared.Workflow)

	return handleWithCache(s, c, prepared.Request, prepared.Workflow, s.dispatchEmbeddings)
}

func (s *translatedInferenceService) dispatchEmbeddings(c *echo.Context, req *core.EmbeddingRequest, workflow *core.Workflow) error {
	failovers := len(s.inference().FailoverSelectors(workflow))
	s.observeLiveProviderAttempts(c, failovers)
	adm, err := enforceAdmission(c, s.rateLimiter, s.budgetChecker,
		rateLimitRouteFromWorkflow(workflow).withFailovers(failovers))
	if err != nil {
		return handleError(c, err)
	}
	defer adm.release()

	requestID := requestIDFromContextOrHeader(c.Request())
	ctx := adm.dispatchContext(c.Request().Context())
	result, err := s.inference().ExecuteEmbeddings(ctx, workflow, req, requestID, "/v1/embeddings")
	adm.applyHeaders(c)
	if err != nil {
		return handleError(c, err)
	}
	enrichRequestLogEntryWithProviderAttempts(c)
	if result.Meta.UsedFailover {
		markRequestFailoverUsed(c)
		requestlog.EnrichEntryWithFailover(c, result.Meta.FailoverModel)
	}
	requestlog.EnrichEntryWithResolvedRoute(
		c,
		qualifyExecutedModel(workflow, result.Response.Model, result.Meta.ProviderName),
		result.Meta.ProviderType,
		result.Meta.ProviderName,
	)

	return c.JSON(http.StatusOK, result.Response)
}

func translatedRequestMeta(c *echo.Context) gateway.RequestMeta {
	return gateway.RequestMeta{
		RequestID: requestIDFromContextOrHeader(c.Request()),
		Endpoint:  core.DescribeEndpoint(c.Request().Method, c.Request().URL.Path),
		Workflow:  core.GetWorkflow(c.Request().Context()),
	}
}

func attachPreparedWorkflow(c *echo.Context, ctx context.Context, workflow *core.Workflow) {
	if ctx != nil {
		c.SetRequest(c.Request().WithContext(ctx))
	}
	cacheWorkflowResolutionHints(c, workflow)
	storeWorkflow(c, workflow)
}

// recordPrepareOutcome puts the prompt phase's outcome on the request: the
// resolved workflow, the guardrail trail and the prompt plugin revisions. A
// block, a fail-closed outcome and a short-circuit still belong to the
// resolved workflow, so the request log entry carries it like every other
// outcome; nothing was forwarded then, so the revisions have no request after.
func (s *translatedInferenceService) recordPrepareOutcome(c *echo.Context, ctx context.Context, workflow *core.Workflow, req, prepared any, err error) {
	if err != nil {
		ctx, prepared = prepareContext(c, ctx), nil
	}
	attachPreparedWorkflow(c, ctx, workflow)
	s.recordGuardrailOutcomes(c)
	recordPromptPluginRevisions(c, s.logger, req, prepared)
}

// observeLiveProviderAttempts surfaces provider attempts in the live request log
// preview as they are recorded (e.g. a failed primary while failover is still
// in flight), instead of only once the request finishes. It installs the
// observer only when failover targets exist, so non-failover requests — the hot
// path — take on no extra per-request work. failovers is the number of failover
// targets the workflow resolves to, which admission needs too: callers resolve
// them once for both.
func (s *translatedInferenceService) observeLiveProviderAttempts(c *echo.Context, failovers int) {
	if failovers == 0 {
		return
	}
	req := c.Request()
	c.SetRequest(req.WithContext(gateway.WithAttemptObserver(req.Context(), func() {
		enrichRequestLogEntryWithProviderAttempts(c)
	})))
}

func cacheWorkflowResolutionHints(c *echo.Context, workflow *core.Workflow) {
	if c == nil || workflow == nil || workflow.Resolution == nil {
		return
	}
	if env := core.GetWhiteBoxPrompt(c.Request().Context()); env != nil {
		env.RouteHints.Model = workflow.Resolution.ResolvedSelector.Model
		env.RouteHints.Provider = workflow.Resolution.ResolvedSelector.Provider
	}
}

// handleStreamingReadCloser flushes a provider SSE stream to the client while
// fanning request log, usage, and generation-trace observers off the canonical
// (OpenAI-shaped) stream. generation is the stream result's
// GenerationObserver, nil for synthesized streams.
// outerWrap, when non-nil, wraps the observed stream as the outermost layer —
// used by the Anthropic /v1/messages dialect to re-encode the SSE events after
// the observers have already seen the canonical form.
func (s *translatedInferenceService) handleStreamingReadCloser(
	c *echo.Context,
	workflow *core.Workflow,
	meta gateway.ExecutionMeta,
	stream io.ReadCloser,
	generation streaming.Observer,
	outerWrap func(io.ReadCloser) io.ReadCloser,
	extra ...streaming.Observer,
) error {
	model, provider, providerName := meta.Model, meta.ProviderType, meta.ProviderName
	requestlog.MarkEntryAsStreaming(c, true)
	requestlog.EnrichEntryWithStream(c, true)
	enrichRequestLogEntryWithProviderAttempts(c)
	requestlog.EnrichEntryWithFailover(c, meta.FailoverModel)
	requestlog.EnrichEntryWithResolvedRoute(c, qualifyExecutedModel(workflow, model, providerName), provider, providerName)

	entry := requestlog.GetStreamEntryFromContext(c)
	requestLogEnabled := s.logger != nil && s.logger.Config().Enabled && (workflow == nil || workflow.RequestLogEnabled())
	if requestLogEnabled && entry != nil {
		requestlog.PopulateRequestData(entry, c.Request(), s.logger.Config())
	}
	streamEntry := requestlog.CreateStreamEntry(c.Request().Context(), entry)
	if streamEntry != nil {
		streamEntry.StatusCode = http.StatusOK
	}

	requestID := requestIDFromContextOrHeader(c.Request())
	endpoint := core.RecordedEndpoint(c.Request().URL.Path)
	observers := make([]streaming.Observer, 0, 4+len(extra))
	observers = append(observers, extra...)
	if generation != nil {
		observers = append(observers, generation)
	}
	if requestLogEnabled && streamEntry != nil {
		observers = append(observers, requestlog.NewStreamLogObserver(s.logger, streamEntry, endpoint))
	}
	if s.usageLogger != nil && s.usageLogger.Config().Enabled && (workflow == nil || workflow.UsageEnabled()) {
		usageObserver := usage.NewStreamUsageObserver(s.usageLogger, model, provider, requestID, endpoint, s.pricingResolver, core.UserPathFromContext(c.Request().Context()))
		if usageObserver != nil {
			usageObserver.SetProviderName(providerName)
			usageObserver.SetSessionID(core.SessionIDFromContext(c.Request().Context()))
			usageObserver.SetAuthKeyID(core.GetAuthKeyID(c.Request().Context()))
			usageObserver.SetLabels(core.RequestLabelsFromContext(c.Request().Context()))
			usageObserver.SetGenAIOperation(core.GenAIOperationFromContext(c.Request().Context()))
			usageObserver.SetRewriteTokensSaved(core.RewriteTokensSavedFromContext(c.Request().Context()))
			if !meta.Synthetic && workflow != nil && workflow.Resolution != nil && workflow.Resolution.RoutePlan != nil {
				plan := workflow.Resolution.RoutePlan
				usageObserver.SetRouteOrigin(plan.OwnerSource, plan.Strategy)
				usageObserver.SetRoutingSavings(plan.BaselineModel, plan.ClassifierCostUSD)
			}
			usageObserver.SetOutputTokenCounter(core.StreamOutputTokensFromContext(c.Request().Context()))
			usageObserver.SetCostReport(usage.CostReportFromContext(c.Request().Context()))
			observers = append(observers, usageObserver)
		}
	} else if tokenObserver := usage.NewStreamOutputTokenObserver(core.StreamOutputTokensFromContext(c.Request().Context()), provider); tokenObserver != nil {
		observers = append(observers, tokenObserver)
	}
	if hasResponseFeedbackObservers(c) {
		observers = append(observers, &responseFeedbackStreamObserver{
			ctx:          c.Request().Context(),
			observers:    responseFeedbackObservers(c),
			requestID:    requestID,
			sessionID:    core.SessionIDFromContext(c.Request().Context()),
			endpoint:     ext.Endpoint(endpoint),
			model:        model,
			providerType: provider,
			providerName: providerName,
		})
	}
	stream = guardStreamCompletion(endpoint, stream)
	wrappedStream := streaming.NewObservedSSEStream(paceForResponseCost(c, stream), observers...)
	if outerWrap != nil {
		wrappedStream = outerWrap(wrappedStream)
	}

	defer func() {
		_ = wrappedStream.Close() //nolint:errcheck
	}()

	// Response and stream phase plugins decide while the body is read. When
	// the request runs any, the headers wait for the first bytes, so a warn
	// from a buffered response still reaches the client as a header.
	if s.hasPostResponsePlugins(c.Request().Context()) {
		wrappedStream = primeStream(wrappedStream)
	}
	applyPluginResponseHeaders(c)
	c.Response().Header().Set("Content-Type", "text/event-stream")
	c.Response().Header().Set("Cache-Control", "no-cache")
	c.Response().Header().Set("Connection", "keep-alive")

	if requestLogEnabled && streamEntry != nil && s.logger.Config().LogHeaders {
		requestlog.PopulateResponseHeaders(streamEntry, c.Response().Header())
	}

	c.Response().WriteHeader(http.StatusOK)
	if err := flushStream(c.Response(), wrappedStream); err != nil {
		recordStreamFailure(c, streamEntry, "stream terminated abnormally", err, "model", model, "provider", provider)
		if s.streamDisconnectGrace(workflow) > 0 && clientGone(c.Request().Context(), err) {
			// The provider reports the stream's usage in its last event, so
			// the rest is read for the observers without being relayed. The
			// stream runs under a context that outlives the client by the
			// grace (see outliveClient), which ends the read once it passed.
			_, _ = io.Copy(io.Discard, wrappedStream)
		}
	}
	return nil
}

// clientGone reports whether relaying a stream stopped because its client
// went away, rather than because the client stalled or the provider failed.
func clientGone(ctx context.Context, err error) bool {
	if errors.Is(err, ErrClientStall) || isNetworkReadError(err) || errors.Is(err, streaming.ErrStreamIncomplete) {
		return false
	}
	return ctx.Err() != nil || isClientDisconnect(ctx, err)
}

// handleStreamingDispatchError records request log context for a streaming request
// that failed before any chunks could be flushed. It marks the entry as
// streaming and distinguishes client cancellations from upstream failures so
// the request log reflects the actual cause.
func handleStreamingDispatchError(c *echo.Context, err error) error {
	requestlog.EnrichEntryWithStream(c, true)
	if isClientDisconnectDuringDispatch(c.Request().Context(), err) {
		requestlog.EnrichEntryWithError(c, "client_disconnected", err.Error(), "")
		return nil
	}
	return handleError(c, err)
}

// classifyStreamError names the request log error_type of a failure while writing
// a stream to the client.
func classifyStreamError(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, ErrClientStall):
		return "client_stalled"
	case isNetworkReadError(err):
		// The gateway reads only from the provider while relaying, so the
		// failed connection is the provider's even if the client has since
		// gone away too.
		return "stream_error"
	case errors.Is(err, streaming.ErrStreamIncomplete) && (ctx == nil || ctx.Err() != context.Canceled):
		// The provider stream failed while being read, so a connection reset
		// it wraps is the provider's, not the client's.
		return "stream_error"
	case isClientDisconnect(ctx, err):
		return "client_disconnected"
	}
	return "stream_error"
}

// isNetworkReadError reports a network read that failed.
func isNetworkReadError(err error) bool {
	opErr, ok := errors.AsType[*net.OpError](err)
	return ok && opErr.Op == "read"
}

// recordStreamFailure records a response that broke after it had started, so
// the request log row does not show a clean 200. The classified error lands on
// streamEntry when the stream owns its request log row and on the request's entry
// otherwise, where an error recorded earlier is kept as the real cause. It
// must run before the handler returns: the request log middleware queues the
// request's entry for writing as soon as the handler is done.
func recordStreamFailure(c *echo.Context, streamEntry *requestlog.LogEntry, msg string, err error, attrs ...any) {
	if err == nil {
		// A caller with only a canceled context to report.
		err = c.Request().Context().Err()
	}
	if err == nil {
		return
	}
	errorType := classifyStreamError(c.Request().Context(), err)

	switch {
	case streamEntry != nil:
		streamEntry.ErrorType = errorType
		if streamEntry.Data == nil {
			streamEntry.Data = &requestlog.LogData{}
		}
		streamEntry.Data.ErrorMessage = err.Error()
	case !requestlog.HasRecordedError(c):
		requestlog.EnrichEntryWithError(c, errorType, err.Error(), "")
	}
	logStreamFailure(c, msg, errorType, err, attrs...)
}

// logStreamFailure logs a response that broke after it had started. A client
// that hung up is routine and logged at debug, like a request canceled before
// the response started.
func logStreamFailure(c *echo.Context, msg, errorType string, err error, attrs ...any) {
	req := c.Request()
	level := slog.LevelWarn
	if errorType == "client_disconnected" {
		level = slog.LevelDebug
	}
	attrs = append([]any{"error", err, "error_type", errorType}, attrs...)
	attrs = append(attrs, "path", req.URL.Path, "request_id", requestIDFromContextOrHeader(req))
	slog.Log(req.Context(), level, msg, attrs...)
}

// isClientDisconnect classifies write-phase streaming errors (errors returned
// after the gateway has begun writing the SSE response back to the client). At
// this phase EPIPE / ECONNRESET on the response writer can only come from the
// downstream client connection, so they are treated as client disconnects. The
// nil-err / canceled-context branch supports callers that only have a context
// signal to report.
func isClientDisconnect(ctx context.Context, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	return err == nil && ctx != nil && ctx.Err() == context.Canceled
}

// isClientDisconnectDuringDispatch classifies a streaming dispatch error - one
// that happened before any response bytes were flushed to the client. At this
// phase the only socket in play is the upstream provider connection, so
// EPIPE / ECONNRESET on err belong to the provider and must NOT be swallowed
// as client disconnects. Only a cancellation of the request context proves
// the client is gone. The ctx-only branch still requires err == nil so a
// concrete upstream failure racing with a cancellation surfaces as a real
// upstream error.
func isClientDisconnectDuringDispatch(ctx context.Context, err error) bool {
	if errors.Is(err, context.Canceled) {
		return true
	}
	return err == nil && ctx != nil && ctx.Err() == context.Canceled
}

func qualifyExecutedModel(workflow *core.Workflow, model, providerName string) string {
	return gateway.QualifyExecutedModel(workflow, model, providerName)
}

func markRequestFailoverUsed(c *echo.Context) {
	if c == nil || c.Request() == nil {
		return
	}
	c.SetRequest(c.Request().WithContext(core.WithFailoverUsed(c.Request().Context())))
}

func resolvedModelFromWorkflow(workflow *core.Workflow, fallback string) string {
	return gateway.ResolvedModelFromWorkflow(workflow, fallback)
}

func marshalRequestBody(req any) ([]byte, error) {
	return json.Marshal(req)
}
