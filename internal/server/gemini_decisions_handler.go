package server

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/goccy/go-json"
	"github.com/labstack/echo/v5"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/geminiapi"
)

var geminiDecisionsRoute = nativeJSONRoute{path: core.GeminiDecisionsPath, endpoint: "decisions", operation: "decisions"}

// maxTranslatedDecisionAnswerBytes caps a System One answer read to be
// translated into Gemini's shape. A request holds at most 1,000 questions,
// so a real answer is far smaller.
const maxTranslatedDecisionAnswerBytes = 8 << 20

// GeminiDecisions handles POST /v1beta/decisions.
//
// It accepts Gemini's Decisions request (an input plus a map of noul,
// choice, and score questions) and forwards it natively to a Gemini decision
// model: the body reaches the provider unchanged apart from the routed model
// name and guardrail edits to the input. System One asks the same questions,
// so a request for a System One model is translated to System One and the
// answer back, and the caller sees Gemini's shapes either way.
//
// @Summary      Answer typed questions about an input (Gemini Decisions)
// @Description  Available when a gemini, jev, openrouter, or azure provider is configured. Gemini's decision models (gemini-decision-1) answer natively and read text, images, audio, video, and PDF documents. System One models (Jev, Kev, OpenRouter's decision models, Azure Microsoft-Decision-1) answer through System One, translated both ways; they read text, and hosted Jev inline PNG and JPEG images.
// @Tags         gemini
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Security     GeminiApiKey
// @Security     GeminiQueryKey
// @Param        request  body      object  true  "Decisions request: model, input, and questions"
// @Success      200      {object}  object  "Answers keyed by question name, and usage"
// @Failure      400      {object}  geminiapi.ErrorResponse
// @Failure      401      {object}  geminiapi.ErrorResponse
// @Failure      404      {object}  geminiapi.ErrorResponse
// @Failure      429      {object}  geminiapi.ErrorResponse
// @Failure      502      {object}  geminiapi.ErrorResponse
// @Router       /v1beta/decisions [post]
func (h *Handler) GeminiDecisions(c *echo.Context) error {
	return h.translatedInference().serveGeminiDecisions(c)
}

// serveGeminiDecisions resolves, guards, and forwards one Gemini Decisions
// request.
func (s *translatedInferenceService) serveGeminiDecisions(c *echo.Context) error {
	if !systemOneAvailable(s.provider) {
		return handleError(c, core.NewNotFoundError("POST "+geminiDecisionsRoute.path+" is available only when a gemini, jev, openrouter, or azure provider is configured"))
	}
	body, err := requestBodyBytes(c)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	var req core.GeminiDecisionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	if err := validateNativeDecisionBody(body, "model", "input", "questions"); err != nil {
		return handleError(c, err)
	}
	if strings.TrimSpace(req.Model) == "" {
		return handleError(c, core.NewInvalidRequestError("model is required", nil).WithParam("model"))
	}
	// Guardrails, the translation, and the provider must read one input.
	if err := validateDecisionInputMembers(req.Input, "a block", "type", "text", "data", "uri", "mime_type"); err != nil {
		return handleError(c, err)
	}

	workflow, err := s.decisionWorkflow(c, req.Model)
	if err != nil {
		return handleError(c, err)
	}
	resolution := workflow.Resolution
	if s.modelAuthorizer != nil {
		if err := s.modelAuthorizer.ValidateModelAccess(c.Request().Context(), resolution.Requested, resolution.ResolvedSelector); err != nil {
			return handleError(c, err)
		}
	}
	// The models that answer are the ones /v1/systemone serves: the two APIs
	// ask the same questions.
	if reason := s.systemOneUnsupportedReason(systemOneEvaluate, resolution.ResolvedSelector, resolution.ProviderType); reason != "" {
		return handleError(c, geminiDecisionsUnsupportedModelError(c, resolution, reason))
	}

	body, err = s.guardGeminiDecisionInput(c, workflow, &req, body)
	if err != nil {
		return handleError(c, err)
	}
	// Media is read from the guarded body, the one every target receives.
	media := geminiDecisionBodyMedia(body)
	eligible := func(selector core.ModelSelector, providerType string) bool {
		return s.systemOneUnsupportedReason(systemOneEvaluate, selector, providerType) == "" && s.readsGeminiDecisionMedia(selector, providerType, media)
	}
	if !s.readsGeminiDecisionMedia(resolution.ResolvedSelector, resolution.ProviderType, media) {
		promoted, ok := s.readingFailover(c.Request().Context(), workflow, eligible)
		if !ok {
			return handleError(c, unreadableGeminiDecisionMediaError(resolution, media))
		}
		workflow = promoted
		storeWorkflow(c, workflow)
	}
	return s.dispatchNativeJSONWithCache(c, geminiDecisionsRoute, workflow, body, func() error {
		return s.dispatchNativeJSON(c, geminiDecisionsRoute, workflow, eligible,
			func(ctx context.Context, selector core.ModelSelector, providerType, providerName string, headers http.Header) (*core.PassthroughResponse, error) {
				// Gemini clients send the gateway's own key in this header.
				// It must not reach a provider, where it would also replace
				// the provider's key.
				headers.Del("x-goog-api-key")
				return s.sendGeminiDecision(ctx, selector, providerType, providerName, headers, body)
			})
	})
}

// sendGeminiDecision sends the body to one target: as sent to a gemini
// provider, and translated to System One, with the answer translated back,
// to every other.
func (s *translatedInferenceService) sendGeminiDecision(
	ctx context.Context,
	selector core.ModelSelector,
	providerType, providerName string,
	headers http.Header,
	body []byte,
) (*core.PassthroughResponse, error) {
	if providerType == geminiProviderType {
		return sendGeminiDecisions(ctx, s.provider, geminiDecisionsRoute.endpoint, geminiDecisionsRoute.operation, selector, providerType, providerName, headers, body)
	}
	passthroughProvider, ok := s.provider.(core.RoutablePassthrough)
	if !ok {
		return nil, core.NewInvalidRequestError("provider passthrough is not supported by the current provider router", nil)
	}
	plan, err := geminiapi.DecisionToSystemOne(body)
	if err != nil {
		return nil, err
	}
	if plan.Images {
		// TypeSafe serves image assets only with this opt-in.
		if headers == nil {
			headers = http.Header{}
		}
		headers.Set("TypeSafe-Danger-Zone-Images", "true")
	}
	resp, err := sendSystemOne(ctx, passthroughProvider, systemOneEvaluate, selector, providerType, providerName, headers, plan.Body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxTranslatedDecisionAnswerBytes+1))
	if err != nil {
		return nil, core.NewProviderError(providerType, http.StatusBadGateway, "failed to read System One answer", err)
	}
	if len(answer) > maxTranslatedDecisionAnswerBytes {
		return nil, core.NewProviderError(providerType, http.StatusBadGateway, "System One answer is too large to translate", nil)
	}
	translated, err := plan.Answer(answer)
	if err != nil {
		return nil, core.NewProviderError(providerType, http.StatusBadGateway, "failed to translate System One answer: "+err.Error(), err)
	}
	return resp.WithJSONBody(translated), nil
}

// geminiDecisionMedia describes the media a Gemini Decisions input holds.
type geminiDecisionMedia struct {
	images decisionImages
	// imageType is the MIME type of the first inline image that is not a
	// PNG or JPEG, which only Gemini's own models read; "" when there is
	// none.
	imageType string
	// other names the first block of a kind only Gemini's own models read
	// (audio, video, document); "" when the input holds none.
	other string
}

// geminiDecisionBodyMedia reports which media a Gemini Decisions request
// body's input holds.
func geminiDecisionBodyMedia(body []byte) geminiDecisionMedia {
	var media geminiDecisionMedia
	visit := func(block gjson.Result) {
		switch kind := block.Get("type").String(); kind {
		case "", "text":
		case "image":
			media.images.any = true
			if block.Get("data").String() == "" {
				media.images.links = true
			} else if mimeType := block.Get("mime_type").String(); media.imageType == "" {
				if _, ok := geminiapi.SystemOneImageFormat(mimeType); !ok {
					media.imageType = strings.TrimSpace(mimeType)
					if media.imageType == "" {
						media.imageType = "untyped"
					}
				}
			}
		default:
			if media.other == "" {
				media.other = kind
			}
		}
	}
	switch input := gjson.GetBytes(body, "input"); {
	case input.IsObject():
		visit(input)
	case input.IsArray():
		input.ForEach(func(_, block gjson.Result) bool {
			visit(block)
			return true
		})
	}
	return media
}

// readsGeminiDecisionMedia reports whether the model may read the input's
// media. Gemini's own models read every block. A System One model reads
// text, and an inline PNG or JPEG image when its provider reads images; see
// readsImages.
func (s *translatedInferenceService) readsGeminiDecisionMedia(selector core.ModelSelector, providerType string, media geminiDecisionMedia) bool {
	if strings.TrimSpace(providerType) == geminiProviderType {
		return true
	}
	if media.other != "" || media.images.links || media.imageType != "" {
		return false
	}
	if !media.images.any {
		return true
	}
	return s.readsImages(selector, providerType, media.images)
}

// unreadableGeminiDecisionMediaError explains why the resolved model cannot
// read the request's media, when no failover target can either.
func unreadableGeminiDecisionMediaError(resolution *core.RequestModelResolution, media geminiDecisionMedia) error {
	what := "images"
	switch {
	case media.other != "":
		what = media.other + " blocks"
	case media.images.links:
		what = "linked images; send each image inline as base64 data"
	case media.imageType != "":
		what = media.imageType + " images; send each image as a PNG or JPEG"
	}
	return core.NewInvalidRequestError(fmt.Sprintf(
		"model %q does not read %s; send text only, or use a model that reads them, such as gemini-decision-1",
		resolution.RequestedQualifiedModel(), what,
	), nil).WithParam("input")
}

// sanitizeLogString strips CR/LF characters from user-controlled values before
// passing them to slog attributes so single-line log parsers cannot be forged.
func sanitizeLogString(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	return strings.ReplaceAll(s, "\n", "")
}

// geminiDecisionsUnsupportedModelError explains a request whose model cannot
// answer Gemini Decisions. It is also logged: a virtual model that sends
// decisions to a chat model is an operator mistake the caller cannot fix.
func geminiDecisionsUnsupportedModelError(c *echo.Context, resolution *core.RequestModelResolution, reason string) error {
	requested := resolution.RequestedQualifiedModel()
	resolved := resolution.ResolvedQualifiedModel()
	slog.Warn("Gemini Decisions request routed to a model that answers no decision API",
		"request_id", sanitizeLogString(requestIDFromContextOrHeader(c.Request())),
		"requested_model", sanitizeLogString(requested),
		"resolved_model", sanitizeLogString(resolved),
		"provider_type", resolution.ProviderType,
		"reason", reason,
	)
	target := fmt.Sprintf("%q", requested)
	if resolved != requested {
		target += fmt.Sprintf(" (resolved to %q)", resolved)
	}
	return core.NewInvalidRequestError(fmt.Sprintf(
		"model %s %s; %s answers with decision models only, so use gemini-decision-1 or a System One model such as a jev model",
		target, strings.Replace(reason, "not a System One model", "not a decision model", 1), geminiDecisionsRoute.path,
	), nil).WithParam("model")
}

// guardGeminiDecisionInput runs the workflow's prompt guardrails over the
// input and returns the body carrying their edits.
func (s *translatedInferenceService) guardGeminiDecisionInput(c *echo.Context, workflow *core.Workflow, req *core.GeminiDecisionRequest, body []byte) ([]byte, error) {
	patcher, ok := s.translatedRequestPatcher.(gateway.GeminiDecisionRequestPatcher)
	if !ok {
		return body, nil
	}
	return guardNativeMember(s, c, workflow, body, "input", req, patcher.PatchGeminiDecisionRequest,
		func(r *core.GeminiDecisionRequest) json.RawMessage { return r.Input })
}
