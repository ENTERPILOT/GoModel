// Package requestlog provides request logging for the AI gateway.
// It captures request/response metadata and stores it in configurable backends.
package requestlog

import (
	"context"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/goccy/go-json"
	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/storage"
)

// LogStore defines the interface for request log storage backends.
// Implementations must be safe for concurrent use.
type LogStore interface {
	// WriteBatch writes multiple log entries to storage.
	// This is called by the Logger when flushing buffered entries.
	WriteBatch(ctx context.Context, entries []*LogEntry) error

	// Flush forces any pending writes to complete.
	// Called during graceful shutdown.
	Flush(ctx context.Context) error

	// Close releases resources and flushes pending writes.
	Close() error
}

const (
	CacheTypeExact    = "exact"
	CacheTypeSemantic = "semantic"

	AuthMethodAPIKey    = "api_key"
	AuthMethodMasterKey = "master_key"
	AuthMethodNoKey     = "no_key"
	AuthMethodExtension = "extension"
)

const (
	AttemptKindPrimary  = "primary"
	AttemptKindFailover = "failover"
	AttemptKindRetry    = "retry"
)

// Guardrail outcome actions: the plugin decisions plus "failure" for an
// instance that errored instead of deciding.
const (
	GuardrailActionAllow   = "allow"
	GuardrailActionWarn    = "warn"
	GuardrailActionBlock   = "block"
	GuardrailActionRespond = "respond"
	GuardrailActionFailure = "failure"

	GuardrailFailModeOpen   = "open"
	GuardrailFailModeClosed = "closed"

	GuardrailTargetRequest  = "request"
	GuardrailTargetResponse = "response"
)

// LiveEventRequestLogPrefix starts every request log live event type. A live
// stream filters on it without the trailing dot.
const LiveEventRequestLogPrefix = "request_log."

const (
	LiveEventRequestLogStarted   = LiveEventRequestLogPrefix + "started"
	LiveEventRequestLogUpdated   = LiveEventRequestLogPrefix + "updated"
	LiveEventRequestLogStream    = LiveEventRequestLogPrefix + "stream"
	LiveEventRequestLogCompleted = LiveEventRequestLogPrefix + "completed"
	LiveEventRequestLogFailed    = LiveEventRequestLogPrefix + "failed"
	LiveEventRequestLogFlushed   = LiveEventRequestLogPrefix + "flushed"
	LiveEventRequestLogRemoved   = LiveEventRequestLogPrefix + "removed"
)

const maxAttemptErrorMessageLength = 2048

// LiveEventPublisher receives compact request log lifecycle snapshots for realtime
// dashboard preview. Implementations must not block request handling.
type LiveEventPublisher interface {
	PublishRequestLogEvent(eventType string, entry *LogEntry)
}

// LiveEventEmitter is implemented by loggers that can publish request log lifecycle
// previews before the entry is persisted.
type LiveEventEmitter interface {
	PublishLiveEvent(eventType string, entry *LogEntry)
}

// LiveSubscriberReporter is optionally implemented by live publishers (and
// emitters) that can report whether any dashboard subscriber is currently
// connected. Publishers that cannot tell are treated as always subscribed.
type LiveSubscriberReporter interface {
	HasLiveSubscribers() bool
}

// LogEntry represents a single request log entry.
// Core fields are indexed for efficient queries.
type LogEntry struct {
	// pendingRevisions is revision work still running off the request path;
	// CompleteRequestRevisions folds it in before the entry is written.
	pendingRevisions []*pendingRequestRevisions
	// guardrailOutcomes rebuilds Data.Guardrails right before the entry is
	// written: the response and stream phases finish after the handler
	// returned (see EnrichEntryWithGuardrailOutcomes).
	guardrailOutcomes func() []GuardrailOutcomeSnapshot

	// ID is a unique identifier for this log entry (UUID)
	ID string `json:"id" bson:"_id"`

	// Timestamp is when the request started
	Timestamp time.Time `json:"timestamp" bson:"timestamp"`

	// DurationNs is the request duration in nanoseconds
	DurationNs int64 `json:"duration_ns" bson:"duration_ns"`

	// Core fields (indexed for queries)
	RequestedModel    string `json:"requested_model" bson:"requested_model,omitempty"`
	ResolvedModel     string `json:"resolved_model,omitempty" bson:"resolved_model,omitempty"`
	Provider          string `json:"provider" bson:"provider"` // canonical provider type used for routing and filters
	ProviderName      string `json:"provider_name,omitempty" bson:"provider_name,omitempty"`
	AliasUsed         bool   `json:"alias_used,omitempty" bson:"alias_used,omitempty"`
	WorkflowVersionID string `json:"workflow_version_id,omitempty" bson:"workflow_version_id,omitempty"`
	CacheType         string `json:"cache_type,omitempty" bson:"cache_type,omitempty"`
	StatusCode        int    `json:"status_code" bson:"status_code"`

	// Extracted fields for efficient filtering (indexed in relational DBs)
	RequestID   string `json:"request_id,omitempty" bson:"request_id,omitempty"`
	PrincipalID string `json:"principal_id,omitempty" bson:"principal_id,omitempty"`
	AuthKeyID   string `json:"auth_key_id,omitempty" bson:"auth_key_id,omitempty"`
	AuthMethod  string `json:"auth_method,omitempty" bson:"auth_method,omitempty"`
	ClientIP    string `json:"client_ip,omitempty" bson:"client_ip,omitempty"`
	Method      string `json:"method,omitempty" bson:"method,omitempty"`
	Path        string `json:"path,omitempty" bson:"path,omitempty"`
	UserPath    string `json:"user_path,omitempty" bson:"user_path,omitempty"`
	SessionID   string `json:"session_id,omitempty" bson:"session_id,omitempty"`
	Stream      bool   `json:"stream,omitempty" bson:"stream,omitempty"`
	ErrorType   string `json:"error_type,omitempty" bson:"error_type,omitempty"`

	// Data contains flexible request/response information as JSON
	Data *LogData `json:"data,omitempty" bson:"data,omitempty"`

	// Stamp marks the batch write that persisted the entry; other replicas
	// read it to show the entry in their live log view. The logger sets it
	// when it flushes, so it is nil until then.
	Stamp *storage.WriteStamp `json:"-" bson:",inline"`
}

// LogData contains flexible request/response information.
// Fields that are commonly filtered are stored as columns in LogEntry.
// This struct contains the remaining flexible data.
type LogData struct {
	// Identity
	UserAgent  string `json:"user_agent,omitempty" bson:"user_agent,omitempty"`
	APIKeyHash string `json:"api_key_hash,omitempty" bson:"api_key_hash,omitempty"`
	// EventType identifies non-request security lifecycle entries written
	// through the extension authentication event recorder.
	EventType string `json:"event_type,omitempty" bson:"event_type,omitempty"`

	// Labels are request labels extracted from configured tagging headers.
	Labels []string `json:"labels,omitempty" bson:"labels,omitempty"`

	// WorkflowFeatures captures the request-time effective workflow features
	// after runtime caps were applied. This keeps request log views historically accurate
	// even if the active process config changes later.
	WorkflowFeatures *WorkflowFeaturesSnapshot `json:"workflow_features,omitempty" bson:"workflow_features,omitempty"`

	// Failover captures runtime redirect details when translated execution
	// moved from the primary selector to a configured failover target.
	Failover *FailoverSnapshot `json:"failover,omitempty" bson:"failover,omitempty"`

	// Attempts captures provider calls made for this logical request. SQL
	// stores split this into request_log_attempts; Mongo stores it embedded.
	Attempts []AttemptSnapshot `json:"attempts,omitempty" bson:"attempts,omitempty"`

	// RequestRevisions captures the ingress request-rewrite chain: one entry
	// per registered rewriter that ran, in application order, followed by the
	// prompt-guardrail steps. Rewriters that changed the body carry the
	// rewritten body; those that left it alone are recorded with NoChange so
	// the request log still shows the step ran. Each prompt guardrail that
	// edited the prompt is a changed revision, in step order, carrying the
	// request as it stood right after that step (the next step's input) with
	// its sizes; one that objected (warn, block, respond) or failed without
	// editing is a NoChange entry carrying the decision, and a silent allow
	// leaves no entry. RequestBody always remains the original client
	// request; the last changed revision is what was forwarded downstream —
	// when every step was a no-op there is no such revision and the original
	// body is what went upstream.
	RequestRevisions []RequestRevisionSnapshot `json:"request_revisions,omitempty" bson:"request_revisions,omitempty"`

	// Guardrails records the outcome of every guardrail (plugin instance)
	// that ran for the request, in execution order across the prompt,
	// response and stream phases: what each decided, whether it edited the
	// request or response, and how it failed. It is the decision trail;
	// RequestRevisions is the body trail. A configured step without an
	// outcome did not run (an earlier block, a cache hit).
	Guardrails []GuardrailOutcomeSnapshot `json:"guardrails,omitempty" bson:"guardrails,omitempty"`

	// RoutingTrace holds an optional, JSON-serializable decision summary
	// produced by a registered ext.RouteEngine. It must never carry secrets
	// or raw prompt text.
	RoutingTrace any `json:"routing_trace,omitempty" bson:"routing_trace,omitempty"`

	// Request parameters
	Temperature *float64 `json:"temperature,omitempty" bson:"temperature,omitempty"`
	MaxTokens   *int     `json:"max_tokens,omitempty" bson:"max_tokens,omitempty"`

	// Error details (message can be long, so kept in JSON)
	ErrorMessage string `json:"error_message,omitempty" bson:"error_message,omitempty"`
	ErrorCode    string `json:"error_code,omitempty" bson:"error_code,omitempty"`
	// ErrorProvider names the upstream provider an error came from; empty when
	// the gateway itself raised the error (authentication, validation, budget,
	// ...), which tells a provider's 401 apart from a rejected gateway key.
	ErrorProvider string `json:"error_provider,omitempty" bson:"error_provider,omitempty"`

	// Optional headers (when LOGGING_LOG_HEADERS=true)
	// Sensitive headers are auto-redacted
	RequestHeaders  map[string]string `json:"request_headers,omitempty" bson:"request_headers,omitempty"`
	ResponseHeaders map[string]string `json:"response_headers,omitempty" bson:"response_headers,omitempty"`

	// Optional bodies (when LOGGING_LOG_BODIES=true). Captured JSON is kept
	// as json.RawMessage; other captures (string fallbacks, audio/image logs,
	// stream-built responses) keep their own types. The MongoDB writer decodes
	// raw JSON into documents so they stay queryable — see body.go.
	RequestBody  any `json:"request_body,omitempty" bson:"request_body,omitempty"`
	ResponseBody any `json:"response_body,omitempty" bson:"response_body,omitempty"`

	// Body capture status flags (set when body exceeds 1MB limit)
	RequestBodyTooBigToHandle  bool `json:"request_body_too_big_to_handle,omitempty" bson:"request_body_too_big_to_handle,omitempty"`
	ResponseBodyTooBigToHandle bool `json:"response_body_too_big_to_handle,omitempty" bson:"response_body_too_big_to_handle,omitempty"`
}

// WorkflowFeaturesSnapshot stores the effective workflow feature state that
// applied to one request. Fields intentionally do not use omitempty so "false"
// remains explicit once the snapshot exists.
type WorkflowFeaturesSnapshot struct {
	Cache       bool `json:"cache" bson:"cache"`
	RequestLogs bool `json:"request_logs" bson:"request_logs"`
	Usage       bool `json:"usage" bson:"usage"`
	Budget      bool `json:"budget" bson:"budget"`
	Guardrails  bool `json:"guardrails" bson:"guardrails"`
	Failover    bool `json:"failover" bson:"failover"`
}

// workflowFeaturesSnapshotWire is WorkflowFeaturesSnapshot as JSON and BSON.
// The request_logs flag was named audit through v0.2.5, and dashboards and
// replicas of that version read only audit, so both keys are written to the
// API and to storage. request_logs wins when both are read; entries stored by
// v0.2.5 and earlier carry audit alone.
type workflowFeaturesSnapshotWire struct {
	Cache       bool  `json:"cache" bson:"cache"`
	RequestLogs *bool `json:"request_logs,omitempty" bson:"request_logs,omitempty"`
	Audit       *bool `json:"audit,omitempty" bson:"audit,omitempty"`
	Usage       bool  `json:"usage" bson:"usage"`
	Budget      bool  `json:"budget" bson:"budget"`
	Guardrails  bool  `json:"guardrails" bson:"guardrails"`
	Failover    bool  `json:"failover" bson:"failover"`
}

func (s WorkflowFeaturesSnapshot) wire() workflowFeaturesSnapshotWire {
	return workflowFeaturesSnapshotWire{
		Cache:       s.Cache,
		RequestLogs: &s.RequestLogs,
		Audit:       &s.RequestLogs, // deprecated alias: drop this line to stop writing it
		Usage:       s.Usage,
		Budget:      s.Budget,
		Guardrails:  s.Guardrails,
		Failover:    s.Failover,
	}
}

func (w workflowFeaturesSnapshotWire) snapshot() WorkflowFeaturesSnapshot {
	return WorkflowFeaturesSnapshot{
		Cache:       w.Cache,
		RequestLogs: core.RequestLogsFlag(w.RequestLogs, w.Audit),
		Usage:       w.Usage,
		Budget:      w.Budget,
		Guardrails:  w.Guardrails,
		Failover:    w.Failover,
	}
}

// MarshalJSON writes request_logs and its deprecated alias audit.
func (s WorkflowFeaturesSnapshot) MarshalJSON() ([]byte, error) { return json.Marshal(s.wire()) }

// UnmarshalJSON reads request_logs, falling back to its deprecated alias audit.
func (s *WorkflowFeaturesSnapshot) UnmarshalJSON(data []byte) error {
	var wire workflowFeaturesSnapshotWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*s = wire.snapshot()
	return nil
}

// MarshalBSON writes request_logs and its deprecated alias audit.
func (s WorkflowFeaturesSnapshot) MarshalBSON() ([]byte, error) { return bson.Marshal(s.wire()) }

// UnmarshalBSON reads request_logs, falling back to its deprecated alias audit.
func (s *WorkflowFeaturesSnapshot) UnmarshalBSON(data []byte) error {
	var wire workflowFeaturesSnapshotWire
	if err := bson.Unmarshal(data, &wire); err != nil {
		return err
	}
	*s = wire.snapshot()
	return nil
}

// FailoverSnapshot stores the runtime failover selection used for one request.
// The target model is the configured failover selector, not the model echoed by
// the provider response body.
type FailoverSnapshot struct {
	TargetModel string `json:"target_model,omitempty" bson:"target_model,omitempty"`
}

// RequestRevisionSnapshot records one ingress rewrite of the request body,
// so operators can trace how a request changed on its way to the provider.
type RequestRevisionSnapshot struct {
	Seq         int    `json:"seq" bson:"seq"`
	Rewriter    string `json:"rewriter" bson:"rewriter"`
	BytesBefore int    `json:"bytes_before" bson:"bytes_before"`
	BytesAfter  int    `json:"bytes_after" bson:"bytes_after"`

	// TokensSaved is the rewriter-reported estimate of prompt tokens this
	// revision saved (e.g. token compression); zero when the rewriter does
	// not report savings.
	TokensSaved int `json:"tokens_saved,omitempty" bson:"tokens_saved,omitempty"`

	// Body is the request body after this revision (the raw JSON, or a string
	// when not valid JSON — see body.go). Populated only when body logging is
	// enabled and the body is within the capture limit.
	Body any `json:"body,omitempty" bson:"body,omitempty"`

	// Detail is an optional rewriter-provided structured summary of what
	// changed (for example a compression block report).
	Detail any `json:"detail,omitempty" bson:"detail,omitempty"`

	// NoChange marks a rewriter that ran and left the body untouched. Such
	// revisions record the step for operators — BytesAfter equals BytesBefore,
	// Body is empty and TokensSaved is zero, though Detail may explain why
	// nothing changed — but are not part of the chain that produced the
	// forwarded request. Absent on entries written before no-change steps were
	// tracked, which is why the flag is positive: an old revision always
	// changed the body.
	NoChange bool `json:"no_change,omitempty" bson:"no_change,omitempty"`
}

// GuardrailOutcomeSnapshot stores the outcome of one guardrail instance for
// one request. Detail is the plugin's own request log summary and must not contain
// secrets; the admin list projection and live previews leave it out.
type GuardrailOutcomeSnapshot struct {
	Seq      int    `json:"seq" bson:"seq"`
	Phase    string `json:"phase" bson:"phase"`
	Step     int    `json:"step,omitempty" bson:"step,omitempty"`
	Instance string `json:"instance" bson:"instance"`
	Type     string `json:"type,omitempty" bson:"type,omitempty"`
	// Action is the decision (allow, warn, block, respond) or "failure" when
	// the instance errored; FailMode then says whether the chain carried on
	// ("open") or the request failed ("closed").
	Action   string `json:"action" bson:"action"`
	Code     string `json:"code,omitempty" bson:"code,omitempty"`
	Message  string `json:"message,omitempty" bson:"message,omitempty"`
	Detail   any    `json:"detail,omitempty" bson:"detail,omitempty"`
	Error    string `json:"error,omitempty" bson:"error,omitempty"`
	FailMode string `json:"fail_mode,omitempty" bson:"fail_mode,omitempty"`
	// Edited reports that the instance changed the request (prompt phase)
	// or the response (response and stream phases); Target names which.
	Edited bool   `json:"edited,omitempty" bson:"edited,omitempty"`
	Target string `json:"target,omitempty" bson:"target,omitempty"`
	// ReplacedEvents and DroppedEvents count the stream events an in-flight
	// stream instance rewrote or withheld.
	ReplacedEvents int   `json:"replaced_events,omitempty" bson:"replaced_events,omitempty"`
	DroppedEvents  int   `json:"dropped_events,omitempty" bson:"dropped_events,omitempty"`
	DurationNs     int64 `json:"duration_ns,omitempty" bson:"duration_ns,omitempty"`
}

// AttemptSnapshot stores one external provider attempt made for a logical
// request. It intentionally stores structured errors, not raw upstream bodies.
type AttemptSnapshot struct {
	Seq          int       `json:"seq" bson:"seq"`
	Kind         string    `json:"kind" bson:"kind"`
	ProviderType string    `json:"provider_type,omitempty" bson:"provider_type,omitempty"`
	ProviderName string    `json:"provider_name,omitempty" bson:"provider_name,omitempty"`
	Model        string    `json:"model,omitempty" bson:"model,omitempty"`
	StatusCode   int       `json:"status_code,omitempty" bson:"status_code,omitempty"`
	Success      bool      `json:"success" bson:"success"`
	ErrorType    string    `json:"error_type,omitempty" bson:"error_type,omitempty"`
	ErrorCode    string    `json:"error_code,omitempty" bson:"error_code,omitempty"`
	ErrorMessage string    `json:"error_message,omitempty" bson:"error_message,omitempty"`
	StartedAt    time.Time `json:"started_at" bson:"started_at,omitempty"`
	DurationNs   int64     `json:"duration_ns,omitempty" bson:"duration_ns,omitempty"`

	// ResponseBody and ResponseHeaders capture the raw upstream error response
	// of a failed attempt. ResponseBody is the parsed JSON (or a string when the
	// body is not JSON); ResponseHeaders is redacted. Both are populated only
	// when request log body/header logging is enabled.
	ResponseBody    any               `json:"response_body,omitempty" bson:"response_body,omitempty"`
	ResponseHeaders map[string]string `json:"response_headers,omitempty" bson:"response_headers,omitempty"`
}

// marshalLogData marshals the Data field to JSON for SQL storage.
// Returns nil if data is nil, or "{}" if marshaling fails.
// This is used by PostgreSQL and SQLite stores.
func marshalLogData(data *LogData, entryID string) []byte {
	if data == nil {
		return nil
	}
	data = data.withoutAttempts()
	// HTML escaping would write each "<", ">" and "&" as six bytes, so a
	// caller could store six times what the capture limits count.
	dataJSON, err := json.MarshalWithOption(data, json.DisableHTMLEscape())
	if err != nil {
		slog.Warn("failed to marshal log data", "error", err, "id", entryID)
		return []byte("{}")
	}
	return dataJSON
}

func (d *LogData) withoutAttempts() *LogData {
	if d == nil || len(d.Attempts) == 0 {
		return d
	}
	clean := *d
	clean.Attempts = nil
	return &clean
}

func requestLogAttempts(entry *LogEntry) []AttemptSnapshot {
	if entry == nil || entry.Data == nil || len(entry.Data.Attempts) == 0 {
		return nil
	}
	return normalizeAttemptSnapshots(entry.Data.Attempts)
}

func normalizeAttemptSnapshots(attempts []AttemptSnapshot) []AttemptSnapshot {
	if len(attempts) == 0 {
		return nil
	}
	normalized := make([]AttemptSnapshot, 0, len(attempts))
	for _, attempt := range attempts {
		attempt.Kind = normalizeAttemptKind(attempt.Kind)
		if attempt.Kind == "" {
			continue
		}
		if attempt.Seq <= 0 {
			attempt.Seq = len(normalized) + 1
		}
		attempt.ProviderType = strings.TrimSpace(attempt.ProviderType)
		attempt.ProviderName = strings.TrimSpace(attempt.ProviderName)
		attempt.Model = strings.TrimSpace(attempt.Model)
		attempt.ErrorType = strings.TrimSpace(attempt.ErrorType)
		attempt.ErrorCode = strings.TrimSpace(attempt.ErrorCode)
		attempt.ErrorMessage = truncateAttemptErrorMessage(strings.TrimSpace(attempt.ErrorMessage))
		normalized = append(normalized, attempt)
	}
	return normalized
}

// normalizeGuardrailOutcomes trims the outcomes, drops those without an
// instance or action, numbers them in order and bounds the error text.
func normalizeGuardrailOutcomes(outcomes []GuardrailOutcomeSnapshot) []GuardrailOutcomeSnapshot {
	if len(outcomes) == 0 {
		return nil
	}
	normalized := make([]GuardrailOutcomeSnapshot, 0, len(outcomes))
	for _, outcome := range outcomes {
		outcome.Instance = strings.TrimSpace(outcome.Instance)
		outcome.Action = normalizeGuardrailAction(outcome.Action)
		if outcome.Instance == "" || outcome.Action == "" {
			continue
		}
		outcome.Seq = len(normalized) + 1
		outcome.Phase = strings.ToLower(strings.TrimSpace(outcome.Phase))
		outcome.Type = strings.TrimSpace(outcome.Type)
		outcome.Code = strings.TrimSpace(outcome.Code)
		outcome.Message = strings.TrimSpace(outcome.Message)
		outcome.Error = truncateAttemptErrorMessage(strings.TrimSpace(outcome.Error))
		if outcome.Action != GuardrailActionFailure {
			outcome.FailMode = ""
		}
		if !outcome.Edited {
			outcome.Target = ""
		}
		normalized = append(normalized, outcome)
	}
	return normalized
}

func normalizeGuardrailAction(action string) string {
	switch strings.ToLower(strings.TrimSpace(action)) {
	case GuardrailActionAllow, "":
		return GuardrailActionAllow
	case GuardrailActionWarn:
		return GuardrailActionWarn
	case GuardrailActionBlock:
		return GuardrailActionBlock
	case GuardrailActionRespond:
		return GuardrailActionRespond
	case GuardrailActionFailure:
		return GuardrailActionFailure
	default:
		return ""
	}
}

func normalizeAttemptKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case AttemptKindPrimary:
		return AttemptKindPrimary
	case AttemptKindFailover:
		return AttemptKindFailover
	case AttemptKindRetry:
		return AttemptKindRetry
	default:
		return ""
	}
}

func truncateAttemptErrorMessage(message string) string {
	if len(message) <= maxAttemptErrorMessageLength {
		return message
	}
	// Back the cut off the byte limit to the nearest rune boundary so a
	// multi-byte rune (common in non-ASCII provider errors) is never split into
	// invalid UTF-8, which would be mangled when JSON-marshaled for storage.
	cut := maxAttemptErrorMessageLength
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut]
}

func normalizeCacheType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case CacheTypeExact:
		return CacheTypeExact
	case CacheTypeSemantic:
		return CacheTypeSemantic
	default:
		return ""
	}
}

func displayRequestLogProviderName(providerName, provider string) string {
	if trimmed := strings.TrimSpace(providerName); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(provider)
}

// RedactHeaders redacts credential headers (isSensitiveHeader) from a header
// map. Values are replaced with "[REDACTED]" to prevent leaking secrets. The
// original map is not modified; a new map is returned.
func RedactHeaders(headers map[string]string) map[string]string {
	if headers == nil {
		return nil
	}

	result := make(map[string]string, len(headers))
	for key, value := range headers {
		result[key] = redactHeaderValue(key, value)
	}
	return result
}

// redactHeaderValue returns the request-log-safe value of one header.
func redactHeaderValue(key, value string) string {
	if isSensitiveHeader(key) {
		return "[REDACTED]"
	}
	// Any header can carry a URL: proxies copy the original path and query into
	// X-Original-URL, X-Forwarded-Uri and similar. Values without "?" return as is.
	return core.RedactSensitiveURLQuery(value)
}

// Config holds request logging configuration
type Config struct {
	// Enabled controls whether request logging is active
	Enabled bool

	// LogBodies enables logging of full request/response bodies
	LogBodies bool

	// LogAudioBodies refines LogBodies for audio endpoints (base64 audio for
	// /v1/audio/speech, upload metadata for transcriptions). Requires LogBodies:
	// when LogBodies is off no audio body is captured; when LogBodies is on but
	// this is off, audio responses are recorded as a lightweight placeholder.
	LogAudioBodies bool

	// LogImageInputs and LogImageOutputs refine LogBodies for the image
	// endpoints: uploaded edit sources/masks and generated images are embedded
	// as base64 only when the matching flag is on (LOGGING_LOG_IMAGE_BODIES
	// plus its scope). Image metadata and hosted URLs are always kept.
	LogImageInputs  bool
	LogImageOutputs bool

	// LogEmbeddingBodies refines LogBodies for embeddings endpoints, including
	// provider passthrough calls to one. Requires LogBodies: when LogBodies is
	// on but this is off, embedding entries keep their metadata and drop the
	// request and response bodies.
	LogEmbeddingBodies bool

	// LogRevisionBodies refines LogBodies for the request-revision chain:
	// only when both are enabled does each rewriter and each prompt
	// guardrail that changed the body store its rewritten copy. Revision
	// metadata is always kept.
	LogRevisionBodies bool

	// LogGuardrailSteps records each editing prompt guardrail as its own
	// revision (see LogData.RequestRevisions); off, the chain's edits are
	// one revision carrying the request as forwarded.
	LogGuardrailSteps bool

	// LogHeaders enables logging of request/response headers
	LogHeaders bool

	// BufferSize is the number of log entries to buffer before flushing
	BufferSize int

	// FlushInterval is how often to flush buffered logs
	FlushInterval time.Duration

	// RetentionDays is how long to keep logs (0 = forever)
	RetentionDays int

	// OnlyModelInteractions limits logging to AI model endpoints only
	// When true, only paths matched by core.IsModelInteractionPath are logged
	OnlyModelInteractions bool

	// APIKeyHashSecret keys LogData.APIKeyHash. It is generated once per
	// deployment and kept in the database, so the fingerprint of a key is
	// stable across restarts and replicas. Empty leaves the fingerprint out.
	APIKeyHashSecret string
}
