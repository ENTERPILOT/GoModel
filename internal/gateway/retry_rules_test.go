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

type utilityCaptureProvider struct {
	namedRouteProvider
}

func (utilityCaptureProvider) CountResponseInputTokens(context.Context, string, *core.ResponsesRequest) (*core.ResponseInputTokensResponse, error) {
	return nil, nil
}

func (utilityCaptureProvider) CompactResponse(context.Context, string, *core.ResponsesRequest) (*core.ResponseCompactResponse, error) {
	return nil, nil
}

// attemptStatusResolver answers with one rule whose retry count depends on
// the concrete attempt target, so a test can tell primary and failover apart.
type attemptStatusResolver struct {
	ModelResolver
}

func (r attemptStatusResolver) ResolveAttemptRetryRules(_ context.Context, _ *core.RequestModelResolution, attempt core.ModelSelector) core.UpstreamRetryRules {
	maxRetries := 2
	if attempt.Model == "gpt-5" {
		maxRetries = 7
	}
	return core.UpstreamRetryRules{{Status: http.StatusServiceUnavailable, MaxRetries: maxRetries}}
}

func TestExecuteResponsesUtilityUsesAttemptRetryRules(t *testing.T) {
	o, workflow := failoverTestFixture()
	o.modelResolver = attemptStatusResolver{}
	o.provider = utilityCaptureProvider{}
	workflow.ProviderType = "anthropic"
	workflow.Resolution.ResolvedSelector = core.ModelSelector{Provider: "anthropic", Model: "claude"}
	workflow.Resolution.ProviderName = "anthropic"

	var got [][]httpclient.AttemptRetryRule
	invoke := func(_ core.NativeResponseUtilityRoutableProvider, ctx context.Context, _ string, _ *core.ResponsesRequest) (*core.ResponseInputTokensResponse, error) {
		got = append(got, httpclient.AttemptRetryRulesFromContext(ctx))
		if len(got) == 1 {
			return nil, core.NewProviderError("anthropic", http.StatusServiceUnavailable, "down", nil)
		}
		return &core.ResponseInputTokensResponse{}, nil
	}

	resp, meta, err := executeResponsesUtility(o, context.Background(), workflow, &core.ResponsesRequest{Provider: "anthropic", Model: "claude"}, "response input token counting", false, invoke, func(*core.ResponseInputTokensResponse) {})

	require.NoError(t, err)
	require.NotNil(t, resp)
	require.True(t, meta.UsedFailover)
	assert.Equal(t, [][]httpclient.AttemptRetryRule{
		{{Status: http.StatusServiceUnavailable, MaxRetries: 2}},
		{{Status: http.StatusServiceUnavailable, MaxRetries: 7}},
	}, got)
}
