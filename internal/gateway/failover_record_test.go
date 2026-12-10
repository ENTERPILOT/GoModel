package gateway

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/stretchr/testify/require"
)

// recordingFailoverResolver is a FailoverResolver that also records which
// failover target served each request.
type recordingFailoverResolver struct {
	stubFailoverResolver
	mu       sync.Mutex
	sessions []string
	served   []string
}

func (r *recordingFailoverResolver) RecordFailover(ctx context.Context, resolution *core.RequestModelResolution, served core.ModelSelector) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions = append(r.sessions, core.SessionIDFromContext(ctx))
	r.served = append(r.served, served.QualifiedModel())
}

func recordingFixture() (*InferenceOrchestrator, *core.Workflow, *recordingFailoverResolver) {
	o, workflow := failoverTestFixture()
	recorder := &recordingFailoverResolver{selectors: []core.ModelSelector{
		{Provider: "openai", Model: "gpt-5"},
		{Provider: "anthropic", Model: "claude"},
	}}
	o.failoverResolver = recorder
	return o, workflow, recorder
}

// The resolver learns the failover target that answered, not the first one
// tried, so a session can follow the target that actually served it.
func TestTryFailoverResponseRecordsServingTarget(t *testing.T) {
	o, workflow, recorder := recordingFixture()
	ctx := core.WithSessionID(context.Background(), "sess-a")

	primaryErr := core.NewProviderError("openai", http.StatusInternalServerError, "primary boom", nil)
	call := func(selector core.ModelSelector, _, _ string) (string, string, error) {
		if selector.Provider == "openai" {
			return "", "", core.NewProviderError("openai", http.StatusBadGateway, "fallback boom", nil)
		}
		return "ok", "anthropic", nil
	}

	_, meta, err := tryFailoverResponse(ctx, o, workflow, "openai/gpt-4o", "openai", primaryErr, nil, call)

	require.NoError(t, err)
	require.True(t, meta.UsedFailover)
	require.Equal(t, []string{"anthropic/claude"}, recorder.served)
	require.Equal(t, []string{"sess-a"}, recorder.sessions)
}

func TestTryFailoverResponseRecordsNothingWhenEveryTargetFails(t *testing.T) {
	o, workflow, recorder := recordingFixture()

	primaryErr := core.NewProviderError("openai", http.StatusInternalServerError, "primary boom", nil)
	call := func(core.ModelSelector, string, string) (string, string, error) {
		return "", "", core.NewProviderError("openai", http.StatusBadGateway, "fallback boom", nil)
	}

	_, _, err := tryFailoverResponse(context.Background(), o, workflow, "openai/gpt-4o", "openai", primaryErr, nil, call)

	require.Error(t, err)
	require.Empty(t, recorder.served)
}

func TestExecuteWithFailoverResponseRecordsNothingWhenPrimaryServes(t *testing.T) {
	o, workflow, recorder := recordingFixture()

	primary := func() (string, string, string, error) { return "ok", "openai", "openai", nil }
	_, meta, err := executeWithFailoverResponse(context.Background(), o, workflow, "openai/gpt-4o", "openai", primary, nil,
		func(core.ModelSelector, string, string) (string, string, error) { return "", "", nil })

	require.NoError(t, err)
	require.False(t, meta.UsedFailover)
	require.Empty(t, recorder.served)
}

func TestTryFailoverStreamRecordsServingTarget(t *testing.T) {
	o, workflow, recorder := recordingFixture()
	ctx := core.WithSessionID(context.Background(), "sess-a")

	primaryErr := core.NewProviderError("openai", http.StatusInternalServerError, "primary boom", nil)
	call := func(selector core.ModelSelector, _, _ string) (io.ReadCloser, string, string, error) {
		if selector.Provider == "openai" {
			return nil, "", "", core.NewProviderError("openai", http.StatusTooManyRequests, "fallback busy", nil)
		}
		return io.NopCloser(strings.NewReader("data")), "anthropic", "claude", nil
	}

	stream, _, err := tryFailoverStream(ctx, o, workflow, "openai/gpt-4o", "openai", primaryErr, call)

	require.NoError(t, err)
	require.NotNil(t, stream)
	require.Equal(t, []string{"anthropic/claude"}, recorder.served)
	require.Equal(t, []string{"sess-a"}, recorder.sessions)
	stream.Close()
}
