package gateway

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/httpclient"
)

// withAttemptRetryRules attaches the rules of the concrete target one
// provider attempt goes to. Attaching even an empty list matters: without it
// the client would fall back to the primary resolution's rules.
func (o *InferenceOrchestrator) withAttemptRetryRules(ctx context.Context, attempt core.ModelSelector) context.Context {
	return o.withWorkflowRetryRules(ctx, core.GetWorkflow(ctx), attempt)
}

// withWorkflowRetryRules is withAttemptRetryRules for callers that hold the
// request's workflow themselves: an internal call's context may carry none, or
// that of the request it was made for.
func (o *InferenceOrchestrator) withWorkflowRetryRules(ctx context.Context, workflow *core.Workflow, attempt core.ModelSelector) context.Context {
	if httpclient.HasAttemptRetryRules(ctx) {
		return ctx
	}
	resolver, ok := o.modelResolver.(ModelAttemptRetryRulesResolver)
	if !ok || workflow == nil || workflow.Resolution == nil {
		return ctx
	}
	resolved := resolver.ResolveAttemptRetryRules(ctx, workflow.Resolution, attempt)
	return httpclient.WithAttemptRetryRules(ctx, httpclient.AttemptRetryRulesFromUpstream(resolved))
}
