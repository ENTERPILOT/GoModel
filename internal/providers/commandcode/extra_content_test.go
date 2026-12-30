package commandcode

import (
	"context"
	"net/http"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

const signedReplay = `"extra_content":{"anthropic":{"thinking_blocks":[{"type":"thinking","thinking":"plan","signature":"sig-1"}]}}`

// TestRouterToolFollowUp_ThinkingReplayFollowsEndpoint keeps signed thinking on /messages only.
func TestRouterToolFollowUp_ThinkingReplayFollowsEndpoint(t *testing.T) {
	respond := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}
	}
	server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/models": respond(`{"object":"list","data":[{"id":"claude-sonnet-5-5","object":"model"},{"id":"glm-5.3-flash","object":"model"}]}`),
		"/messages": respond(`{"id":"msg_1","model":"claude-sonnet-5-5","content":[{"type":"text","text":"done"}],
			"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`),
		"/chat/completions": respond(`{"id":"c1","object":"chat.completion","model":"glm-5.3-flash",
			"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`),
	})

	registry := providers.NewModelRegistry()
	registry.RegisterProviderWithNameAndType(newTestProvider(server.URL, server.Client()), "commandcode", "commandcode")
	require.NoError(t, registry.Initialize(context.Background()))
	router, err := providers.NewRouter(registry)
	require.NoError(t, err)

	chat := func(t *testing.T, model string) {
		var req core.ChatRequest
		require.NoError(t, json.Unmarshal([]byte(`{"messages":[
			{"role":"user","content":"hi"},
			{"role":"assistant","content":null,`+signedReplay+`,
			 "tool_calls":[{"id":"call_1","type":"function","function":{"name":"f","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_1","content":"ok"}]}`), &req))
		req.Model, req.Provider = model, "commandcode"
		_, err := router.ChatCompletion(context.Background(), &req)
		require.NoError(t, err)
	}
	responses := func(t *testing.T, model string) {
		var req core.ResponsesRequest
		require.NoError(t, json.Unmarshal([]byte(`{"model":"`+model+`","input":[
			{"type":"message","role":"user","content":"hi"},
			{"type":"reasoning","summary":[],`+signedReplay+`},
			{"type":"function_call","call_id":"call_1","name":"f","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`), &req))
		req.Provider = "commandcode"
		_, err := router.Responses(context.Background(), &req)
		require.NoError(t, err)
	}

	for name, send := range map[string]func(*testing.T, string){"chat": chat, "responses": responses} {
		t.Run(name+" messages model keeps replay", func(t *testing.T) {
			send(t, "claude-sonnet-5-5")

			sent := capture.Last(t)
			assert.Equal(t, "/messages", sent.Path)
			assert.Contains(t, string(sent.Body), `{"type":"thinking","thinking":"plan","signature":"sig-1"}`)
		})
		t.Run(name+" chat model strips replay", func(t *testing.T) {
			send(t, "glm-5.3-flash")

			sent := capture.Last(t)
			assert.Equal(t, "/chat/completions", sent.Path)
			assert.NotContains(t, string(sent.Body), "extra_content")
			assert.NotContains(t, string(sent.Body), "sig-1")
		})
	}
}
