package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/usage"
)

// ExecuteChatCompletion executes a non-streaming chat request and records usage on success.
func (o *InferenceOrchestrator) ExecuteChatCompletion(ctx context.Context, workflow *core.Workflow, req *core.ChatRequest, requestID, endpoint string) (*ChatCompletionResult, error) {
	if err := o.validateProviderAndRequest(req != nil, "chat request is required"); err != nil {
		return nil, err
	}
	return executeResultWithSlowdown(ctx, workflow, func() (*ChatCompletionResult, error) {
		return executeTranslatedResult(o, ctx, workflow, req, requestID, endpoint, chatExecutionSpec)
	})
}

// DispatchChatCompletion executes a non-streaming chat request without usage side effects.
func (o *InferenceOrchestrator) DispatchChatCompletion(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.ChatRequest,
) (*core.ChatResponse, ExecutionMeta, error) {
	if err := o.validateProviderAndRequest(req != nil, "chat request is required"); err != nil {
		return nil, ExecutionMeta{}, err
	}
	return dispatchTranslatedWithSlowdown(ctx, workflow, func() (*core.ChatResponse, ExecutionMeta, error) {
		return o.executeChatCompletion(ctx, workflow, req)
	})
}

// StreamChatCompletion opens a chat SSE stream. Stream usage is recorded by the caller's stream observer.
func (o *InferenceOrchestrator) StreamChatCompletion(ctx context.Context, workflow *core.Workflow, req *core.ChatRequest) (*StreamResult, error) {
	if err := o.validateProviderAndRequest(req != nil, "chat request is required"); err != nil {
		return nil, err
	}
	started := time.Now()
	streamReq, providerType, providerName, usageModel := o.ResolveChatRoute(workflow, req)
	ctx, generation := core.StartGenerationTrace(ctx)
	stream, meta, err := o.streamChatCompletion(ctx, workflow, streamReq, providerType, providerName, usageModel)
	if err != nil {
		generation.Finish(core.GenerationOutcome{Request: req})
		return nil, err
	}
	return &StreamResult{
		Stream:           stream,
		slowdownFactor:   workflowSlowdown(workflow),
		inferenceStarted: started,
		Meta:             meta,
		generation:       newChatGenerationObserver(generation, req),
	}, nil
}

// ExecuteResponses executes a non-streaming Responses API request and records usage on success.
func (o *InferenceOrchestrator) ExecuteResponses(ctx context.Context, workflow *core.Workflow, req *core.ResponsesRequest, requestID, endpoint string) (*ResponsesResult, error) {
	if err := o.validateProviderAndRequest(req != nil, "responses request is required"); err != nil {
		return nil, err
	}
	return executeResultWithSlowdown(ctx, workflow, func() (*ResponsesResult, error) {
		return executeTranslatedResult(o, ctx, workflow, req, requestID, endpoint, responsesExecutionSpec)
	})
}

// ExecuteResponseInputTokens executes POST /v1/responses/input_tokens with
// per-attempt overrides, ceilings, and failover across native-utility targets.
func (o *InferenceOrchestrator) ExecuteResponseInputTokens(ctx context.Context, workflow *core.Workflow, req *core.ResponsesRequest) (*ResponseInputTokensResult, error) {
	if err := o.validateProviderAndRequest(req != nil, "responses request is required"); err != nil {
		return nil, err
	}
	resp, meta, err := o.executeResponseInputTokens(ctx, workflow, req)
	if err != nil {
		return nil, err
	}
	return &ResponseInputTokensResult{Response: resp, Meta: meta}, nil
}

// ExecuteCompactResponse executes POST /v1/responses/compact with per-attempt
// overrides, ceilings, failover, usage metering, and slowdown.
func (o *InferenceOrchestrator) ExecuteCompactResponse(ctx context.Context, workflow *core.Workflow, req *core.ResponsesRequest, requestID, endpoint string) (*ResponseCompactResult, error) {
	if err := o.validateProviderAndRequest(req != nil, "responses request is required"); err != nil {
		return nil, err
	}
	return executeResultWithSlowdown(ctx, workflow, func() (*ResponseCompactResult, error) {
		return executeTranslatedResult(o, ctx, workflow, req, requestID, endpoint, compactResponseExecutionSpec)
	})
}

// DispatchResponses executes a non-streaming Responses request without usage side effects.
func (o *InferenceOrchestrator) DispatchResponses(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.ResponsesRequest,
) (*core.ResponsesResponse, ExecutionMeta, error) {
	if err := o.validateProviderAndRequest(req != nil, "responses request is required"); err != nil {
		return nil, ExecutionMeta{}, err
	}
	return dispatchTranslatedWithSlowdown(ctx, workflow, func() (*core.ResponsesResponse, ExecutionMeta, error) {
		return o.executeResponses(ctx, workflow, req)
	})
}

// StreamResponses opens a Responses API SSE stream. Stream usage is recorded by the caller's stream observer.
func (o *InferenceOrchestrator) StreamResponses(ctx context.Context, workflow *core.Workflow, req *core.ResponsesRequest) (*StreamResult, error) {
	if err := o.validateProviderAndRequest(req != nil, "responses request is required"); err != nil {
		return nil, err
	}
	started := time.Now()
	providerType, providerName, usageModel := o.routeMetadata(workflow, req.Model)
	if (workflow == nil || workflow.UsageEnabled()) && o.ShouldEnforceReturningUsageData() {
		ctx = core.WithEnforceReturningUsageData(ctx, true)
	}
	ctx, generation := core.StartGenerationTrace(ctx)
	stream, meta, err := o.streamResponses(ctx, workflow, req, providerType, providerName, usageModel)
	if err != nil {
		generation.Finish(core.GenerationOutcome{Request: req})
		return nil, err
	}
	return &StreamResult{
		Stream:           stream,
		slowdownFactor:   workflowSlowdown(workflow),
		inferenceStarted: started,
		Meta:             meta,
		generation:       newResponsesGenerationObserver(generation, req),
	}, nil
}

// ExecuteEmbeddings executes an embeddings request and records usage on success.
func (o *InferenceOrchestrator) ExecuteEmbeddings(ctx context.Context, workflow *core.Workflow, req *core.EmbeddingRequest, requestID, endpoint string) (*EmbeddingResult, error) {
	if err := o.validateProviderAndRequest(req != nil, "embeddings request is required"); err != nil {
		return nil, err
	}
	started := time.Now()
	resp, meta, err := o.executeEmbeddings(ctx, workflow, req)
	if err != nil {
		return nil, err
	}
	meta.Model = resp.Model
	pricingModel := usagePricingModel(workflow, req.Model, meta.FailoverModel, meta.Model)
	executedModel := strings.TrimSpace(meta.ExecutedModel)
	if executedModel == "" {
		executedModel = ResolvedModelFromWorkflow(workflow, req.Model)
	}
	o.logUsageWithExecutedModel(ctx, workflow, pricingModel, executedModel, meta.ProviderType, meta.ProviderName, func(pricing *core.ModelPricing) *usage.UsageEntry {
		return usage.ExtractFromEmbeddingResponse(resp, requestID, meta.ProviderType, endpoint, pricing)
	})
	if err := waitForInferenceSlowdown(ctx, workflow, time.Since(started)); err != nil {
		return nil, err
	}
	return &EmbeddingResult{
		Response: resp,
		Meta:     meta,
	}, nil
}

// DispatchEmbeddings executes an embeddings request without usage side effects.
func (o *InferenceOrchestrator) DispatchEmbeddings(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.EmbeddingRequest,
) (*core.EmbeddingResponse, string, string, error) {
	if err := o.validateProviderAndRequest(req != nil, "embeddings request is required"); err != nil {
		return nil, "", "", err
	}
	started := time.Now()
	resp, meta, err := o.executeEmbeddings(ctx, workflow, req)
	if err != nil {
		return nil, "", "", err
	}
	if err := waitForInferenceSlowdown(ctx, workflow, time.Since(started)); err != nil {
		return nil, "", "", err
	}
	return resp, meta.ProviderType, meta.ProviderName, nil
}

// ResolveChatRoute returns the provider route and the request to send for chat streams.
func (o *InferenceOrchestrator) ResolveChatRoute(workflow *core.Workflow, req *core.ChatRequest) (*core.ChatRequest, string, string, string) {
	providerType, providerName, usageModel := o.routeMetadata(workflow, "")
	if req != nil {
		usageModel = ResolvedModelFromWorkflow(workflow, req.Model)
	}
	if req == nil || !req.Stream || (workflow != nil && !workflow.UsageEnabled()) || !o.ShouldEnforceReturningUsageData() {
		return req, providerType, providerName, usageModel
	}

	streamReq := CloneChatRequestForStreamUsage(req)
	if streamReq.StreamOptions == nil {
		streamReq.StreamOptions = &core.StreamOptions{}
	}
	streamReq.StreamOptions.IncludeUsage = true
	return streamReq, providerType, providerName, usageModel
}

func (o *InferenceOrchestrator) routeMetadata(workflow *core.Workflow, failoverModel string) (string, string, string) {
	providerType := ProviderTypeFromWorkflow(workflow)
	providerName := ProviderNameFromWorkflow(workflow)
	model := ResolvedModelFromWorkflow(workflow, failoverModel)
	return providerType, providerName, model
}

func (o *InferenceOrchestrator) executeChatCompletion(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.ChatRequest,
) (*core.ChatResponse, ExecutionMeta, error) {
	if err := o.validateProviderAndRequest(req != nil, "chat request is required"); err != nil {
		return nil, ExecutionMeta{}, err
	}
	call := withRequestOverrides(o, workflow, chatRequestSelectorOf, ChatRequestWithOverrides, rebuildChatAttempt, o.chatCompletionProviderCall)
	return executeTranslatedProviderRequest(o, ctx, workflow, req, req.Model, req.Provider, CloneChatRequestForSelector, call, chatResponseProvider)
}

func (o *InferenceOrchestrator) streamChatCompletion(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.ChatRequest,
	providerType, providerName, usageModel string,
) (io.ReadCloser, ExecutionMeta, error) {
	if err := o.validateProviderAndRequest(req != nil, "chat request is required"); err != nil {
		return nil, ExecutionMeta{}, err
	}
	call := withRequestOverrides(o, workflow, chatRequestSelectorOf, ChatRequestWithOverrides, rebuildChatAttempt, o.streamChatCompletionProviderCall)
	return streamTranslatedProviderRequest(o, ctx, workflow, req, req.Model, req.Provider, providerType, providerName, usageModel, CloneChatRequestForSelector, call)
}

func (o *InferenceOrchestrator) executeResponses(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.ResponsesRequest,
) (*core.ResponsesResponse, ExecutionMeta, error) {
	if err := o.validateProviderAndRequest(req != nil, "responses request is required"); err != nil {
		return nil, ExecutionMeta{}, err
	}
	call := withRequestOverrides(o, workflow, responsesRequestSelectorOf, ResponsesRequestWithOverrides, rebuildResponsesAttempt, patchedResponsesCall(o, workflow, o.responsesProviderCall))
	return executeTranslatedProviderRequest(o, ctx, workflow, req, req.Model, req.Provider, CloneResponsesRequestForSelector, call, responsesResponseProvider)
}

// patchedResponsesCall runs the Responses attempt patcher, when configured,
// in front of call. The attempt's provider type comes from the request's own
// selector, which the primary carries after resolution and a failover clone
// carries from its target, falling back to the workflow's provider type.
func patchedResponsesCall[T any](o *InferenceOrchestrator, workflow *core.Workflow, call func(context.Context, *core.ResponsesRequest, string) (T, error)) func(context.Context, *core.ResponsesRequest, string) (T, error) {
	if o.responsesAttemptPatcher == nil {
		return call
	}
	return func(ctx context.Context, req *core.ResponsesRequest, providerName string) (T, error) {
		providerType := o.ProviderTypeForSelector(core.ModelSelector{Model: req.Model, Provider: req.Provider}, ProviderTypeFromWorkflow(workflow))
		patched, err := o.responsesAttemptPatcher.PatchResponsesAttempt(ctx, req, providerType)
		if err != nil {
			var zero T
			return zero, err
		}
		return call(ctx, patched, providerName)
	}
}

func (o *InferenceOrchestrator) streamResponses(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.ResponsesRequest,
	providerType, providerName, usageModel string,
) (io.ReadCloser, ExecutionMeta, error) {
	if err := o.validateProviderAndRequest(req != nil, "responses request is required"); err != nil {
		return nil, ExecutionMeta{}, err
	}
	call := withRequestOverrides(o, workflow, responsesRequestSelectorOf, ResponsesRequestWithOverrides, rebuildResponsesAttempt, patchedResponsesCall(o, workflow, o.streamResponsesProviderCall))
	return streamTranslatedProviderRequest(o, ctx, workflow, req, req.Model, req.Provider, providerType, providerName, usageModel, CloneResponsesRequestForSelector, call)
}

type translatedExecutionSpec[Req any, Resp any, Result any] struct {
	execute func(*InferenceOrchestrator, context.Context, *core.Workflow, Req) (Resp, ExecutionMeta, error)
	model   func(Resp) string
	request func(Req) string
	usage   func(Resp, string, string, string, string, *core.ModelPricing) *usage.UsageEntry
	build   func(Resp, ExecutionMeta) Result
}

var chatExecutionSpec = translatedExecutionSpec[*core.ChatRequest, *core.ChatResponse, *ChatCompletionResult]{
	execute: (*InferenceOrchestrator).executeChatCompletion,
	model:   chatResponseModel,
	request: chatRequestModel,
	usage: func(resp *core.ChatResponse, _, requestID, providerType, endpoint string, pricing *core.ModelPricing) *usage.UsageEntry {
		return usage.ExtractFromChatResponse(resp, requestID, providerType, endpoint, pricing)
	},
	build: func(resp *core.ChatResponse, meta ExecutionMeta) *ChatCompletionResult {
		return &ChatCompletionResult{Response: resp, Meta: meta}
	},
}

var responsesExecutionSpec = translatedExecutionSpec[*core.ResponsesRequest, *core.ResponsesResponse, *ResponsesResult]{
	execute: (*InferenceOrchestrator).executeResponses,
	model:   responsesResponseModel,
	request: responsesRequestModel,
	usage: func(resp *core.ResponsesResponse, _, requestID, providerType, endpoint string, pricing *core.ModelPricing) *usage.UsageEntry {
		return usage.ExtractFromResponsesResponse(resp, requestID, providerType, endpoint, pricing)
	},
	build: func(resp *core.ResponsesResponse, meta ExecutionMeta) *ResponsesResult {
		return &ResponsesResult{Response: resp, Meta: meta}
	},
}

var compactResponseExecutionSpec = translatedExecutionSpec[*core.ResponsesRequest, *core.ResponseCompactResponse, *ResponseCompactResult]{
	execute: (*InferenceOrchestrator).executeCompactResponse,
	model:   func(*core.ResponseCompactResponse) string { return "" },
	request: responsesRequestModel,
	usage: func(resp *core.ResponseCompactResponse, executedModel, requestID, providerType, endpoint string, pricing *core.ModelPricing) *usage.UsageEntry {
		return usage.ExtractFromResponseCompactResponse(resp, executedModel, requestID, providerType, endpoint, pricing)
	},
	build: func(resp *core.ResponseCompactResponse, meta ExecutionMeta) *ResponseCompactResult {
		return &ResponseCompactResult{Response: resp, Meta: meta}
	},
}

func executeTranslatedResult[Req any, Resp any, Result any](
	o *InferenceOrchestrator,
	ctx context.Context,
	workflow *core.Workflow,
	req Req,
	requestID, endpoint string,
	spec translatedExecutionSpec[Req, Resp, Result],
) (Result, error) {
	ctx, generation := core.StartGenerationTrace(ctx)
	resp, meta, err := executeWithUsage(o, ctx, workflow,
		func() (Resp, ExecutionMeta, error) {
			return spec.execute(o, ctx, workflow, req)
		},
		requestModel(req, spec.request),
		spec.model,
		func(resp Resp, executedModel, providerType string, pricing *core.ModelPricing) *usage.UsageEntry {
			return spec.usage(resp, executedModel, requestID, providerType, endpoint, pricing)
		},
	)
	outcome := core.GenerationOutcome{Request: req}
	if err == nil {
		outcome.Response = resp
	}
	generation.Finish(outcome)
	if err != nil {
		var zero Result
		return zero, err
	}
	return spec.build(resp, meta), nil
}

func executeWithUsage[Resp any](
	o *InferenceOrchestrator,
	ctx context.Context,
	workflow *core.Workflow,
	execute func() (Resp, ExecutionMeta, error),
	requestedModel string,
	modelFromResponse func(Resp) string,
	entry func(Resp, string, string, *core.ModelPricing) *usage.UsageEntry,
) (Resp, ExecutionMeta, error) {
	resp, meta, err := execute()
	if err != nil {
		var zero Resp
		return zero, ExecutionMeta{}, err
	}
	meta.Model = modelFromResponse(resp)
	pricingModel := usagePricingModel(workflow, requestedModel, meta.FailoverModel, meta.Model)
	executedModel := strings.TrimSpace(meta.ExecutedModel)
	if executedModel == "" {
		executedModel = ResolvedModelFromWorkflow(workflow, requestedModel)
	}
	o.logUsageWithExecutedModel(ctx, workflow, pricingModel, executedModel, meta.ProviderType, meta.ProviderName, func(pricing *core.ModelPricing) *usage.UsageEntry {
		return entry(resp, executedModel, meta.ProviderType, pricing)
	})
	return resp, meta, nil
}

func requestModel[Req any](req Req, model func(Req) string) string {
	if model == nil {
		return ""
	}
	return strings.TrimSpace(model(req))
}

func usagePricingModel(workflow *core.Workflow, requestedModel, failoverModel, responseModel string) string {
	requestedModel = strings.TrimSpace(requestedModel)
	failoverModel = strings.TrimSpace(failoverModel)
	if failoverModel != "" {
		return failoverModel
	}
	if model := ResolvedModelFromWorkflow(workflow, requestedModel); model != "" {
		return model
	}
	return strings.TrimSpace(responseModel)
}

func executeTranslatedProviderRequest[Req any, Resp any](
	o *InferenceOrchestrator,
	ctx context.Context,
	workflow *core.Workflow,
	req Req,
	model, provider string,
	cloneForSelector func(Req, core.ModelSelector) Req,
	call func(context.Context, Req, string) (Resp, error),
	responseProvider func(Resp) string,
) (Resp, ExecutionMeta, error) {
	resp, meta, err := executeTranslatedWithFailover(ctx, o, workflow, req, model, provider, cloneForSelector,
		func(ctx context.Context, req Req, providerName string) (Resp, string, error) {
			resp, err := call(ctx, req, providerName)
			if err != nil {
				var zero Resp
				return zero, "", err
			}
			return resp, responseProvider(resp), nil
		},
	)
	if err != nil {
		return resp, meta, err
	}
	// The provider type drives routing and request log filters, so it is what the
	// attempt reported above; the client-facing field names the configured
	// instance that served the request, as errors and breaker messages do.
	return nameProviderInstance(resp, meta.ProviderName), meta, nil
}

// nameProviderInstance rewrites the response's public provider field to the
// configured provider instance name. The router stamps the provider type; an
// instance name is more precise whenever two instances share a type, and it
// matches how the gateway names providers everywhere else. A request served
// without a configured name keeps the type.
func nameProviderInstance[Resp any](resp Resp, providerName string) Resp {
	providerName = strings.TrimSpace(providerName)
	if providerName == "" {
		return resp
	}
	switch typed := any(resp).(type) {
	case *core.ChatResponse:
		if typed != nil {
			typed.Provider = providerName
		}
	case *core.ResponsesResponse:
		if typed != nil {
			typed.Provider = providerName
		}
	case *core.ResponseCompactResponse:
		if typed != nil {
			typed.Provider = providerName
		}
	case *core.EmbeddingResponse:
		if typed != nil {
			typed.Provider = providerName
		}
	}
	return resp
}

func streamTranslatedProviderRequest[Req any](
	o *InferenceOrchestrator,
	ctx context.Context,
	workflow *core.Workflow,
	req Req,
	model, provider string,
	providerType, providerName, usageModel string,
	cloneForSelector func(Req, core.ModelSelector) Req,
	call func(context.Context, Req, string) (io.ReadCloser, error),
) (io.ReadCloser, ExecutionMeta, error) {
	started := time.Now()
	var stream io.ReadCloser
	// See executeTranslatedWithFailover: a rate-saturated primary route skips
	// the provider call and enters the failover sweep with its stored 429.
	err := core.PrimaryRouteSaturated(ctx)
	if err == nil {
		stream, err = call(ctx, req, providerName)
		if err == nil && stream != nil {
			recordProviderAttempt(ctx, providerAttemptFromResult(AttemptKindPrimary, providerType, providerName, currentSelectorForWorkflow(workflow, model, provider), started, nil))
			return stream, ExecutionMeta{ProviderType: providerType, ProviderName: providerName, Model: usageModel}, nil
		}
		if err == nil {
			err = emptyProviderStreamError(providerName)
		}
	}
	recordProviderAttempt(ctx, providerAttemptFromResult(AttemptKindPrimary, providerType, providerName, currentSelectorForWorkflow(workflow, model, provider), started, err))

	return tryFailoverStream(ctx, o, workflow, model, provider, err,
		func(selector core.ModelSelector, targetProviderType, targetProviderName string) (io.ReadCloser, string, string, error) {
			// See executeTranslatedWithFailover: no idempotency key on failover.
			failoverCtx := core.WithIdempotencyKey(ctx, "")
			failoverCtx = core.WithCrossProviderFailover(failoverCtx, isCrossProviderFailover(providerName, providerType, targetProviderName, targetProviderType))
			stream, err := call(failoverCtx, cloneForSelector(req, selector), targetProviderName)
			if err != nil {
				return nil, "", "", err
			}
			if stream == nil {
				return nil, "", "", emptyProviderStreamError(targetProviderName)
			}
			return stream, targetProviderType, selector.Model, nil
		},
	)
}

func (o *InferenceOrchestrator) validateProviderAndRequest(requestPresent bool, requiredMessage string) *core.GatewayError {
	if o == nil || o.provider == nil {
		return core.NewInvalidRequestError("provider is not configured", nil)
	}
	if !requestPresent {
		return core.NewInvalidRequestError(requiredMessage, nil)
	}
	return nil
}

// The provider name of the attempt — not the provider type the response body
// carries — names these gateway-raised errors, so an operator running two
// instances of one type can tell which instance answered (see
// ResolvedProviderName).
func (o *InferenceOrchestrator) chatCompletionProviderCall(ctx context.Context, req *core.ChatRequest, providerName string) (*core.ChatResponse, error) {
	ctx = o.withAttemptRetryRules(ctx, core.ModelSelector{Provider: req.Provider, Model: req.Model})
	resp, err := o.provider.ChatCompletion(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, emptyProviderResponseError(providerName)
	}
	if len(resp.Choices) == 0 {
		return nil, core.NewNoChoicesProviderError(providerName)
	}
	return resp, nil
}

func (o *InferenceOrchestrator) responsesProviderCall(ctx context.Context, req *core.ResponsesRequest, providerName string) (*core.ResponsesResponse, error) {
	ctx = o.withAttemptRetryRules(ctx, core.ModelSelector{Provider: req.Provider, Model: req.Model})
	resp, err := o.provider.Responses(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, emptyProviderResponseError(providerName)
	}
	return resp, nil
}

func (o *InferenceOrchestrator) streamChatCompletionProviderCall(ctx context.Context, req *core.ChatRequest, _ string) (io.ReadCloser, error) {
	return o.provider.StreamChatCompletion(o.withAttemptRetryRules(ctx, core.ModelSelector{Provider: req.Provider, Model: req.Model}), req)
}

func (o *InferenceOrchestrator) streamResponsesProviderCall(ctx context.Context, req *core.ResponsesRequest, _ string) (io.ReadCloser, error) {
	return o.provider.StreamResponses(o.withAttemptRetryRules(ctx, core.ModelSelector{Provider: req.Provider, Model: req.Model}), req)
}

func emptyProviderResponseError(provider string) *core.GatewayError {
	return core.NewEmptyProviderResponseError(provider)
}

func emptyProviderStreamError(provider string) *core.GatewayError {
	return core.NewProviderError(provider, http.StatusBadGateway, "provider returned empty stream", nil)
}

func chatResponseModel(resp *core.ChatResponse) string {
	if resp == nil {
		return ""
	}
	return resp.Model
}

func chatRequestModel(req *core.ChatRequest) string {
	if req == nil {
		return ""
	}
	return req.Model
}

func chatResponseProvider(resp *core.ChatResponse) string {
	if resp == nil {
		return ""
	}
	return resp.Provider
}

func embeddingResponseProvider(resp *core.EmbeddingResponse) string {
	if resp == nil {
		return ""
	}
	return resp.Provider
}

func responsesResponseModel(resp *core.ResponsesResponse) string {
	if resp == nil {
		return ""
	}
	return resp.Model
}

func responsesRequestModel(req *core.ResponsesRequest) string {
	if req == nil {
		return ""
	}
	return req.Model
}

func responsesResponseProvider(resp *core.ResponsesResponse) string {
	if resp == nil {
		return ""
	}
	return resp.Provider
}

func (o *InferenceOrchestrator) executeEmbeddings(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.EmbeddingRequest,
) (*core.EmbeddingResponse, ExecutionMeta, error) {
	if err := o.validateProviderAndRequest(req != nil, "embeddings request is required"); err != nil {
		return nil, ExecutionMeta{}, err
	}
	return executeTranslatedProviderRequest(o, ctx, workflow, req, req.Model, req.Provider,
		CloneEmbeddingRequestForSelector, o.embeddingsProviderCall, embeddingResponseProvider)
}

func (o *InferenceOrchestrator) embeddingsProviderCall(ctx context.Context, req *core.EmbeddingRequest, providerName string) (*core.EmbeddingResponse, error) {
	ctx = o.withAttemptRetryRules(ctx, core.ModelSelector{Provider: req.Provider, Model: req.Model})
	resp, err := o.provider.Embeddings(ctx, req)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, emptyProviderResponseError(providerName)
	}
	return resp, nil
}

func (o *InferenceOrchestrator) executeResponseInputTokens(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.ResponsesRequest,
) (*core.ResponseInputTokensResponse, ExecutionMeta, error) {
	return executeResponsesUtility(o, ctx, workflow, req, "response input token counting", false,
		core.NativeResponseUtilityRoutableProvider.CountResponseInputTokens,
		func(resp *core.ResponseInputTokensResponse) {
			if resp.Object == "" {
				resp.Object = "response.input_tokens"
			}
		},
	)
}

func (o *InferenceOrchestrator) executeCompactResponse(
	ctx context.Context,
	workflow *core.Workflow,
	req *core.ResponsesRequest,
) (*core.ResponseCompactResponse, ExecutionMeta, error) {
	return executeResponsesUtility(o, ctx, workflow, req, "response compaction", true,
		core.NativeResponseUtilityRoutableProvider.CompactResponse,
		func(resp *core.ResponseCompactResponse) {
			if resp.Object == "" {
				resp.Object = "response.compaction"
			}
		},
	)
}

func executeResponsesUtility[Resp any](
	o *InferenceOrchestrator,
	ctx context.Context,
	workflow *core.Workflow,
	req *core.ResponsesRequest,
	opName string,
	checkBudget bool,
	invoke func(core.NativeResponseUtilityRoutableProvider, context.Context, string, *core.ResponsesRequest) (*Resp, error),
	normalize func(*Resp),
) (*Resp, ExecutionMeta, error) {
	primaryType := ProviderTypeFromWorkflow(workflow)
	if primaryType == "" {
		return nil, ExecutionMeta{}, core.NewProviderError("response_router", http.StatusBadGateway, "unable to resolve provider for response utility operation", nil)
	}
	router, ok := o.provider.(core.NativeResponseUtilityRoutableProvider)
	if !ok {
		return nil, ExecutionMeta{}, unsupportedResponseUtilityOperation(opName + " is not supported by the current provider router")
	}

	type utilityReply struct {
		resp         *Resp
		providerType string
	}
	call := withRequestOverrides(o, workflow, responsesRequestSelectorOf, ResponsesRequestWithOverrides, rebuildResponsesAttempt,
		patchedResponsesCall(o, workflow, func(ctx context.Context, req *core.ResponsesRequest, providerName string) (utilityReply, error) {
			providerType := o.ProviderTypeForSelector(core.ModelSelector{Model: req.Model, Provider: req.Provider}, primaryType)
			route := FirstNonEmpty(providerName, providerType)
			if strings.TrimSpace(providerName) == "" {
				ctx = core.WithProviderTypeSelector(ctx)
			}
			ctx = o.withWorkflowRetryRules(ctx, workflow, responsesRequestSelectorOf(req))
			resp, err := invoke(router, ctx, route, req)
			if err != nil {
				if isUnsupportedNativeResponseUtilityError(err) {
					return utilityReply{}, unsupportedResponseUtilityOperation(opName + " is not supported by this provider")
				}
				return utilityReply{}, err
			}
			if resp == nil {
				return utilityReply{}, emptyProviderResponseError(route)
			}
			normalize(resp)
			return utilityReply{resp: resp, providerType: providerType}, nil
		}),
	)

	primaryName := ProviderNameFromWorkflow(workflow)
	eligible := o.nativeResponseUtilityEligible()
	reply, meta, err := executeWithFailover(ctx, o, workflow, req.Model, req.Provider, checkBudget,
		func() (utilityReply, string, string, error) {
			started := time.Now()
			qualified := currentSelectorForWorkflow(workflow, req.Model, req.Provider)
			if saturated := core.PrimaryRouteSaturated(ctx); saturated != nil {
				recordProviderAttempt(ctx, providerAttemptFromResult(AttemptKindPrimary, primaryType, primaryName, qualified, started, saturated))
				return utilityReply{}, "", "", saturated
			}
			reply, err := call(ctx, req, primaryName)
			attemptType := FirstNonEmpty(reply.providerType, primaryType)
			recordProviderAttempt(ctx, providerAttemptFromResult(AttemptKindPrimary, attemptType, primaryName, qualified, started, err))
			if err != nil {
				return utilityReply{}, "", "", err
			}
			return reply, attemptType, primaryName, nil
		},
		eligible,
		func(selector core.ModelSelector, providerType, providerName string) (utilityReply, string, error) {
			failoverCtx := core.WithIdempotencyKey(ctx, "")
			failoverCtx = core.WithCrossProviderFailover(failoverCtx, isCrossProviderFailover(primaryName, primaryType, providerName, providerType))
			reply, err := call(failoverCtx, CloneResponsesRequestForSelector(req, selector), providerName)
			if err != nil {
				return utilityReply{}, "", err
			}
			return reply, FirstNonEmpty(reply.providerType, providerType), nil
		},
	)
	if err != nil {
		return nil, meta, err
	}
	return nameProviderInstance(reply.resp, FirstNonEmpty(meta.ProviderName, meta.ProviderType)), meta, nil
}

func (o *InferenceOrchestrator) nativeResponseUtilityEligible() func(core.ModelSelector, string) bool {
	lister, ok := o.provider.(core.NativeResponseUtilityProviderTypeLister)
	if !ok {
		return nil
	}
	supported := lister.NativeResponseUtilityProviderTypes()
	return func(_ core.ModelSelector, providerType string) bool {
		return slices.Contains(supported, strings.TrimSpace(providerType))
	}
}

func unsupportedResponseUtilityOperation(message string) *core.GatewayError {
	return core.NewInvalidRequestErrorWithStatus(http.StatusNotImplemented, message, nil).WithCode("unsupported_response_operation")
}

func isUnsupportedNativeResponseUtilityError(err error) bool {
	gatewayErr, ok := errors.AsType[*core.GatewayError](err)
	if !ok {
		return false
	}
	if gatewayErr.HTTPStatusCode() != http.StatusBadRequest && gatewayErr.HTTPStatusCode() != http.StatusNotImplemented {
		return false
	}
	return gatewayErr.Code != nil && strings.TrimSpace(*gatewayErr.Code) == "unsupported_response_operation"
}
