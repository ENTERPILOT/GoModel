package commandcode

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

// effortServer serves a minimal chat completion and records the outgoing body.
func effortServer(t *testing.T) (*httptest.Server, *providertest.Capture) {
	t.Helper()
	return providertest.JSONServer(t, http.StatusOK, `{
		"id":"chatcmpl-cc",
		"created":1677652288,
		"model":"z-ai/glm-5.3-flash",
		"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]
	}`)
}

const effortModel = "z-ai/glm-5.3-flash"

func TestChatCompletion_InjectsDefaultReasoningEffortWhenAbsent(t *testing.T) {
	t.Setenv(defaultReasoningEffortEnvVar, "")
	server, capture := effortServer(t)

	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), &core.ChatRequest{
		Model:    effortModel,
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)
	got := capture.Last(t).JSON(t)
	assert.Equal(t, "low", got["reasoning_effort"])
	assert.NotContains(t, got, "reasoning")
}

// An explicit client "none" becomes upstream "off" (see
// TestNormalizeReasoningEffort) — and stays "off" under any ceiling
// above "none": the gateway leaves a within-ceiling "none" untouched,
// so it keeps the client's meaning. Under a "none" ceiling the adapter
// cannot tell a gateway-rewritten "none" from a client's own, so both
// keep the documented floor (the cheapest level every model accepts,
// "low"), never "off", which glm/ember/kimi refuse. Without a ceiling
// the client's "none" goes through as "off". An explicit client "off"
// is the caller's own word and is never floored, with or without a
// ceiling.
func TestChatCompletion_NonesUnderCeilings(t *testing.T) {
	for _, tt := range []struct {
		name    string
		effort  string
		ceiling string
		want    string
	}{
		{name: "none, no ceiling", effort: "none", want: "off"},
		{name: "none, ceiling none", effort: "none", ceiling: "none", want: "low"},
		{name: "none, ceiling minimal", effort: "none", ceiling: "minimal", want: "off"},
		{name: "none, ceiling low", effort: "none", ceiling: "low", want: "off"},
		{name: "off, no ceiling", effort: "off", want: "off"},
		{name: "off, ceiling none", effort: "off", ceiling: "none", want: "off"},
		{name: "off, ceiling low", effort: "off", ceiling: "low", want: "off"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := effortServer(t)

			ctx := context.Background()
			if tt.ceiling != "" {
				ctx = core.WithRequestCeilings(ctx, core.RequestCeilings{ReasoningEffort: tt.ceiling})
			}
			_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, &core.ChatRequest{
				Model:     effortModel,
				Messages:  []core.Message{{Role: "user", Content: "hi"}},
				Reasoning: &core.Reasoning{Effort: tt.effort},
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, capture.Last(t).JSON(t)["reasoning_effort"])
		})
	}
}

// TestNormalizeReasoningEffort pins the measured mapping: Command Code's
// openai shape refuses "none" and "minimal" (400 Invalid option), refuses
// "off" per-model on glm/ember/kimi (400 unsupported_value) but accepts it
// on deepseek/hy4/mimo, and accepts low/medium/high/xhigh/max. GoModel's
// "none" therefore maps to the upstream's own "off" — the models that can
// think off switch off, the others answer their own 400 — while "minimal"
// stays at the cheapest accepted level, "low".
func TestNormalizeReasoningEffort(t *testing.T) {
	tests := []struct {
		effort string
		want   string
	}{
		{"none", "off"},
		{"NONE", "off"},
		{" minimal ", "low"},
		{"low", "low"},
		{"medium", "medium"},
		{"high", "high"},
		{"xhigh", "xhigh"},
		{"max", "max"},
		{"MAX", "max"},
		{"off", "off"},
		{"turbo", "turbo"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, normalizeReasoningEffort(tt.effort), "effort %q", tt.effort)
	}
}

func TestChatCompletion_MapsExplicitReasoningEffort(t *testing.T) {
	tests := []struct {
		name   string
		effort string
		want   string
	}{
		{name: "none becomes off", effort: "none", want: "off"},
		{name: "minimal becomes low", effort: "minimal", want: "low"},
		{name: "low passes through", effort: "low", want: "low"},
		{name: "medium passes through", effort: "medium", want: "medium"},
		{name: "high passes through", effort: "high", want: "high"},
		{name: "xhigh passes through", effort: "xhigh", want: "xhigh"},
		{name: "max passes through", effort: "MAX", want: "max"},
		{name: "off passes through", effort: "off", want: "off"},
		{name: "unknown level passes through", effort: "turbo", want: "turbo"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := effortServer(t)

			_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), &core.ChatRequest{
				Model:     effortModel,
				Messages:  []core.Message{{Role: "user", Content: "hi"}},
				Reasoning: &core.Reasoning{Effort: tt.effort},
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, capture.Last(t).JSON(t)["reasoning_effort"])
		})
	}
}

func TestChatCompletion_KeepsClientSuppliedFlatReasoningEffort(t *testing.T) {
	server, capture := effortServer(t)

	extra, err := core.MergeUnknownJSONFields(core.UnknownJSONFields{}, map[string]json.RawMessage{
		"reasoning_effort": json.RawMessage(`"high"`),
	})
	require.NoError(t, err)
	_, err = newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), &core.ChatRequest{
		Model:       effortModel,
		Messages:    []core.Message{{Role: "user", Content: "hi"}},
		ExtraFields: extra,
	})
	require.NoError(t, err)
	assert.Equal(t, "high", capture.Last(t).JSON(t)["reasoning_effort"])
}

// TestChatCompletion_NormalizesFlatReasoningEffort proves the flat wire
// field goes through the same mapping as the nested shape: OpenAI SDKs
// emit reasoning_effort directly, and "none"/"minimal" are refused
// upstream verbatim (400 Invalid option), so "none" becomes the upstream's
// own "off" and "minimal" the cheapest accepted level, "low".
func TestChatCompletion_NormalizesFlatReasoningEffort(t *testing.T) {
	for _, tt := range []struct{ flat, want string }{
		{`"none"`, "off"},
		{`"minimal"`, "low"},
		{`"off"`, "off"},
		{`"low"`, "low"},
	} {
		t.Run(tt.flat, func(t *testing.T) {
			server, capture := effortServer(t)
			extra, err := core.MergeUnknownJSONFields(core.UnknownJSONFields{}, map[string]json.RawMessage{
				"reasoning_effort": json.RawMessage(tt.flat),
			})
			require.NoError(t, err)
			_, err = newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), &core.ChatRequest{
				Model:       effortModel,
				Messages:    []core.Message{{Role: "user", Content: "hi"}},
				ExtraFields: extra,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, capture.Last(t).JSON(t)["reasoning_effort"])
		})
	}
}

// TestChatCompletion_NestedReasoningWinsOverFlatField pins the precedence a
// self-contradicting request gets: reasoning.effort is GoModel's canonical
// field, so it wins over a flat reasoning_effort sent alongside it,
// matching every other provider built on AdaptReasoningEffortRequest. The
// flat field is only authoritative when no canonical reasoning is present,
// where it stops the default from being injected over it.
func TestChatCompletion_NormalizesFlatReasoningEffortEvenWhenDefaultDisabled(t *testing.T) {
	t.Setenv(defaultReasoningEffortEnvVar, "none")

	server, capture := effortServer(t)
	extra, err := core.MergeUnknownJSONFields(core.UnknownJSONFields{}, map[string]json.RawMessage{
		"reasoning_effort": json.RawMessage(`"none"`),
	})
	require.NoError(t, err)
	_, err = newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), &core.ChatRequest{
		Model:       effortModel,
		Messages:    []core.Message{{Role: "user", Content: "hi"}},
		ExtraFields: extra,
	})
	require.NoError(t, err)
	assert.Equal(t, "off", capture.Last(t).JSON(t)["reasoning_effort"],
		"disabling default injection must not resurrect the upstream 400 Invalid option on a flat none")
}

func TestChatCompletion_NestedReasoningWinsOverFlatField(t *testing.T) {
	server, capture := effortServer(t)

	extra, err := core.MergeUnknownJSONFields(core.UnknownJSONFields{}, map[string]json.RawMessage{
		"reasoning_effort": json.RawMessage(`"max"`),
	})
	require.NoError(t, err)
	_, err = newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), &core.ChatRequest{
		Model:       effortModel,
		Messages:    []core.Message{{Role: "user", Content: "hi"}},
		Reasoning:   &core.Reasoning{Effort: "none"},
		ExtraFields: extra,
	})
	require.NoError(t, err)
	assert.Equal(t, "off", capture.Last(t).JSON(t)["reasoning_effort"])
}

func TestChatCompletion_DefaultReasoningEffortEnvOverride(t *testing.T) {
	t.Setenv(defaultReasoningEffortEnvVar, "medium")

	server, capture := effortServer(t)
	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), &core.ChatRequest{
		Model:    effortModel,
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "medium", capture.Last(t).JSON(t)["reasoning_effort"])
}

func TestChatCompletion_DefaultReasoningEffortDisabled(t *testing.T) {
	for _, value := range []string{"none", "OFF"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv(defaultReasoningEffortEnvVar, value)

			server, capture := effortServer(t)
			_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), &core.ChatRequest{
				Model:    effortModel,
				Messages: []core.Message{{Role: "user", Content: "hi"}},
			})
			require.NoError(t, err)
			assert.NotContains(t, capture.Last(t).JSON(t), "reasoning_effort", "want absent when injection is disabled")
		})
	}
}

func TestStreamChatCompletion_InjectsDefaultReasoningEffort(t *testing.T) {
	server, capture := providertest.SSEServer(t, "data: [DONE]\n\n")

	body, err := newTestProvider(server.URL, server.Client()).StreamChatCompletion(context.Background(), &core.ChatRequest{
		Model:    effortModel,
		Messages: []core.Message{{Role: "user", Content: "hi"}},
		Stream:   true,
	})
	require.NoError(t, err)

	_, _ = io.Copy(io.Discard, body)
	_ = body.Close()

	assert.Equal(t, "low", capture.Last(t).JSON(t)["reasoning_effort"])
}

// TestResponses_InjectsDefaultReasoningEffort covers the /v1/responses
// path: it is translated to a chat completion by ResponsesViaChat, so the
// adaptation must reach the upstream body there too.
func TestResponses_InjectsDefaultReasoningEffort(t *testing.T) {
	server, capture := effortServer(t)
	_, err := newTestProvider(server.URL, server.Client()).Responses(context.Background(), &core.ResponsesRequest{
		Model: effortModel,
		Input: "hi",
	})
	require.NoError(t, err)
	assert.Equal(t, "low", capture.Last(t).JSON(t)["reasoning_effort"])
}

// TestChatCompletion_StripsAnthropicReplayOnChatRoute proves the chat
// adapter drops anthropic replay the router preserved for this provider
// type: on the OpenAI-shaped route that vendor is foreign, so it must
// not reach upstream; the caller's request stays untouched.
func TestChatCompletion_StripsAnthropicReplayOnChatRoute(t *testing.T) {
	server, capture := effortServer(t)

	extra, err := core.MergeUnknownJSONFields(core.UnknownJSONFields{}, map[string]json.RawMessage{
		core.ExtraContentField: json.RawMessage(`{"anthropic":{"thinking_blocks":[{"type":"thinking","thinking":"sig","signature":"x"}]}}`),
	})
	require.NoError(t, err)
	req := &core.ChatRequest{
		Model:    effortModel,
		Messages: []core.Message{{Role: "user", Content: "hi", ExtraFields: extra}},
	}

	_, err = newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), req)
	require.NoError(t, err)

	body := string(capture.Last(t).Body)
	assert.NotContains(t, body, "thinking_blocks", "anthropic replay must not reach the chat route")
	assert.Equal(t, string(extra.Lookup(core.ExtraContentField)), string(req.Messages[0].ExtraFields.Lookup(core.ExtraContentField)), "caller's request must not be mutated")
}

// TestChatCompletion_MessagesModelUnaffected pins that the injection lives
// on the /chat/completions path only: the Anthropic-native dialect has no
// reasoning_effort field.
func TestChatCompletion_MessagesModelUnaffected(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"id":"msg_cc",
		"model":"claude-sonnet-5-5",
		"content":[{"type":"text","text":"hello"}],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":5,"output_tokens":2}
	}`)
	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)
	assert.NotContains(t, capture.Last(t).JSON(t), "reasoning_effort", "want absent on the /messages dialect")
}

func TestAdaptChatRequest_NilRequest(t *testing.T) {
	req, err := adaptChatRequest(defaultReasoningEffort)(nil)
	require.NoError(t, err)
	require.Nil(t, req)
}

func TestLoadDefaultReasoningEffort(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want string
	}{
		{name: "unset uses default", env: "", want: "low"},
		{name: "override normalized", env: " XHIGH ", want: "xhigh"},
		{name: "none disables", env: "none", want: ""},
		{name: "off disables", env: "off", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(defaultReasoningEffortEnvVar, tt.env)
			assert.Equal(t, tt.want, loadDefaultReasoningEffort())
		})
	}
}
