package server

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/responsecache"
	"github.com/enterpilot/gomodel/internal/usage"
)

// InternalChatCompletionExecutorConfig configures the transport-free translated
// chat execution path used by gateway-owned workflows such as guardrails.
type InternalChatCompletionExecutorConfig struct {
	ModelResolver          RequestModelResolver
	ModelAuthorizer        RequestModelAuthorizer
	WorkflowPolicyResolver RequestWorkflowPolicyResolver
	FailoverResolver       RequestFailoverResolver
	FailoverPolicy         *gateway.FailoverPolicy
	RequestLogger          requestlog.LoggerInterface
	UsageLogger            usage.LoggerInterface
	PricingResolver        usage.PricingResolver
	ResponseCache          *responsecache.ResponseCacheMiddleware
	// RateLimiter and BudgetChecker, when set, admit every call before it
	// dispatches and gate failover targets. Leave them unset for callers
	// admitted with their request, such as guardrails.
	RateLimiter   RateLimiter
	BudgetChecker BudgetChecker
}

const chatCompletionsPath = "/v1/chat/completions"

// InternalChatCompletionExecutor executes internal translated chat requests
// without synthesizing an HTTP request or Echo context.
type InternalChatCompletionExecutor struct {
	provider               core.RoutableProvider
	modelResolver          RequestModelResolver
	workflowPolicyResolver RequestWorkflowPolicyResolver
	logger                 requestlog.LoggerInterface
	orchestrator           *gateway.InferenceOrchestrator
	modelAuthorizer        RequestModelAuthorizer
	responseCache          *responsecache.ResponseCacheMiddleware
	rateLimiter            RateLimiter
	budgetChecker          BudgetChecker
}

// NewInternalChatCompletionExecutor creates a transport-free translated chat
// executor that reuses workflow resolution, failover, usage, and request logging.
func NewInternalChatCompletionExecutor(provider core.RoutableProvider, cfg InternalChatCompletionExecutorConfig) *InternalChatCompletionExecutor {
	inference := gateway.InferenceConfig{
		Provider:                 provider,
		ModelResolver:            cfg.ModelResolver,
		ModelAuthorizer:          cfg.ModelAuthorizer,
		WorkflowPolicyResolver:   cfg.WorkflowPolicyResolver,
		FailoverResolver:         cfg.FailoverResolver,
		FailoverPolicy:           cfg.FailoverPolicy,
		UsageLogger:              cfg.UsageLogger,
		PricingResolver:          cfg.PricingResolver,
		TranslatedRequestPatcher: nil,
	}
	if cfg.RateLimiter != nil {
		inference.RouteGate = cfg.RateLimiter
	}
	if gate, ok := cfg.BudgetChecker.(gateway.BudgetGate); ok {
		inference.BudgetGate = gate
	}
	return &InternalChatCompletionExecutor{
		provider:               provider,
		modelResolver:          cfg.ModelResolver,
		modelAuthorizer:        cfg.ModelAuthorizer,
		workflowPolicyResolver: cfg.WorkflowPolicyResolver,
		logger:                 cfg.RequestLogger,
		responseCache:          cfg.ResponseCache,
		rateLimiter:            cfg.RateLimiter,
		budgetChecker:          cfg.BudgetChecker,
		orchestrator:           gateway.NewInferenceOrchestrator(inference),
	}
}

// ChatCompletion executes one internal translated chat request.
func (e *InternalChatCompletionExecutor) ChatCompletion(ctx context.Context, req *core.ChatRequest) (resp *core.ChatResponse, err error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("chat request is required", nil)
	}
	if req.Stream {
		return nil, core.NewInvalidRequestError("internal translated chat executor does not support streaming requests", nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if core.GetRequestOrigin(ctx) != core.RequestOriginPlugin {
		ctx = core.WithRequestOrigin(ctx, core.RequestOriginGuardrail)
	}
	ctx = gateway.WithAttemptRecorder(ctx)

	requestID := strings.TrimSpace(core.GetRequestID(ctx))
	requested := core.NewRequestedModelSelector(req.Model, req.Provider)
	start := time.Now()
	entry := newInternalRequestLogEntry(e.logger, ctx, requestID, requested, chatCompletionsPath)
	var workflow *core.Workflow
	var cacheType string
	var meta gateway.ExecutionMeta
	defer func() {
		finishInternalRequestLogEntry(e.logger, ctx, entry, internalExchange{
			path: chatCompletionsPath, start: start, workflow: workflow, request: req, response: resp,
			model: chatResponseModel(resp), err: err, cacheType: cacheType, meta: meta,
		})
	}()

	resolution, err := resolveRequestModelWithAuthorizer(ctx, e.provider, e.modelResolver, e.modelAuthorizer, requested)
	if err != nil {
		return nil, err
	}
	workflow, err = translatedWorkflow(
		ctx,
		requestID,
		core.DescribeEndpoint(http.MethodPost, chatCompletionsPath),
		resolution,
		e.workflowPolicyResolver,
	)
	if err != nil {
		return nil, err
	}
	ctx, release, err := admitInternal(ctx, e.rateLimiter, e.budgetChecker, workflow, len(e.orchestrator.FailoverSelectors(workflow)))
	if err != nil {
		return nil, err
	}
	defer release()

	ctx = e.orchestrator.WithRequestCeilings(e.orchestrator.WithCacheRequestContext(ctx, workflow), workflow)
	execReq := gateway.CloneChatRequestForSelector(req, resolution.ResolvedSelector)
	resp, meta, cacheType, err = e.executeChatCompletion(ctx, workflow, execReq)
	if err != nil {
		return nil, err
	}
	if meta.UsedFailover && meta.ExecutedModel != "" {
		workflow = executedNativeWorkflow(workflow, core.ModelSelector{
			Provider: meta.ProviderName,
			Model:    meta.ExecutedModel,
		}, meta)
	}

	if cacheType == "" {
		e.orchestrator.LogUsage(ctx, workflow, resp.Model, meta.ProviderType, meta.ProviderName, func(pricing *core.ModelPricing) *usage.UsageEntry {
			return usage.ExtractFromChatResponse(resp, requestID, meta.ProviderType, chatCompletionsPath, pricing)
		})
	}
	return resp, nil
}

// executeChatCompletion dispatches through the response cache when one is
// configured. The returned cache type is empty for a provider round trip.
func (e *InternalChatCompletionExecutor) executeChatCompletion(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.ChatRequest,
) (*core.ChatResponse, gateway.ExecutionMeta, string, error) {
	if e.responseCache == nil || (workflow != nil && !workflow.CacheEnabled()) {
		return e.dispatchChatCompletionNoCache(ctx, workflow, req)
	}

	body, err := json.Marshal(req)
	if err != nil {
		slog.Warn("json.Marshal(req) failed; bypassing cache", "err", err)
		return e.dispatchChatCompletionNoCache(ctx, workflow, req)
	}

	var (
		resp *core.ChatResponse
		meta gateway.ExecutionMeta
	)
	result, err := e.responseCache.HandleInternalRequest(ctx, http.MethodPost, chatCompletionsPath, body, func(callCtx context.Context) (*responsecache.InternalResponse, error) {
		var execErr error
		resp, meta, execErr = e.orchestrator.DispatchChatCompletion(callCtx, workflow, req)
		if execErr != nil {
			return nil, execErr
		}
		respBody, marshalErr := json.Marshal(resp)
		if marshalErr != nil {
			return nil, marshalErr
		}
		return &responsecache.InternalResponse{
			StatusCode:   http.StatusOK,
			ContentType:  "application/json",
			Body:         respBody,
			FailoverUsed: meta.UsedFailover,
		}, nil
	})
	if err != nil {
		return nil, gateway.ExecutionMeta{}, "", err
	}
	if result != nil && result.CacheType != "" {
		var cached core.ChatResponse
		if err := json.Unmarshal(result.Body, &cached); err != nil {
			return nil, gateway.ExecutionMeta{}, "", err
		}
		cachedMeta := gateway.ExecutionMeta{}
		if workflow != nil {
			cachedMeta.ProviderType = workflow.ProviderType
			cachedMeta.ProviderName = gateway.ProviderNameFromWorkflow(workflow)
		}
		return &cached, cachedMeta, result.CacheType, nil
	}
	return resp, meta, "", nil
}

func (e *InternalChatCompletionExecutor) dispatchChatCompletionNoCache(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.ChatRequest,
) (*core.ChatResponse, gateway.ExecutionMeta, string, error) {
	resp, meta, err := e.orchestrator.DispatchChatCompletion(ctx, workflow, req)
	return resp, meta, "", err
}

func chatResponseModel(resp *core.ChatResponse) string {
	if resp == nil {
		return ""
	}
	return resp.Model
}
