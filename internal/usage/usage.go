// Package usage provides token usage tracking for the AI gateway.
// It captures detailed token usage from API responses and stores them for analytics.
package usage

import (
	"context"
	"time"

	"github.com/enterpilot/gomodel/internal/storage"
)

// UsageStore defines the interface for usage storage backends.
// Implementations must be safe for concurrent use.
type UsageStore interface {
	// WriteBatch writes multiple usage entries to storage.
	// This is called by the Logger when flushing buffered entries.
	// An error with a FailedEntryIDs() ([]string, bool) method names the
	// entries that were not stored; the Logger treats the rest as stored.
	WriteBatch(ctx context.Context, entries []*UsageEntry) error

	// Flush forces any pending writes to complete.
	// Called during graceful shutdown.
	Flush(ctx context.Context) error

	// Close releases resources and flushes pending writes.
	Close() error
}

const (
	LiveEventUsageCompleted = "usage.completed"
	LiveEventUsageFailed    = "usage.failed"
	LiveEventUsageFlushed   = "usage.flushed"
)

// LiveEventPublisher receives compact usage snapshots for realtime dashboard
// preview. Implementations must not block request handling.
type LiveEventPublisher interface {
	PublishUsageEvent(eventType string, entry *UsageEntry)
}

// RouteOrigin identifies the virtual model, ext.RouteEngine strategy, and
// executed catalog model ID for a request's ResolvedRoutePlan.
type RouteOrigin struct {
	Source   string
	Strategy string
	Model    string
}

// UsageEntry represents a single token usage record.
type UsageEntry struct {
	// ID is a unique identifier for this usage entry (UUID)
	ID string `json:"id" bson:"_id"`

	// RequestID links to the request log entry (from X-Request-ID header)
	RequestID string `json:"request_id" bson:"request_id"`

	// ProviderID is the provider's response ID (e.g., "chatcmpl-abc123", "msg_xyz")
	ProviderID string `json:"provider_id" bson:"provider_id"`

	// Timestamp is when the request completed
	Timestamp time.Time `json:"timestamp" bson:"timestamp"`

	// Request context
	Model        string `json:"model" bson:"model"`
	Provider     string `json:"provider" bson:"provider"` // canonical provider type used for routing, filters, and pricing
	ProviderName string `json:"provider_name,omitempty" bson:"provider_name,omitempty"`
	Endpoint     string `json:"endpoint" bson:"endpoint"`
	UserPath     string `json:"user_path,omitempty" bson:"user_path,omitempty"`
	SessionID    string `json:"session_id,omitempty" bson:"session_id,omitempty"`
	CacheType    string `json:"cache_type,omitempty" bson:"cache_type,omitempty"`

	// AuthKeyID is the managed auth key that authenticated the request, so
	// spend can be attributed per key. Empty for master-key or unauthenticated
	// traffic.
	AuthKeyID string `json:"auth_key_id,omitempty" bson:"auth_key_id,omitempty"`

	// Labels are request labels extracted from configured tagging headers.
	Labels []string `json:"labels,omitempty" bson:"labels,omitempty"`

	// Standard token counts (normalized across providers)
	InputTokens  int `json:"input_tokens" bson:"input_tokens"`
	OutputTokens int `json:"output_tokens" bson:"output_tokens"`
	TotalTokens  int `json:"total_tokens" bson:"total_tokens"`

	// RawData contains provider-specific extended usage data (JSONB)
	// Examples:
	//   OpenAI: {"cached_tokens": 100, "reasoning_tokens": 50}
	//   Anthropic: {"cache_creation_input_tokens": 200, "cache_read_input_tokens": 150}
	//   Gemini: {"cached_tokens": 100, "thought_tokens": 75, "tool_use_tokens": 25}
	RawData map[string]any `json:"raw_data,omitempty" bson:"raw_data,omitempty"`

	// Cost fields (nil = unknown/model not in list, 0.0 = free)
	InputCost  *float64 `json:"input_cost,omitempty" bson:"input_cost,omitempty"`
	OutputCost *float64 `json:"output_cost,omitempty" bson:"output_cost,omitempty"`
	TotalCost  *float64 `json:"total_cost,omitempty" bson:"total_cost,omitempty"`
	CostSource string   `json:"cost_source,omitempty" bson:"cost_source,omitempty"`

	// CostsCalculationCaveat describes any incomplete aspects of cost calculation.
	// Empty means all token types were fully mapped to pricing data.
	CostsCalculationCaveat string `json:"costs_calculation_caveat,omitempty" bson:"costs_calculation_caveat,omitempty"`

	// RoutedModel is the model the request was routed to when it differs from
	// the answering Model (e.g. gpt-4o-mini answered as gpt-4o-mini-2024-07-18).
	// Markup selection prefers it, as pricing does. Not persisted.
	RoutedModel string `json:"-" bson:"-"`

	// RouteOrigin records the owning virtual model, ext.RouteEngine strategy,
	// and executed catalog model ID for the request's ResolvedRoutePlan so
	// optional ext.RouteUsageObserver hooks receive post-execution cache usage.
	// Kept as a nil pointer on unrouted traffic to avoid allocating route
	// metadata strings on unrouted requests. Not persisted.
	RouteOrigin *RouteOrigin `json:"-" bson:"-"`

	// Operation is the GenAI operation of the provider call that served the
	// entry (core.GenAIOperation), so token metrics name the same operation
	// as the duration metric. Empty when unknown. Not persisted.
	Operation string `json:"-" bson:"-"`

	// Repeated marks an entry this process handed to its logger before: a
	// batch's usage, written again because its marker could not be saved.
	// Storage drops the repeat by ID, and the token and cost metrics skip it.
	// Not persisted.
	Repeated bool `json:"-" bson:"-"`

	// MarkupPercent is the pricing.markups percentage applied on top of
	// TotalCost, and MarkupSelector the selector it came from (nil and empty
	// when no markup rule matched). A pricing.user_path_markups rule is
	// recorded as "<user path>:<selector>", for example "/acme:openai/gpt-5".
	MarkupPercent  *float64 `json:"markup_percent,omitempty" bson:"markup_percent,omitempty"`
	MarkupSelector string   `json:"markup_selector,omitempty" bson:"markup_selector,omitempty"`

	// BilledCost is what the caller is billed for this request: TotalCost plus
	// markup, or zero for a response-cache hit when cache hits are not billed
	// (nil = cost unknown, or the row predates billing).
	BilledCost *float64 `json:"billed_cost,omitempty" bson:"billed_cost,omitempty"`

	// Billable is false when the provider that served the request is
	// configured with billable: false, so its cost is not owed by the caller:
	// the row is billed at zero and user-path and label budgets skip it. nil
	// means billable, the default, so rows written before the field read as
	// billable.
	Billable *bool `json:"billable,omitempty" bson:"billable,omitempty"`

	// RewriteTokensSaved is the prompt tokens that request rewriters (ext
	// extensions, e.g. token compression) estimate they removed from this
	// request before it reached the provider. Zero when no rewriter reported
	// savings.
	RewriteTokensSaved int `json:"rewrite_tokens_saved,omitempty" bson:"rewrite_tokens_saved,omitempty"`

	// RewriteCostSaved is the estimated gross input cost avoided by removing
	// those tokens. It uses the request's observed blended input rate when
	// available, including its provider prompt-cache rate mix while excluding
	// unchanged fixed input charges, and falls back to static model pricing.
	// Prompt-cache changes caused by rewriting are not included
	// (nil = cost unavailable).
	RewriteCostSaved *float64 `json:"rewrite_cost_saved,omitempty" bson:"rewrite_cost_saved,omitempty"`

	// RoutingBaselineModel is the counterfactual baseline model a routing engine
	// recorded for savings attribution, and RoutingCostSaved is the estimated
	// net USD saved versus that baseline (after subtracting classifier cost).
	RoutingBaselineModel string   `json:"routing_baseline_model,omitempty" bson:"routing_baseline_model,omitempty"`
	RoutingCostSaved     *float64 `json:"routing_cost_saved,omitempty" bson:"routing_cost_saved,omitempty"`

	// Stamp marks the batch write that persisted the entry; other replicas
	// read it to show the entry in their live log view. The logger sets it
	// when it flushes, so it is nil until then.
	Stamp *storage.WriteStamp `json:"-" bson:",inline"`

	// billabilityDecided is set once a BillableTap looked the provider up, so
	// an entry stamped for the response is recorded with that decision.
	billabilityDecided bool
}

// Config holds usage tracking configuration
type Config struct {
	// Enabled controls whether usage tracking is active
	Enabled bool

	// EnforceReturningUsageData controls whether to ask streaming providers to return usage data when possible.
	// When true, stream_options: {"include_usage": true} is added for provider paths that support it.
	// Default: true
	EnforceReturningUsageData bool

	// BufferSize is the number of usage entries to buffer before flushing
	BufferSize int

	// FlushInterval is how often to flush buffered entries
	FlushInterval time.Duration

	// StreamDisconnectGrace is how long a provider stream may keep running
	// after its client disconnected, so the usage reported at its end is still
	// recorded. Zero closes the provider stream together with the client.
	StreamDisconnectGrace time.Duration

	// RetentionDays is how long to keep usage data (0 = forever)
	RetentionDays int
}

// DefaultConfig returns a Config with sensible defaults
func DefaultConfig() Config {
	return Config{
		Enabled:                   false,
		EnforceReturningUsageData: true,
		BufferSize:                1000,
		FlushInterval:             5 * time.Second,
		RetentionDays:             90,
	}
}

// IsBillable reports whether the caller owes the entry's cost; see Billable.
func (e *UsageEntry) IsBillable() bool {
	return e == nil || e.Billable == nil || *e.Billable
}

// MarkNonBillable records that the caller does not owe the entry's cost.
func (e *UsageEntry) MarkNonBillable() {
	if e == nil {
		return
	}
	billable := false
	e.Billable = &billable
}
