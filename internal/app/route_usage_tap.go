package app

import (
	"log/slog"
	"strings"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/usage"
)

type registeredRouteUsageObserver struct {
	name     string
	observer ext.RouteUsageObserver
}

type routeUsageTap struct {
	inner      usage.LoggerInterface
	byStrategy map[string]registeredRouteUsageObserver
}

// wrapUsageLoggerForRouteEngines decorates inner so final provider token and
// prompt-cache usage for requests routed by an ext.RouteEngine is delivered to
// that engine's optional ext.RouteUsageObserver hook. When no registered engine
// implements ext.RouteUsageObserver, inner is returned unchanged with zero overhead.
func wrapUsageLoggerForRouteEngines(inner usage.LoggerInterface, engines []ext.RouteEngine, usageEnabled bool) usage.LoggerInterface {
	if inner == nil || len(engines) == 0 {
		return inner
	}
	byStrategy := make(map[string]registeredRouteUsageObserver)
	for _, engine := range engines {
		observer, ok := engine.(ext.RouteUsageObserver)
		if !ok || observer == nil {
			continue
		}
		strategy := safeEngineStrategy(engine)
		if strategy == "" {
			continue
		}
		byStrategy[strategy] = registeredRouteUsageObserver{
			name:     engineLabel(engine),
			observer: observer,
		}
	}
	if len(byStrategy) == 0 {
		return inner
	}
	if !usageEnabled {
		slog.Warn("route engine usage feedback requires usage tracking, which is disabled; prompt-cache usage callbacks will not fire",
			"hint", "set USAGE_ENABLED=true (usage.enabled) to deliver route usage feedback")
	}
	return &routeUsageTap{
		inner:      inner,
		byStrategy: byStrategy,
	}
}

func safeEngineStrategy(engine ext.RouteEngine) (strategy string) {
	if engine == nil {
		return ""
	}
	defer func() {
		if recover() != nil {
			strategy = ""
		}
	}()
	return strings.ToLower(strings.TrimSpace(engine.Strategy()))
}

func (t *routeUsageTap) Write(entry *usage.UsageEntry) {
	t.observe(entry)
	t.inner.Write(entry)
}

func (t *routeUsageTap) observe(entry *usage.UsageEntry) {
	if entry == nil || entry.Repeated || entry.CacheType != "" || entry.RouteOrigin == nil {
		return
	}
	source := strings.TrimSpace(entry.RouteOrigin.Source)
	strategy := strings.ToLower(strings.TrimSpace(entry.RouteOrigin.Strategy))
	if source == "" || strategy == "" {
		return
	}
	reg, ok := t.byStrategy[strategy]
	if !ok {
		return
	}
	if entry.InputTokens <= 0 && entry.OutputTokens <= 0 && entry.TotalTokens <= 0 && len(entry.RawData) == 0 {
		return
	}

	provider := strings.TrimSpace(entry.ProviderName)
	if provider == "" {
		provider = strings.TrimSpace(entry.Provider)
	}
	model := strings.TrimSpace(entry.RouteOrigin.Model)
	if model == "" {
		model = strings.TrimSpace(entry.RoutedModel)
	}
	if model == "" {
		model = strings.TrimSpace(entry.Model)
	}
	if provider == "" || model == "" {
		return
	}

	logged := usage.UsageLogEntry{
		Provider:     entry.Provider,
		InputTokens:  entry.InputTokens,
		OutputTokens: entry.OutputTokens,
		TotalTokens:  entry.TotalTokens,
		RawData:      entry.RawData,
	}
	uncached, cached, cacheWrite := usage.EntryInputSegments(logged)
	reasoning, included := usage.EntryReasoningTokens(logged)
	outputTokens := int64(max(entry.OutputTokens, 0))
	if !included {
		outputTokens += reasoning
	}
	inputTokens := uncached + cached + cacheWrite
	if inputTokens <= 0 && outputTokens <= 0 && cached <= 0 && cacheWrite <= 0 {
		return
	}

	outcome := ext.RouteUsageOutcome{
		Provider:              provider,
		Model:                 model,
		ProviderType:          strings.TrimSpace(entry.Provider),
		Source:                source,
		SessionID:             strings.TrimSpace(entry.SessionID),
		Endpoint:              strings.TrimSpace(entry.Endpoint),
		InputTokens:           int(inputTokens),
		CachedInputTokens:     int(cached),
		CacheWriteInputTokens: int(cacheWrite),
		OutputTokens:          int(outputTokens),
	}

	defer func() {
		if recover() != nil {
			slog.Error("route engine panicked during observation",
				"engine", reg.name, "event", "route_usage")
		}
	}()
	reg.observer.OnRouteUsage(outcome)
}

// StampBilling implements usage.BillingStamper so response-cost calculation
// continues to reach underlying markup and billability taps.
func (t *routeUsageTap) StampBilling(entry *usage.UsageEntry) {
	usage.StampBilling(t.inner, entry)
}

// SetLivePublisher forwards dashboard live-usage subscriptions to the wrapped logger.
func (t *routeUsageTap) SetLivePublisher(p usage.LiveEventPublisher) {
	if logger, ok := t.inner.(interface {
		SetLivePublisher(usage.LiveEventPublisher)
	}); ok {
		logger.SetLivePublisher(p)
	}
}

func (t *routeUsageTap) Config() usage.Config {
	return t.inner.Config()
}

func (t *routeUsageTap) Close() error {
	return t.inner.Close()
}
