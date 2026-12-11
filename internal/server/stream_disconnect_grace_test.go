package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/guardrails"
	"github.com/enterpilot/gomodel/internal/usage"
	"github.com/enterpilot/gomodel/pluginapi"
)

// A provider reports a stream's usage in its last event. When the client
// leaves before that, the provider stream ends with it and nothing is
// recorded, unless usage.stream_disconnect_grace lets the stream outlive the
// client: it is then read on, through every layer that wraps it, and its
// usage recorded.
func TestStreamingUsageAfterClientDisconnect(t *testing.T) {
	bufferingPlugin := func(t *testing.T, cfg *Config) {
		resolver := staticChainsResolver{chains: phaseChains(t, map[string]string{"stream": "buffer"},
			guardrails.StepReference{Ref: "phase", Phase: pluginapi.KindStream, Step: 1})}
		cfg.PluginChainsResolver = resolver
		cfg.TranslatedRequestPatcher = guardrails.NewWorkflowRequestPatcher(resolver)
	}
	slowedDown := func(_ *testing.T, cfg *Config) { cfg.ModelResolver = &audioSlowdownResolver{factor: 0.01} }

	tests := []struct {
		name      string
		grace     time.Duration
		configure func(*testing.T, *Config)
		hangs     bool
		wantUsage bool
	}{
		{name: "without a grace the provider stream ends with the client"},
		{name: "with a grace the stream is read on for its usage", grace: time.Minute, wantUsage: true},
		{name: "a buffering plugin still gets the whole stream", grace: time.Minute, configure: bufferingPlugin, wantUsage: true},
		{name: "a slowed-down stream is read on by its one reader", grace: time.Minute, configure: slowedDown, wantUsage: true},
		{name: "a provider that never finishes is cut off once the grace has passed", grace: 10 * time.Millisecond, hangs: true},
	}
	// The translated formats: a stream relayed natively is not read on.
	for _, request := range streamedCostRequests[:3] {
		for _, tt := range tests {
			t.Run(request.name+"/"+tt.name, func(t *testing.T) {
				ctx, leave := context.WithCancel(context.Background())
				defer leave()
				provider := &leavingClientProvider{mockProvider: request.provider(), leave: leave, hangs: tt.hangs}
				logger := &usageCaptureLogger{config: usage.Config{Enabled: true, StreamDisconnectGrace: tt.grace}}
				cfg := &Config{UsageLogger: logger}
				if tt.configure != nil {
					tt.configure(t, cfg)
				}
				req := httptest.NewRequest(http.MethodPost, request.path, strings.NewReader(request.body)).WithContext(ctx)
				req.Header.Set("Content-Type", "application/json")

				New(provider, cfg).ServeHTTP(goneClientWriter{brokenClientWriter{ResponseWriter: httptest.NewRecorder()}}, req)

				entries := logger.Entries()
				if tt.wantUsage {
					require.Len(t, entries, 1)
					assert.Equal(t, 15, entries[0].TotalTokens)
				} else {
					assert.Empty(t, entries)
				}
				require.NotNil(t, provider.ctx, "the provider was not called")
				assert.Error(t, provider.ctx.Err(), "the provider context was not released")
			})
		}
	}
}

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
			handler := NewHandler(&mockProvider{}, nil, tt.logger, nil)

			assert.Equal(t, tt.want, handler.translatedInference().streamDisconnectGrace(tt.workflow))
		})
	}
}

// leavingClientProvider streams what its mockProvider does, bound to the
// context of the call as a provider body is, to a client that leaves as soon
// as the stream is read.
type leavingClientProvider struct {
	*mockProvider
	leave context.CancelFunc
	hangs bool
	ctx   context.Context
}

func (p *leavingClientProvider) StreamChatCompletion(ctx context.Context, _ *core.ChatRequest) (io.ReadCloser, error) {
	return p.stream(ctx), nil
}

func (p *leavingClientProvider) StreamResponses(ctx context.Context, _ *core.ResponsesRequest) (io.ReadCloser, error) {
	return p.stream(ctx), nil
}

func (p *leavingClientProvider) stream(ctx context.Context) io.ReadCloser {
	p.ctx = ctx
	// One byte per read: the first write to the client fails long before
	// the usage event has been read.
	return &contextBoundStream{ctx: ctx, leave: p.leave, hangs: p.hangs, data: iotest.OneByteReader(strings.NewReader(p.streamData))}
}

type contextBoundStream struct {
	ctx   context.Context
	leave context.CancelFunc
	hangs bool
	data  io.Reader
}

func (s *contextBoundStream) Read(p []byte) (int, error) {
	s.leave()
	if s.hangs {
		<-s.ctx.Done()
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	return s.data.Read(p)
}

func (s *contextBoundStream) Close() error { return nil }

// goneClientWriter is a flushable brokenClientWriter, as a streaming response
// needs.
type goneClientWriter struct {
	brokenClientWriter
}

func (goneClientWriter) Flush() {}
