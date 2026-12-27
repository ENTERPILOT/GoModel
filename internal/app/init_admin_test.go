package app

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDashboardVirtualModelStrategies_IncludesRoutePlugins(t *testing.T) {
	cases := []struct {
		name    string
		engines []string
		plugins []string
		want    string
	}{
		{name: "no plugins", want: "round_robin,cost,failover"},
		{name: "plugins appended", plugins: []string{"cheapest_healthy", " latency_aware "}, want: "round_robin,cost,failover,plugin:cheapest_healthy,plugin:latency_aware"},
		{name: "engine before plugins", engines: []string{"intelligent"}, plugins: []string{"cheapest_healthy"}, want: "round_robin,cost,failover,intelligent,plugin:cheapest_healthy"},
		{name: "blank names skipped", plugins: []string{"", "x"}, want: "round_robin,cost,failover,plugin:x"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := dashboardVirtualModelStrategies(tc.engines, tc.plugins)
			require.Equal(t, tc.want, got)
		})
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestRouteOutcome_MapsClientResults(t *testing.T) {
	var _ net.Error = timeoutErr{}
	cases := []struct {
		name        string
		info        llmclient.ResponseInfo
		wantSuccess bool
		wantTimeout bool
	}{
		{name: "200", info: llmclient.ResponseInfo{StatusCode: 200, Duration: time.Second}, wantSuccess: true},
		{name: "500 with error", info: llmclient.ResponseInfo{StatusCode: 500, Error: errors.New("upstream")}},
		{name: "4xx without error", info: llmclient.ResponseInfo{StatusCode: 429}},
		{name: "deadline", info: llmclient.ResponseInfo{Error: context.DeadlineExceeded}, wantTimeout: true},
		{name: "net timeout", info: llmclient.ResponseInfo{Error: timeoutErr{}}, wantTimeout: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.info.Provider, tc.info.Model = "openai", "gpt-4o"
			got := routeOutcome("smart", tc.info)
			require.Equal(t, "smart", got.Source)
			require.Equal(t, "openai/gpt-4o", got.Target.Qualified(), "outcome = %+v, want source smart and target openai/gpt-4o", got)
			require.Equal(t, tc.wantSuccess, got.Success)
			require.Equal(t, tc.wantTimeout, got.Timeout, "outcome = %+v, want success=%v timeout=%v", got, tc.wantSuccess, tc.wantTimeout)
			require.Equal(t, tc.info.StatusCode, got.StatusCode)
			require.Equal(t, tc.info.Duration, got.Latency, "outcome = %+v, want status and latency copied", got)
		})
	}
}

type captureRouteEngine struct {
	starts  []ext.RouteTarget
	headers []ext.AttemptHeaderOutcome
	closes  []ext.StreamCloseOutcome
}

func (e *captureRouteEngine) Name() string                                          { return "capture" }
func (e *captureRouteEngine) Strategy() string                                      { return "intelligent" }
func (e *captureRouteEngine) ValidateConfig(map[string]any, []map[string]any) error { return nil }
func (e *captureRouteEngine) Route(context.Context, ext.RouteContext) (ext.RoutePlan, bool) {
	return ext.RoutePlan{}, false
}
func (e *captureRouteEngine) OnAttemptStart(t ext.RouteTarget)             { e.starts = append(e.starts, t) }
func (e *captureRouteEngine) OnAttemptHeader(o ext.AttemptHeaderOutcome)   { e.headers = append(e.headers, o) }
func (e *captureRouteEngine) OnStreamClose(o ext.StreamCloseOutcome)       { e.closes = append(e.closes, o) }

func TestRouteEngineHooks_IgnoresNonModelTrafficAndPrefersOwnerSource(t *testing.T) {
	eng := &captureRouteEngine{}
	hooks := routeEngineHooks(eng)

	// Non-inference traffic (model discovery GETs, health probes) carries empty or "unknown" model.
	hooks.OnAttemptStart(context.Background(), llmclient.RequestInfo{Provider: "openai", Model: ""})
	hooks.OnAttemptStart(context.Background(), llmclient.RequestInfo{Provider: "openai", Model: llmclient.UnknownModel})
	hooks.OnAttemptEnd(context.Background(), llmclient.ResponseInfo{Provider: "openai", Model: ""})
	hooks.OnStreamClose(context.Background(), llmclient.StreamCloseInfo{Provider: "openai", Model: llmclient.UnknownModel})
	assert.Empty(t, eng.starts)
	assert.Empty(t, eng.headers)
	assert.Empty(t, eng.closes)

	// Chained virtual model (outer -> auto) must report OwnerSource ("auto") to match RouteContext.Source.
	wf := &core.Workflow{
		Resolution: &core.RequestModelResolution{
			Requested:        core.NewRequestedModelSelector("outer", ""),
			ResolvedSelector: core.ModelSelector{Provider: "openai", Model: "gpt-4o-mini"},
			AliasApplied:     true,
			RoutePlan: &core.ResolvedRoutePlan{
				OwnerSource: "auto",
				Strategy:    "intelligent",
			},
		},
	}
	ctx := core.WithSessionID(core.WithWorkflow(context.Background(), wf), "sess-42")
	hooks.OnAttemptStart(ctx, llmclient.RequestInfo{Provider: "openai", Model: "gpt-4o-mini"})
	hooks.OnAttemptEnd(ctx, llmclient.ResponseInfo{Provider: "openai", Model: "gpt-4o-mini", StatusCode: 200})
	hooks.OnStreamClose(ctx, llmclient.StreamCloseInfo{Provider: "openai", Model: "gpt-4o-mini", OutputTokens: 128})

	require.Len(t, eng.starts, 1)
	assert.Equal(t, "openai/gpt-4o-mini", eng.starts[0].Qualified())
	require.Len(t, eng.headers, 1)
	assert.Equal(t, "auto", eng.headers[0].Source)
	assert.Equal(t, "sess-42", eng.headers[0].SessionID)
	require.Len(t, eng.closes, 1)
	assert.Equal(t, "auto", eng.closes[0].Source)
	assert.Equal(t, "sess-42", eng.closes[0].SessionID)
	assert.Equal(t, 128, eng.closes[0].OutputTokens)
}
