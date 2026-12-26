package cohere

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

func TestChatCompletionReplaysCohereToolPlan(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"id":"turn-1","finish_reason":"TOOL_CALL",
		"message":{"role":"assistant","tool_plan":"Look up the weather.",
		"tool_calls":[{"id":"call-1","type":"function","function":{"name":"weather","arguments":"{}"}}]},
		"usage":{}
	}`)
	p := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
	ctx := context.Background()
	req := &core.ChatRequest{
		Model:    "command-a-03-2025",
		Messages: []core.Message{{Role: "user", Content: "Weather?"}},
	}
	first, err := p.ChatCompletion(ctx, req)
	require.NoError(t, err)
	require.Len(t, first.Choices, 1)

	// Simulate a client replaying the returned assistant message over the wire.
	wire, err := json.Marshal(first.Choices[0].Message)
	require.NoError(t, err)
	var assistant core.Message
	require.NoError(t, json.Unmarshal(wire, &assistant))
	require.Equal(t, "Look up the weather.", rawString(assistant.ExtraFields.Lookup("tool_plan")))

	req.Messages = append(req.Messages, assistant, core.Message{Role: "tool", ToolCallID: "call-1", Content: "sunny"})
	_, err = p.ChatCompletion(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 2, capture.Count())
	messages := capture.Last(t).JSON(t)["messages"].([]any)
	require.Len(t, messages, 3)
	replayed := messages[1].(map[string]any)
	assert.Equal(t, "Look up the weather.", replayed["tool_plan"])
	assert.Equal(t, "call-1", replayed["tool_calls"].([]any)[0].(map[string]any)["id"])
	assert.Equal(t, "call-1", messages[2].(map[string]any)["tool_call_id"])
	assert.NotContains(t, messages[0], "tool_plan")
	assert.NotContains(t, messages[2], "tool_plan")

	streamServer, streamCapture := providertest.SSEServer(t, sseBody(
		`data: {"type":"message-start","id":"turn-2"}`,
		"",
		`data: {"type":"content-delta","delta":{"message":{"content":{"text":"Sunny."}}}}`,
		"",
		`data: {"type":"message-end","delta":{"finish_reason":"COMPLETE"}}`,
		"", "",
	))
	streamProvider := newTestProvider("key", streamServer.URL, streamServer.Client(), llmclient.Hooks{})
	stream, err := streamProvider.StreamChatCompletion(ctx, req)
	require.NoError(t, err)
	defer func() { _ = stream.Close() }()
	body, err := io.ReadAll(stream)
	require.NoError(t, err)
	assert.Contains(t, string(body), "Sunny.")
	streamMessages := streamCapture.Last(t).JSON(t)["messages"].([]any)
	require.Len(t, streamMessages, 3)
	assert.Equal(t, "Look up the weather.", streamMessages[1].(map[string]any)["tool_plan"])
}

func TestCohereToolPlanIsAssistantOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		role string
		plan json.RawMessage
	}{
		{name: "absent", role: "assistant"},
		{name: "null", role: "assistant", plan: json.RawMessage(`null`)},
		{name: "empty", role: "assistant", plan: json.RawMessage(`""`)},
		{name: "noncanonical role", role: " Assistant ", plan: json.RawMessage(`"not a canonical assistant plan"`)},
		{name: "not a string", role: "assistant", plan: json.RawMessage(`{"step":"lookup"}`)},
		{name: "user", role: "user", plan: json.RawMessage(`"not a plan"`)},
		{name: "system", role: "system", plan: json.RawMessage(`"not a plan"`)},
		{name: "tool", role: "tool", plan: json.RawMessage(`"not a plan"`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{"id":"answer","finish_reason":"COMPLETE","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]},"usage":{}}`)
			p := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
			msg := core.Message{Role: tc.role, Content: "hello"}
			if tc.role == "tool" {
				msg.ToolCallID = "call-1"
			}
			if tc.plan != nil {
				msg.ExtraFields = core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"tool_plan": tc.plan})
			}
			_, err := p.ChatCompletion(context.Background(), &core.ChatRequest{Model: "command-a-03-2025", Messages: []core.Message{msg}})
			require.NoError(t, err)
			messages := capture.Last(t).JSON(t)["messages"].([]any)
			require.Len(t, messages, 1)
			assert.NotContains(t, messages[0], "tool_plan")
		})
	}
}
