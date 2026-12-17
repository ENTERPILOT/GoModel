package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/goccy/go-json"
	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/edenai/ocr"
)

// OCRRequest references an uploaded file or a URL fetched by the provider.
type OCRRequest struct {
	Model string `json:"model" binding:"required"`
	Input struct {
		File     string `json:"file" binding:"required"`
		Language string `json:"language,omitempty"`
	} `json:"input" binding:"required"`
}

// OCR handles synchronous text detection.
//
// @Summary      Extract text from a document
// @Description  Use a configured Eden AI OCR model or a virtual model. Supply a direct HTTPS URL in input.file. Global callers can also use an Eden AI upload ID.
// @Tags         ocr
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        request body OCRRequest true "Document and model"
// @Success      200 {object} object "Eden AI text detection result"
// @Failure      400 {object} core.OpenAIErrorEnvelope
// @Failure      401 {object} core.OpenAIErrorEnvelope
// @Failure      404 {object} core.OpenAIErrorEnvelope
// @Failure      429 {object} core.OpenAIErrorEnvelope
// @Failure      502 {object} core.OpenAIErrorEnvelope
// @Router       /v1/ocr [post]
func (h *Handler) OCR(c *echo.Context) error {
	s := h.translatedInference()
	router, ok := s.provider.(core.RoutablePassthrough)
	if !ok {
		return handleError(c, core.NewNotFoundError("OCR is unavailable"))
	}
	body, err := requestBodyBytes(c)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body", err))
	}
	var req OCRRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid OCR request", err))
	}
	if strings.TrimSpace(req.Model) == "" {
		return handleError(c, core.NewInvalidRequestError("model is required", nil).WithParam("model"))
	}
	if strings.TrimSpace(req.Input.File) == "" {
		return handleError(c, core.NewInvalidRequestError("input.file is required", nil).WithParam("input.file"))
	}

	// Eden AI passthrough uploads are not tracked by the gateway's file
	// store. A scoped caller must supply a direct link, never an account ID.
	ctx := c.Request().Context()
	if !core.AccessScopeFromContext(ctx).Global() {
		u, err := url.Parse(req.Input.File)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
			return handleError(c, core.NewNotFoundError("file not found"))
		}
	}
	workflow, err := ensureTranslatedWorkflow(c, s.provider, s.modelResolver, s.workflowPolicyResolver)
	if err != nil {
		return handleError(c, err)
	}
	if workflow == nil || workflow.Resolution == nil {
		return handleError(c, core.NewInvalidRequestError("could not resolve OCR model", nil))
	}
	resolution := workflow.Resolution
	if s.modelAuthorizer != nil {
		if err := s.modelAuthorizer.ValidateModelAccess(c.Request().Context(), resolution.Requested, resolution.ResolvedSelector); err != nil {
			return handleError(c, err)
		}
	}
	eligible := func(selector core.ModelSelector, providerType string) bool {
		return ocr.Supports(providerType, selector.Model)
	}
	if !eligible(resolution.ResolvedSelector, resolution.ProviderType) {
		return handleError(c, core.NewInvalidRequestError("model does not support synchronous OCR", nil).WithParam("model"))
	}
	// The native document and result have no chat message representation.
	// Refuse workflows that require guardrails we cannot apply.
	if chains := s.pluginChainsFor(c.Request().Context()); chains != nil && (!chains.Prompt.Empty() || !chains.Response.Empty()) {
		return handleError(c, core.NewInvalidRequestError("OCR cannot run the selected prompt or response guardrails", nil))
	}
	// A URL can change or expire. Revalidate it with the provider on every
	// call instead of returning text cached under a file reference.
	route := nativeJSONRoute{path: "/v1/ocr", endpoint: ocr.Endpoint, operation: "ocr"}
	return s.dispatchNativeJSON(c, route, workflow, eligible, func(ctx context.Context, selector core.ModelSelector, providerType, providerName string, headers http.Header) (*core.PassthroughResponse, error) {
		// Rebuild the body with the authorized target. Do not pass client-supplied
		// upstream routing or fallback options through the model-scoped route.
		target := req
		target.Model = selector.Model
		data, err := json.Marshal(target)
		if err != nil {
			return nil, core.NewInvalidRequestError("invalid OCR request", err)
		}
		headers.Set("Content-Type", "application/json")
		resp, err := router.Passthrough(ctx, providerType, &core.PassthroughRequest{
			Method: http.MethodPost, Endpoint: route.endpoint, Operation: route.operation, Model: target.Model,
			ProviderName: providerName, Headers: headers, Body: io.NopCloser(bytes.NewReader(data)),
		})
		return nativeJSONResult(providerType, resp, err)
	})
}
