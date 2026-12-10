package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	batchstore "github.com/enterpilot/gomodel/internal/batch"
	"github.com/enterpilot/gomodel/internal/batchrewrite"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/usage"
)

// BatchConfig configures native batch orchestration.
type BatchConfig struct {
	Provider                             core.RoutableProvider
	ModelResolver                        ModelResolver
	ModelAuthorizer                      ModelAuthorizer
	InputFileProviderResolver            BatchInputFileProviderResolver
	WorkflowPolicyResolver               WorkflowPolicyResolver
	BatchRequestPreparer                 BatchRequestPreparer
	BatchStore                           batchstore.Store
	CleanupPreparedBatchInputFile        func(context.Context, string, string)
	CleanupStoredBatchRewrittenInputFile func(context.Context, *batchstore.StoredBatch) bool
	UsageLogger                          usage.LoggerInterface
	PricingResolver                      usage.PricingResolver
	BudgetEnforcer                       func(context.Context) error
}

// BatchOrchestrator owns native batch lifecycle behavior independent of HTTP.
type BatchOrchestrator struct {
	provider                             core.RoutableProvider
	modelResolver                        ModelResolver
	modelAuthorizer                      ModelAuthorizer
	inputFileProviderResolver            BatchInputFileProviderResolver
	workflowPolicyResolver               WorkflowPolicyResolver
	batchRequestPreparer                 BatchRequestPreparer
	batchStore                           batchstore.Store
	cleanupPreparedBatchInputFile        func(context.Context, string, string)
	cleanupStoredBatchRewrittenInputFile func(context.Context, *batchstore.StoredBatch) bool
	usageLogger                          usage.LoggerInterface
	pricingResolver                      usage.PricingResolver
	budgetEnforcer                       func(context.Context) error
	usageClaimTimeout                    time.Duration
	usageCompleteTimeout                 time.Duration
	usageHandoffs                        batchUsageHandoffs
}

// batchUsageClaimTimeout is how old a usage claim must be before another
// results fetch takes it over. Writing a batch's entries hands them to the
// logger's buffer and takes milliseconds, so a claim this old belongs to a
// process that stopped. batchUsageClaimPoll is the first wait of a fetch
// that finds the claim held; the wait doubles up to a second.
// batchUsageCompleteTimeout is how long a fetch waits for the store to mark
// the usage as logged before it returns the results without the marker.
const (
	batchUsageClaimTimeout    = 30 * time.Second
	batchUsageClaimPoll       = 10 * time.Millisecond
	batchUsageCompleteTimeout = 5 * time.Second
)

// NewBatchOrchestrator creates a native batch orchestrator.
func NewBatchOrchestrator(cfg BatchConfig) *BatchOrchestrator {
	return &BatchOrchestrator{
		provider:                             cfg.Provider,
		modelResolver:                        cfg.ModelResolver,
		modelAuthorizer:                      cfg.ModelAuthorizer,
		inputFileProviderResolver:            cfg.InputFileProviderResolver,
		workflowPolicyResolver:               cfg.WorkflowPolicyResolver,
		batchRequestPreparer:                 cfg.BatchRequestPreparer,
		batchStore:                           cfg.BatchStore,
		cleanupPreparedBatchInputFile:        cfg.CleanupPreparedBatchInputFile,
		cleanupStoredBatchRewrittenInputFile: cfg.CleanupStoredBatchRewrittenInputFile,
		usageLogger:                          cfg.UsageLogger,
		pricingResolver:                      cfg.PricingResolver,
		budgetEnforcer:                       cfg.BudgetEnforcer,
		usageClaimTimeout:                    batchUsageClaimTimeout,
		usageCompleteTimeout:                 batchUsageCompleteTimeout,
	}
}

// BatchMeta carries transport-derived metadata into native batch use cases.
type BatchMeta struct {
	RequestID string
	Endpoint  core.EndpointDescriptor
	Workflow  *core.Workflow
}

// BatchCreateResult is the result of creating a native batch.
type BatchCreateResult struct {
	Batch        *core.BatchResponse
	Workflow     *core.Workflow
	ProviderType string
}

// BatchResult is the result of a single batch lifecycle operation.
type BatchResult struct {
	Batch        *core.BatchResponse
	ProviderType string
}

// BatchListParams contains native batch list pagination options.
type BatchListParams struct {
	Limit int
	After string
}

// BatchResultsResult is the result of retrieving batch output items.
type BatchResultsResult struct {
	Response     *core.BatchResultsResponse
	ProviderType string
}

// Create creates a native provider batch and persists the gateway batch mapping.
func (o *BatchOrchestrator) Create(ctx context.Context, req *core.BatchRequest, meta BatchMeta) (*BatchCreateResult, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("batch request is required", nil)
	}
	// The ID whose ownership is checked is the ID the provider is given.
	req.InputFileID = strings.TrimSpace(req.InputFileID)
	ctx = contextWithRequestID(ctx, meta.RequestID)
	batchPreparation := &core.BatchPreparationMetadata{}
	ctx = core.WithBatchPreparationMetadata(ctx, batchPreparation)

	nativeRouter, ok := o.provider.(core.NativeBatchRoutableProvider)
	if !ok {
		return nil, core.NewInvalidRequestError("batch routing is not supported by the current provider router", nil)
	}

	selection, err := DetermineBatchExecutionSelectionWithAuthorizerAndInputFileResolver(ctx, o.provider, o.modelResolver, o.modelAuthorizer, o.inputFileProviderResolver, req)
	if err != nil {
		return nil, err
	}
	providerType := selection.ProviderType
	workflow, err := o.workflowForBatch(ctx, meta, selection)
	if err != nil {
		return nil, err
	}
	ctx = core.WithWorkflow(ctx, workflow)
	if o.budgetEnforcer != nil {
		if err := o.budgetEnforcer(ctx); err != nil {
			return nil, err
		}
	}

	forward := req
	var preparedHints map[string]string
	if o.batchRequestPreparer != nil {
		prepared, err := o.batchRequestPreparer.PrepareBatchRequest(ctx, providerType, req)
		if err != nil {
			return nil, err
		}
		if prepared != nil {
			if prepared.Request != nil {
				forward = prepared.Request
			}
			batchrewrite.RecordResult(ctx, prepared)
			preparedHints = prepared.RequestEndpointHints
		}
	}

	var (
		upstream     *core.BatchResponse
		hints        map[string]string
		providerName string
	)
	switch router := o.provider.(type) {
	case core.NativeBatchInstanceRoutableProvider:
		upstream, hints, providerName, err = router.CreateBatchOnInstance(ctx, providerType, forward)
	case core.NativeBatchHintRoutableProvider:
		upstream, hints, err = router.CreateBatchWithHints(ctx, providerType, forward)
	default:
		upstream, err = nativeRouter.CreateBatch(ctx, providerType, forward)
	}
	if providerName == "" {
		providerName = batchProviderName(o.provider, providerType)
	}
	if err != nil {
		o.rollbackPreparedBatch(ctx, providerType, batchPreparation, "")
		return nil, err
	}
	if upstream == nil {
		o.rollbackPreparedBatch(ctx, providerType, batchPreparation, "")
		return nil, core.NewProviderError(providerType, http.StatusBadGateway, "provider returned empty batch response", nil)
	}

	providerBatchID := upstream.ProviderBatchID
	if providerBatchID == "" {
		providerBatchID = upstream.ID
	}
	if providerBatchID == "" {
		o.rollbackPreparedBatch(ctx, providerType, batchPreparation, "")
		return nil, core.NewProviderError(providerType, http.StatusBadGateway, "provider response missing batch id", nil)
	}

	resp := *upstream
	resp.Provider = providerType
	resp.ProviderBatchID = providerBatchID
	resp.ID = "batch_" + uuid.NewString()
	resp.Object = "batch"
	resp.InputFileID = FirstNonEmpty(req.InputFileID, batchPreparation.OriginalInputFileID, resp.InputFileID)
	if resp.Endpoint == "" {
		resp.Endpoint = core.NormalizeOperationPath(req.Endpoint)
	}
	if resp.CompletionWindow == "" {
		resp.CompletionWindow = req.CompletionWindow
	}
	if resp.CompletionWindow == "" {
		resp.CompletionWindow = "24h"
	}
	if resp.Metadata == nil {
		resp.Metadata = map[string]string{}
	}
	resp.Metadata["provider"] = providerType
	resp.Metadata["provider_batch_id"] = providerBatchID
	resp.Metadata = SanitizePublicBatchMetadata(resp.Metadata)

	if o.batchStore != nil {
		mergedHints := batchrewrite.MergeEndpointHints(preparedHints, hints)
		stored := &batchstore.StoredBatch{
			Batch:                     &resp,
			RequestEndpointByCustomID: mergedHints,
			OriginalInputFileID:       batchPreparation.OriginalInputFileID,
			RewrittenInputFileID:      batchPreparation.RewrittenInputFileID,
			RequestID:                 strings.TrimSpace(meta.RequestID),
			ProviderName:              providerName,
			UserPath:                  core.UserPathFromContext(ctx),
			SessionID:                 core.SessionIDFromContext(ctx),
			AuthKeyID:                 core.GetAuthKeyID(ctx),
			WorkflowVersionID:         workflowVersionID(workflow),
			UsageEnabled:              new(workflow == nil || workflow.UsageEnabled()),
		}
		if err := o.batchStore.Create(ctx, stored); err != nil {
			o.rollbackPreparedBatch(ctx, providerType, batchPreparation, providerBatchID)
			return nil, core.NewProviderError("batch_store", http.StatusInternalServerError, "failed to persist batch", err)
		}
		if hintedRouter, ok := o.provider.(core.NativeBatchHintRoutableProvider); ok && len(mergedHints) > 0 {
			hintedRouter.ClearBatchResultHints(providerType, providerBatchID)
		}
	}

	return &BatchCreateResult{Batch: &resp, Workflow: workflow, ProviderType: providerType}, nil
}

// batchProviderName is the fallback for a router that does not name the
// instance it submitted to: the first registered instance of the type, which
// is the one type-routed calls pick. It is empty when the router cannot say.
func batchProviderName(provider core.Provider, providerType string) string {
	resolver, ok := provider.(core.ProviderTypeNameResolver)
	if !ok {
		return ""
	}
	return strings.TrimSpace(resolver.GetProviderNameForType(providerType))
}

func (o *BatchOrchestrator) workflowForBatch(ctx context.Context, meta BatchMeta, selection BatchExecutionSelection) (*core.Workflow, error) {
	workflow := cloneWorkflow(meta.Workflow)
	if workflow == nil {
		workflow = &core.Workflow{
			RequestID:    strings.TrimSpace(meta.RequestID),
			Endpoint:     meta.Endpoint,
			Capabilities: core.CapabilitiesForEndpoint(meta.Endpoint),
		}
	}
	workflow.Mode = core.ExecutionModeNativeBatch
	workflow.ProviderType = strings.TrimSpace(selection.ProviderType)

	if o.workflowPolicyResolver != nil {
		selector := core.NewWorkflowSelector(selection.Selector.Provider, selection.Selector.Model, core.UserPathFromContext(ctx))
		if err := ApplyWorkflowPolicy(ctx, workflow, o.workflowPolicyResolver, selector); err != nil {
			return nil, err
		}
	}
	return workflow, nil
}

func cloneWorkflow(workflow *core.Workflow) *core.Workflow {
	if workflow == nil {
		return nil
	}
	cloned := *workflow
	return &cloned
}

func (o *BatchOrchestrator) rollbackPreparedBatch(ctx context.Context, providerType string, batchPreparation *core.BatchPreparationMetadata, providerBatchID string) {
	if batchPreparation != nil && o.cleanupPreparedBatchInputFile != nil {
		o.cleanupPreparedBatchInputFile(ctx, providerType, batchPreparation.RewrittenInputFileID)
	}
	o.clearUpstreamBatchResultHints(providerType, providerBatchID)
	o.cancelUpstreamBatch(ctx, providerType, providerBatchID)
}

func (o *BatchOrchestrator) clearUpstreamBatchResultHints(providerType, batchID string) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return
	}
	if hintedRouter, ok := o.provider.(core.NativeBatchHintRoutableProvider); ok {
		hintedRouter.ClearBatchResultHints(providerType, batchID)
	}
}

func (o *BatchOrchestrator) cancelUpstreamBatch(ctx context.Context, providerType, batchID string) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return
	}
	nativeRouter, ok := o.provider.(core.NativeBatchRoutableProvider)
	if !ok {
		return
	}
	if _, err := nativeRouter.CancelBatch(ctx, providerType, batchID); err != nil {
		slog.Warn(
			"failed to cancel upstream batch during rollback",
			"provider", providerType,
			"provider_batch_id", batchID,
			"error", err,
		)
	}
}

// Get refreshes and returns a stored batch.
func (o *BatchOrchestrator) Get(ctx context.Context, id string) (*BatchResult, error) {
	stored, err := o.requireStoredBatch(ctx, id)
	if err != nil {
		return nil, err
	}

	nativeRouter, ok := o.provider.(core.NativeBatchRoutableProvider)
	if !ok || stored.Batch.Provider == "" || stored.Batch.ProviderBatchID == "" {
		return &BatchResult{Batch: stored.Batch, ProviderType: stored.Batch.Provider}, nil
	}

	latest, err := nativeRouter.GetBatch(ctx, stored.Batch.Provider, stored.Batch.ProviderBatchID)
	if err != nil {
		return nil, err
	}
	updated := false
	if latest != nil {
		MergeStoredBatchFromUpstream(stored, latest)
		updated = true
	}
	if IsTerminalBatchStatus(stored.Batch.Status) && o.cleanupStoredBatchRewrittenInputFile != nil && o.cleanupStoredBatchRewrittenInputFile(ctx, stored) {
		updated = true
	}
	if updated && o.batchStore != nil {
		if err := o.batchStore.Update(ctx, stored); err != nil && !errors.Is(err, batchstore.ErrNotFound) {
			return nil, core.NewProviderError("batch_store", http.StatusInternalServerError, "failed to persist refreshed batch", err)
		}
	}

	return &BatchResult{Batch: stored.Batch, ProviderType: stored.Batch.Provider}, nil
}

// List returns gateway-tracked batches.
func (o *BatchOrchestrator) List(ctx context.Context, params BatchListParams) (*core.BatchListResponse, error) {
	if o.batchStore == nil {
		return nil, core.NewProviderError("batch_store", http.StatusInternalServerError, "batch store is unavailable", nil)
	}

	limit := params.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	after := strings.TrimSpace(params.After)

	// Scoped callers see only their subtree; the store filters so paging
	// stays exact and never exposes a foreign cursor.
	scope := core.AccessScopeFromContext(ctx)
	scopeFilter := ""
	if !scope.Global() {
		scopeFilter = scope.UserPath
	}
	items, err := o.batchStore.List(ctx, limit+1, after, scopeFilter)
	if err != nil {
		if errors.Is(err, batchstore.ErrNotFound) {
			return nil, core.NewNotFoundError("after cursor batch not found: " + after)
		}
		return nil, core.NewProviderError("batch_store", http.StatusInternalServerError, "failed to list batches", err)
	}

	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}

	data := make([]core.BatchResponse, 0, len(items))
	for _, item := range items {
		if item == nil || item.Batch == nil {
			continue
		}
		data = append(data, *item.Batch)
	}

	resp := &core.BatchListResponse{
		Object:  "list",
		Data:    data,
		HasMore: hasMore,
	}
	if len(data) > 0 {
		resp.FirstID = data[0].ID
		resp.LastID = data[len(data)-1].ID
	}
	return resp, nil
}

// Cancel cancels an upstream native batch and persists refreshed state.
func (o *BatchOrchestrator) Cancel(ctx context.Context, id string) (*BatchResult, error) {
	stored, err := o.requireStoredBatch(ctx, id)
	if err != nil {
		return nil, err
	}

	nativeRouter, ok := o.provider.(core.NativeBatchRoutableProvider)
	if !ok || stored.Batch.Provider == "" || stored.Batch.ProviderBatchID == "" {
		return nil, core.NewInvalidRequestError("native batch cancellation is not available", nil)
	}

	latest, err := nativeRouter.CancelBatch(ctx, stored.Batch.Provider, stored.Batch.ProviderBatchID)
	if err != nil {
		return nil, err
	}
	if latest != nil {
		MergeStoredBatchFromUpstream(stored, latest)
	}
	if IsTerminalBatchStatus(stored.Batch.Status) && o.cleanupStoredBatchRewrittenInputFile != nil {
		o.cleanupStoredBatchRewrittenInputFile(ctx, stored)
	}

	if err := o.batchStore.Update(ctx, stored); err != nil {
		if errors.Is(err, batchstore.ErrNotFound) {
			return nil, core.NewNotFoundError("batch not found: " + id)
		}
		return nil, core.NewProviderError("batch_store", http.StatusInternalServerError, "failed to cancel batch", err)
	}

	return &BatchResult{Batch: stored.Batch, ProviderType: stored.Batch.Provider}, nil
}

// Delete removes an ended batch from the upstream provider (when its batch API
// supports deletion) and from the gateway store. Batches still processing must
// be canceled first, matching the Anthropic Message Batches contract.
func (o *BatchOrchestrator) Delete(ctx context.Context, id string) (*BatchResult, error) {
	stored, err := o.requireStoredBatch(ctx, id)
	if err != nil {
		return nil, err
	}

	// Refresh from upstream first so a batch that ended since the last poll is
	// deletable without an interim Get call.
	nativeRouter, hasUpstream := o.provider.(core.NativeBatchRoutableProvider)
	if hasUpstream && stored.Batch.Provider != "" && stored.Batch.ProviderBatchID != "" {
		if latest, err := nativeRouter.GetBatch(ctx, stored.Batch.Provider, stored.Batch.ProviderBatchID); err == nil && latest != nil {
			MergeStoredBatchFromUpstream(stored, latest)
		}
	}
	if !IsTerminalBatchStatus(stored.Batch.Status) {
		return nil, core.NewInvalidRequestError(
			"batch is still processing (status: "+stored.Batch.Status+"); cancel it or wait for it to end before deleting", nil)
	}

	if deleteRouter, ok := o.provider.(core.NativeBatchDeleteRoutableProvider); ok &&
		stored.Batch.Provider != "" && stored.Batch.ProviderBatchID != "" {
		if err := deleteRouter.DeleteBatch(ctx, stored.Batch.Provider, stored.Batch.ProviderBatchID); err != nil &&
			!errors.Is(err, core.ErrNativeBatchDeleteUnsupported) {
			return nil, err
		}
	}

	if o.cleanupStoredBatchRewrittenInputFile != nil {
		o.cleanupStoredBatchRewrittenInputFile(ctx, stored)
	}
	if err := o.batchStore.Delete(ctx, id); err != nil {
		if errors.Is(err, batchstore.ErrNotFound) {
			return nil, core.NewNotFoundError("batch not found: " + id)
		}
		return nil, core.NewProviderError("batch_store", http.StatusInternalServerError, "failed to delete batch", err)
	}

	return &BatchResult{Batch: stored.Batch, ProviderType: stored.Batch.Provider}, nil
}

// Results returns native batch output items and persists result/usage refreshes.
func (o *BatchOrchestrator) Results(ctx context.Context, id, fallbackRequestID string) (*BatchResultsResult, error) {
	stored, err := o.requireStoredBatch(ctx, id)
	if err != nil {
		return nil, err
	}

	nativeRouter, ok := o.provider.(core.NativeBatchRoutableProvider)
	if !ok || stored.Batch.Provider == "" || stored.Batch.ProviderBatchID == "" {
		return &BatchResultsResult{
			Response: &core.BatchResultsResponse{
				Object:  "list",
				BatchID: stored.Batch.ID,
				Data:    stored.Batch.Results,
			},
			ProviderType: stored.Batch.Provider,
		}, nil
	}

	var upstream *core.BatchResultsResponse
	if hintedRouter, ok := nativeRouter.(core.NativeBatchHintRoutableProvider); ok && len(stored.RequestEndpointByCustomID) > 0 {
		upstream, err = hintedRouter.GetBatchResultsWithHints(ctx, stored.Batch.Provider, stored.Batch.ProviderBatchID, stored.RequestEndpointByCustomID)
	} else {
		upstream, err = nativeRouter.GetBatchResults(ctx, stored.Batch.Provider, stored.Batch.ProviderBatchID)
	}
	if err != nil {
		if pending, latest := IsNativeBatchResultsPending(ctx, nativeRouter, stored.Batch.Provider, stored.Batch.ProviderBatchID, err); pending {
			if latest != nil {
				MergeStoredBatchFromUpstream(stored, latest)
				if updateErr := o.batchStore.Update(ctx, stored); updateErr != nil && !errors.Is(updateErr, batchstore.ErrNotFound) {
					slog.Warn(
						"failed to update batch store after refreshing pending results",
						"batch_id", stored.Batch.ID,
						"provider", stored.Batch.Provider,
						"provider_batch_id", stored.Batch.ProviderBatchID,
						"error", updateErr,
					)
				}
			}
			status := strings.TrimSpace(stored.Batch.Status)
			if status == "" {
				status = "in_progress"
			}
			return nil, core.NewInvalidRequestErrorWithStatus(
				http.StatusConflict,
				fmt.Sprintf("batch results are not ready yet (status: %s)", status),
				err,
			)
		}
		return nil, err
	}
	if upstream == nil {
		return nil, core.NewProviderError(stored.Batch.Provider, http.StatusBadGateway, "provider returned empty batch results response", nil)
	}

	result := *upstream
	result.BatchID = stored.Batch.ID
	usageLogged := logBatchUsage(stored, &result, fallbackRequestID, o.usageLogger, o.pricingResolver, o.batchUsageClaim(ctx, stored.Batch))
	if len(result.Data) > 0 {
		stored.Batch.Results = result.Data
	}
	cleanedRewrittenInput := false
	if IsTerminalBatchStatus(stored.Batch.Status) && o.cleanupStoredBatchRewrittenInputFile != nil {
		cleanedRewrittenInput = o.cleanupStoredBatchRewrittenInputFile(ctx, stored)
	}
	if len(result.Data) > 0 || usageLogged || cleanedRewrittenInput {
		if updateErr := o.batchStore.Update(ctx, stored); updateErr != nil {
			slog.Warn(
				"failed to update batch store after receiving batch results",
				"batch_id", stored.Batch.ID,
				"provider", stored.Batch.Provider,
				"provider_batch_id", stored.Batch.ProviderBatchID,
				"error", updateErr,
			)
		}
	}

	return &BatchResultsResult{Response: &result, ProviderType: stored.Batch.Provider}, nil
}

// batchUsageClaim makes the fetches of one batch's results write its usage
// entries once, without losing them when the writer stops halfway.
//
// A fetch claims the batch in the store, hands every entry to the usage
// logger, and only then marks the usage as logged. A fetch that finds a
// claim held waits for it: it returns once the usage is logged, or takes the
// claim over when it is batchUsageClaimTimeout old, which means its holder
// stopped, and writes every entry itself. So a fetch returns results only
// after the batch's usage was handed to a logger.
//
// Usage storage drops the entries a takeover repeats, because their IDs are
// derived from the batch; the token and cost metrics would count them again.
// Entries are repeated only when they were written without their marker
// being saved: a holder that stops or stalls past the timeout mid-write, or
// a store that fails while claiming or marking. In the last case the entries
// are written unguarded, since losing billable usage is worse than counting
// it twice in a metric.
//
// A process that repeats a batch it wrote in full itself marks the entries
// as repeated (see batchUsageHandoffs), and the metrics skip them. A repeat
// by another process, or of a write that stopped partway, is counted again:
// that is the price of never skipping an entry.
func (o *BatchOrchestrator) batchUsageClaim(ctx context.Context, batch *core.BatchResponse) *batchUsageClaim {
	warn := func(msg string, err error) {
		slog.Warn(msg, "batch_id", batch.ID, "provider", batch.Provider, "error", err)
	}
	return &batchUsageClaim{
		take: func() bool {
			wait := batchUsageClaimPoll
			for {
				claim, err := o.batchStore.ClaimUsage(ctx, batch.ID, time.Now().UTC(), o.usageClaimTimeout)
				switch {
				case err != nil && ctx.Err() != nil:
					// Nobody receives these results; a later fetch logs them.
					return false
				case err != nil:
					warn("failed to claim batch usage; writing it unguarded", err)
					return true
				case claim != batchstore.UsagePending:
					return claim == batchstore.UsageClaimed
				}
				select {
				case <-ctx.Done():
					return false
				case <-time.After(wait):
					wait = min(2*wait, time.Second)
				}
			}
		},
		repeated: func() bool { return o.usageHandoffs.has(batch.ID) },
		done: func(loggedAt time.Time) {
			// The caller may be gone by now; the entries are written all the
			// same, so the marker is saved without the request's cancellation.
			// It gets a bound of its own instead: a store that does not answer
			// must not hold back results whose usage is already with the logger.
			markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.usageCompleteTimeout)
			defer cancel()
			err := o.batchStore.CompleteUsage(markCtx, batch.ID, loggedAt)
			if err != nil {
				warn("failed to mark batch usage as logged; a later results fetch may write it again", err)
			}
			o.usageHandoffs.set(batch.ID, err != nil)
		},
	}
}

func (o *BatchOrchestrator) requireStoredBatch(ctx context.Context, id string) (*batchstore.StoredBatch, error) {
	if o.batchStore == nil {
		return nil, core.NewProviderError("batch_store", http.StatusInternalServerError, "batch store is unavailable", nil)
	}

	stored, err := o.batchStore.Get(ctx, id)
	if err != nil {
		if errors.Is(err, batchstore.ErrNotFound) {
			return nil, core.NewNotFoundError("batch not found: " + id)
		}
		return nil, core.NewProviderError("batch_store", http.StatusInternalServerError, "failed to load batch", err)
	}
	if stored == nil || stored.Batch == nil {
		return nil, core.NewProviderError("batch_store", http.StatusInternalServerError, "stored batch payload missing", nil)
	}
	// Another tenant's batch is indistinguishable from a missing one.
	if !core.AccessScopeFromContext(ctx).Allows(stored.UserPath) {
		return nil, core.NewNotFoundError("batch not found: " + id)
	}
	return stored, nil
}

func workflowVersionID(workflow *core.Workflow) string {
	if workflow == nil {
		return ""
	}
	return workflow.WorkflowVersionID()
}
