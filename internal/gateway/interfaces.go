// Package gateway contains transport-independent gateway use cases.
package gateway

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestparams"
)

// ModelResolver resolves raw request selectors into concrete model selectors
// before provider execution.
type ModelResolver interface {
	ResolveModel(requested core.RequestedModelSelector) (core.ModelSelector, bool, error)
}

// UserPathModelResolver is an optional ModelResolver that resolves with
// awareness of the effective request user path, so a redirect (alias) can be
// scoped to specific user_paths and fall through to the literal model name for
// callers that do not match. Resolvers that do not implement it are resolved
// unscoped via ResolveModel.
type UserPathModelResolver interface {
	ResolveModelForUserPath(ctx context.Context, requested core.RequestedModelSelector) (core.ModelSelector, bool, error)
}

// RoutedModelResolver is an optional UserPathModelResolver that also returns
// the virtual models the resolution routed through, outermost first, so a
// per-attempt setting can follow the route routing chose where several lead
// to the same concrete model. A nil route means none was recorded.
type RoutedModelResolver interface {
	ResolveModelRouteForUserPath(ctx context.Context, requested core.RequestedModelSelector) (selector core.ModelSelector, route []string, changed bool, err error)
}

// PlannedModelResolver is an optional RoutedModelResolver that also returns
// the ResolvedRoutePlan produced by a registered ext.RouteEngine.
type PlannedModelResolver interface {
	ResolveModelPlanForUserPath(ctx context.Context, requested core.RequestedModelSelector) (selector core.ModelSelector, route []string, plan *core.ResolvedRoutePlan, changed bool, err error)
}

// ModelSlowdownResolver optionally resolves an extra-time factor for a
// requested/resolved model pair. The context carries the effective user path.
type ModelSlowdownResolver interface {
	ResolveSlowdown(context.Context, core.RequestedModelSelector, core.ModelSelector) float64
}

// ModelTimeoutsResolver optionally resolves the per-attempt upstream
// timeouts for a requested/resolved model pair; route is the virtual-model
// path resolution recorded. The context carries the effective user path.
type ModelTimeoutsResolver interface {
	ResolveTimeouts(ctx context.Context, requested core.RequestedModelSelector, resolved core.ModelSelector, route []string) core.UpstreamTimeouts
}

// ModelRetryRulesResolver optionally resolves the per-status upstream retry
// rules for a requested/resolved model pair; route is the virtual-model path
// resolution recorded. The context carries the effective user path.
type ModelRetryRulesResolver interface {
	ResolveRetryRules(ctx context.Context, requested core.RequestedModelSelector, resolved core.ModelSelector, route []string) core.UpstreamRetryRules
}

// ModelAttemptRetryRulesResolver optionally resolves retry rules for one
// concrete provider attempt, including failover targets.
type ModelAttemptRetryRulesResolver interface {
	ResolveAttemptRetryRules(ctx context.Context, resolution *core.RequestModelResolution, attempt core.ModelSelector) core.UpstreamRetryRules
}

// ModelRequestOverridesResolver optionally resolves the operator-forced
// reasoning effort and request parameters for one provider attempt:
// resolution is the request's model resolution and attempt the concrete model
// the attempt goes to. A zero result keeps the client's request. The context
// carries the effective user path.
type ModelRequestOverridesResolver interface {
	ResolveRequestOverrides(ctx context.Context, resolution *core.RequestModelResolution, attempt core.ModelSelector) requestparams.Overrides
}

// FailoverResolver resolves alternate concrete model selectors for a translated
// request after the primary selector has already been resolved.
type FailoverResolver interface {
	ResolveFailovers(resolution *core.RequestModelResolution, op core.Operation) []core.ModelSelector
}

// FailoverRecorder is an optional FailoverResolver capability: it learns
// which failover target served a request after the resolved target failed,
// so the session the request belongs to can stay on that target.
type FailoverRecorder interface {
	RecordFailover(ctx context.Context, resolution *core.RequestModelResolution, served core.ModelSelector)
}

// ModelAuthorizer validates request-scoped access to concrete models.
// requested is the model the request names, so an allowlist that names a
// virtual model grants the models that virtual model routes to; it is the
// zero value when selector is not reached through a request's model name. A
// request that names its provider explicitly bypasses virtual models, so its
// name grants nothing.
type ModelAuthorizer interface {
	ValidateModelAccess(ctx context.Context, requested core.RequestedModelSelector, selector core.ModelSelector) error
	// ValidateProviderAccess checks a request that names a provider but no
	// model against the caller's allowlists.
	ValidateProviderAccess(ctx context.Context, provider string) error
	AllowsModel(ctx context.Context, requested core.RequestedModelSelector, selector core.ModelSelector) bool
	FilterPublicModels(ctx context.Context, models []core.Model) []core.Model
}

// WorkflowPolicyResolver matches persisted workflow versions for requests.
type WorkflowPolicyResolver interface {
	Match(selector core.WorkflowSelector) (*core.ResolvedWorkflowPolicy, error)
}

// TranslatedRequestPatcher applies request-level transforms for translated
// routes after workflow resolution has resolved the concrete execution selector.
type TranslatedRequestPatcher interface {
	PatchChatRequest(ctx context.Context, req *core.ChatRequest) (*core.ChatRequest, error)
	PatchResponsesRequest(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesRequest, error)
}

// SystemOneRequestPatcher is an optional TranslatedRequestPatcher capability:
// it runs the prompt phase over a System One decision request's state.
type SystemOneRequestPatcher interface {
	PatchSystemOneRequest(ctx context.Context, req *core.SystemOneRequest) (*core.SystemOneRequest, error)
}

// GeminiDecisionRequestPatcher is an optional TranslatedRequestPatcher
// capability: it runs the prompt phase over a Gemini Decisions request's
// input.
type GeminiDecisionRequestPatcher interface {
	PatchGeminiDecisionRequest(ctx context.Context, req *core.GeminiDecisionRequest) (*core.GeminiDecisionRequest, error)
}

// DecisionRequestPatcher is an optional TranslatedRequestPatcher capability:
// it runs the prompt phase over an OpenAI Decisions request's input.
type DecisionRequestPatcher interface {
	PatchDecisionRequest(ctx context.Context, req *core.DecisionRequest) (*core.DecisionRequest, error)
}

// PromptContentEditor is an optional TranslatedRequestPatcher capability: it
// reports whether the prompt phase may rewrite the content of this request.
// Only a rewriting prompt phase (anonymization, redaction) needs the replayed
// history of a chained request in its input; a patcher that does not implement
// this interface is assumed to rewrite.
type PromptContentEditor interface {
	EditsPromptContent(ctx context.Context) bool
}

// ResponsesAttemptPatcher adapts a Responses request to the provider one
// attempt is about to reach, after failover has chosen the target. It runs
// for the primary attempt and for every failover attempt with that target's
// provider type, so a field one provider resolves itself (previous_response_id
// on a native Responses provider) can be rewritten only for targets that
// cannot.
type ResponsesAttemptPatcher interface {
	PatchResponsesAttempt(ctx context.Context, req *core.ResponsesRequest, providerType string) (*core.ResponsesRequest, error)
}

// ResponsesHistoryResolver expands the history a Responses request refers to
// (a gateway-managed conversation, a stored previous response) into its
// input. It runs once the workflow is resolved and before the prompt-phase
// patch, so guardrails see every message the provider will receive.
// providerTypes lists the primary target's provider type, then each failover
// target's. The returned context carries whatever the resolver keeps for the
// rest of the request.
type ResponsesHistoryResolver interface {
	ResolveResponsesHistory(ctx context.Context, req *core.ResponsesRequest, providerTypes []string) (context.Context, *core.ResponsesRequest, error)
}

// BatchRequestPreparer rewrites a native batch request before provider
// submission. This keeps batch-specific policy out of provider decorators.
type BatchRequestPreparer interface {
	PrepareBatchRequest(ctx context.Context, providerType string, req *core.BatchRequest) (*core.BatchRewriteResult, error)
}
