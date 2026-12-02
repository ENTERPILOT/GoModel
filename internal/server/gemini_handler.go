package server

import (
	"io"
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/geminiapi"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

// GeminiListModels handles GET /v1beta/models and GET /v1beta/models/.
func (h *Handler) GeminiListModels(c *echo.Context) error {
	if ok, err := applyUserPathHeaderToContext(c); !ok {
		return err
	}
	resp, err := h.visibleModels(c)
	if err != nil {
		return handleError(c, err)
	}
	var models []core.Model
	if resp != nil {
		models = resp.Data
	}
	return c.JSON(http.StatusOK, geminiapi.FromModels(models))
}

// GeminiGetModel handles GET /v1beta/models/*.
func (h *Handler) GeminiGetModel(c *echo.Context) error {
	path := ""
	if c != nil && c.Request() != nil && c.Request().URL != nil {
		path = c.Request().URL.Path
	}
	trimmed := strings.TrimSpace(strings.TrimSuffix(path, "/"))
	if trimmed == "/v1beta/models" {
		return h.GeminiListModels(c)
	}
	if _, _, isAction := core.ParseGeminiModelActionPath(path); isAction {
		return echo.NewHTTPError(http.StatusMethodNotAllowed, "method not allowed")
	}
	model, ok := core.ParseGeminiModelPath(path)
	if !ok {
		return handleError(c, core.NewNotFoundError("unknown API endpoint: "+http.MethodGet+" "+path))
	}

	if ok, err := applyUserPathHeaderToContext(c); !ok {
		return err
	}
	resp, err := h.visibleModels(c)
	if err != nil {
		return handleError(c, err)
	}
	if resp != nil {
		for _, item := range resp.Data {
			if item.ID == model {
				return c.JSON(http.StatusOK, geminiapi.ModelInfoFromCore(item))
			}
		}
	}
	return handleError(c, core.NewModelNotFoundError(model))
}

// GeminiModelAction handles POST /v1beta/models/*.
func (h *Handler) GeminiModelAction(c *echo.Context) error {
	return h.translatedInference().GeminiModelAction(c)
}

// GeminiModelAction dispatches :generateContent, :streamGenerateContent, and :countTokens.
func (s *translatedInferenceService) GeminiModelAction(c *echo.Context) error {
	path, method := "", http.MethodPost
	if c != nil && c.Request() != nil {
		method = c.Request().Method
		if c.Request().URL != nil {
			path = c.Request().URL.Path
		}
	}
	model, action, ok := core.ParseGeminiModelActionPath(path)
	if !ok {
		return handleError(c, core.NewNotFoundError("unknown API endpoint: "+method+" "+path))
	}

	if action == "streamGenerateContent" && c.QueryParam("alt") != "sse" {
		return handleError(c, core.NewInvalidRequestError("alt=sse query parameter is required", nil).WithParam("alt"))
	}

	body, err := requestBodyBytes(c)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	decoded, err := geminiapi.DecodeGenerateContentRequest(body)
	if err != nil {
		return handleError(c, err)
	}

	if action == "countTokens" {
		return s.countGeminiTokens(c, model, decoded)
	}

	stream := action == "streamGenerateContent"
	req, err := geminiapi.ToChatRequest(model, decoded, stream)
	if err != nil {
		return handleError(c, err)
	}

	ctx := core.WithRequestDialect(promptEditCaptureContext(c, s.logger), core.RequestDialectGemini)
	ctx, prepared, workflow, err := prepareChatCompletionRequest(s, ctx, req, translatedRequestMeta(c))
	if err != nil {
		attachPreparedWorkflow(c, prepareContext(c, ctx), workflow)
		s.recordGuardrailOutcomes(c)
		recordPromptPluginRevisions(c, s.logger, req, nil)
		if short := shortCircuitOf(err); short != nil {
			return s.writeChatShortCircuit(c, workflow, req, short, geminiJSON, geminiOuterWrap(resolvedModelFromWorkflow(workflow, req.Model)))
		}
		return handleError(c, err)
	}
	attachPreparedWorkflow(c, ctx, workflow)
	s.recordGuardrailOutcomes(c)
	recordPromptPluginRevisions(c, s.logger, req, prepared)
	applyPluginRequestHeaders(c)

	if prepared.Stream {
		// Bypass response cache on Gemini SSE streams because responsecache
		// requires OpenAI data: [DONE] termination markers.
		return s.dispatchGemini(c, prepared, workflow)
	}
	return handleWithCache(s, c, prepared, workflow, s.dispatchGemini)
}

func (s *translatedInferenceService) countGeminiTokens(c *echo.Context, model string, req *geminiapi.GenerateContentRequest) error {
	if ok, err := applyUserPathHeaderToContext(c); !ok {
		return err
	}
	if err := s.authorizeGeminiCountTokens(c, model); err != nil {
		return handleError(c, err)
	}

	return c.JSON(http.StatusOK, geminiapi.CountTokensResponse{
		TotalTokens: geminiapi.EstimateTokens(req),
	})
}

func (s *translatedInferenceService) authorizeGeminiCountTokens(c *echo.Context, model string) error {
	if workflow := currentTranslatedWorkflow(c); workflow != nil && workflow.Resolution != nil {
		if s.modelAuthorizer == nil {
			return nil
		}
		return s.modelAuthorizer.ValidateModelAccess(c.Request().Context(), workflow.Resolution.Requested, workflow.Resolution.ResolvedSelector)
	}
	if s.provider != nil {
		_, err := resolveAndStoreRequestModelResolution(c, s.provider, s.modelResolver, s.modelAuthorizer, model, "")
		return err
	}
	if s.modelAuthorizer == nil {
		return nil
	}
	selector, err := core.ParseModelSelector(model, "")
	if err != nil {
		return core.NewInvalidRequestError(err.Error(), err)
	}
	return s.modelAuthorizer.ValidateModelAccess(c.Request().Context(), core.NewRequestedModelSelector(model, ""), selector)
}

func (s *translatedInferenceService) dispatchGemini(c *echo.Context, req *core.ChatRequest, workflow *core.Workflow) error {
	s.observeLiveProviderAttempts(c, workflow)
	ctx := c.Request().Context()
	requestID := requestIDFromContextOrHeader(c.Request())

	adm, err := enforceAdmission(c, s.rateLimiter, s.budgetChecker,
		rateLimitRouteFromWorkflow(workflow).withFailovers(len(s.inference().FailoverSelectors(workflow))))
	if err != nil {
		return handleError(c, err)
	}
	defer adm.release()
	ctx = adm.dispatchContext(ctx)

	if req.Stream {
		if hasResponseFeedbackObservers(c) {
			req = gateway.CloneChatRequestForStreamUsage(req)
			if req.StreamOptions == nil {
				req.StreamOptions = &core.StreamOptions{}
			}
			req.StreamOptions.IncludeUsage = true
		}
		result, err := s.inference().StreamChatCompletion(ctx, workflow, req)
		if err != nil {
			return handleStreamingDispatchError(c, err)
		}
		if result.Meta.UsedFailover {
			markRequestFailoverUsed(c)
		}
		stream := s.wrapPluginStream(ctx, workflow, chatStreamDialect(true), chatPromptOf(req), result.Stream)
		return s.handleStreamingReadCloser(c, workflow, result.Meta, stream, result.GenerationObserver(), func(stream io.ReadCloser) io.ReadCloser {
			converted := geminiapi.NewStreamConverter(stream, result.Meta.Model)
			return result.WrapDeliveryStream(ctx, converted)
		})
	}

	result, err := s.inference().ExecuteChatCompletion(ctx, workflow, req, requestID, c.Request().URL.Path)
	if err != nil {
		return handleError(c, err)
	}
	enrichRequestLogEntryWithProviderAttempts(c)
	result.Response, err = chatResponsePhase.run(s, c, workflow, req, result.Response)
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
	notifyChatResponseFeedback(
		c,
		ext.Endpoint(c.Request().URL.Path),
		result.Response,
		result.Meta.Model,
		result.Meta.ProviderType,
		result.Meta.ProviderName,
	)

	applyPluginResponseHeaders(c)
	return c.JSON(http.StatusOK, geminiapi.FromChatResponse(result.Response))
}

func geminiOuterWrap(model string) func(io.ReadCloser) io.ReadCloser {
	return func(stream io.ReadCloser) io.ReadCloser {
		return geminiapi.NewStreamConverter(stream, model)
	}
}

func geminiJSON(resp *core.ChatResponse) any { return geminiapi.FromChatResponse(resp) }
