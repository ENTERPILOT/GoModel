package server

import (
	"io"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

// translatedChatDialect is what a chat route (OpenAI chat completions,
// Anthropic Messages, Gemini generateContent) adds to the dispatch of its chat
// request.
type translatedChatDialect struct {
	// endpoint is what usage and response feedback record the request under.
	endpoint string
	// pluginStream is the dialect stream plugins read the provider's stream in.
	pluginStream func(meta gateway.ExecutionMeta) streamDialect
	// convertStream renders the provider's chat stream in the client's dialect.
	convertStream func(stream io.ReadCloser, model string) io.ReadCloser
	// render renders a buffered chat response in the client's dialect.
	render func(resp *core.ChatResponse) any
}

// dispatchTranslatedChat runs a chat request, OpenAI's own or one translated
// from another dialect, through admission, the provider call, the response
// plugins and the request log, and answers in the route's dialect.
func (s *translatedInferenceService) dispatchTranslatedChat(c *echo.Context, req *core.ChatRequest, workflow *core.Workflow, dialect translatedChatDialect) error {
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
		ctx, release := s.outliveClient(ctx, workflow)
		defer release()
		result, err := s.inference().StreamChatCompletion(ctx, workflow, req)
		adm.applyHeaders(c)
		if err != nil {
			return handleStreamingDispatchError(c, err)
		}
		if result.Meta.UsedFailover {
			markRequestFailoverUsed(c)
		}
		stream := s.wrapPluginStream(ctx, workflow, dialect.pluginStream(result.Meta), chatPromptOf(req), result.Stream)
		return s.handleStreamingReadCloser(c, workflow, result.Meta, stream, result.GenerationObserver(), func(stream io.ReadCloser) io.ReadCloser {
			return result.WrapDeliveryStream(ctx, dialect.convertStream(stream, result.Meta.Model))
		})
	}

	result, err := s.inference().ExecuteChatCompletion(ctx, workflow, req, requestID, dialect.endpoint)
	adm.applyHeaders(c)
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
		ext.Endpoint(dialect.endpoint),
		result.Response,
		result.Meta.Model,
		result.Meta.ProviderType,
		result.Meta.ProviderName,
	)

	applyPluginResponseHeaders(c)
	return c.JSON(http.StatusOK, dialect.render(result.Response))
}
