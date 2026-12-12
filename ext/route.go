package ext

import (
	"context"
	"net/http"
	"time"
)

// CandidateMetadata carries catalog-derived capabilities, limits, benchmarks,
// and per-million-token pricing for one concrete candidate target. Nil pointers
// indicate that the catalog has no value for that field.
type CandidateMetadata struct {
	InputPerMtok       *float64
	CachedInputPerMtok *float64
	OutputPerMtok      *float64
	ContextWindow      *int
	MaxOutputTokens    *int
	ModalitiesInput    []string
	Capabilities       map[string]bool
	BenchmarkElo       *float64
}

// RouteCandidate is one currently viable concrete target offered to a
// RouteEngine. Pricing and capability metadata are copied from the catalog so
// extensions cannot mutate shared gateway state.
type RouteCandidate struct {
	// Provider is the configured provider name (e.g. "openai", "azure-eu").
	Provider string
	// Model is the provider-native model ID (e.g. "gpt-4o").
	Model string
	// Qualified is "provider/model", the stable key routing answers with.
	Qualified string
	// Weight is the operator-configured target weight; 0 means unset (treat as 1).
	Weight float64
	// Meta carries optional per-target extension metadata declared on the virtual model.
	Meta    map[string]any
	Catalog CandidateMetadata
}

// RouteContext provides the request, session, configuration, and candidate pool
// to a RouteEngine during virtual-model resolution.
type RouteContext struct {
	// Source is the virtual model name the request addressed.
	Source string
	// Endpoint is the HTTP request path (e.g. "/v1/chat/completions").
	Endpoint string
	// Operation is the core operation name (e.g. "chat_completions").
	Operation string
	// RawBody is the post-rewrite request body snapshot, when present. Read-only.
	RawBody []byte
	// Header is a credential-redacted clone of the inbound request headers.
	Header http.Header
	// UserPath is the canonical authenticated user path, when present.
	UserPath string
	// RequestID is the correlation ID (X-Request-ID).
	RequestID string
	// SessionID is the detected client session, already scoped by UserPath.
	SessionID string
	// SessionTarget is the qualified target that already served this session
	// when core session affinity is enabled and a pin exists.
	SessionTarget string
	// StrategyConfig is the virtual model's per-route configuration map.
	StrategyConfig map[string]any
	// Candidates are the flattened, catalog-supported, rate-limit-viable leaves.
	Candidates []RouteCandidate
}

// RoutePlan is the ordered execution plan returned by a RouteEngine.
type RoutePlan struct {
	// Primary is the chosen candidate's Qualified "provider/model".
	Primary string
	// Failovers is the ordered list of Qualified failover candidates (excluding Primary).
	Failovers []string
	// BaselineModel is the Qualified counterfactual model used for cost-savings
	// attribution. Leave empty when no savings calculation applies.
	BaselineModel string
	// ClassifierCostUSD is any internal inference cost incurred while deciding.
	ClassifierCostUSD float64
	// ResponseHeaders are merged onto the HTTP response (e.g. X-GoModel-Route-*).
	ResponseHeaders map[string]string
	// Trace is an optional JSON-serializable decision summary attached to the
	// request log. It must never contain secrets, credentials, or raw prompt text.
	Trace any
}

// RouteTarget identifies a provider/model pair as seen by the upstream client layer.
type RouteTarget struct {
	Provider string
	Model    string
}

// Qualified returns the "provider/model" key matching RouteCandidate.Qualified.
func (t RouteTarget) Qualified() string { return t.Provider + "/" + t.Model }

// AttemptHeaderOutcome describes one upstream HTTP attempt once response headers
// (or a transport/breaker error) arrive. For streaming calls Duration measures
// time to stream establishment (TTFT); for non-streaming calls it measures the
// full round-trip including any transport retries.
type AttemptHeaderOutcome struct {
	RouteTarget
	Source     string
	SessionID  string
	Endpoint   string
	StatusCode int
	Duration   time.Duration
	// RetryAfter is the parsed upstream Retry-After / rate-limit reset duration,
	// when the upstream reported one.
	RetryAfter time.Duration
	Stream     bool
	Err        error
}

// StreamCloseOutcome describes the terminal state of a streaming response once
// its body finishes or fails.
type StreamCloseOutcome struct {
	RouteTarget
	Source       string
	SessionID    string
	BodyDuration time.Duration
	OutputTokens int
	Err          error
}

// RouteEngine implements a named virtual-model routing strategy registered via
// ext.Registry.RegisterRouteEngine.
//
// Engines may also implement ext.InferenceAware and ext.SharedStoreAware to
// receive internal inference executors and the shared cluster store.
type RouteEngine interface {
	Name() string
	// Strategy returns the lowercase virtual-model strategy identifier this
	// engine owns (e.g. "intelligent").
	Strategy() string
	// ValidateConfig checks a virtual model's strategy_config and per-target
	// metadata when saved via the admin API or loaded declaratively at startup.
	ValidateConfig(strategyConfig map[string]any, targetMetas []map[string]any) error
	// Route chooses the primary target and ordered failover plan for req.
	// Returning (_, false) fails open to core weighted round-robin.
	Route(ctx context.Context, req RouteContext) (RoutePlan, bool)
	// OnAttemptStart fires before an upstream provider call starts.
	OnAttemptStart(target RouteTarget)
	// OnAttemptHeader fires when upstream response headers or an error arrive.
	OnAttemptHeader(outcome AttemptHeaderOutcome)
	// OnStreamClose fires when a streaming upstream response body closes.
	OnStreamClose(outcome StreamCloseOutcome)
}
