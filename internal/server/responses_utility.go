package server

import (
	"cmp"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/plugins"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/usage"
)

type preparedResponsesUtility struct {
	req           *core.ResponsesRequest
	workflow      *core.Workflow
	providerType  string
	providerName  string
	providerRoute string
	resolvedModel string
}

// CountResponseInputTokens handles POST /v1/responses/input_tokens through the
// shared Responses preparation pipeline so model authorization, default models,
// conversation and previous_response_id scoping, prompt guardrails, overrides,
// ceilings, and request rate limits apply uniformly. Like /v1/audio/voices,
// token counting is an unbilled upstream call: rate limits apply, spend budgets
// and usage rows do not.
func (s *translatedInferenceService) CountResponseInputTokens(c *echo.Context) error {
	prepared, err := s.prepareResponsesUtilityRequest(c)
	if err != nil {
		return handleError(c, err)
	}

	release, err := enforceRateLimit(c, s.rateLimiter, rateLimitRouteFromWorkflow(prepared.workflow))
	if err != nil {
		return handleError(c, err)
	}
	defer release()

	router, ok := s.provider.(core.NativeResponseUtilityRoutableProvider)
	if !ok {
		return handleError(c, unsupportedResponseOperation("response input token counting is not supported by the current provider router"))
	}
	resp, err := router.CountResponseInputTokens(c.Request().Context(), prepared.providerRoute, prepared.req)
	if err != nil {
		if isUnsupportedNativeResponseError(err) {
			return handleError(c, unsupportedResponseOperation("response input token counting is not supported by this provider"))
		}
		return handleError(c, err)
	}
	if resp == nil {
		return handleError(c, core.NewEmptyProviderResponseError(prepared.providerRoute))
	}
	if resp.Object == "" {
		resp.Object = "response.input_tokens"
	}
	applyPluginResponseHeaders(c)
	return c.JSON(http.StatusOK, resp)
}

// CompactResponse handles POST /v1/responses/compact. Compaction is a billed
// model call, so it shares full Responses preparation (model access, history
// ownership, prompt guardrails, virtual-model overrides, and user-path
// ceilings), rate-limit and budget admission, multi-instance provider routing,
// usage and cost accounting, and slowdown.
func (s *translatedInferenceService) CompactResponse(c *echo.Context) error {
	prepared, err := s.prepareResponsesUtilityRequest(c)
	if err != nil {
		return handleError(c, err)
	}

	adm, err := enforceAdmission(c, s.rateLimiter, s.budgetChecker, rateLimitRouteFromWorkflow(prepared.workflow))
	if err != nil {
		return handleError(c, err)
	}
	defer adm.release()

	router, ok := s.provider.(core.NativeResponseUtilityRoutableProvider)
	if !ok {
		return handleError(c, unsupportedResponseOperation("response compaction is not supported by the current provider router"))
	}

	ctx, generation := core.StartGenerationTrace(c.Request().Context())
	started := time.Now()
	resp, err := router.CompactResponse(ctx, prepared.providerRoute, prepared.req)
	inferenceTime := time.Since(started)
	outcome := core.GenerationOutcome{Request: prepared.req}
	if err == nil {
		outcome.Response = resp
	}
	generation.Finish(outcome)
	if err != nil {
		if isUnsupportedNativeResponseError(err) {
			return handleError(c, unsupportedResponseOperation("response compaction is not supported by this provider"))
		}
		return handleError(c, err)
	}
	if resp == nil {
		return handleError(c, core.NewEmptyProviderResponseError(prepared.providerRoute))
	}
	if resp.Object == "" {
		resp.Object = "response.compaction"
	}
	resp.Provider = prepared.providerRoute

	requestID := requestIDFromContextOrHeader(c.Request())
	s.inference().LogUsage(
		ctx,
		prepared.workflow,
		prepared.resolvedModel,
		prepared.providerType,
		prepared.providerName,
		func(pricing *core.ModelPricing) *usage.UsageEntry {
			return usage.ExtractFromResponseCompactResponse(resp, prepared.resolvedModel, requestID, prepared.providerType, "/v1/responses/compact", pricing)
		},
	)
	if err := waitForModelSlowdownFactor(ctx, workflowSlowdownFactor(prepared.workflow), inferenceTime); err != nil {
		return handleError(c, err)
	}

	applyPluginResponseHeaders(c)
	return c.JSON(http.StatusOK, resp)
}

func (s *translatedInferenceService) prepareResponsesUtilityRequest(c *echo.Context) (preparedResponsesUtility, error) {
	req, err := canonicalJSONRequestFromSemantics[*core.ResponsesRequest](c, core.DecodeResponsesRequest)
	if err != nil {
		return preparedResponsesUtility{}, invalidRequestBodyError(c, err)
	}
	if req == nil {
		return preparedResponsesUtility{}, core.NewInvalidRequestError("responses request body is required", nil)
	}

	ctx, preparedReq, workflow, err := prepareResponsesRequest(s, promptEditCaptureContext(c, s.logger), req, translatedRequestMeta(c))
	s.recordPrepareOutcome(c, ctx, workflow, req, preparedReq, err)
	if err != nil {
		if short := shortCircuitOf(err); short != nil {
			return preparedResponsesUtility{}, plugins.BlockError(short.Decision, http.StatusBadRequest)
		}
		return preparedResponsesUtility{}, err
	}
	applyPluginRequestHeaders(c)

	providerType := ""
	if workflow != nil {
		providerType = strings.TrimSpace(workflow.ProviderType)
	}
	if providerType == "" {
		return preparedResponsesUtility{}, core.NewProviderError("response_router", http.StatusBadGateway, "unable to resolve provider for response utility operation", nil)
	}
	providerName := gateway.ProviderNameFromWorkflow(workflow)
	providerRoute := cmp.Or(providerName, providerType)
	resolvedModel := resolvedModelFromWorkflow(workflow, preparedReq.Model)

	requestlog.EnrichEntry(c, resolvedModel, providerType)
	requestlog.EnrichEntryWithResolvedRoute(
		c,
		qualifyExecutedModel(workflow, resolvedModel, providerName),
		providerType,
		providerName,
	)

	return preparedResponsesUtility{
		req:           preparedReq,
		workflow:      workflow,
		providerType:  providerType,
		providerName:  providerName,
		providerRoute: providerRoute,
		resolvedModel: resolvedModel,
	}, nil
}
