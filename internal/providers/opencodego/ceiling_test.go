package opencodego

import (
	"context"
	"io"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

// The effort this adapter injects or rounds to stays within the caller's
// effort ceiling.
func TestWithinEffortCeiling(t *testing.T) {
	tests := []struct {
		name          string
		reasoning     *core.Reasoning
		flat          string
		defaultEffort string
		ceiling       string
		// want is the effort sent upstream; "" means the request is kept.
		want string
	}{
		{name: "no ceiling keeps the default", defaultEffort: "max"},
		{name: "a default above the ceiling is lowered", defaultEffort: "max", ceiling: "high", want: "high"},
		{name: "a default within the ceiling is kept", defaultEffort: "low", ceiling: "medium"},
		{name: "a ceiling below every level sends the lowest", defaultEffort: "high", ceiling: "none", want: "low"},
		{name: "no injection, nothing to bound", ceiling: "low"},
		{name: "xhigh rounds to max upstream, so it is lowered", reasoning: &core.Reasoning{Effort: "xhigh"}, defaultEffort: "low", ceiling: "xhigh", want: "high"},
		{name: "a flat effort above the ceiling is replaced", flat: `"max"`, defaultEffort: "low", ceiling: "high", want: "high"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &core.ChatRequest{Model: "kimi-k2-thinking", Reasoning: tt.reasoning}
			if tt.flat != "" {
				req.ExtraFields = core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"reasoning_effort": json.RawMessage(tt.flat)})
			}
			ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: tt.ceiling})

			got := withinEffortCeiling(ctx, req, tt.defaultEffort)

			if tt.want == "" {
				assert.Same(t, req, got)
				return
			}
			require.NotNil(t, got.Reasoning)
			assert.Equal(t, tt.want, got.Reasoning.Effort)
			assert.Nil(t, got.ExtraFields.Lookup("reasoning_effort"))
		})
	}
}

// TestWithinEffortCeiling_NilRequest pins that an absent request does not panic:
// upstreamEffort reads req.Reasoning, so the nil guard must run before it is
// evaluated.
func TestWithinEffortCeiling_NilRequest(t *testing.T) {
	ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: "max"})

	assert.NotPanics(t, func() {
		assert.Nil(t, withinEffortCeiling(ctx, nil, "max"))
	})
}

// TestEffortCeiling_NormalizesFlatReasoningEffort pins that a flat
// reasoning_effort — the chat wire shape the adapters leave untouched when no
// nested object accompanies it — is normalized to low/high/max on the
// chat-to-Responses route, where the value otherwise travels upstream without
// ever being rounded.
func TestEffortCeiling_NormalizesFlatReasoningEffort(t *testing.T) {
	tests := []struct {
		name    string
		ceiling string
		flat    string
		want    string
	}{
		{name: "medium with a high ceiling becomes low", ceiling: "high", flat: `"medium"`, want: "low"},
		{name: "xhigh with a high ceiling becomes high", ceiling: "high", flat: `"xhigh"`, want: "high"},
		{name: "medium with a max ceiling becomes low", ceiling: "max", flat: `"medium"`, want: "low"},
		{name: "xhigh with a max ceiling becomes max", ceiling: "max", flat: `"xhigh"`, want: "max"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url, capture := routedServer(t)
			ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: tt.ceiling})
			req := chatRequest("muse-spark-1.3-contributor")
			req.ExtraFields = core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"reasoning_effort": json.RawMessage(tt.flat)})

			_, err := newTestProvider(url, nil).ChatCompletion(ctx, req)
			require.NoError(t, err)

			body := capture.Last(t).JSON(t)
			reasoning, ok := body["reasoning"].(map[string]any)
			require.True(t, ok, "missing reasoning object in %v", body)
			assert.Equal(t, tt.want, reasoning["effort"], "the flat effort must be normalized, never forwarded literal")
			assert.NotContains(t, body, "reasoning_effort", "the Responses dialect carries the effort nested")
		})
	}
}

// TestEffortCeiling_AppliedToTheFinalRequest pins where the ceiling runs: the
// adapter is what injects the default effort and what rounds xhigh up to max,
// so a ceiling applied before it bounds a request that still carries no effort
// and lets the adapter's level exceed the caller's policy. Every route must
// therefore bound the effort it actually sends, after adapting.
func TestEffortCeiling_AppliedToTheFinalRequest(t *testing.T) {
	t.Setenv(defaultReasoningEffortEnvVar, "max")
	ceiling := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: "high"})

	routes := []struct {
		name  string
		model string
		path  string
		// chat builds a chat request instead of a Responses request.
		chat   bool
		stream bool
	}{
		{name: "chat completions", model: "glm-5.1", path: "/chat/completions", chat: true},
		{name: "chat request to a Responses model", model: "muse-spark-1.3-contributor", path: "/responses", chat: true},
		{name: "streaming chat request to a Responses model", model: "grok-4.7", path: "/responses", chat: true, stream: true},
		{name: "native Responses request", model: "muse-spark-1.3-contributor", path: "/responses"},
		{name: "streaming native Responses request", model: "grok-4.7", path: "/responses", stream: true},
	}
	efforts := []struct {
		name  string
		value string
	}{
		{name: "without an effort"},
		{name: "with an effort above the ceiling", value: "xhigh"},
	}
	for _, route := range routes {
		for _, effort := range efforts {
			t.Run(route.name+"/"+effort.name, func(t *testing.T) {
				url, capture := routedServer(t)

				err := sendCeilingRequest(t, newTestProvider(url, nil), ceiling, route.model, route.chat, route.stream, effort.value)
				require.NoError(t, err)

				req := capture.Last(t)
				require.Equal(t, route.path, req.Path)
				body := req.JSON(t)
				if route.path == "/chat/completions" {
					assert.Equal(t, "high", body["reasoning_effort"],
						"the chat dialect carries the effort flat, and it must stay within the ceiling")
					assert.NotContains(t, body, "reasoning")
					return
				}
				reasoning, ok := body["reasoning"].(map[string]any)
				require.True(t, ok, "missing reasoning object in %v", body)
				assert.Equal(t, "high", reasoning["effort"],
					"the injected default must be bounded by the caller's ceiling")
				assert.NotContains(t, body, "reasoning_effort", "the Responses dialect carries the effort nested")
			})
		}
	}
}

// TestEffortCeiling_KeepsTheClientSummary pins the interaction with the summary
// restore: lowering the effort must not wipe the reasoning object the
// chat-to-Responses translation reads the summary from.
func TestEffortCeiling_KeepsTheClientSummary(t *testing.T) {
	t.Setenv(defaultReasoningEffortEnvVar, "max")
	ctx := core.WithRequestCeilings(context.Background(), core.RequestCeilings{ReasoningEffort: "high"})
	url, capture := routedServer(t)

	_, err := newTestProvider(url, nil).ChatCompletion(ctx, &core.ChatRequest{
		Model:     "muse-spark-1.3-contributor",
		Messages:  []core.Message{{Role: "user", Content: "hi"}},
		Reasoning: &core.Reasoning{Effort: "xhigh", Summary: "detailed"},
	})
	require.NoError(t, err)

	reasoning, ok := capture.Last(t).JSON(t)["reasoning"].(map[string]any)
	require.True(t, ok, "missing reasoning object")
	assert.Equal(t, "high", reasoning["effort"])
	assert.Equal(t, "detailed", reasoning["summary"], "lowering the effort must not drop the client's summary")
}

// sendCeilingRequest sends one request on the route the model and flags select,
// draining a stream so the upstream request is completed.
func sendCeilingRequest(t *testing.T, p *Provider, ctx context.Context, model string, chat, stream bool, effort string) error {
	t.Helper()
	if chat {
		req := chatRequest(model)
		req.Reasoning = reasoningWithEffort(effort)
		if !stream {
			_, err := p.ChatCompletion(ctx, req)
			return err
		}
		req.Stream = true
		s, err := p.StreamChatCompletion(ctx, req)
		if err != nil {
			return err
		}
		defer func() { _ = s.Close() }()
		_, err = io.Copy(io.Discard, s)
		return err
	}
	req := &core.ResponsesRequest{Model: model, Input: "hi", Reasoning: reasoningWithEffort(effort)}
	if !stream {
		_, err := p.Responses(ctx, req)
		return err
	}
	s, err := p.StreamResponses(ctx, req)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	_, err = io.Copy(io.Discard, s)
	return err
}

// reasoningWithEffort returns the reasoning object a client sends for effort,
// or nil when it sends none.
func reasoningWithEffort(effort string) *core.Reasoning {
	if effort == "" {
		return nil
	}
	return &core.Reasoning{Effort: effort}
}
