package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unsafe"

	"github.com/goccy/go-json"
	"github.com/labstack/echo/v5"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/anthropicapi"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/streaming"
)

const anthropicProviderType = "anthropic"

// canForwardMessagesNatively reports whether a prepared /v1/messages request
// can skip the translated pipeline and be forwarded to the provider in its
// original Anthropic dialect. Native forwarding preserves fields the canonical
// translation cannot round-trip (cache_control breakpoints, thinking block
// signatures, anthropic-beta headers), which Claude Code clients depend on.
// Features that operate on the canonical translated request take precedence:
// requests using guardrails patching, response caching, failover, or a forced
// reasoning effort stay on the translated pipeline. So does a request replaying an unsigned thinking
// block, which Anthropic rejects and only the translated pipeline can drop.
func (s *translatedInferenceService) canForwardMessagesNatively(ctx context.Context, workflow *core.Workflow, unsignedThinking bool) bool {
	if workflow == nil || strings.TrimSpace(workflow.ProviderType) != anthropicProviderType {
		return false
	}
	if unsignedThinking {
		return false
	}
	if s.translatedRequestPatcher != nil {
		return false
	}
	if s.hasPostResponsePlugins(ctx) {
		return false
	}
	if s.responseCache != nil && workflow.CacheEnabled() {
		return false
	}
	if len(s.inference().FailoverSelectors(workflow)) > 0 {
		return false
	}
	// A forced reasoning effort or request parameters rewrite the request,
	// which the verbatim body cannot carry. Ceilings do not take a request off
	// the native path: dispatchMessagesNative lowers max_tokens, the thinking
	// config and output_config.effort where they stand in the body, so one
	// above them keeps its anthropic-beta headers and every member the
	// translation does not model (metadata, context_management).
	if s.inference().RequestOverrides(ctx, workflow).Forces() {
		return false
	}
	_, ok := s.provider.(core.RoutablePassthrough)
	return ok
}

// dispatchMessagesNative forwards the original Anthropic Messages body to the
// resolved Anthropic provider and relays the provider-native response (JSON or
// SSE) unchanged, with admission, request logging, and streaming usage accounting.
// decoded is the body as the gateway read it.
func (s *translatedInferenceService) dispatchMessagesNative(c *echo.Context, req *core.ChatRequest, decoded *anthropicapi.MessagesRequest, workflow *core.Workflow) error {
	passthroughProvider, ok := s.provider.(core.RoutablePassthrough)
	if !ok {
		return handleError(c, core.NewInvalidRequestError("provider passthrough is not supported by the current provider router", nil))
	}

	body, err := requestBodyBytes(c)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	// A request served by its user path's default model may name no model
	// at all, so the resolved one is added where there is none to replace.
	body, err = setMessagesModel(body, req.Model)
	if err != nil {
		return handleError(c, invalidRequestBodyError(c, err))
	}
	reqCtx := c.Request().Context()
	if workflow != nil && workflow.Resolution != nil {
		if resolver, ok := s.provider.(interface {
			ResolveModelRuntime(core.ModelSelector) (*core.ModelMetadata, core.ModelRuntimeTraits, bool)
		}); ok {
			if meta, traits, found := resolver.ResolveModelRuntime(workflow.Resolution.ResolvedSelector); found {
				reqCtx = core.WithModelRuntimeFor(reqCtx, anthropicProviderType, workflow.Resolution.ResolvedSelector.Model, meta, traits)
			}
		}
	}
	ceilings := nativeMessagesCeilings(reqCtx, workflow, s.inference().RequestOverrides(reqCtx, workflow).Ceilings)
	body, err = messagesBodyWithinCeilingsWithMode(body, decoded, ceilings, modelAlwaysThinks(reqCtx, workflow), modelDefaultThinks(reqCtx, workflow))
	if err != nil {
		return handleError(c, err)
	}

	s.observeLiveProviderAttempts(c, len(s.inference().FailoverSelectors(workflow)))

	adm, err := enforceAdmission(c, s.rateLimiter, s.budgetChecker, rateLimitRouteFromWorkflow(workflow))
	if err != nil {
		return handleError(c, err)
	}
	defer adm.release()
	ctx := adm.dispatchContext(c.Request().Context())

	providerName := ""
	if workflow.Resolution != nil {
		providerName = workflow.Resolution.ProviderName
	}

	started := time.Now()
	resp, err := passthroughProvider.Passthrough(ctx, anthropicProviderType, &core.PassthroughRequest{
		Method:       http.MethodPost,
		Endpoint:     "messages",
		Operation:    "anthropic.messages",
		Model:        req.Model,
		Stream:       req.Stream,
		Body:         io.NopCloser(bytes.NewReader(body)),
		Headers:      buildPassthroughHeaders(ctx, c.Request().Header),
		ProviderName: providerName,
	})
	if err != nil {
		return handleError(c, err)
	}
	if err := slowDownNativeMessages(ctx, workflow, req.Stream, resp, started); err != nil {
		_ = resp.Body.Close()
		return handleError(c, err)
	}

	requestlog.EnrichEntryWithWorkflow(c, workflow)
	info := &core.PassthroughRouteInfo{
		Provider:           anthropicProviderType,
		ProviderName:       providerName,
		NormalizedEndpoint: "messages",
		SemanticOperation:  "anthropic.messages",
		GenAIOperation:     "chat",
		Stream:             req.Stream,
		RequestLogPath:     "/v1/messages",
		Model:              req.Model,
	}
	// Request rewriters (ext extensions) that asked for response feedback
	// observe the native SSE stream too; its Anthropic-native usage events
	// are understood by the feedback observer.
	var extraObservers []streaming.Observer
	if hasResponseFeedbackObservers(c) {
		extraObservers = append(extraObservers, &responseFeedbackStreamObserver{
			ctx:          c.Request().Context(),
			observers:    responseFeedbackObservers(c),
			requestID:    requestIDFromContextOrHeader(c.Request()),
			sessionID:    core.SessionIDFromContext(c.Request().Context()),
			endpoint:     ext.Endpoint("/v1/messages"),
			model:        req.Model,
			providerType: anthropicProviderType,
			providerName: providerName,
		})
	}
	return proxyPassthroughResponse(c, s.logger, s.usageLogger, s.pricingResolver, anthropicProviderType, providerName, "messages", info, resp, extraObservers...)
}

// rewriteMessagesModel returns body with its top-level "model" value replaced
// by the resolved model so aliased/renamed models reach the provider under
// their real name. Only the model value's bytes are spliced; every other byte
// of the request is preserved. The body is returned unchanged when the model
// already matches or has no model field (upstream validation rejects that).
func rewriteMessagesModel(body []byte, model string) ([]byte, error) {
	if strings.TrimSpace(model) == "" {
		return body, nil
	}
	encoded, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	return replaceTopLevelMember(body, "model", encoded)
}

// setMessagesModel is rewriteMessagesModel for a body that may have no model
// member: the member is then added at the start of the object.
func setMessagesModel(body []byte, model string) ([]byte, error) {
	if strings.TrimSpace(model) == "" {
		return body, nil
	}
	encoded, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	return spliceTopLevelMember(body, "model", encoded, true)
}

// replaceTopLevelMember returns body with the value of its top-level key
// member replaced by value, splicing only those bytes. The body is returned
// unchanged when the member is absent or already holds value.
func replaceTopLevelMember(body []byte, key string, value []byte) ([]byte, error) {
	return spliceTopLevelMember(body, key, value, false)
}

// spliceTopLevelMember is replaceTopLevelMember that, when add is set, puts
// an absent member first in the object instead of leaving the body as it is.
func spliceTopLevelMember(body []byte, key string, value []byte, add bool) ([]byte, error) {
	return editTopLevelMember(body, key, add, func([]byte) ([]byte, error) { return value, nil })
}

// editTopLevelMember is spliceTopLevelMember whose value comes from edit,
// which is given the member's current value, nil when it is absent. That
// value is a sub-slice of body: edit must not change it or keep it. A member
// matches by its decoded name, so "mod\u0065l" is model. A body that is not
// one valid JSON object is refused.
func editTopLevelMember(body []byte, key string, add bool, edit func(found []byte) ([]byte, error)) ([]byte, error) {
	// The Messages decoder trims Unicode space around the body before it
	// decodes, so a body it accepted may end in space that is not JSON
	// whitespace (a form feed, a no-break space). That tail is left out of
	// the check and is forwarded as it came.
	if !gjson.ValidBytes(bytes.TrimRightFunc(body, unicode.IsSpace)) {
		return nil, errors.New("request body is not valid JSON")
	}
	// The body is viewed as a string without copying it, and the walk below
	// keeps offsets only, so its cost does not grow with a copy of every
	// member (a long messages array) the way decoding them would.
	root := gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body)))
	if !root.IsObject() {
		return nil, errors.New("request body is not a JSON object")
	}
	// Walk every top-level member and remember the span of the last matching
	// value: decoders keep the last duplicate member, so that is the one the
	// gateway read and the one to rewrite.
	start, end, empty := -1, 0, true
	root.ForEach(func(name, value gjson.Result) bool {
		empty = false
		if name.Str == key {
			start, end = value.Index, value.Index+len(value.Raw)
		}
		return true
	})
	var found []byte
	if start >= 0 {
		found = body[start:end]
	}
	if found == nil && !add {
		return body, nil
	}
	value, err := edit(found)
	if err != nil {
		return nil, err
	}
	if found == nil {
		member, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		member = append(append(member, ':'), value...)
		if !empty {
			member = append(member, ',')
		}
		open := root.Index + 1
		return slices.Concat(body[:open], member, body[open:]), nil
	}
	if bytes.Equal(found, value) {
		return body, nil
	}
	return slices.Concat(body[:start], value, body[end:]), nil
}

// slowDownNativeMessages applies the resolved slowdown to a natively relayed
// Messages response, so a slowed model behaves the same on this path as on
// the translated pipeline. A JSON response is read in full first, as the
// translated pipeline reads it, so the wait scales the whole upstream time
// and the body is not left open on the upstream connection meanwhile. A
// stream is paced chunk by chunk on the scaled timeline; every event in it,
// an in-stream error included, keeps its relative timing. Upstream HTTP
// errors relay without a delay, like failed translated calls.
func slowDownNativeMessages(ctx context.Context, workflow *core.Workflow, stream bool, resp *core.PassthroughResponse, started time.Time) error {
	factor := workflowSlowdownFactor(workflow)
	if factor <= 0 || resp == nil || resp.Body == nil || resp.StatusCode >= http.StatusBadRequest {
		return nil
	}
	if stream {
		resp.Body = streaming.NewSlowdownStream(ctx, resp.Body, factor, started)
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return core.NewProviderError(anthropicProviderType, http.StatusBadGateway, "failed to read provider response", err)
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return waitForModelSlowdownFactor(ctx, factor, time.Since(started))
}
