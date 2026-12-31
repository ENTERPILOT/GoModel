package server

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/goccy/go-json"
	"github.com/labstack/echo/v5"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/geminiapi"
	"github.com/enterpilot/gomodel/internal/plugins"
)

// systemOneRoute is one System One route the gateway serves natively.
type systemOneRoute struct {
	nativeJSONRoute
	// kevOnly marks the diagnostic routes only Kev servers implement; the
	// hosted API and OpenRouter serve the evaluation route alone.
	kevOnly bool
}

var (
	systemOneEvaluate = systemOneRoute{path: "/v1/systemone", endpoint: "systemone", operation: "systemone"}
	systemOnePermute  = systemOneRoute{path: "/v1/systemone/permute", endpoint: "systemone/permute", operation: "systemone_permute", kevOnly: true}
	systemOneSeparate = systemOneRoute{path: "/v1/systemone/separate", endpoint: "systemone/separate", operation: "systemone_separate", kevOnly: true}
)

const (
	jevProviderType        = "jev"
	openRouterProviderType = "openrouter"
	azureProviderType      = "azure"
	geminiProviderType     = "gemini"
)

// systemOneProviderTypes are the provider types that answer System One
// requests. Three serve the API natively: jev (TypeSafe's hosted Jev and
// self-hosted Kev servers), OpenRouter, which serves Jev and Kev at the same
// path with the same request and answer shapes, and Azure, whose Foundry
// resources serve Microsoft-Decision-1 with them too. Gemini's Decisions API
// asks the same questions under the same names, so a gemini provider answers
// by renaming the members that differ. Configuring any makes /v1/systemone
// available.
var systemOneProviderTypes = []string{jevProviderType, openRouterProviderType, azureProviderType, geminiProviderType}

// SystemOne handles POST /v1/systemone.
//
// It accepts TypeSafe's System One decision request (a state plus a map of
// typed questions) and forwards it natively: the body reaches the provider
// unchanged apart from the routed model name and guardrail edits to the
// state. Gemini's decision models ask the same questions, so a request for
// one is sent as a Gemini Decisions request and answered in System One's
// shape. Requests are never translated to chat, so a model that answers
// neither API is rejected.
//
// @Summary      Evaluate a System One decision request (Jev / Kev)
// @Description  Available when a jev, openrouter, azure, or gemini provider is configured. The request and answer follow TypeSafe's System One API. Gemini's decision models (gemini-decision-1) answer through Gemini's Decisions API, translated both ways; chat models are rejected rather than translated.
// @Tags         systemone
// @Accept       json,mpfd
// @Produce      json
// @Security     BearerAuth
// @Param        request  body      object  true  "System One request: model, state, and questions"
// @Success      200      {object}  object  "System One answers, in the provider's shape"
// @Failure      400      {object}  core.OpenAIErrorEnvelope
// @Failure      401      {object}  core.OpenAIErrorEnvelope
// @Failure      404      {object}  core.OpenAIErrorEnvelope
// @Failure      429      {object}  core.OpenAIErrorEnvelope
// @Failure      502      {object}  core.OpenAIErrorEnvelope
// @Router       /v1/systemone [post]
func (h *Handler) SystemOne(c *echo.Context) error {
	return h.translatedInference().serveSystemOne(c, systemOneEvaluate)
}

// SystemOnePermute handles POST /v1/systemone/permute.
//
// @Summary      Run one Choice question with several option orders (Kev)
// @Description  A Kev server diagnostic: the request is a System One request, and n_perm (1 to 64, default 6) sets how many option orders run. Only jev providers pointing at a Kev server serve it.
// @Tags         systemone
// @Accept       json,mpfd
// @Produce      json
// @Security     BearerAuth
// @Param        request  body      object  true  "System One request with one Choice question"
// @Success      200      {object}  object  "Kev's answer, in the provider's shape"
// @Failure      400      {object}  core.OpenAIErrorEnvelope
// @Failure      401      {object}  core.OpenAIErrorEnvelope
// @Failure      404      {object}  core.OpenAIErrorEnvelope
// @Failure      429      {object}  core.OpenAIErrorEnvelope
// @Failure      502      {object}  core.OpenAIErrorEnvelope
// @Router       /v1/systemone/permute [post]
func (h *Handler) SystemOnePermute(c *echo.Context) error {
	return h.translatedInference().serveSystemOne(c, systemOnePermute)
}

// SystemOneSeparate handles POST /v1/systemone/separate.
//
// @Summary      Run each System One question in its own forward pass (Kev)
// @Description  A Kev server diagnostic that answers each question separately. Only jev providers pointing at a Kev server serve it.
// @Tags         systemone
// @Accept       json,mpfd
// @Produce      json
// @Security     BearerAuth
// @Param        request  body      object  true  "System One request: model, state, and questions"
// @Success      200      {object}  object  "Kev's answer, in the provider's shape"
// @Failure      400      {object}  core.OpenAIErrorEnvelope
// @Failure      401      {object}  core.OpenAIErrorEnvelope
// @Failure      404      {object}  core.OpenAIErrorEnvelope
// @Failure      429      {object}  core.OpenAIErrorEnvelope
// @Failure      502      {object}  core.OpenAIErrorEnvelope
// @Router       /v1/systemone/separate [post]
func (h *Handler) SystemOneSeparate(c *echo.Context) error {
	return h.translatedInference().serveSystemOne(c, systemOneSeparate)
}

// serveSystemOne resolves, guards, and forwards one System One request.
func (s *translatedInferenceService) serveSystemOne(c *echo.Context, route systemOneRoute) error {
	if !systemOneAvailable(s.provider) {
		return handleError(c, core.NewNotFoundError("POST "+route.path+" is available only when a jev, openrouter, azure, or gemini provider is configured"))
	}
	body, err := requestBodyBytes(c)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	if isMultipartFormData(c.Request().Header.Get("Content-Type")) {
		if body, err = systemOneMultipartToJSON(c.Request().Header.Get("Content-Type"), body); err != nil {
			return handleError(c, core.NewInvalidRequestError("invalid multipart request: "+err.Error(), err))
		}
	}
	var req core.SystemOneRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	if err := validateNativeDecisionBody(body, "model", "state", "assets", "questions"); err != nil {
		return handleError(c, err)
	}
	if strings.TrimSpace(req.Model) == "" {
		return handleError(c, core.NewInvalidRequestError("model is required", nil).WithParam("model"))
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
	if reason := s.systemOneUnsupportedReason(route, resolution.ResolvedSelector, resolution.ProviderType); reason != "" {
		return handleError(c, systemOneUnsupportedModelError(c, route, resolution, reason))
	}

	body, err = s.guardSystemOneState(c, workflow, &req, body)
	if err != nil {
		return handleError(c, err)
	}
	return s.dispatchNativeJSONWithCache(c, route.nativeJSONRoute, workflow, body, func() error {
		return s.dispatchSystemOne(c, route, workflow, body)
	})
}

// systemOneAvailable reports whether a provider that serves System One is
// configured. It is checked per request rather than at route registration so
// a provider added at runtime makes the endpoint available without a restart.
func systemOneAvailable(provider core.RoutableProvider) bool {
	named, ok := provider.(core.ProviderTypeNameResolver)
	if !ok {
		return false
	}
	for _, providerType := range systemOneProviderTypes {
		if strings.TrimSpace(named.GetProviderNameForType(providerType)) != "" {
			return true
		}
	}
	return false
}

// decisionWorkflow resolves the model of a System One or Decisions request
// (virtual models first, then the catalog, then any unlisted-model policy) and
// builds its workflow in a single pass.
func (s *translatedInferenceService) decisionWorkflow(c *echo.Context, model string) (*core.Workflow, error) {
	if workflow := core.GetWorkflow(c.Request().Context()); workflow != nil && workflow.Resolution != nil {
		return workflow, nil
	}
	resolution, err := resolveAndStoreRequestModelResolutionWithOptions(
		c, s.provider, s.modelResolver, nil, model, "",
		gateway.ResolveRequestModelOptions{AllowUnlisted: true},
	)
	if err != nil {
		return nil, err
	}
	workflow, err := translatedWorkflowForRequest(c, resolution, s.workflowPolicyResolver)
	if err != nil {
		return nil, err
	}
	storeWorkflow(c, workflow)
	return workflow, nil
}

// modelCatalog describes single catalog models; the provider router
// implements it.
type modelCatalog interface {
	LookupModel(model string) (*core.Model, bool)
}

// systemOneUnsupportedReason explains why a model cannot answer a request on
// route, or returns "" when it can. The provider must serve the API, a Kev
// diagnostic route needs a jev provider, and since OpenRouter and Azure also
// serve chat models, the model must not be catalogued with a generation mode. A
// model the catalog does not describe is given the benefit of the doubt: the
// upstream reports it if it is wrong.
func (s *translatedInferenceService) systemOneUnsupportedReason(route systemOneRoute, selector core.ModelSelector, providerType string) string {
	providerType = strings.TrimSpace(providerType)
	if !slices.Contains(systemOneProviderTypes, providerType) {
		return fmt.Sprintf("is served by provider type %s, which has no System One API", providerType)
	}
	if route.kevOnly && providerType != jevProviderType {
		return fmt.Sprintf("is served by provider type %s, which answers only %s; this route is served by Kev servers", providerType, systemOneEvaluate.path)
	}
	catalog, ok := s.provider.(modelCatalog)
	if !ok {
		return ""
	}
	model, ok := catalog.LookupModel(selector.QualifiedModel())
	if !ok || model == nil || model.Metadata == nil || len(model.Metadata.Modes) == 0 {
		return ""
	}
	return fmt.Sprintf("is a %s model, not a System One model", strings.Join(model.Metadata.Modes, "/"))
}

// systemOneOnlyModel reports whether the resolved model answers only System
// One requests: served by a System One provider and catalogued as a utility
// model with no generation mode, as jev models and OpenRouter's decision
// models are. The catalog is consulted rather than the provider, so the check
// holds from startup, before any provider has listed its models again.
func systemOneOnlyModel(provider core.RoutableProvider, resolution *core.RequestModelResolution) bool {
	if resolution == nil || !slices.Contains(systemOneProviderTypes, strings.TrimSpace(resolution.ProviderType)) {
		return false
	}
	catalog, ok := provider.(modelCatalog)
	if !ok {
		return false
	}
	model, ok := catalog.LookupModel(resolution.ResolvedQualifiedModel())
	if !ok || model == nil || model.Metadata == nil || len(model.Metadata.Modes) > 0 {
		return false
	}
	return slices.Contains(model.Metadata.Categories, core.CategoryUtility)
}

// systemOneOnlyModelError points a chat, Responses, or embeddings request for
// a System One model at /v1/systemone. Without it the caller would see the
// upstream's own advice, which names the upstream's endpoint, not the
// gateway's.
func systemOneOnlyModelError(operation core.Operation, resolution *core.RequestModelResolution) error {
	surface := strings.ReplaceAll(string(operation), "_", " ")
	return core.NewInvalidRequestError(fmt.Sprintf(
		"model %q is a decision model and does not support %s; it answers decision requests: send them to POST %s in OpenAI's format, to POST %s in System One's, or to POST %s in Gemini's",
		resolution.RequestedQualifiedModel(), surface, decisionsRoute.path, systemOneEvaluate.path, geminiDecisionsRoute.path,
	), nil).WithParam("model")
}

// systemOneUnsupportedModelError explains a request whose model cannot answer
// System One. It is also logged: a virtual model that sends System One
// traffic to a chat model is an operator mistake the caller cannot fix.
func systemOneUnsupportedModelError(c *echo.Context, route systemOneRoute, resolution *core.RequestModelResolution, reason string) error {
	requested := resolution.RequestedQualifiedModel()
	resolved := resolution.ResolvedQualifiedModel()
	slog.Warn("System One request routed to a model without the System One API",
		"request_id", requestIDFromContextOrHeader(c.Request()),
		"path", route.path,
		"requested_model", requested,
		"resolved_model", resolved,
		"provider_type", resolution.ProviderType,
		"reason", reason,
	)
	target := fmt.Sprintf("%q", requested)
	if resolved != requested {
		target += fmt.Sprintf(" (resolved to %q)", resolved)
	}
	advice := "a jev model, OpenRouter's typesafe/jev-1.13, an Azure Microsoft-Decision-1 deployment, or Gemini's gemini-decision-1"
	if route.kevOnly {
		advice = "a model of a jev provider that points at a Kev server"
	}
	return core.NewInvalidRequestError(fmt.Sprintf(
		"model %s %s; %s answers with decision models only and does not translate requests to chat, so use %s",
		target, reason, route.path, advice,
	), nil).WithParam("model")
}

// guardSystemOneState runs the workflow's prompt guardrails over the state
// and returns the body carrying their edits.
func (s *translatedInferenceService) guardSystemOneState(c *echo.Context, workflow *core.Workflow, req *core.SystemOneRequest, body []byte) ([]byte, error) {
	patcher, ok := s.translatedRequestPatcher.(gateway.SystemOneRequestPatcher)
	if !ok {
		return body, nil
	}
	return guardNativeMember(s, c, workflow, body, "state", req, patcher.PatchSystemOneRequest,
		func(r *core.SystemOneRequest) json.RawMessage { return r.State })
}

// guardNativeMember runs the workflow's prompt guardrails over one top-level
// member of a native body (System One's state, Decisions' input) through
// patch, and returns the body carrying the edit. A guardrail that answers
// the request itself blocks it instead: its answer is chat text, and a
// decision caller expects typed answers.
func guardNativeMember[Req any](
	s *translatedInferenceService,
	c *echo.Context,
	workflow *core.Workflow,
	body []byte,
	member string,
	req *Req,
	patch func(context.Context, *Req) (*Req, error),
	valueOf func(*Req) json.RawMessage,
) ([]byte, error) {
	if !workflow.GuardrailsEnabled() {
		return body, nil
	}
	// Compare against a copy: a patcher may redact the member in place and
	// return the same request, and that edit must still reach the body.
	original := bytes.Clone(valueOf(req))
	patched, err := patch(c.Request().Context(), req)
	s.recordGuardrailOutcomes(c)
	if err != nil {
		if short := shortCircuitOf(err); short != nil {
			return nil, plugins.BlockError(short.Decision, http.StatusBadRequest)
		}
		return nil, err
	}
	applyPluginRequestHeaders(c)
	if patched == nil || bytes.Equal(valueOf(patched), original) {
		return body, nil
	}
	rewritten, err := spliceTopLevelMember(body, member, valueOf(patched), true)
	if err != nil {
		return nil, core.NewInvalidRequestError("invalid request body: "+err.Error(), err)
	}
	return rewritten, nil
}

// validateNativeDecisionBody refuses a native decision or System One request
// body that is not a JSON object, repeats a top-level member, or spells one
// of the gateway-read canonicalMembers in another letter case. Decoders,
// translators, and upstreams otherwise disagree on which member counts.
func validateNativeDecisionBody(body []byte, canonicalMembers ...string) error {
	trimmed := bytes.TrimSpace(body)
	if !gjson.ValidBytes(trimmed) {
		return core.NewInvalidRequestError("invalid request body: not valid JSON", nil)
	}
	root := gjson.ParseBytes(trimmed)
	if !root.IsObject() {
		return core.NewInvalidRequestError("invalid request body: a JSON object is required", nil)
	}
	if name, repeated := geminiapi.RepeatedObjectMember(trimmed); repeated {
		err := core.NewInvalidRequestError(fmt.Sprintf("request body repeats the member %q; send each member once", name), nil)
		if name != "" {
			err = err.WithParam(name)
		}
		return err
	}
	var recased, canonical string
	root.ForEach(func(key, _ gjson.Result) bool {
		member := key.String()
		folded := strings.ToLower(member)
		if member != folded && slices.Contains(canonicalMembers, folded) {
			recased, canonical = member, folded
			return false
		}
		return true
	})
	if canonical != "" {
		return core.NewInvalidRequestError(fmt.Sprintf("request body spells %q as %q; use %q", canonical, recased, canonical), nil).WithParam(canonical)
	}
	return nil
}

// validateDecisionInputMembers refuses a Decisions input whose objects repeat
// a member or spell one of canonicalMembers in another letter case.
func validateDecisionInputMembers(input []byte, kind string, canonicalMembers ...string) error {
	if name, repeated := geminiapi.RepeatedInputMember(input); repeated {
		return core.NewInvalidRequestError(fmt.Sprintf("input: %s repeats the member %q; send each member once", kind, name), nil).WithParam("input")
	}
	var recased, canonical string
	var walk func(gjson.Result) bool
	walk = func(value gjson.Result) bool {
		switch {
		case value.IsObject():
			value.ForEach(func(key, child gjson.Result) bool {
				member := key.String()
				folded := strings.ToLower(member)
				if member != folded && slices.Contains(canonicalMembers, folded) {
					recased, canonical = member, folded
					return false
				}
				return walk(child)
			})
		case value.IsArray():
			value.ForEach(func(_, item gjson.Result) bool { return walk(item) })
		}
		return canonical == ""
	}
	walk(gjson.ParseBytes(input))
	if canonical != "" {
		return core.NewInvalidRequestError(fmt.Sprintf("input: %s spells %q as %q; use %q", kind, canonical, recased, canonical), nil).WithParam("input")
	}
	return nil
}
