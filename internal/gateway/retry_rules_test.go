package gateway

import (
	"context"
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requestedStatusResolver answers with one rule whose retry count depends on
// the requested model, so a test can tell which workflow was consulted.
type requestedStatusResolver struct {
	ModelResolver
	maxRetries map[string]int
}

func (r requestedStatusResolver) ResolveAttemptRetryRules(_ context.Context, resolution *core.RequestModelResolution, _ core.ModelSelector) core.UpstreamRetryRules {
	return core.UpstreamRetryRules{{Status: 503, MaxRetries: r.maxRetries[resolution.Requested.Model]}}
}

func TestExecutePassthroughWithFailoverUsesSuppliedWorkflowRetryRules(t *testing.T) {
	parent := &core.Workflow{Resolution: &core.RequestModelResolution{
		Requested: core.NewRequestedModelSelector("parent", ""),
	}}
	for name, ctx := range map[string]context.Context{
		"context without a workflow":     context.Background(),
		"context with a parent workflow": core.WithWorkflow(context.Background(), parent),
	} {
		t.Run(name, func(t *testing.T) {
			o, workflow := failoverTestFixture()
			o.modelResolver = requestedStatusResolver{maxRetries: map[string]int{"internal": 2, "parent": 9}}
			workflow.Resolution.Requested = core.NewRequestedModelSelector("internal", "")
			workflow.Resolution.ResolvedSelector = core.ModelSelector{Provider: "anthropic", Model: "claude"}

			var got [][]httpclient.AttemptRetryRule
			_, _, meta, err := o.ExecutePassthroughWithFailover(ctx, workflow, nil,
				func(ctx context.Context, _ core.ModelSelector, _, _ string) (*core.PassthroughResponse, error) {
					got = append(got, httpclient.AttemptRetryRulesFromContext(ctx))
					if len(got) == 1 {
						return nil, core.NewProviderError("anthropic", http.StatusServiceUnavailable, "down", nil)
					}
					return &core.PassthroughResponse{StatusCode: http.StatusOK}, nil
				})
			require.NoError(t, err)
			require.True(t, meta.UsedFailover)
			want := []httpclient.AttemptRetryRule{{Status: 503, MaxRetries: 2}}
			assert.Equal(t, [][]httpclient.AttemptRetryRule{want, want}, got)
		})
	}
}
