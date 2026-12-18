package app

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/usage"
)

type stubUsageLogger struct {
	written []*usage.UsageEntry
	stamped []*usage.UsageEntry
}

func (l *stubUsageLogger) Write(entry *usage.UsageEntry)        { l.written = append(l.written, entry) }
func (l *stubUsageLogger) StampBilling(entry *usage.UsageEntry) { l.stamped = append(l.stamped, entry) }
func (l *stubUsageLogger) Config() usage.Config                 { return usage.Config{Enabled: true} }
func (l *stubUsageLogger) Close() error                         { return nil }

type usageObservingRouteEngine struct {
	name     string
	strategy string
	panicOn  bool
	outcomes []ext.RouteUsageOutcome
}

func (e *usageObservingRouteEngine) Name() string     { return e.name }
func (e *usageObservingRouteEngine) Strategy() string { return e.strategy }
func (e *usageObservingRouteEngine) ValidateConfig(map[string]any, []map[string]any) error {
	return nil
}
func (e *usageObservingRouteEngine) Route(context.Context, ext.RouteContext) (ext.RoutePlan, bool) {
	return ext.RoutePlan{}, false
}
func (e *usageObservingRouteEngine) OnAttemptStart(ext.RouteTarget)           {}
func (e *usageObservingRouteEngine) OnAttemptHeader(ext.AttemptHeaderOutcome) {}
func (e *usageObservingRouteEngine) OnStreamClose(ext.StreamCloseOutcome)     {}
func (e *usageObservingRouteEngine) OnRouteUsage(outcome ext.RouteUsageOutcome) {
	if e.panicOn {
		panic("boom")
	}
	e.outcomes = append(e.outcomes, outcome)
}

func TestWrapUsageLoggerForRouteEngines(t *testing.T) {
	inner := &stubUsageLogger{}

	// Without RouteUsageObserver implementations, inner is returned unwrapped.
	unwrapped := wrapUsageLoggerForRouteEngines(inner, []ext.RouteEngine{&routeObservationEngine{}}, true)
	assert.Same(t, inner, unwrapped)

	engine := &usageObservingRouteEngine{name: "pro-intelligent", strategy: "intelligent"}
	wrapped := wrapUsageLoggerForRouteEngines(inner, []ext.RouteEngine{engine}, true)
	require.NotSame(t, inner, wrapped)

	// StampBilling forwards transparently to underlying logger.
	billEntry := &usage.UsageEntry{ID: "bill-1"}
	usage.StampBilling(wrapped, billEntry)
	require.Len(t, inner.stamped, 1)
	assert.Same(t, billEntry, inner.stamped[0])

	origin := &usage.RouteOrigin{Source: "smart-router", Strategy: "intelligent"}

	// Anthropic disjoint segments + RoutedModel preservation (upstream snapshot date vs catalog model ID).
	wrapped.Write(&usage.UsageEntry{
		Provider:     "anthropic",
		ProviderName: "anthropic-eu",
		Model:        "claude-opus-4-6-20260201",
		RoutedModel:  "claude-opus-4-6",
		RouteOrigin:  origin,
		SessionID:    "sess-42",
		Endpoint:     "/v1/messages",
		InputTokens:  200,
		OutputTokens: 50,
		RawData: map[string]any{
			"cache_read_input_tokens":     1800,
			"cache_creation_input_tokens": 400,
		},
	})
	require.Len(t, engine.outcomes, 1)
	assert.Equal(t, ext.RouteUsageOutcome{
		Provider:              "anthropic-eu",
		Model:                 "claude-opus-4-6",
		ProviderType:          "anthropic",
		Source:                "smart-router",
		SessionID:             "sess-42",
		Endpoint:              "/v1/messages",
		InputTokens:           2400,
		CachedInputTokens:     1800,
		CacheWriteInputTokens: 400,
		OutputTokens:          50,
	}, engine.outcomes[0])

	// Response-cache hits, repeated batch entries, unattributed requests, and empty usage are ignored.
	wrapped.Write(&usage.UsageEntry{
		Provider:    "openai",
		Model:       "gpt-5.4",
		RouteOrigin: origin,
		CacheType:   usage.CacheTypeExact,
		InputTokens: 500,
	})
	wrapped.Write(&usage.UsageEntry{
		Provider:    "openai",
		Model:       "gpt-5.4",
		RouteOrigin: origin,
		Repeated:    true,
		InputTokens: 500,
	})
	wrapped.Write(&usage.UsageEntry{
		Provider:    "openai",
		Model:       "gpt-5.4",
		InputTokens: 500,
	})
	wrapped.Write(&usage.UsageEntry{
		Provider:    "openai",
		Model:       "gpt-5.4",
		RouteOrigin: origin,
	})
	wrapped.Write(&usage.UsageEntry{
		Provider:    "openai",
		Model:       "gpt-4o-realtime-preview",
		RouteOrigin: origin,
		RawData:     map[string]any{"audio_seconds": 12},
	})
	assert.Len(t, engine.outcomes, 1)

	// Panicking observer is isolated and still writes usage to inner logger.
	engine.panicOn = true
	prevWritten := len(inner.written)
	assert.NotPanics(t, func() {
		wrapped.Write(&usage.UsageEntry{
			Provider:     "openai",
			ProviderName: "openai",
			Model:        "gpt-5.4",
			RouteOrigin:  origin,
			InputTokens:  1200,
			OutputTokens: 30,
		})
	})
	assert.Len(t, inner.written, prevWritten+1)
}

type failoverChatStub struct {
	failPrimary bool
	respModel   string
	usage       core.Usage
}

func (p *failoverChatStub) Supports(string) bool { return true }
func (p *failoverChatStub) ChatCompletion(_ context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	if p.failPrimary && req.Model == "gpt-4o" {
		return nil, core.NewProviderError("openai", 503, "primary down", nil)
	}
	model := p.respModel
	if model == "" {
		model = req.Model
	}
	return &core.ChatResponse{
		ID:       "chatcmpl-failover",
		Model:    model,
		Provider: req.Provider,
		Choices: []core.Choice{{
			Index:        0,
			FinishReason: "stop",
			Message:      core.ResponseMessage{Role: "assistant", Content: "ok"},
		}},
		Usage: p.usage,
	}, nil
}
func (p *failoverChatStub) StreamChatCompletion(context.Context, *core.ChatRequest) (io.ReadCloser, error) {
	return nil, nil
}
func (p *failoverChatStub) ListModels(context.Context) (*core.ModelsResponse, error) {
	return nil, nil
}
func (p *failoverChatStub) Responses(context.Context, *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	return nil, nil
}
func (p *failoverChatStub) StreamResponses(context.Context, *core.ResponsesRequest) (io.ReadCloser, error) {
	return nil, nil
}
func (p *failoverChatStub) Embeddings(context.Context, *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	return nil, nil
}
func (p *failoverChatStub) GetProviderType(string) string { return "openai" }
func (p *failoverChatStub) GetProviderTypeByName(name string) string {
	if name == "openrouter" {
		return "openrouter"
	}
	return "openai"
}

type staticFailoverResolver []core.ModelSelector

func (r staticFailoverResolver) ResolveFailovers(*core.RequestModelResolution, core.Operation) []core.ModelSelector {
	return r
}

func TestRouteUsageTapPropagation(t *testing.T) {
	t.Run("non-streaming failover preserves unqualified catalog model ID", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			failover      core.ModelSelector
			respModel     string
			wantProvider  string
			wantModel     string
			wantQualified string
		}{
			{
				name:          "standard failover target",
				failover:      core.ModelSelector{Provider: "openai-eu", Model: "gpt-4o-mini"},
				respModel:     "gpt-4o-mini-2024-07-18",
				wantProvider:  "openai-eu",
				wantModel:     "gpt-4o-mini",
				wantQualified: "openai-eu/gpt-4o-mini",
			},
			{
				name:          "slash model ID on openrouter",
				failover:      core.ModelSelector{Provider: "openrouter", Model: "anthropic/claude-sonnet-4"},
				respModel:     "anthropic/claude-sonnet-4-20250514",
				wantProvider:  "openrouter",
				wantModel:     "anthropic/claude-sonnet-4",
				wantQualified: "openrouter/anthropic/claude-sonnet-4",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				inner := &stubUsageLogger{}
				engine := &usageObservingRouteEngine{name: "pro-intelligent", strategy: "intelligent"}
				wrapped := wrapUsageLoggerForRouteEngines(inner, []ext.RouteEngine{engine}, true)

				orch := gateway.NewInferenceOrchestrator(gateway.InferenceConfig{
					Provider: &failoverChatStub{
						failPrimary: true,
						respModel:   tc.respModel,
						usage: core.Usage{
							PromptTokens:     1000,
							CompletionTokens: 80,
							TotalTokens:      1080,
							PromptTokensDetails: &core.PromptTokensDetails{
								CachedTokens: 600,
							},
						},
					},
					FailoverResolver: staticFailoverResolver{tc.failover},
					UsageLogger:      wrapped,
				})
				workflow := &core.Workflow{
					Endpoint: core.DescribeEndpoint("POST", "/v1/chat/completions"),
					Resolution: &core.RequestModelResolution{
						ResolvedSelector: core.ModelSelector{Provider: "openai", Model: "gpt-4o"},
						RoutePlan: &core.ResolvedRoutePlan{
							OwnerSource: "smart-router",
							Strategy:    "intelligent",
						},
					},
					Policy: &core.ResolvedWorkflowPolicy{
						Features: core.WorkflowFeatures{Failover: true, Usage: true},
					},
				}

				ctx := core.WithSessionID(context.Background(), "sess-failover")
				_, err := orch.ExecuteChatCompletion(ctx, workflow, &core.ChatRequest{Model: "gpt-4o", Provider: "openai"}, "gpt-4o", "openai")
				require.NoError(t, err)
				require.Len(t, engine.outcomes, 1)
				assert.Equal(t, tc.wantProvider, engine.outcomes[0].Provider)
				assert.Equal(t, tc.wantModel, engine.outcomes[0].Model)
				assert.Equal(t, tc.wantQualified, engine.outcomes[0].Qualified())
				assert.Equal(t, "smart-router", engine.outcomes[0].Source)
				assert.Equal(t, "sess-failover", engine.outcomes[0].SessionID)
				assert.Equal(t, 1000, engine.outcomes[0].InputTokens)
				assert.Equal(t, 600, engine.outcomes[0].CachedInputTokens)
				assert.Equal(t, 80, engine.outcomes[0].OutputTokens)
			})
		}
	})

	t.Run("split-stream cache-only message_start merges into final route usage", func(t *testing.T) {
		inner := &stubUsageLogger{}
		engine := &usageObservingRouteEngine{name: "pro-intelligent", strategy: "intelligent"}
		wrapped := wrapUsageLoggerForRouteEngines(inner, []ext.RouteEngine{engine}, true)

		obs := usage.NewStreamUsageObserver(wrapped, "claude-opus-4-6", "anthropic", "req-split", "/v1/messages", nil, "")
		require.NotNil(t, obs)
		obs.SetProviderName("anthropic-eu")
		obs.SetSessionID("sess-split")
		obs.SetRouteOrigin("smart-router", "intelligent")

		// Anthropic message_start with input_tokens=0 and cache_read_input_tokens=1500.
		obs.OnJSONEvent(map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":    "msg_1",
				"model": "claude-opus-4-6-20260301",
				"usage": map[string]any{
					"input_tokens":            float64(0),
					"output_tokens":           float64(0),
					"cache_read_input_tokens": float64(1500),
				},
			},
		})
		// Final message_delta with output_tokens only.
		obs.OnJSONEvent(map[string]any{
			"type": "message_delta",
			"usage": map[string]any{
				"output_tokens": float64(40),
			},
		})
		obs.OnStreamClose()

		require.Len(t, engine.outcomes, 1)
		assert.Equal(t, "anthropic-eu", engine.outcomes[0].Provider)
		assert.Equal(t, "claude-opus-4-6", engine.outcomes[0].Model)
		assert.Equal(t, "anthropic-eu/claude-opus-4-6", engine.outcomes[0].Qualified())
		assert.Equal(t, 1500, engine.outcomes[0].InputTokens)
		assert.Equal(t, 1500, engine.outcomes[0].CachedInputTokens)
		assert.Equal(t, 40, engine.outcomes[0].OutputTokens)
	})
}
