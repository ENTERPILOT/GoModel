package gateway

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/usage"
)

func TestStreamDisconnectGrace(t *testing.T) {
	configured := &usageCaptureLogger{config: usage.Config{Enabled: true, StreamDisconnectGrace: time.Minute}}
	tests := []struct {
		name     string
		logger   usage.LoggerInterface
		workflow *core.Workflow
		want     time.Duration
	}{
		{name: "no usage logger"},
		{
			name:   "usage tracking disabled",
			logger: &usageCaptureLogger{config: usage.Config{StreamDisconnectGrace: time.Minute}},
		},
		{
			name:   "workflow without usage",
			logger: configured,
			workflow: &core.Workflow{Policy: &core.ResolvedWorkflowPolicy{
				VersionID: "workflow-usage-off",
				Features:  core.WorkflowFeatures{RequestLogs: true},
			}},
		},
		{name: "configured", logger: configured, want: time.Minute},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orchestrator := NewInferenceOrchestrator(InferenceConfig{UsageLogger: tt.logger})

			assert.Equal(t, tt.want, orchestrator.streamDisconnectGrace(tt.workflow))
		})
	}
}

// openOutlivingStream runs a provider call through outliveClient and returns
// the context the provider was called with.
func openOutlivingStream(parent context.Context, grace time.Duration, callErr error) (context.Context, io.ReadCloser, error) {
	var providerCtx context.Context
	call := outliveClient(grace, func(ctx context.Context, _ *core.ChatRequest, _ string) (io.ReadCloser, error) {
		providerCtx = ctx
		if callErr != nil {
			return nil, callErr
		}
		return io.NopCloser(strings.NewReader("")), nil
	})
	stream, err := call(parent, &core.ChatRequest{}, "primary")
	return providerCtx, stream, err
}

func TestOutliveClient(t *testing.T) {
	t.Run("without a grace the provider stream ends with the client", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		providerCtx, stream, err := openOutlivingStream(parent, 0, nil)
		require.NoError(t, err)
		defer stream.Close() //nolint:errcheck

		cancel()

		require.ErrorIs(t, providerCtx.Err(), context.Canceled)
	})

	t.Run("with a grace the provider stream outlives the client until it is closed", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		providerCtx, stream, err := openOutlivingStream(parent, time.Hour, nil)
		require.NoError(t, err)

		cancel()
		assert.Never(t, func() bool { return providerCtx.Err() != nil }, 50*time.Millisecond, 5*time.Millisecond)

		require.NoError(t, stream.Close())
		require.ErrorIs(t, providerCtx.Err(), context.Canceled)
	})

	t.Run("the provider stream ends once the grace has passed", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		providerCtx, stream, err := openOutlivingStream(parent, 10*time.Millisecond, nil)
		require.NoError(t, err)
		defer stream.Close() //nolint:errcheck

		cancel()

		require.Eventually(t, func() bool { return providerCtx.Err() != nil }, 5*time.Second, 5*time.Millisecond)
	})

	t.Run("a failed call releases the provider context", func(t *testing.T) {
		callErr := errors.New("provider unavailable")

		providerCtx, stream, err := openOutlivingStream(context.Background(), time.Hour, callErr)

		require.ErrorIs(t, err, callErr)
		require.Nil(t, stream)
		require.ErrorIs(t, providerCtx.Err(), context.Canceled)
	})
}

// contextCapturingProvider records the context of its last stream call.
type contextCapturingProvider struct {
	*streamFailoverProvider
	ctx context.Context
}

func (p *contextCapturingProvider) StreamChatCompletion(ctx context.Context, _ *core.ChatRequest) (io.ReadCloser, error) {
	p.ctx = ctx
	return io.NopCloser(strings.NewReader("")), nil
}

func (p *contextCapturingProvider) StreamResponses(ctx context.Context, _ *core.ResponsesRequest) (io.ReadCloser, error) {
	p.ctx = ctx
	return io.NopCloser(strings.NewReader("")), nil
}

func TestStreamsOutliveTheClientByTheConfiguredGrace(t *testing.T) {
	tests := []struct {
		name string
		open func(*InferenceOrchestrator, context.Context) (*StreamResult, error)
	}{
		{
			name: "chat completions",
			open: func(o *InferenceOrchestrator, ctx context.Context) (*StreamResult, error) {
				return o.StreamChatCompletion(ctx, nil, &core.ChatRequest{Model: "gpt-4o", Stream: true})
			},
		},
		{
			name: "responses",
			open: func(o *InferenceOrchestrator, ctx context.Context) (*StreamResult, error) {
				return o.StreamResponses(ctx, nil, &core.ResponsesRequest{Model: "gpt-4o", Stream: true})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &contextCapturingProvider{streamFailoverProvider: &streamFailoverProvider{}}
			orchestrator := NewInferenceOrchestrator(InferenceConfig{
				Provider:    provider,
				UsageLogger: &usageCaptureLogger{config: usage.Config{Enabled: true, StreamDisconnectGrace: time.Hour}},
			})
			ctx, cancel := context.WithCancel(context.Background())

			result, err := tt.open(orchestrator, ctx)
			require.NoError(t, err)
			cancel()

			assert.Never(t, func() bool { return provider.ctx.Err() != nil }, 50*time.Millisecond, 5*time.Millisecond)
			require.NoError(t, result.Stream.Close())
			require.ErrorIs(t, provider.ctx.Err(), context.Canceled)
		})
	}
}
