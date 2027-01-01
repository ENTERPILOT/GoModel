package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/realtime"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/usage"
)

// Usage markers gate realtime usage parsing: conversation sessions report usage
// in "response.done" events, transcription sessions in
// "conversation.item.input_audio_transcription.completed" events. A cheap byte
// scan avoids JSON-parsing every audio delta on the relay hot path.
var (
	responseDoneMarker       = []byte(`"response.done"`)
	transcriptionUsageMarker = []byte(`"conversation.item.input_audio_transcription.completed"`)
)

// realtimeService adapts Echo requests to the realtime websocket reverse proxy.
// It stays a thin transport layer: validate, authorize, enforce budget, resolve
// the upstream target (credential injection lives in the provider), then relay
// frames. The realtime event schema is the wire format, so no request or
// response translation happens here; a provider with its own protocol brings a
// translator in its target.
type realtimeService struct {
	provider        core.RoutableProvider
	modelResolver   RequestModelResolver
	modelAuthorizer RequestModelAuthorizer
	budgetChecker   BudgetChecker
	rateLimiter     RateLimiter
	usageLogger     usage.LoggerInterface
	pricingResolver usage.PricingResolver
	calls           *realtime.CallRegistry
	httpClient      *http.Client
	enabled         bool
	allowedOrigins  []string
}

// realtimeRoute carries the resolved routing identity for one session, used to
// label its usage entries and lifecycle logs the same way audio does. endpoint,
// when set, overrides the usage entry endpoint so WebRTC calls are
// distinguishable from websocket sessions. selector is the fully resolved model,
// used to route upstream on the concrete model rather than the requested alias.
// realtimeClassifierBudget tracks unamortized ClassifierCostUSD across the
// billable turns of a single realtime session so a small first turn whose
// savings clamp at zero carries its remaining classifier charge into later turns.
type realtimeClassifierBudget struct {
	mu        sync.Mutex
	remaining float64
}

func newRealtimeClassifierBudget(cost float64) *realtimeClassifierBudget {
	if cost <= 0 {
		return nil
	}
	return &realtimeClassifierBudget{remaining: cost}
}

func (b *realtimeClassifierBudget) claimAll() float64 {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.remaining <= 0 {
		return 0
	}
	claimed := b.remaining
	b.remaining = 0
	return claimed
}

func (b *realtimeClassifierBudget) claimUpTo(maxAmount float64) float64 {
	if b == nil || maxAmount <= 0 {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.remaining <= 0 {
		return 0
	}
	if b.remaining <= maxAmount {
		claimed := b.remaining
		b.remaining = 0
		return claimed
	}
	b.remaining -= maxAmount
	return maxAmount
}

type realtimeRoute struct {
	selector         core.ModelSelector
	model            string
	providerType     string
	providerName     string
	requestID        string
	userPath         string
	sessionID        string
	authKeyID        string
	labels           []string
	endpoint         string
	routePlan        *core.ResolvedRoutePlan
	classifierBudget *realtimeClassifierBudget
}

// Realtime handles GET /v1/realtime, routing by the model query parameter. The
// intent query parameter selects a specialized session type on providers that
// offer one.
func (s *realtimeService) Realtime(c *echo.Context) error {
	return s.handle(c, strings.TrimSpace(c.QueryParam("model")), strings.TrimSpace(c.QueryParam("provider")), strings.TrimSpace(c.QueryParam("intent")))
}

// RealtimeTranslations handles GET /v1/realtime/translations, the dedicated
// endpoint for speech translation sessions. It is the same session flow with the
// intent fixed by the route, mirroring the provider surface clients already
// target.
func (s *realtimeService) RealtimeTranslations(c *echo.Context) error {
	return s.handle(c, strings.TrimSpace(c.QueryParam("model")), strings.TrimSpace(c.QueryParam("provider")), core.RealtimeIntentTranslation)
}

// PassthroughRealtime handles a websocket upgrade on /p/{provider}/v1/realtime
// and /p/{provider}/v1/realtime/translations. It routes by the same model
// resolution as the typed routes, pinning the provider named in the path as the
// resolution hint.
func (s *realtimeService) PassthroughRealtime(c *echo.Context, providerType, intent string) error {
	if intent == "" {
		intent = strings.TrimSpace(c.QueryParam("intent"))
	}
	return s.handle(c, strings.TrimSpace(c.QueryParam("model")), providerType, intent)
}

// handle is the single realtime entry point: gate, resolve+authorize, dial, relay.
// A call_id query parameter attaches to an existing WebRTC/SIP call as a sideband
// channel; the route is recalled from the call registry, or, for a global
// credential, taken from explicit model/provider parameters when the call was
// created elsewhere.
func (s *realtimeService) handle(c *echo.Context, model, providerHint, intent string) error {
	if !s.enabled {
		return handleError(c, core.NewInvalidRequestErrorWithStatus(http.StatusNotImplemented, "realtime sessions are disabled", nil))
	}
	if !explicitCredentialAuthenticated(c.Request().Context()) {
		if err := realtime.ValidateOrigin(c.Request(), s.allowedOrigins); err != nil {
			return handleError(c, core.NewPermissionError(err.Error()))
		}
	}
	router, ok := s.provider.(core.RealtimeRouter)
	if !ok {
		return handleError(c, core.NewInvalidRequestError("realtime is not supported by the current provider router", nil))
	}
	callID := strings.TrimSpace(c.QueryParam("call_id"))
	if model == "" && callID == "" {
		return handleError(c, core.NewInvalidRequestError("model query parameter is required", nil))
	}
	registered := false
	// requested is the model the caller named, which an allowlist may grant
	// as a virtual model. A registered call keeps the name it was created by.
	requested := core.NewRequestedModelSelector(model, providerHint)
	if callID != "" {
		callRoute, ok := s.calls.Lookup(callID)
		// The attach reaches the call with the gateway's provider credential,
		// so a scoped caller may only attach to a call the gateway recorded
		// inside its scope. A call created elsewhere has no known owner.
		if scope := core.AccessScopeFromContext(c.Request().Context()); !scope.Global() && (!ok || !scope.Allows(callRoute.UserPath)) {
			return handleError(c, core.NewNotFoundError("call not found: "+callID))
		}
		switch {
		case ok:
			registered = true
			// The registry is authoritative for gateway-created calls: the attach
			// dials by call_id alone, so a client-supplied model or provider that
			// disagrees with the registered route must not steer model-access or
			// rate-limit checks toward a model the call is not running.
			model = callRoute.Model
			if callRoute.Provider != "" {
				providerHint = callRoute.Provider
			}
			requested = core.NewRequestedModelSelector(model, providerHint)
			if callRoute.RequestedModel != "" {
				requested = core.NewRequestedModelSelector(callRoute.RequestedModel, callRoute.RequestedProvider)
			}
		case model == "":
			return handleError(c, core.NewNotFoundError("unknown call_id; pass model (and provider) query parameters to attach to a call created elsewhere"))
		}
	}

	ctx, route, err := s.prepare(c, requested, model, providerHint)
	if err != nil {
		return handleError(c, err)
	}
	// Translation sessions are priced per second rather than per token, so their
	// usage is labeled with the surface they ran on — the same label the typed
	// route and the intent dial share, and the one the signaling routes use.
	if core.EqualRealtimeIntent(intent, core.RealtimeIntentTranslation) {
		route.endpoint = realtimeTranslationsPath
	}
	// The proxy call blocks for the whole websocket session, so the released
	// concurrency slot spans the session lifetime.
	release, err := enforceRateLimit(c, s.rateLimiter, rateLimitRoute{provider: route.providerName, model: route.model})
	if err != nil {
		return handleError(c, err)
	}
	defer release()
	// Route on the resolved selector: an alias never reaches the provider lookup.
	// The intent asks the provider for a transcription or translation session;
	// the model still resolves routing, access, and usage attribution above.
	target, err := router.RealtimeTarget(ctx, &core.RealtimeRequest{
		Model:    route.selector.Model,
		Provider: route.selector.Provider,
		CallID:   callID,
		Intent:   intent,
	})
	if err != nil {
		return handleError(c, err)
	}
	// Raised by the tap when the session records usage of its own; it decides
	// whether a metered session falls back to billing the audio it relayed.
	var reported atomic.Bool
	tap := s.usageTap(ctx, route, &reported)
	if registered {
		// The gateway created this call and its sideband observer already records
		// usage; tapping the attach session too would double-count every response.
		tap = nil
	}
	// A provider with its own websocket protocol brings a translator that
	// converts the session to and from the OpenAI event schema; without one the
	// frames relay verbatim.
	hooks := realtime.Hooks{OnServerFrame: tap, Translator: target.Translator}
	// A provider that leaves the model out of the upstream URL (OpenAI
	// transcription sessions) asks the gateway to pin the client's in-session
	// model selection to the routed model the caller was authorized for.
	if model := strings.TrimSpace(target.PinSessionModel); model != "" {
		hooks.MapClientFrame = pinTranscriptionModel(model)
	}
	// A session that may report no usage of its own — translation sessions never
	// do, transcription sessions do unless their model omits usage from the
	// completed event — is billed from the audio the gateway relays into it.
	// The audio is metered as it flows, because the session only reveals at its
	// end whether it reported anything, and by then the frames are gone.
	var meter *usage.RealtimeInputAudioMeter
	if target.MeterInputAudio && tap != nil {
		meter = &usage.RealtimeInputAudioMeter{}
		hooks.OnClientFrame = meter.Observe
	}

	err = s.proxy(c, ctx, target, route, hooks)
	billed := reported.Load()
	if tap != nil && s.recordTranslatorUsage(route, target.Translator) {
		billed = true
	}
	s.recordMeteredUsage(route, meter, billed)
	return err
}

// recordTranslatorUsage writes the usage a translator added up from its
// provider's own reports, which never pass the usage tap, and reports whether
// there was any. Such a session is then billed and must not be metered on top.
func (s *realtimeService) recordTranslatorUsage(route realtimeRoute, translator core.RealtimeTranslator) bool {
	reporter, ok := translator.(core.RealtimeUsageReporter)
	if !ok {
		return false
	}
	entry := usage.NewRealtimeTokenEntry(reporter.Usage(), route.requestID, route.model, route.providerType, s.pricingFor(route))
	s.writeUsage(entry, route)
	return entry != nil
}

// recordMeteredUsage writes the single usage entry for a metered session once it
// ends. It is a fallback for sessions that reported no usage of their own, so it
// is their only accounting; a session that relayed no audio produced no billable
// duration and is skipped. A session that did report is already billed by its
// own usage events, and billing the same audio again would double-count it.
//
// The fallback is all or nothing by design. A session that reports usage for
// only part of what it heard leaves the rest unbilled, because the gateway
// cannot tell which audio a partial report already covered, and billing the
// whole session on top of it would overcharge for the part that was reported.
// Undercounting a provider that reports inconsistently is the safer error.
func (s *realtimeService) recordMeteredUsage(route realtimeRoute, meter *usage.RealtimeInputAudioMeter, reported bool) {
	if meter == nil || reported {
		return
	}
	seconds := meter.Seconds()
	if seconds <= 0 {
		return
	}
	entry := usage.NewRealtimeDurationEntry(seconds, route.requestID, route.model, route.providerType, s.pricingFor(route))
	s.writeUsage(entry, route)
}

// prepare resolves and authorizes the model, enforces budget, and stamps the
// request id. It mirrors audioService.prepare so realtime sessions are gated by
// the same model-access and budget rules as the other model endpoints.
// requested is the model the caller named, for the access check; it differs
// from model only on an attach to a registered call, which runs on the
// registered route.
func (s *realtimeService) prepare(c *echo.Context, requested core.RequestedModelSelector, model, providerHint string) (context.Context, realtimeRoute, error) {
	selector, _, plan, err := resolveServiceModelPlan(c.Request().Context(), s.provider, s.modelResolver, model, providerHint)
	if err != nil {
		return nil, realtimeRoute{}, err
	}
	if s.modelAuthorizer != nil {
		if err := s.modelAuthorizer.ValidateModelAccess(c.Request().Context(), requested, selector); err != nil {
			return nil, realtimeRoute{}, err
		}
	}
	providerName := selectorProviderName(s.provider, selector)
	if err := enforceBudget(c, s.budgetChecker, rateLimitRoute{provider: providerName}); err != nil {
		return nil, realtimeRoute{}, err
	}
	requestlog.EnrichEntry(c, selector.Model, "")
	applyRoutePlanResponse(c, plan)

	ctx, requestID := requestContextWithRequestID(c.Request())
	c.SetRequest(c.Request().WithContext(ctx))

	qualified := selector.QualifiedModel()
	var classifierBudget *realtimeClassifierBudget
	if plan != nil && plan.ClassifierCostUSD > 0 {
		classifierBudget = newRealtimeClassifierBudget(plan.ClassifierCostUSD)
	}
	route := realtimeRoute{
		selector:         selector,
		model:            selector.Model,
		providerType:     s.provider.GetProviderType(qualified),
		providerName:     providerName,
		requestID:        requestID,
		userPath:         core.UserPathFromContext(ctx),
		sessionID:        core.SessionIDFromContext(ctx),
		authKeyID:        core.GetAuthKeyID(ctx),
		labels:           core.RequestLabelsFromContext(ctx),
		routePlan:        plan,
		classifierBudget: classifierBudget,
	}
	return ctx, route, nil
}

// proxy injects credentials, relays frames, and logs the session lifecycle. A
// pre-upgrade dial failure becomes a normal HTTP error; once upgraded the
// connection is hijacked and the outcome is logged.
func (s *realtimeService) proxy(c *echo.Context, ctx context.Context, target *core.RealtimeTarget, route realtimeRoute, hooks realtime.Hooks) error {
	if target == nil || strings.TrimSpace(target.URL) == "" {
		return handleError(c, core.NewProviderError(route.providerType, http.StatusBadGateway, "provider returned no realtime target", nil))
	}

	t := realtime.Target{
		URL:              target.URL,
		Headers:          realtimeUpstreamHeaders(ctx, c.Request().Header, target.Headers),
		Subprotocols:     target.Subprotocols,
		HTTPClient:       target.HTTPClient,
		AllowedOrigins:   s.allowedOrigins,
		AllowCrossOrigin: explicitCredentialAuthenticated(ctx),
	}

	slog.Info("realtime session opened", "request_id", route.requestID, "model", route.model, "provider", route.providerType)
	err := realtime.Proxy(c.Response(), c.Request(), t, hooks)

	if de, ok := errors.AsType[*realtime.DialError](err); ok {
		slog.Warn("realtime upstream dial failed", "request_id", route.requestID, "provider", route.providerType, "error", de.Err)
		return handleError(c, core.NewProviderError(route.providerType, http.StatusBadGateway, "failed to connect to realtime upstream", de.Err))
	}
	if err != nil {
		slog.Warn("realtime session closed with error", "request_id", route.requestID, "error", err)
		return nil // connection already hijacked; nothing to write
	}
	slog.Info("realtime session closed", "request_id", route.requestID)
	return nil
}

// usageTap returns a frame observer that records one usage entry per realtime
// usage event ("response.done", or the transcription completed event for
// transcription sessions), or nil when usage tracking is off (so the proxy skips
// the tap entirely). It honors both the global usage setting and per-workflow
// usage policy, mirroring the other streaming paths. usageLogger.Write is
// non-blocking, so the tap runs inline.
//
// reported, when non-nil, is raised as soon as the session records usage of its
// own, which tells a metered session it is already billed and must not be
// metered on top. It is set on the relay goroutine and read after the session
// ends, so it is atomic.
func (s *realtimeService) usageTap(ctx context.Context, route realtimeRoute, reported *atomic.Bool) func([]byte) {
	if s.usageLogger == nil || !s.usageLogger.Config().Enabled {
		return nil
	}
	if workflow := core.GetWorkflow(ctx); workflow != nil && !workflow.UsageEnabled() {
		return nil
	}
	return func(frame []byte) {
		isResponseDone := bytes.Contains(frame, responseDoneMarker)
		if !isResponseDone && !bytes.Contains(frame, transcriptionUsageMarker) {
			return
		}
		pricing := s.pricingFor(route)
		var entry *usage.UsageEntry
		if isResponseDone {
			entry = usage.ExtractFromRealtimeResponseDone(frame, route.requestID, route.model, route.providerType, pricing)
		} else {
			entry = usage.ExtractFromRealtimeTranscriptionCompleted(frame, route.requestID, route.model, route.providerType, pricing)
		}
		// Only billable usage counts as a report. An event that carries no usage
		// object bills nothing, and neither does one whose usage is present but
		// all zeros, so in both cases the session is still unaccounted for and
		// the fallback must remain free to meter the audio it relayed.
		if reported != nil && usage.HasBillableUsage(entry) {
			reported.Store(true)
		}
		s.writeUsage(entry, route)
	}
}

// pricingFor resolves the model pricing used to cost a session's usage entries.
func (s *realtimeService) pricingFor(route realtimeRoute) *core.ModelPricing {
	if s.pricingResolver == nil {
		return nil
	}
	provider := route.providerName
	if provider == "" {
		provider = route.providerType
	}
	return s.pricingResolver.ResolvePricing(route.model, provider)
}

// writeUsage labels a usage entry with the session's routing identity and hands
// it to the logger. It ignores a nil entry so callers can pass the result of an
// extraction that found nothing billable.
func (s *realtimeService) writeUsage(entry *usage.UsageEntry, route realtimeRoute) {
	if entry == nil || s.usageLogger == nil {
		return
	}
	if route.endpoint != "" {
		entry.Endpoint = route.endpoint
	}
	entry.ProviderName = strings.TrimSpace(route.providerName)
	entry.RoutedModel = strings.TrimSpace(route.model)
	entry.UserPath = route.userPath
	entry.SessionID = route.sessionID
	entry.AuthKeyID = route.authKeyID
	entry.Labels = route.labels
	if route.routePlan != nil && (entry.InputTokens > 0 || entry.OutputTokens > 0 || entry.TotalTokens > 0) {
		if src, strat := strings.TrimSpace(route.routePlan.OwnerSource), strings.TrimSpace(route.routePlan.Strategy); src != "" || strat != "" {
			entry.RouteOrigin = &usage.RouteOrigin{Source: src, Strategy: strat}
		}
	}
	if route.routePlan != nil && route.routePlan.BaselineModel != "" {
		pricingProvider := route.providerName
		if pricingProvider == "" {
			pricingProvider = route.providerType
		}
		actualType := usage.ResolveCanonicalProviderType(s.pricingResolver, route.providerType)
		if actualType == "" {
			actualType = usage.ResolveCanonicalProviderType(s.pricingResolver, entry.Provider)
		}
		baselinePricing := usage.ResolveRoutingBaselinePricing(s.pricingResolver, route.routePlan.BaselineModel, pricingProvider)
		baselineType := usage.ResolveRoutingBaselineProviderType(s.pricingResolver, route.routePlan.BaselineModel, actualType)
		usage.ApplyRoutingSavings(entry, route.routePlan.BaselineModel, baselinePricing, 0, baselineType, actualType)
		if usage.HasBillableUsage(entry) {
			claimed := 0.0
			if entry.RoutingCostSaved == nil {
				if route.classifierBudget != nil {
					claimed = route.classifierBudget.claimAll()
				} else if route.routePlan.ClassifierCostUSD > 0 {
					claimed = route.routePlan.ClassifierCostUSD
				}
			} else if *entry.RoutingCostSaved > 0 {
				if route.classifierBudget != nil {
					claimed = route.classifierBudget.claimUpTo(*entry.RoutingCostSaved)
				} else if route.routePlan.ClassifierCostUSD > 0 {
					claimed = route.routePlan.ClassifierCostUSD
				}
			}
			if claimed > 0 {
				usage.ApplyRoutingSavings(entry, route.routePlan.BaselineModel, baselinePricing, claimed, baselineType, actualType)
			}
		}
	}
	s.usageLogger.Write(entry)
}

// realtimeUpstreamHeaders builds the upstream handshake headers: forward the
// client's safe headers (auth and hop-by-hop already stripped), drop the
// websocket handshake headers the dialer regenerates, then overlay the provider
// target headers so injected credentials win.
func realtimeUpstreamHeaders(ctx context.Context, clientHeaders, target http.Header) http.Header {
	h := buildPassthroughHeaders(ctx, clientHeaders)
	if h == nil {
		h = http.Header{}
	}
	for key := range h {
		if strings.HasPrefix(http.CanonicalHeaderKey(key), "Sec-Websocket") {
			h.Del(key)
		}
	}
	// Drop the legacy realtime beta header: the GA endpoint rejects it, so a
	// client that still sends it would otherwise turn a valid session into an
	// upstream dial failure. Providers that need it set it via the target.
	h.Del("OpenAI-Beta")
	for key, values := range target {
		h.Del(key)
		for _, value := range values {
			h.Add(key, value)
		}
	}
	if len(h) == 0 {
		return nil
	}
	return h
}

// isWebSocketUpgrade reports whether the request is a websocket upgrade handshake
// (Connection: Upgrade + Upgrade: websocket, case-insensitive).
func isWebSocketUpgrade(r *http.Request) bool {
	if r == nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for token := range strings.SplitSeq(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
			return true
		}
	}
	return false
}
