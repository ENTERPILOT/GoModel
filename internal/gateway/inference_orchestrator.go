package gateway

import (
	"context"
	"io"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/streaming"
	"github.com/enterpilot/gomodel/internal/usage"
)

// RouteGate reports whether a provider/model route currently has rate-limit
// capacity. Failover uses it to skip saturated targets; admission at the
// handler layer stays the authoritative check.
type RouteGate interface {
	RouteAvailable(providerName, model string) bool
}

// BudgetGate reports whether a provider still has budget left. Failover uses
// it to skip targets whose provider budget is exhausted; admission at the
// handler layer stays the authoritative check for the primary route.
type BudgetGate interface {
	ProviderWithinBudget(ctx context.Context, providerName string) bool
	// FailoverWithinBudget reports whether a request admitted on the primary
	// provider may fail over to target. Besides target's provider budgets it
	// covers the user-path and label budgets admission skipped when the
	// primary was not billable.
	FailoverWithinBudget(ctx context.Context, primary, target string) bool
}

// InferenceConfig configures translated inference orchestration.
type InferenceConfig struct {
	Provider                 core.RoutableProvider
	ModelResolver            ModelResolver
	ModelAuthorizer          ModelAuthorizer
	WorkflowPolicyResolver   WorkflowPolicyResolver
	FailoverResolver         FailoverResolver
	FailoverPolicy           *FailoverPolicy // Optional: nil applies the default failover policy
	TranslatedRequestPatcher TranslatedRequestPatcher
	ResponsesAttemptPatcher  ResponsesAttemptPatcher  // Optional: per-attempt Responses request adaptation
	ResponsesHistoryResolver ResponsesHistoryResolver // Optional: expands Responses history before the prompt phase
	UsageLogger              usage.LoggerInterface
	PricingResolver          usage.PricingResolver
	RouteGate                RouteGate
	BudgetGate               BudgetGate
	GuardrailsHash           string
}

// InferenceOrchestrator owns translated inference workflow resolution, request
// patching, provider dispatch, failover, usage logging, and cache metadata.
type InferenceOrchestrator struct {
	provider                 core.RoutableProvider
	modelResolver            ModelResolver
	modelAuthorizer          ModelAuthorizer
	workflowPolicyResolver   WorkflowPolicyResolver
	failoverResolver         FailoverResolver
	failoverPolicy           *FailoverPolicy
	translatedRequestPatcher TranslatedRequestPatcher
	responsesAttemptPatcher  ResponsesAttemptPatcher
	responsesHistoryResolver ResponsesHistoryResolver
	usageLogger              usage.LoggerInterface
	pricingResolver          usage.PricingResolver
	routeGate                RouteGate
	budgetGate               BudgetGate
	guardrailsHash           string
}

// NewInferenceOrchestrator creates a translated inference orchestrator.
func NewInferenceOrchestrator(cfg InferenceConfig) *InferenceOrchestrator {
	return &InferenceOrchestrator{
		provider:                 cfg.Provider,
		modelResolver:            cfg.ModelResolver,
		modelAuthorizer:          cfg.ModelAuthorizer,
		workflowPolicyResolver:   cfg.WorkflowPolicyResolver,
		failoverResolver:         cfg.FailoverResolver,
		failoverPolicy:           cfg.FailoverPolicy,
		translatedRequestPatcher: cfg.TranslatedRequestPatcher,
		responsesAttemptPatcher:  cfg.ResponsesAttemptPatcher,
		responsesHistoryResolver: cfg.ResponsesHistoryResolver,
		usageLogger:              cfg.UsageLogger,
		pricingResolver:          cfg.PricingResolver,
		routeGate:                cfg.RouteGate,
		budgetGate:               cfg.BudgetGate,
		guardrailsHash:           cfg.GuardrailsHash,
	}
}

// RequestMeta carries transport-derived metadata into gateway use cases.
type RequestMeta struct {
	RequestID string
	Endpoint  core.EndpointDescriptor
	Workflow  *core.Workflow
}

// PreparedChatRequest is a translated chat request ready for cache lookup or execution.
type PreparedChatRequest struct {
	Context  context.Context
	Request  *core.ChatRequest
	Workflow *core.Workflow
}

// PreparedResponsesRequest is a translated Responses request ready for cache lookup or execution.
type PreparedResponsesRequest struct {
	Context  context.Context
	Request  *core.ResponsesRequest
	Workflow *core.Workflow
}

// PreparedEmbeddingRequest is a translated embeddings request ready for execution.
type PreparedEmbeddingRequest struct {
	Context  context.Context
	Request  *core.EmbeddingRequest
	Workflow *core.Workflow
}

// ExecutionMeta describes the concrete route used for provider execution.
type ExecutionMeta struct {
	ProviderType  string
	ProviderName  string
	Model         string
	FailoverModel string
	ExecutedModel string
	UsedFailover  bool
	Synthetic     bool
}

// ChatCompletionResult is the non-streaming chat completion result.
type ChatCompletionResult struct {
	Response *core.ChatResponse
	Meta     ExecutionMeta
}

// ResponsesResult is the non-streaming Responses API result.
type ResponsesResult struct {
	Response *core.ResponsesResponse
	Meta     ExecutionMeta
}

// ResponseInputTokensResult is the Responses input_tokens utility result.
type ResponseInputTokensResult struct {
	Response *core.ResponseInputTokensResponse
	Meta     ExecutionMeta
}

// ResponseCompactResult is the Responses compact utility result.
type ResponseCompactResult struct {
	Response *core.ResponseCompactResponse
	Meta     ExecutionMeta
}

// EmbeddingResult is the embeddings result.
type EmbeddingResult struct {
	Response *core.EmbeddingResponse
	Meta     ExecutionMeta
}

// StreamResult is a provider SSE stream plus route metadata for observers.
// Stream is intentionally unbuffered so accounting observers can consume the
// provider events before WrapDeliveryStream applies any client-facing delay.
type StreamResult struct {
	Stream io.ReadCloser
	Meta   ExecutionMeta

	slowdownFactor   float64
	inferenceStarted time.Time
	generation       *generationStreamObserver
}

// GenerationObserver returns the stream observer that completes this
// result's generation trace when the stream closes, or nil when the request
// is not traced. Attach it with the other observers of the canonical stream.
func (r *StreamResult) GenerationObserver() streaming.Observer {
	if r == nil || r.generation == nil {
		return nil
	}
	return r.generation
}

// WrapDeliveryStream applies this result's client-facing slowdown after any
// accounting or persistence wrappers have been attached to stream. Usage is
// then recorded ahead of the events delivered, so the cost a response returns
// travels with them: each event is written beside the cost of the usage read
// up to it, not of what was read since.
func (r *StreamResult) WrapDeliveryStream(ctx context.Context, stream io.ReadCloser) io.ReadCloser {
	if r == nil {
		return stream
	}
	if report := usage.CostReportFromContext(ctx); report != nil {
		return streaming.NewSlowdownStreamWithState(ctx, stream, r.slowdownFactor, r.inferenceStarted, report)
	}
	return streaming.NewSlowdownStream(ctx, stream, r.slowdownFactor, r.inferenceStarted)
}
