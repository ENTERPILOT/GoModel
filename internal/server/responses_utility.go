package server

import (
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/plugins"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

// CountResponseInputTokens handles POST /v1/responses/input_tokens through the
// shared Responses preparation and failover pipeline so model authorization,
// default models, conversation and previous_response_id scoping, prompt
// guardrails, overrides, ceilings, and request rate limits apply uniformly.
// Like /v1/audio/voices, token counting is an unbilled upstream call: rate
// limits apply, spend budgets and usage rows do not.
func (s *translatedInferenceService) CountResponseInputTokens(c *echo.Context) error {
	req, workflow, err := s.prepareResponsesUtilityRequest(c)
	if err != nil {
		return handleError(c, err)
	}

	failovers := len(s.inference().FailoverSelectors(workflow))
	s.observeLiveProviderAttempts(c, failovers)
	adm, err := enforceAdmission(c, s.rateLimiter, nil, rateLimitRouteFromWorkflow(workflow).withFailovers(failovers))
	if err != nil {
		return handleError(c, err)
	}
	defer adm.release()

	ctx := adm.dispatchContext(c.Request().Context())
	result, err := s.inference().ExecuteResponseInputTokens(ctx, workflow, req)
	enrichRequestLogEntryWithProviderAttempts(c)
	if err != nil {
		return handleError(c, err)
	}
	s.enrichResponsesUtilityOutcome(c, workflow, req.Model, result.Meta)

	applyPluginResponseHeaders(c)
	return c.JSON(http.StatusOK, result.Response)
}

// CompactResponse handles POST /v1/responses/compact. Compaction is a billed
// model call, so it shares full Responses preparation (model access, history
// ownership, prompt guardrails, virtual-model overrides, and user-path
// ceilings), rate-limit and budget admission, failover across eligible native
// targets, multi-instance provider routing, usage and cost accounting, and
// slowdown.
func (s *translatedInferenceService) CompactResponse(c *echo.Context) error {
	req, workflow, err := s.prepareResponsesUtilityRequest(c)
	if err != nil {
		return handleError(c, err)
	}

	failovers := len(s.inference().FailoverSelectors(workflow))
	s.observeLiveProviderAttempts(c, failovers)
	adm, err := enforceAdmission(c, s.rateLimiter, s.budgetChecker, rateLimitRouteFromWorkflow(workflow).withFailovers(failovers))
	if err != nil {
		return handleError(c, err)
	}
	defer adm.release()

	requestID := requestIDFromContextOrHeader(c.Request())
	ctx := adm.dispatchContext(c.Request().Context())
	result, err := s.inference().ExecuteCompactResponse(ctx, workflow, req, requestID, "/v1/responses/compact")
	enrichRequestLogEntryWithProviderAttempts(c)
	if err != nil {
		return handleError(c, err)
	}
	s.enrichResponsesUtilityOutcome(c, workflow, req.Model, result.Meta)

	applyPluginResponseHeaders(c)
	return c.JSON(http.StatusOK, result.Response)
}

func (s *translatedInferenceService) prepareResponsesUtilityRequest(c *echo.Context) (*core.ResponsesRequest, *core.Workflow, error) {
	req, err := canonicalJSONRequestFromSemantics[*core.ResponsesRequest](c, core.DecodeResponsesRequest)
	if err != nil {
		return nil, nil, invalidRequestBodyError(c, err)
	}
	if req == nil {
		return nil, nil, core.NewInvalidRequestError("responses request body is required", nil)
	}

	c.SetRequest(c.Request().WithContext(gateway.WithAttemptRecorder(c.Request().Context())))
	ctx, preparedReq, workflow, err := prepareResponsesRequest(s, promptEditCaptureContext(c, s.logger), req, translatedRequestMeta(c))
	s.recordPrepareOutcome(c, ctx, workflow, req, preparedReq, err)
	if err != nil {
		if short := shortCircuitOf(err); short != nil {
			return nil, nil, plugins.BlockError(short.Decision, http.StatusBadRequest)
		}
		return nil, nil, err
	}
	applyPluginRequestHeaders(c)
	return preparedReq, workflow, nil
}

func (s *translatedInferenceService) enrichResponsesUtilityOutcome(c *echo.Context, workflow *core.Workflow, fallbackModel string, meta gateway.ExecutionMeta) {
	if meta.UsedFailover {
		markRequestFailoverUsed(c)
		requestlog.EnrichEntryWithFailover(c, meta.FailoverModel)
	}
	executedModel := strings.TrimSpace(meta.ExecutedModel)
	if executedModel == "" {
		executedModel = resolvedModelFromWorkflow(workflow, fallbackModel)
	}
	requestlog.EnrichEntry(c, executedModel, meta.ProviderType)
	requestlog.EnrichEntryWithResolvedRoute(
		c,
		qualifyExecutedModel(workflow, executedModel, meta.ProviderName),
		meta.ProviderType,
		meta.ProviderName,
	)
}
