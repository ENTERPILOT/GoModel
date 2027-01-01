package usage

import (
	"bytes"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/streaming"
)

type streamRoutingInfo struct {
	source         string
	strategy       string
	baselineModel  string
	classifierCost float64
}

// StreamUsageObserver extracts usage data from parsed SSE JSON payloads.
type StreamUsageObserver struct {
	logger             LoggerInterface
	pricingResolver    PricingResolver
	cachedEntry        *UsageEntry
	model              string
	provider           string
	providerName       string
	requestID          string
	endpoint           string
	userPath           string
	sessionID          string
	authKeyID          string
	labels             []string
	operation          *core.GenAIOperation
	rewriteSaved       int
	routing            *streamRoutingInfo
	outputTokenCounter *atomic.Int64
	costReport         *CostReport
	// inheritedCost is set while cachedEntry is priced with a cost the
	// provider reported for the token counts of an earlier event.
	inheritedCost bool
	closed        bool
}

func NewStreamUsageObserver(logger LoggerInterface, model, provider, requestID, endpoint string, pricingResolver PricingResolver, userPath ...string) *StreamUsageObserver {
	if logger == nil {
		return nil
	}
	normalizedUserPath := "/"
	if len(userPath) > 0 {
		if normalized, err := core.NormalizeUserPath(userPath[0]); err == nil {
			if normalized != "" {
				normalizedUserPath = normalized
			}
		} else {
			slog.Warn("stream usage observer received invalid user_path; using root fallback", "error", err)
			normalizedUserPath = "/"
		}
	}
	return &StreamUsageObserver{
		logger:          logger,
		pricingResolver: pricingResolver,
		model:           model,
		provider:        provider,
		requestID:       requestID,
		endpoint:        endpoint,
		userPath:        normalizedUserPath,
	}
}

func (o *StreamUsageObserver) SetProviderName(providerName string) {
	if o == nil {
		return
	}
	o.providerName = strings.TrimSpace(providerName)
}

// SetSessionID attaches the detected, user-path-scoped client session.
func (o *StreamUsageObserver) SetSessionID(sessionID string) {
	if o == nil {
		return
	}
	o.sessionID = strings.TrimSpace(sessionID)
}

// SetAuthKeyID attaches the managed auth key that authenticated the request.
func (o *StreamUsageObserver) SetAuthKeyID(authKeyID string) {
	if o == nil {
		return
	}
	o.authKeyID = strings.TrimSpace(authKeyID)
}

// SetLabels attaches the request labels extracted from tagging headers.
func (o *StreamUsageObserver) SetLabels(labels []string) {
	if o == nil {
		return
	}
	o.labels = labels
}

// SetGenAIOperation attaches the request's operation record, read when the
// stream's usage arrives, after the provider call recorded its operation.
func (o *StreamUsageObserver) SetGenAIOperation(operation *core.GenAIOperation) {
	if o == nil {
		return
	}
	o.operation = operation
}

// SetRewriteTokensSaved attaches the request's rewrite savings estimate so
// the usage entry extracted from the stream records it (with its cost, when
// pricing is resolvable).
func (o *StreamUsageObserver) SetRewriteTokensSaved(tokensSaved int) {
	if o == nil || tokensSaved <= 0 {
		return
	}
	o.rewriteSaved = tokensSaved
}

// SetRouteOrigin records the virtual model source and ext.RouteEngine strategy
// that produced the request's routing plan for post-stream usage callbacks.
func (o *StreamUsageObserver) SetRouteOrigin(source, strategy string) {
	if o == nil {
		return
	}
	source = strings.TrimSpace(source)
	strategy = strings.TrimSpace(strategy)
	if source == "" && strategy == "" {
		return
	}
	if o.routing == nil {
		o.routing = &streamRoutingInfo{}
	}
	o.routing.source = source
	o.routing.strategy = strategy
}

// SetRoutingSavings attaches the routing baseline model and internal classifier
// cost so the usage entry extracted from the stream computes net routing savings.
func (o *StreamUsageObserver) SetRoutingSavings(baselineModel string, classifierCostUSD float64) {
	if o == nil {
		return
	}
	baselineModel = strings.TrimSpace(baselineModel)
	if baselineModel == "" && classifierCostUSD == 0 {
		return
	}
	if o.routing == nil {
		o.routing = &streamRoutingInfo{}
	}
	o.routing.baselineModel = baselineModel
	o.routing.classifierCost = classifierCostUSD
}

// SetOutputTokenCounter attaches an atomic counter updated with observed output
// tokens so stream-close telemetry hooks can compute streaming throughput (TPOT).
func (o *StreamUsageObserver) SetOutputTokenCounter(counter *atomic.Int64) {
	if o == nil {
		return
	}
	o.outputTokenCounter = counter
}

// SetCostReport makes the observer report the cost of the usage it has seen
// so far each time an event adds to it, so a stream can carry its cost in the
// event that carries its final usage.
func (o *StreamUsageObserver) SetCostReport(report *CostReport) {
	if o == nil {
		return
	}
	o.costReport = report
}

var usageKeyLiteral = []byte(`"usage"`)

// HasUsageObject reports whether a raw SSE JSON payload contains a "usage"
// member whose value is a JSON object, at any depth. Usage can only be
// extracted from such a member (top-level, or nested under "response" or
// "message"), so stream observers use this to skip decoding every other event.
//
// Matching the key alone is not enough: OpenAI streams sent with
// stream_options.include_usage, which the gateway forces on by default, carry
// "usage":null in every content chunk. Known trade-off: a provider that
// JSON-escapes key characters would slip past this byte scan; no known
// provider does, and covering it would mean decoding every chunk again.
func HasUsageObject(raw []byte) bool {
	rest := raw
	for {
		i := bytes.Index(rest, usageKeyLiteral)
		if i < 0 {
			return false
		}
		rest = rest[i+len(usageKeyLiteral):]
		j := skipJSONSpace(rest, 0)
		if j < len(rest) && rest[j] == ':' {
			j = skipJSONSpace(rest, j+1)
			if j < len(rest) && rest[j] == '{' {
				return true
			}
		}
	}
}

// WithCostOnlyFilter lets a provider opt a JSON response into accounting
// without token counts. Only these responses bypass the usage object filter.
func (o *StreamUsageObserver) WithCostOnlyFilter(filter func(map[string]any) bool) streaming.Observer {
	if filter == nil {
		return o
	}
	return costOnlyObserver{o, filter}
}

type costOnlyObserver struct {
	observer *StreamUsageObserver
	filter   func(map[string]any) bool
}

func (o costOnlyObserver) OnJSONEvent(body map[string]any) {
	o.observer.observe(body, o.filter(body))
}

func (o costOnlyObserver) OnStreamClose() { o.observer.OnStreamClose() }

// WantsJSONEvent reports whether the raw SSE payload can carry usage data.
// This lets the observed stream skip JSON decoding for content-delta chunks.
func (o *StreamUsageObserver) WantsJSONEvent(raw []byte) bool {
	return HasUsageObject(raw)
}

func (o *StreamUsageObserver) OnJSONEvent(chunk map[string]any) {
	o.observe(chunk, false)
}

func (o *StreamUsageObserver) observe(chunk map[string]any, allowCostOnly bool) {
	entry := o.extractUsageFromEvent(chunk, allowCostOnly)
	if entry == nil {
		return
	}
	cached, reportsCost := o.cachedEntry, isProviderReportedCostSource(entry.CostSource)
	o.cachedEntry = o.mergeWithCachedEntry(entry)
	o.inheritedCost = !reportsCost && (o.inheritedCost || inheritsProviderCost(o.cachedEntry, cached))
	if o.inheritedCost {
		// The cost the provider reported for other token counts is not the
		// cost of these, so this event is returned without one, and routing
		// savings derived against that stale TotalCost must not be persisted
		// or recreated during pricing recalculation.
		if o.cachedEntry != nil {
			o.cachedEntry.RoutingCostSaved = nil
			if o.routing != nil && o.routing.baselineModel != "" {
				if o.cachedEntry.RawData == nil {
					o.cachedEntry.RawData = make(map[string]any, 1)
				}
				o.cachedEntry.RawData[rawKeyRoutingInheritedCost] = true
			}
		}
		o.costReport.Forget()
		return
	}
	if o.cachedEntry != nil && len(o.cachedEntry.RawData) > 0 {
		delete(o.cachedEntry.RawData, rawKeyRoutingInheritedCost)
	}
	o.costReport.Record(o.logger, o.cachedEntry)
}

// inheritsProviderCost reports whether entry, merged with cached, is priced
// with a cost the provider reported for the token counts of cached, which
// entry no longer has.
func inheritsProviderCost(entry, cached *UsageEntry) bool {
	return cached != nil && isProviderReportedCostSource(entry.CostSource) &&
		(entry.InputTokens != cached.InputTokens || entry.OutputTokens != cached.OutputTokens)
}

// mergeWithCachedEntry folds usage from an earlier event into the latest one.
// Providers that report usage across events (Anthropic: input tokens in
// message_start, output tokens in the final message_delta) need the pieces
// combined; providers with cumulative usage chunks (OpenAI) are unaffected
// because their later events carry every field. Costs are recomputed when the
// merge changes token counts.
func (o *StreamUsageObserver) mergeWithCachedEntry(entry *UsageEntry) *UsageEntry {
	cached := o.cachedEntry
	if cached == nil {
		return entry
	}

	merged := false
	if entry.InputTokens == 0 && cached.InputTokens > 0 {
		entry.InputTokens = cached.InputTokens
		merged = true
	}
	if entry.OutputTokens == 0 && cached.OutputTokens > 0 {
		entry.OutputTokens = cached.OutputTokens
		merged = true
	}
	if entry.ProviderID == "" {
		entry.ProviderID = cached.ProviderID
	}
	for key, value := range cached.RawData {
		if entry.RawData == nil {
			entry.RawData = make(map[string]any, len(cached.RawData))
		}
		if _, exists := entry.RawData[key]; !exists {
			entry.RawData[key] = value
			merged = true
		}
	}
	if !merged {
		return entry
	}

	if entry.TotalTokens < entry.InputTokens+entry.OutputTokens {
		entry.TotalTokens = entry.InputTokens + entry.OutputTokens
	}
	var pricingArgs []*core.ModelPricing
	var pricing *core.ModelPricing
	if p := o.resolvePricing(entry.Model); p != nil {
		pricingArgs = append(pricingArgs, p)
		pricing = p
	}
	applyUsageCosts(entry, o.provider, o.endpoint, pricingArgs...)
	o.applySavingsAndCounter(entry, pricing)
	return entry
}

func (o *StreamUsageObserver) OnStreamClose() {
	if o.closed {
		return
	}
	o.closed = true
	if o.cachedEntry != nil && o.logger != nil {
		o.logger.Write(o.cachedEntry)
	}
}

func (o *StreamUsageObserver) extractUsageFromEvent(chunk map[string]any, allowCostOnly bool) *UsageEntry {
	providerID, _ := chunk["id"].(string)

	model := o.model
	if m, ok := chunk["model"].(string); ok && m != "" {
		model = m
	}

	usageRaw, ok := chunk["usage"]
	if !ok {
		switch eventType, _ := chunk["type"].(string); eventType {
		case "response.completed", "response.done", "response.incomplete", "response.failed":
			if response, respOK := chunk["response"].(map[string]any); respOK {
				usageRaw, ok = response["usage"]
				if id, idOK := response["id"].(string); idOK && id != "" {
					providerID = id
				}
				if m, modelOK := response["model"].(string); modelOK && m != "" {
					model = m
				}
			}
		case "message_start":
			// Anthropic-native streams report input_tokens (and cache token
			// details) only here, nested under "message"; the final
			// message_delta usually carries just output_tokens. Both events
			// are extracted and merged in OnJSONEvent.
			if message, msgOK := chunk["message"].(map[string]any); msgOK {
				usageRaw, ok = message["usage"]
				if id, idOK := message["id"].(string); idOK && id != "" {
					providerID = id
				}
				if m, modelOK := message["model"].(string); modelOK && m != "" {
					model = m
				}
			}
		}
	}
	if !ok && !allowCostOnly {
		return nil
	}

	usageMap, ok := usageRaw.(map[string]any)
	if !ok && usageRaw != nil {
		return nil
	}

	var inputTokens, outputTokens, totalTokens int
	rawData := make(map[string]any)

	if v, ok := usageMap["prompt_tokens"].(float64); ok {
		inputTokens = int(v)
	}
	if v, ok := usageMap["input_tokens"].(float64); ok {
		inputTokens = int(v)
	}
	if v, ok := usageMap["completion_tokens"].(float64); ok {
		outputTokens = int(v)
	}
	if v, ok := usageMap["output_tokens"].(float64); ok {
		outputTokens = int(v)
	}
	// Gemini's Decisions API names its totals this way.
	if v, ok := usageMap["total_input_tokens"].(float64); ok {
		inputTokens = int(v)
	}
	if v, ok := usageMap["total_output_tokens"].(float64); ok {
		outputTokens = int(v)
	}
	if v, ok := usageMap["total_tokens"].(float64); ok {
		totalTokens = int(v)
	}

	copyExtendedUsageFields(rawData, usageMap)
	copyRootLevelCost(rawData, chunk)
	copyUsageDetailsFields(rawData, usageMap["prompt_tokens_details"], "prompt_")
	copyUsageDetailsFields(rawData, usageMap["input_tokens_details"], "prompt_")
	copyUsageDetailsFields(rawData, usageMap["completion_tokens_details"], "completion_")
	copyUsageDetailsFields(rawData, usageMap["output_tokens_details"], "completion_")
	copyUsageDetailsFields(rawData, usageMap["cache_creation"], "cache_creation_")

	costOnly := inputTokens == 0 && outputTokens == 0 && totalTokens == 0 && !hasAdditiveCacheUsageTokens(rawData)
	if costOnly && !allowCostOnly {
		return nil
	}
	if len(rawData) == 0 {
		rawData = nil
	}

	var pricingArgs []*core.ModelPricing
	if p := o.resolvePricing(model); p != nil {
		pricingArgs = append(pricingArgs, p)
	}

	entry := ExtractFromSSEUsage(
		providerID,
		inputTokens, outputTokens, totalTokens,
		rawData,
		o.requestID, model, o.provider, o.endpoint,
		pricingArgs...,
	)
	if entry != nil {
		if costOnly && !isProviderReportedCostSource(entry.CostSource) {
			return nil
		}
		entry.ProviderName = o.providerName
		entry.RoutedModel = strings.TrimSpace(o.model)
		if o.routing != nil && (o.routing.source != "" || o.routing.strategy != "") {
			entry.RouteOrigin = &RouteOrigin{
				Source:   o.routing.source,
				Strategy: o.routing.strategy,
			}
		}
		entry.Operation = o.operation.Name()
		entry.UserPath = o.userPath
		entry.SessionID = o.sessionID
		entry.AuthKeyID = o.authKeyID
		entry.Labels = o.labels
		var pricing *core.ModelPricing
		if len(pricingArgs) > 0 {
			pricing = pricingArgs[0]
		}
		o.applySavingsAndCounter(entry, pricing)
	}
	return entry
}

func (o *StreamUsageObserver) applySavingsAndCounter(entry *UsageEntry, pricing *core.ModelPricing) {
	if o == nil || entry == nil {
		return
	}
	ApplyRewriteSavings(entry, o.rewriteSaved, pricing)
	if o.routing != nil && o.routing.baselineModel != "" {
		baselinePricing := ResolveRoutingBaselinePricing(o.pricingResolver, o.routing.baselineModel, o.pricingProvider())
		actualType := o.provider
		if o.providerName != "" && strings.EqualFold(o.provider, o.providerName) {
			actualType = ResolveCanonicalProviderType(o.pricingResolver, o.providerName)
		}
		baselineType := ResolveRoutingBaselineProviderType(o.pricingResolver, o.routing.baselineModel, actualType)
		ApplyRoutingSavings(entry, o.routing.baselineModel, baselinePricing, o.routing.classifierCost, baselineType, actualType)
	}
	if o.outputTokenCounter != nil {
		completed := completeOutputTokens(o.provider, entry.InputTokens, entry.OutputTokens, entry.TotalTokens, entry.RawData)
		if completed > 0 {
			o.outputTokenCounter.Store(int64(completed))
		}
	}
}

// StreamOutputTokenObserver records streaming output token counts into an
// atomic counter when usage persistence is disabled, so stream-close routing
// telemetry (TPOT) stays active regardless of usage logging settings.
type StreamOutputTokenObserver struct {
	counter         *atomic.Int64
	provider        string
	lastInputTokens int
}

// NewStreamOutputTokenObserver returns a lightweight SSE observer that updates
// counter from usage events (applying provider-specific reasoning-token rules
// such as xAI chat completions), or nil when counter is nil.
func NewStreamOutputTokenObserver(counter *atomic.Int64, provider string) *StreamOutputTokenObserver {
	if counter == nil {
		return nil
	}
	return &StreamOutputTokenObserver{
		counter:  counter,
		provider: strings.TrimSpace(provider),
	}
}

func (o *StreamOutputTokenObserver) WantsJSONEvent(raw []byte) bool {
	return HasUsageObject(raw)
}

func (o *StreamOutputTokenObserver) OnJSONEvent(chunk map[string]any) {
	if o == nil || o.counter == nil || chunk == nil {
		return
	}
	usageRaw, ok := chunk["usage"]
	if !ok {
		switch eventType, _ := chunk["type"].(string); eventType {
		case "response.completed", "response.done", "response.incomplete", "response.failed":
			if response, respOK := chunk["response"].(map[string]any); respOK {
				usageRaw, ok = response["usage"]
			}
		case "message_start":
			if message, msgOK := chunk["message"].(map[string]any); msgOK {
				usageRaw, ok = message["usage"]
			}
		}
	}
	if !ok {
		return
	}
	usageMap, ok := usageRaw.(map[string]any)
	if !ok {
		return
	}
	inputTokens := 0
	if v, ok := numericUsageValue(usageMap["prompt_tokens"]); ok {
		inputTokens = v
	}
	if v, ok := numericUsageValue(usageMap["input_tokens"]); ok && v > 0 {
		inputTokens = v
	}
	if inputTokens > 0 {
		o.lastInputTokens = inputTokens
	} else {
		inputTokens = o.lastInputTokens
	}
	outputTokens := 0
	if v, ok := numericUsageValue(usageMap["completion_tokens"]); ok {
		outputTokens = v
	}
	if v, ok := numericUsageValue(usageMap["output_tokens"]); ok && v > 0 {
		outputTokens = v
	}
	totalTokens := 0
	if v, ok := numericUsageValue(usageMap["total_tokens"]); ok {
		totalTokens = v
	}
	rawData := make(map[string]any)
	copyExtendedUsageFields(rawData, usageMap)
	copyUsageDetailsFields(rawData, usageMap["completion_tokens_details"], "completion_")
	copyUsageDetailsFields(rawData, usageMap["output_tokens_details"], "completion_")
	completed := completeOutputTokens(o.provider, inputTokens, outputTokens, totalTokens, rawData)
	if completed > 0 {
		o.counter.Store(int64(completed))
	}
}

func (o *StreamOutputTokenObserver) OnStreamClose() {}

func (o *StreamUsageObserver) pricingModel(responseModel string) string {
	if o == nil {
		return strings.TrimSpace(responseModel)
	}
	if model := strings.TrimSpace(o.model); model != "" {
		return model
	}
	return strings.TrimSpace(responseModel)
}

// resolvePricing prices the routed model or, when only it carries pricing,
// the model that answered; see ResolveServedModelPricing.
func (o *StreamUsageObserver) resolvePricing(responseModel string) *core.ModelPricing {
	if o == nil {
		return nil
	}
	return ResolveServedModelPricing(o.pricingResolver, o.pricingModel(responseModel), o.pricingProvider(),
		func() string { return responseModel })
}

func (o *StreamUsageObserver) pricingProvider() string {
	if o == nil {
		return ""
	}
	if providerName := strings.TrimSpace(o.providerName); providerName != "" {
		return providerName
	}
	return strings.TrimSpace(o.provider)
}

// copyRootLevelCost picks up a provider-reported per-request charge published
// at the chunk root rather than inside usage. Eden AI reports cost there, and
// a streamed chunk reaches the observer as raw JSON, so unlike the
// non-streaming path the provider has no opportunity to relocate it first.
//
// A usage-level cost stays authoritative: it is the conventional location, so
// a provider that reports both is taken at its more specific word. The value
// is only ever interpreted as USD for providers that CalculateUsageCost gates
// on, so harvesting it for everyone adds a raw-usage member without changing
// any other provider's cost math.
func copyRootLevelCost(rawData map[string]any, chunk map[string]any) {
	copyProviderCosts(rawData, chunk, true)
}

// copyExtendedUsageFields copies the usage members without a typed home. The
// provider-reported costs among them are the ones providerCostFields lists.
func copyExtendedUsageFields(rawData map[string]any, usageMap map[string]any) {
	copyProviderCosts(rawData, usageMap, false)
	for key, value := range usageMap {
		switch key {
		case "prompt_tokens", "completion_tokens", "total_tokens", "input_tokens", "output_tokens",
			"total_input_tokens", "total_output_tokens",
			"prompt_tokens_details", "completion_tokens_details", "input_tokens_details", "output_tokens_details":
			continue
		case "is_byok":
			if boolValue, ok := value.(bool); ok {
				rawData[key] = boolValue
			}
			continue
		}
		if isProviderCostMember(key) {
			continue
		}
		if numericValue, ok := numericUsageValue(value); ok && numericValue > 0 {
			rawData[key] = numericValue
		}
	}
}

func copyUsageDetailsFields(rawData map[string]any, detailsValue any, prefix string) {
	details, ok := detailsValue.(map[string]any)
	if !ok {
		return
	}

	for key, value := range details {
		numericValue, ok := numericUsageValue(value)
		if !ok || numericValue <= 0 {
			continue
		}

		switch key {
		case "cache_read_input_tokens", "cache_creation_input_tokens":
			rawData[key] = numericValue
		default:
			rawData[prefix+key] = numericValue
		}
	}
}

func numericUsageValue(value any) (int, bool) {
	switch typed := value.(type) {
	case float64:
		return int(typed), true
	case int:
		return typed, true
	case int64:
		return int(typed), true
	default:
		return 0, false
	}
}

// hasAdditiveCacheUsageTokens reports whether rawData carries Anthropic-style
// additive cache token counts that can be nonzero even when uncached
// input_tokens is 0 (e.g. a 100%-cached message_start event).
func hasAdditiveCacheUsageTokens(rawData map[string]any) bool {
	for _, key := range []string{
		"cache_read_input_tokens",
		"cache_creation_input_tokens",
	} {
		if n, ok := numericUsageValue(rawData[key]); ok && n > 0 {
			return true
		}
	}
	return false
}
