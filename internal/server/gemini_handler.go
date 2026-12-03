package server

import (
	"io"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/geminiapi"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

// GeminiListModels handles GET /v1beta/models and GET /v1beta/models/.
//
// @Summary      List models (Gemini API)
// @Description  Lists the models the caller may use in the Gemini models-list shape. The whole catalog is one page.
// @Tags         gemini
// @Produce      json
// @Security     BearerAuth
// @Security     GeminiApiKey
// @Success      200  {object}  geminiapi.ListModelsResponse
// @Failure      401  {object}  geminiapi.ErrorResponse
// @Router       /v1beta/models [get]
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

// GeminiGetModel handles GET /v1beta/models/*. The model ID may contain
// slashes (openai/gpt-4o), so it is a wildcard route.
//
// @Summary      Get a model (Gemini API)
// @Tags         gemini
// @Produce      json
// @Security     BearerAuth
// @Security     GeminiApiKey
// @Param        model  path      string  true  "Model ID, e.g. gemini-2.5-flash or openai/gpt-4o-mini"
// @Success      200    {object}  geminiapi.ModelInfo
// @Failure      401    {object}  geminiapi.ErrorResponse
// @Failure      404    {object}  geminiapi.ErrorResponse
// @Router       /v1beta/models/{model} [get]
func (h *Handler) GeminiGetModel(c *echo.Context) error {
	path := c.Request().URL.Path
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
	var models []core.Model
	if resp != nil {
		models = resp.Data
	}
	// As on /v1/models/{model}: an ID that works for inference, such as a
	// bare gpt-4o, retrieves the listed model it resolves to.
	item, ok, err := h.listedModel(c.Request().Context(), models, model)
	if err != nil {
		return handleError(c, err)
	}
	if !ok {
		return handleError(c, core.NewModelNotFoundError(model))
	}
	return c.JSON(http.StatusOK, geminiapi.ModelInfoFromCore(item))
}

// GeminiModelAction handles POST /v1beta/models/{model}:{action}.
//
// It accepts the Gemini API request dialect, translates it to the canonical
// chat request, and runs it through the standard chat-completions pipeline so
// it routes to any configured provider with workflow, guardrail, budget,
// failover, cache, usage, and request log support. The model ID may contain
// slashes, so one wildcard route serves every action. See ADR-0017.
//
// @Summary      Generate content, stream it, or count tokens (Gemini API)
// @Description  generateContent returns one GenerateContentResponse. streamGenerateContent requires alt=sse and streams one GenerateContentResponse per server-sent event. countTokens returns an estimated CountTokensResponse.
// @Tags         gemini
// @Accept       json
// @Produce      json
// @Produce      text/event-stream
// @Security     BearerAuth
// @Security     GeminiApiKey
// @Param        model    path      string                            true   "Model ID, e.g. gemini-2.5-flash or openai/gpt-4o-mini"
// @Param        alt      query     string                            false  "Must be sse for streamGenerateContent"
// @Param        request  body      geminiapi.GenerateContentRequest  true   "Gemini generateContent request"
// @Success      200      {object}  geminiapi.GenerateContentResponse
// @Failure      400      {object}  geminiapi.ErrorResponse
// @Failure      401      {object}  geminiapi.ErrorResponse
// @Failure      429      {object}  geminiapi.ErrorResponse
// @Failure      502      {object}  geminiapi.ErrorResponse
// @Router       /v1beta/models/{model}:generateContent [post]
// @Router       /v1beta/models/{model}:streamGenerateContent [post]
// @Router       /v1beta/models/{model}:countTokens [post]
func (h *Handler) GeminiModelAction(c *echo.Context) error {
	return h.translatedInference().GeminiModelAction(c)
}

// GeminiModelAction dispatches :generateContent, :streamGenerateContent, and :countTokens.
func (s *translatedInferenceService) GeminiModelAction(c *echo.Context) error {
	path := c.Request().URL.Path
	model, action, ok := core.ParseGeminiModelActionPath(path)
	if !ok {
		return handleError(c, core.NewNotFoundError("unknown API endpoint: "+c.Request().Method+" "+path))
	}

	if action == core.GeminiActionStreamGenerateContent && c.QueryParam("alt") != "sse" {
		return handleError(c, core.NewInvalidRequestError("alt=sse query parameter is required", nil).WithParam("alt"))
	}

	body, err := requestBodyBytes(c)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}

	if action == core.GeminiActionCountTokens {
		counted, err := geminiapi.DecodeCountTokensRequest(body)
		if err != nil {
			return handleError(c, err)
		}
		return s.countGeminiTokens(c, model, counted)
	}

	decoded, err := geminiapi.DecodeGenerateContentRequest(body)
	if err != nil {
		return handleError(c, err)
	}
	stream := action == core.GeminiActionStreamGenerateContent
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
	// The path names the model, so usage and feedback record its template.
	endpoint := core.RecordedEndpoint(c.Request().URL.Path)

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

	result, err := s.inference().ExecuteChatCompletion(ctx, workflow, req, requestID, endpoint)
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
		ext.Endpoint(endpoint),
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
