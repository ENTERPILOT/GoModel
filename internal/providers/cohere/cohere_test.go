package cohere

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

// sseBody joins SSE lines the way Cohere's stream emits them.
func sseBody(lines ...string) string {
	return strings.Join(lines, "\n")
}

func TestChatCompletionTranslatesRequestAndResponse(t *testing.T) {
	var operation string
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"id":"cohere-id",
		"finish_reason":"TOOL_CALL",
		"message":{
			"role":"assistant",
			"content":[
				{"type":"thinking","thinking":"check the weather"},
				{"type":"text","text":"I will check."}
			],
			"tool_plan":"Use the weather tool.",
			"tool_calls":[
				{"id":"call-2","type":"function","function":{"name":"weather","arguments":"{\"city\":\"Warsaw\"}"}}
			],
			"citations":[{"start":0,"end":1,"text":"I"}]
		},
		"usage":{
			"billed_units":{"input_tokens":10,"output_tokens":3},
			"tokens":{"input_tokens":12,"image_tokens":5,"output_tokens":4},
			"cached_tokens":2
		}
	}`)

	provider := newTestProvider("test-key", server.URL, server.Client(), llmclient.Hooks{
		OnRequestStart: func(ctx context.Context, info llmclient.RequestInfo) context.Context {
			operation = info.Operation
			return ctx
		},
	})
	req := &core.ChatRequest{
		Model: "command-a-03-2025",
		Messages: []core.Message{
			{Role: "developer", Content: []core.ContentPart{{Type: "text", Text: "Be brief."}}},
			{Role: "user", Content: []core.ContentPart{
				{Type: "text", Text: "Weather?"},
				{Type: "image_url", ImageURL: &core.ImageURLContent{URL: "https://example.com/map.png", Detail: "low"}},
			}},
			{
				Role:    "assistant",
				Content: "",
				ToolCalls: []core.ToolCall{{
					ID:   "call-1",
					Type: "function",
					Function: core.FunctionCall{
						Name:      "weather",
						Arguments: `{"city":"Warsaw"}`,
					},
				}},
			},
			{Role: "tool", ToolCallID: "call-1", Content: "sunny"},
		},
		Tools: []map[string]any{{
			"type": "function",
			"function": map[string]any{
				"name":        "weather",
				"description": "Get weather",
				"parameters":  map[string]any{"type": "object"},
			},
		}},
		ToolChoice: map[string]any{
			"type":     "function",
			"function": map[string]any{"name": "weather"},
		},
		ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
			"stop":                  json.RawMessage(`"END"`),
			"max_completion_tokens": json.RawMessage(`250`),
			"response_format": json.RawMessage(`{
				"type":"json_schema",
				"json_schema":{
					"name":"weather",
					"strict":true,
					"schema":{"type":"object","properties":{"summary":{"type":"string"}}}
				}
			}`),
			"top_k":    json.RawMessage(`20`),
			"thinking": json.RawMessage(`{"type":"enabled","token_budget":500}`),
		}),
	}

	resp, err := provider.ChatCompletion(context.Background(), req)
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, "/v2/chat", sent.Path)
	assert.Equal(t, "Bearer test-key", sent.Header.Get("Authorization"))
	assert.Equal(t, "GoModel", sent.Header.Get("X-Client-Name"))
	assert.Equal(t, llmclient.OperationChat, operation)

	captured := sent.JSON(t)
	assert.Equal(t, req.Model, captured["model"])
	require.Contains(t, captured, "stream")
	streamed, _ := captured["stream"].(bool)
	assert.False(t, streamed)

	messages := captured["messages"].([]any)
	assert.Equal(t, "system", messages[0].(map[string]any)["role"], "developer role maps to system")
	assert.Equal(t, "Be brief.", messages[0].(map[string]any)["content"], "developer content becomes a Cohere system string")

	userContent := messages[1].(map[string]any)["content"].([]any)
	image := userContent[1].(map[string]any)
	assert.Equal(t, "image_url", image["type"])

	toolResult := messages[3].(map[string]any)["content"].(string)
	assert.Equal(t, `{"result":"sunny"}`, toolResult)
	assert.Equal(t, "REQUIRED", captured["tool_choice"])
	assert.Equal(t, float64(250), captured["max_tokens"])
	assert.Equal(t, []any{"END"}, captured["stop_sequences"])
	assert.Equal(t, float64(20), captured["k"])

	responseFormat := captured["response_format"].(map[string]any)
	assert.Equal(t, "json_object", responseFormat["type"])
	jsonSchema, ok := responseFormat["json_schema"].(map[string]any)
	require.True(t, ok, "response_format.json_schema = %#v, want translated schema", responseFormat["json_schema"])
	assert.Equal(t, "object", jsonSchema["type"])
	assert.NotContains(t, responseFormat, "name")

	assert.Equal(t, "cohere-id", resp.ID)
	assert.Equal(t, req.Model, resp.Model)
	assert.Equal(t, "cohere", resp.Provider)
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "tool_calls", resp.Choices[0].FinishReason)
	assert.Equal(t, "I will check.", resp.Choices[0].Message.Content)
	assert.Equal(t, "check the weather", rawString(resp.Choices[0].Message.ExtraFields.Lookup("reasoning_content")))
	require.Len(t, resp.Choices[0].Message.ToolCalls, 1)
	assert.Equal(t, `{"city":"Warsaw"}`, resp.Choices[0].Message.ToolCalls[0].Function.Arguments)
	assert.Equal(t, 17, resp.Usage.PromptTokens)
	assert.Equal(t, 4, resp.Usage.CompletionTokens)
	assert.Equal(t, 21, resp.Usage.TotalTokens)
	require.NotNil(t, resp.Usage.PromptTokensDetails)
	assert.Equal(t, 2, resp.Usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, 5, resp.Usage.PromptTokensDetails.ImageTokens)
}

func TestChatCompletionReturnsCohereGenerationFailures(t *testing.T) {
	tests := []struct {
		finishReason string
		wantStatus   int
		wantMessage  string
	}{
		{finishReason: "ERROR", wantStatus: http.StatusBadGateway, wantMessage: "generation failed"},
		{finishReason: "TIMEOUT", wantStatus: http.StatusGatewayTimeout, wantMessage: "generation timed out"},
	}

	for _, tt := range tests {
		t.Run(tt.finishReason, func(t *testing.T) {
			server, _ := providertest.JSONServer(t, http.StatusOK, `{
				"id":"failed-generation",
				"finish_reason":"`+tt.finishReason+`",
				"message":{"role":"assistant","content":[]},
				"usage":{}
			}`)

			provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
			resp, err := provider.ChatCompletion(context.Background(), &core.ChatRequest{
				Model:    "command-a",
				Messages: []core.Message{{Role: "user", Content: "hello"}},
			})
			require.Nil(t, resp)

			var gatewayErr *core.GatewayError
			require.ErrorAs(t, err, &gatewayErr)
			assert.Equal(t, core.ErrorTypeProvider, gatewayErr.Type)
			assert.Equal(t, tt.wantStatus, gatewayErr.StatusCode)
			assert.Contains(t, strings.ToLower(gatewayErr.Message), tt.wantMessage)
		})
	}
}

func TestStreamChatCompletionConvertsCohereEvents(t *testing.T) {
	server, capture := providertest.SSEServer(t, sseBody(
		`event: message-start`,
		`data: {"type":"message-start","id":"stream-id","delta":{"message":{"role":"assistant","content":[],"tool_calls":[],"citations":[]}}}`,
		``,
		`event: content-delta`,
		`data: {"type":"content-delta","index":0,"delta":{"message":{"content":{"thinking":"consider"}}}}`,
		``,
		`event: content-delta`,
		`data: {"type":"content-delta","index":0,"delta":{"message":{"content":{"text":"Hello"}}}}`,
		``,
		`event: tool-plan-delta`,
		`data: {"type":"tool-plan-delta","delta":{"message":{"tool_plan":"Use lookup."}}}`,
		``,
		`event: tool-call-start`,
		`data: {"type":"tool-call-start","index":0,"delta":{"message":{"tool_calls":{"id":"call-1","type":"function","function":{"name":"lookup","arguments":""}}}}}`,
		``,
		`event: tool-call-delta`,
		`data: {"type":"tool-call-delta","index":0,"delta":{"message":{"tool_calls":{"function":{"arguments":"{\"q\":\"x\"}"}}}}}`,
		``,
		`event: citation-start`,
		`data: {"type":"citation-start","index":0,"delta":{"message":{"citations":{"start":0,"end":5,"text":"Hello","sources":[{"type":"document","id":"doc-1"}]}}}}`,
		``,
		`event: citation-end`,
		`data: {"type":"citation-end","index":0}`,
		``,
		`event: message-end`,
		`data: {"type":"message-end","delta":{"finish_reason":"TOOL_CALL","usage":{"tokens":{"input_tokens":8,"output_tokens":3},"cached_tokens":1}}}`,
		``,
	))

	provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
	stream, err := provider.StreamChatCompletion(context.Background(), &core.ChatRequest{
		Model:         "command-a",
		Messages:      []core.Message{{Role: "user", Content: "hello"}},
		StreamOptions: &core.StreamOptions{IncludeUsage: true},
	})
	require.NoError(t, err)
	defer stream.Close()

	body, err := io.ReadAll(stream)
	require.NoError(t, err)

	streamed, _ := capture.Last(t).JSON(t)["stream"].(bool)
	assert.True(t, streamed)

	output := string(body)
	for _, want := range []string{
		`"id":"stream-id"`,
		`"role":"assistant"`,
		`"reasoning_content":"consider"`,
		`"content":"Hello"`,
		`"tool_plan":"Use lookup."`,
		`"name":"lookup"`,
		`"arguments":"{\"q\":\"x\"}"`,
		`"citations":[{"start":0,"end":5,"text":"Hello","sources":[{"type":"document","id":"doc-1"}]}]`,
		`"finish_reason":"tool_calls"`,
		`"prompt_tokens":8`,
		`"cached_tokens":1`,
		"data: [DONE]",
	} {
		assert.Contains(t, output, want)
	}
}

func TestStreamMessageEndDoesNotWaitForUpstreamEOF(t *testing.T) {
	for _, responses := range []bool{false, true} {
		for _, failure := range []bool{false, true} {
			t.Run(fmt.Sprintf("responses=%t/failure=%t", responses, failure), func(t *testing.T) {
				terminal := `data: {"type":"message-end","delta":{"finish_reason":"COMPLETE","usage":{"tokens":{"input_tokens":8,"output_tokens":3}}}}`
				if failure {
					terminal = `data: {"type":"message-end","delta":{"finish_reason":"ERROR","error":"capacity exhausted"}}`
				}
				closed := make(chan struct{})
				server, _ := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
					defer close(closed)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, sseBody(
						`data: {"type":"message-start","id":"stream-id","delta":{"message":{"role":"assistant"}}}`, "",
						`data: {"type":"content-delta","delta":{"message":{"content":{"text":"Hello"}}}}`, "",
						terminal, "", "",
					))
					assert.NoError(t, http.NewResponseController(w).Flush())
					// The terminal event is completely dispatched, but this upstream
					// intentionally keeps the connection open until its client closes.
					<-r.Context().Done()
				})
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
				var stream io.ReadCloser
				var err error
				if responses {
					stream, err = provider.StreamResponses(core.WithEnforceReturningUsageData(ctx, true), &core.ResponsesRequest{Model: "command-a", Input: "hello"})
				} else {
					stream, err = provider.StreamChatCompletion(ctx, &core.ChatRequest{
						Model: "command-a", Messages: []core.Message{{Role: "user", Content: "hello"}},
						StreamOptions: &core.StreamOptions{IncludeUsage: true},
					})
				}
				require.NoError(t, err)
				defer stream.Close()
				body, err := io.ReadAll(stream)
				require.NoError(t, err)
				assert.NoError(t, ctx.Err(), "message-end should finish before the upstream read deadline")
				output := string(body)
				assert.Contains(t, output, "Hello")
				assert.NotContains(t, output, "failed to read Cohere stream")
				assert.Equal(t, 1, strings.Count(output, "data: [DONE]"))
				if failure {
					assert.Contains(t, output, "capacity exhausted")
					if responses {
						assert.Contains(t, output, "event: response.failed")
						assert.NotContains(t, output, "event: response.completed")
					}
				} else if responses {
					assert.Contains(t, output, "event: response.completed")
					assert.NotContains(t, output, "event: response.failed")
					assert.Contains(t, output, `"input_tokens":8`)
				} else {
					assert.Contains(t, output, `"finish_reason":"stop"`)
					assert.Contains(t, output, `"prompt_tokens":8`)
				}
				select {
				case <-closed:
				case <-time.After(time.Second):
					t.Error("adapter did not close terminal upstream")
				}
			})
		}
	}
}

func TestStreamMessageEndAtTransportBoundary(t *testing.T) {
	const complete = `data: {"type":"message-end","delta":{"finish_reason":"COMPLETE","usage":{"tokens":{"input_tokens":8,"output_tokens":3}}}}`
	const failed = `data: {"type":"message-end","delta":{"finish_reason":"ERROR","error":"capacity exhausted"}}`
	for _, tt := range []struct {
		name, terminal string
		truncated      bool
		wantError      string
	}{
		{"undelimited_success_read_error", complete + "\n", true, "failed to read Cohere stream"},
		{"undelimited_failure_read_error", failed + "\n", true, "failed to read Cohere stream"},
		{"partial_json_read_error", complete[:len(complete)-1], true, "failed to read Cohere stream"},
		{"undelimited_clean_eof", complete + "\n", false, ""},
		{"undelimited_failure_clean_eof", failed, false, "capacity exhausted"},
		{"framed_success_read_error", complete + "\n\n", true, ""},
		{"framed_failure_read_error", failed + "\n\n", true, "capacity exhausted"},
	} {
		for _, responses := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/responses=%t", tt.name, responses), func(t *testing.T) {
				payload := sseBody(
					`data: {"type":"message-start","id":"stream-id","delta":{"message":{"role":"assistant"}}}`, "",
					`data: {"type":"content-delta","delta":{"message":{"content":{"text":"Hello"}}}}`, "",
					tt.terminal,
				)
				server, _ := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					if tt.truncated {
						// A short HTTP body produces io.ErrUnexpectedEOF rather
						// than a successful EOF even when the JSON is complete.
						w.Header().Set("Content-Length", strconv.Itoa(len(payload)+1))
					}
					_, _ = io.WriteString(w, payload)
					assert.NoError(t, http.NewResponseController(w).Flush())
				})
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
				var stream io.ReadCloser
				var err error
				if responses {
					stream, err = provider.StreamResponses(core.WithEnforceReturningUsageData(ctx, true), &core.ResponsesRequest{Model: "command-a", Input: "hello"})
				} else {
					stream, err = provider.StreamChatCompletion(ctx, &core.ChatRequest{
						Model: "command-a", Messages: []core.Message{{Role: "user", Content: "hello"}},
						StreamOptions: &core.StreamOptions{IncludeUsage: true},
					})
				}
				require.NoError(t, err)
				defer stream.Close()
				body, err := io.ReadAll(stream)
				require.NoError(t, err)
				output := string(body)
				assert.Contains(t, output, "Hello")
				assert.Equal(t, 1, strings.Count(output, "data: [DONE]"))
				if tt.wantError != "" {
					assert.Contains(t, output, tt.wantError)
					if tt.wantError != "capacity exhausted" {
						assert.NotContains(t, output, "capacity exhausted")
					}
					if responses {
						assert.Equal(t, 1, strings.Count(output, "event: response.failed"))
						assert.NotContains(t, output, "event: response.completed")
						assert.NotContains(t, output, `"input_tokens":8`)
					} else {
						assert.Equal(t, 1, strings.Count(output, `"type":"provider_error"`))
						assert.NotContains(t, output, `"finish_reason":"stop"`)
						assert.NotContains(t, output, `"prompt_tokens":8`)
					}
				} else {
					assert.NotContains(t, output, "failed to read Cohere stream")
					if responses {
						assert.Equal(t, 1, strings.Count(output, "event: response.completed"))
						assert.NotContains(t, output, "event: response.failed")
						assert.Contains(t, output, `"input_tokens":8`)
					} else {
						assert.Equal(t, 1, strings.Count(output, `"finish_reason":"stop"`))
						assert.Contains(t, output, `"prompt_tokens":8`)
						assert.NotContains(t, output, `"type":"provider_error"`)
					}
				}
			})
		}
	}
}

func TestStreamPreTerminalDataAtReadError(t *testing.T) {
	const previous = `data: {"type":"content-delta","delta":{"message":{"content":{"text":"Previous"}}}}`
	const pending = `data: {"type":"content-delta","delta":{"message":{"content":{"text":"Pending"}}}}`
	for _, tt := range []struct {
		name, suffix           string
		shortBody, wantPending bool
		wantError              string
	}{
		{"framed_read_error", "\n\n", true, true, "failed to read Cohere stream"},
		{"unframed_read_error", "\n", true, false, "failed to read Cohere stream"},
		{"unframed_clean_eof", "", false, true, "Cohere stream ended before message-end"},
	} {
		for _, responses := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/responses=%t", tt.name, responses), func(t *testing.T) {
				payload := sseBody(previous, "", pending+tt.suffix)
				server, _ := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					if tt.shortBody {
						w.Header().Set("Content-Length", strconv.Itoa(len(payload)+1))
					}
					_, _ = io.WriteString(w, payload)
					assert.NoError(t, http.NewResponseController(w).Flush())
				})
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
				var stream io.ReadCloser
				var err error
				if responses {
					stream, err = provider.StreamResponses(core.WithEnforceReturningUsageData(ctx, true), &core.ResponsesRequest{Model: "command-a", Input: "hello"})
				} else {
					stream, err = provider.StreamChatCompletion(ctx, &core.ChatRequest{Model: "command-a", Messages: []core.Message{{Role: "user", Content: "hello"}}, StreamOptions: &core.StreamOptions{IncludeUsage: true}})
				}
				require.NoError(t, err)
				defer stream.Close()
				body, err := io.ReadAll(stream)
				require.NoError(t, err)
				output := string(body)
				previousAt := strings.Index(output, "Previous")
				errorAt := strings.Index(output, tt.wantError)
				require.GreaterOrEqual(t, previousAt, 0)
				require.Greater(t, errorAt, previousAt, "fully dispatched text must precede failure")
				if tt.wantPending {
					pendingAt := strings.Index(output, "Pending")
					require.Greater(t, pendingAt, previousAt)
					assert.Greater(t, errorAt, pendingAt)
				} else {
					assert.NotContains(t, output, "Pending")
				}
				assert.Equal(t, 1, strings.Count(output, "data: [DONE]"))
				if responses {
					assert.Equal(t, 1, strings.Count(output, "event: response.failed"))
					assert.NotContains(t, output, "event: response.completed")
				} else {
					assert.Equal(t, 1, strings.Count(output, `"type":"provider_error"`))
					assert.NotContains(t, output, `"finish_reason":"stop"`)
				}
			})
		}
	}
}

func TestStreamChatCompletionKeepsLengthFinishAfterToolCall(t *testing.T) {
	server, _ := providertest.SSEServer(t, sseBody(
		`data: {"type":"message-start","id":"stream-id","delta":{"message":{"role":"assistant"}}}`,
		``,
		`data: {"type":"tool-call-start","index":0,"delta":{"message":{"tool_calls":{"id":"call-1","type":"function","function":{"name":"lookup","arguments":""}}}}}`,
		``,
		`data: {"type":"tool-call-delta","index":0,"delta":{"message":{"tool_calls":{"function":{"arguments":"{\"q\":"}}}}}`,
		``,
		`data: {"type":"message-end","delta":{"finish_reason":"MAX_TOKENS"}}`,
		``,
	))

	provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
	stream, err := provider.StreamChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "command-a",
		Messages: []core.Message{{Role: "user", Content: "hello"}},
	})
	require.NoError(t, err)
	defer stream.Close()

	body, err := io.ReadAll(stream)
	require.NoError(t, err)

	output := string(body)
	assert.Contains(t, output, `"finish_reason":"length"`)
	assert.NotContains(t, output, `"finish_reason":"tool_calls"`, "truncated tool call reported as complete")
}

func TestStreamChatCompletionReturnsGenerationFailure(t *testing.T) {
	server, _ := providertest.SSEServer(t, sseBody(
		`data: {"type":"message-start","id":"stream-id","delta":{"message":{"role":"assistant"}}}`,
		``,
		`data: {"type":"message-end","delta":{"finish_reason":"TIMEOUT"}}`,
		``,
	))

	provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
	stream, err := provider.StreamChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "command-a",
		Messages: []core.Message{{Role: "user", Content: "hello"}},
	})
	require.NoError(t, err)
	defer stream.Close()

	body, err := io.ReadAll(stream)
	require.NoError(t, err)

	output := string(body)
	assert.Contains(t, output, `"type":"provider_error"`)
	assert.Contains(t, output, `"message":"Cohere generation timed out"`)
	assert.NotContains(t, output, `"finish_reason":"stop"`, "stream fabricated a successful stop finish")
}

func TestStreamResponsesPropagatesGenerationFailure(t *testing.T) {
	server, _ := providertest.SSEServer(t, sseBody(
		`data: {"type":"message-start","id":"stream-id","delta":{"message":{"role":"assistant"}}}`,
		``,
		`data: {"type":"message-end","delta":{"finish_reason":"ERROR","error":"capacity exhausted"}}`,
		``,
	))

	provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
	stream, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{
		Model: "command-a",
		Input: "hello",
	})
	require.NoError(t, err)
	defer stream.Close()

	body, err := io.ReadAll(stream)
	require.NoError(t, err)

	output := string(body)
	assert.Contains(t, output, "event: response.failed")
	assert.Contains(t, output, `"status":"failed"`)
	assert.Contains(t, output, `"message":"capacity exhausted"`)
	assert.NotContains(t, output, "event: response.completed", "Responses stream fabricated response.completed")
}

func TestStreamResponsesPropagatesAdapterFailures(t *testing.T) {
	tests := []struct {
		name               string
		body               string
		contentLengthExtra int
		wantMessage        string
	}{
		{
			name: "malformed event",
			body: sseBody(
				`data: {"type":"message-start","id":"stream-id","delta":{"message":{"role":"assistant"}}}`,
				``,
				`data: {not-json}`,
				``,
			),
			wantMessage: "failed to parse Cohere stream event",
		},
		{
			name: "upstream read failure",
			body: sseBody(
				`data: {"type":"message-start","id":"stream-id","delta":{"message":{"role":"assistant"}}}`,
				``,
				`data: {"type":"content-delta","delta":{"message":{"content":{"text":"partial"}}}}`,
				``,
			),
			contentLengthExtra: 100,
			wantMessage:        "failed to read Cohere stream",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// An overstated Content-Length makes the client's read fail
			// partway, which must surface as a terminal failure event.
			server, _ := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if tt.contentLengthExtra > 0 {
					w.Header().Set("Content-Length", strconv.Itoa(len(tt.body)+tt.contentLengthExtra))
				}
				_, _ = io.WriteString(w, tt.body)
			})

			provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
			stream, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{
				Model: "command-a",
				Input: "hello",
			})
			require.NoError(t, err)
			defer stream.Close()

			body, err := io.ReadAll(stream)
			require.NoError(t, err)

			output := string(body)
			assert.Contains(t, output, "event: response.failed")
			assert.Contains(t, output, `"status":"failed"`)
			assert.Contains(t, output, `"message":"`+tt.wantMessage+`"`)
			assert.Contains(t, output, "data: [DONE]")
			assert.NotContains(t, output, "event: response.completed", "Responses stream fabricated response.completed")
		})
	}
}

func TestStreamChatCompletionDoesNotTurnIncompleteStreamIntoSuccess(t *testing.T) {
	server, _ := providertest.SSEServer(t, "data: {\"type\":\"content-delta\",\"delta\":{\"message\":{\"content\":{\"text\":\"partial\"}}}}\n\n")

	provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
	stream, err := provider.StreamChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "command-a",
		Messages: []core.Message{{Role: "user", Content: "hello"}},
	})
	require.NoError(t, err)
	defer stream.Close()

	body, err := io.ReadAll(stream)
	require.NoError(t, err)

	output := string(body)
	assert.Contains(t, output, `"message":"Cohere stream ended before message-end"`)
	assert.NotContains(t, output, `"finish_reason":"stop"`, "stream fabricated a successful stop finish")
	assert.Contains(t, output, "data: [DONE]")
}

func TestEmbeddingsTranslatesOpenAIShape(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"id":"embed-id",
		"response_type":"embeddings_by_type",
		"embeddings":{"float":[[0.1,0.2],[0.3,0.4]]},
		"meta":{"billed_units":{"input_tokens":7}}
	}`)

	provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
	dimensions := 2
	resp, err := provider.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model:      "embed-v4.0",
		Input:      []any{"one", "two"},
		Dimensions: &dimensions,
		ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
			"truncate": json.RawMessage(`"END"`),
		}),
	})
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, "/v2/embed", sent.Path)
	captured := sent.JSON(t)
	assert.Equal(t, "search_document", captured["input_type"])
	assert.Equal(t, float64(2), captured["output_dimension"])
	assert.Equal(t, []any{"float"}, captured["embedding_types"])
	assert.Equal(t, "END", captured["truncate"])

	assert.Equal(t, "list", resp.Object)
	assert.Equal(t, "embed-v4.0", resp.Model)
	assert.Equal(t, "cohere", resp.Provider)
	require.Len(t, resp.Data, 2)
	assert.Equal(t, `[0.3,0.4]`, string(resp.Data[1].Embedding))
	assert.Equal(t, 7, resp.Usage.PromptTokens)
	assert.Equal(t, 7, resp.Usage.TotalTokens)
}

func TestEmbeddingsRejectsMismatchedVectorCount(t *testing.T) {
	for _, tc := range []struct {
		name     string
		encoding string
		body     string
		message  string
	}{
		{"fewer float vectors", "", `{"embeddings":{"float":[[0.1]]}}`, "Cohere returned 1 embeddings for 2 inputs"},
		{"extra base64 vectors", "base64", `{"embeddings":{"base64":["AAAA","BBBB","CCCC"]}}`, "Cohere returned 3 embeddings for 2 inputs"},
		{"missing base64 vectors", "base64", `{"embeddings":{"float":[[0.1],[0.2]]}}`, "Cohere returned 0 embeddings for 2 inputs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := providertest.JSONServer(t, http.StatusOK, tc.body)
			provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})

			resp, err := provider.Embeddings(context.Background(), &core.EmbeddingRequest{
				Model:          "embed-v4.0",
				Input:          []string{"one", "two"},
				EncodingFormat: tc.encoding,
			})

			var gatewayErr *core.GatewayError
			require.ErrorAs(t, err, &gatewayErr)
			assert.Equal(t, http.StatusBadGateway, gatewayErr.HTTPStatusCode())
			assert.Equal(t, tc.message, gatewayErr.Message)
			assert.Nil(t, resp)
		})
	}
}

func TestEmbeddingsSupportsBase64(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"embeddings":{"base64":["AAAA","BBBB"]}}`)
	provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})

	resp, err := provider.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model:          "embed-v4.0",
		Input:          []string{"one", "two"},
		EncodingFormat: "base64",
	})
	require.NoError(t, err)
	require.Len(t, resp.Data, 2)
	assert.Equal(t, `"BBBB"`, string(resp.Data[1].Embedding))
}

func TestEmbeddingsSplitsInputsIntoCohereBatches(t *testing.T) {
	server, capture := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Texts []string `json:"texts"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(body.Texts) > 96 {
			http.Error(w, `{"message":"invalid request: total number of texts must be at most 96"}`, http.StatusBadRequest)
			return
		}
		vectors := make([][]float64, 0, len(body.Texts))
		for _, text := range body.Texts {
			n, err := strconv.Atoi(strings.TrimPrefix(text, "input-"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			vectors = append(vectors, []float64{float64(n)})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"embeddings": map[string]any{"float": vectors},
			"meta":       map[string]any{"billed_units": map[string]any{"input_tokens": len(body.Texts)}},
		})
	})
	provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})

	inputs := make([]string, 150)
	for i := range inputs {
		inputs[i] = "input-" + strconv.Itoa(i)
	}
	resp, err := provider.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model: "embed-v4.0",
		Input: inputs,
	})
	require.NoError(t, err)

	var batchSizes []int
	for _, sent := range capture.All() {
		texts, ok := sent.JSON(t)["texts"].([]any)
		require.True(t, ok, "texts must be an array")
		batchSizes = append(batchSizes, len(texts))
	}
	assert.Equal(t, []int{96, 54}, batchSizes)
	require.Len(t, resp.Data, 150)
	for i, data := range resp.Data {
		assert.Equal(t, i, data.Index)
		assert.Equal(t, "["+strconv.Itoa(i)+"]", string(data.Embedding))
	}
	assert.Equal(t, core.EmbeddingUsage{PromptTokens: 150, TotalTokens: 150}, resp.Usage)
}

func TestListModelsFiltersUnsupportedEndpointsAndRotatesKeys(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{"models":[
		{"name":"command-a","endpoints":["chat"],"context_length":128000,"features":["json_mode","json_schema","tools","strict_tools","safety_modes"],"supports_vision":true},
		{"name":"embed-v4.0","endpoints":["embed"]},
		{"name":"cohere-transcribe-03-2026","endpoints":["transcriptions"]},
		{"name":"rerank-v3.5","endpoints":["rerank"]},
		{"name":"legacy-unknown"}
	]}`)

	provider := newTestProvider("first", server.URL, server.Client(), llmclient.Hooks{})
	provider.keys = providers.NewKeyring("first", "second")
	for range 2 {
		resp, err := provider.ListModels(context.Background())
		require.NoError(t, err)
		require.Len(t, resp.Data, 4)
		require.NotNil(t, resp.Data[0].Metadata)
		require.NotNil(t, resp.Data[0].Metadata.ContextWindow)
		assert.Equal(t, 128000, *resp.Data[0].Metadata.ContextWindow)
		assert.Equal(t, map[string]bool{
			"json_mode":         true,
			"structured_output": true,
			"function_calling":  true,
			"strict_tools":      true,
			"safety_modes":      true,
			"vision":            true,
		}, resp.Data[0].Metadata.Capabilities, "features map onto the catalog's keys; Cohere-only ones keep their name")

		wantModes := map[string][]string{
			"command-a":                 {"chat"},
			"embed-v4.0":                {"embedding"},
			"cohere-transcribe-03-2026": {"audio_transcription"},
			"legacy-unknown":            nil,
		}
		for _, model := range resp.Data {
			want := wantModes[model.ID]
			if len(want) == 0 {
				if model.Metadata != nil {
					assert.Empty(t, model.Metadata.Modes, "%s Modes", model.ID)
				}
				continue
			}
			require.NotNil(t, model.Metadata, "%s Metadata", model.ID)
			assert.Equal(t, want, model.Metadata.Modes, "%s Modes", model.ID)
			assert.Equal(t, core.CategoriesForModes(want), model.Metadata.Categories, "%s Categories", model.ID)
		}
	}

	requests := capture.All()
	require.Len(t, requests, 2)
	for i, sent := range requests {
		assert.Equal(t, "/v1/models", sent.Path, "request %d", i)
		assert.Equal(t, "1000", sent.Query.Get("page_size"), "request %d", i)
	}
	assert.Equal(t, "Bearer first", requests[0].Header.Get("Authorization"))
	assert.Equal(t, "Bearer second", requests[1].Header.Get("Authorization"))
}

func TestInvalidCohereRequestsReturnClientErrors(t *testing.T) {
	_, err := toCohereChatRequest(&core.ChatRequest{
		Model:      "command-a",
		Messages:   []core.Message{{Role: "user", Content: "hello"}},
		ToolChoice: "required",
	}, false)
	assertInvalidRequest(t, err)

	_, err = toCohereChatRequest(&core.ChatRequest{
		Model:    "command-a",
		Messages: []core.Message{{Role: "user", Content: "hello"}},
		ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
			"response_format": json.RawMessage(`{"type":"json_schema","json_schema":{"name":"missing-schema"}}`),
		}),
	}, false)
	assertInvalidRequest(t, err)

	_, err = toCohereEmbedRequest(&core.EmbeddingRequest{
		Model: "embed-v4.0",
		Input: []any{"text", []any{1, 2}},
	})
	assertInvalidRequest(t, err)
}

func TestPassthroughForwardsNativeCohereRequest(t *testing.T) {
	const upstreamBody = `{"message":"rate limited"}`
	server, capture := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Upstream-Request-ID", "cohere-request-1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, upstreamBody)
	})

	provider := newTestProvider("test-key", server.URL, server.Client(), llmclient.Hooks{})
	resp, err := provider.Passthrough(context.Background(), &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "v2/rerank?priority=high",
		Body:     io.NopCloser(strings.NewReader(`{"model":"rerank-v3.5","query":"gateway"}`)),
		Headers:  http.Header{"X-Client-Trace": {"trace-123"}},
	})
	require.NoError(t, err)
	defer resp.Body.Close()

	sent := capture.Last(t)
	assert.Equal(t, "/v2/rerank", sent.Path)
	assert.Equal(t, "high", sent.Query.Get("priority"))
	assert.Equal(t, "Bearer test-key", sent.Header.Get("Authorization"))
	assert.Equal(t, "trace-123", sent.Header.Get("X-Client-Trace"))
	assert.Contains(t, string(sent.Body), `"rerank-v3.5"`)

	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.Equal(t, []string{"cohere-request-1"}, resp.Headers["X-Upstream-Request-Id"])

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, upstreamBody, string(body))
}

func assertInvalidRequest(t *testing.T, err error) {
	t.Helper()
	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, core.ErrorTypeInvalidRequest, gatewayErr.Type)
}

func TestToCohereTools_AllowedToolsNarrowsDeclaredTools(t *testing.T) {
	tool := func(name string) map[string]any {
		return map[string]any{"type": "function", "function": map[string]any{"name": name}}
	}
	tools := []map[string]any{tool("tool_a"), tool("tool_b"), tool("tool_c")}
	allowed := func(mode string, names ...string) map[string]any {
		entries := make([]any, 0, len(names))
		for _, name := range names {
			entries = append(entries, map[string]any{"type": "function", "function": map[string]any{"name": name}})
		}
		return map[string]any{"type": "allowed_tools", "allowed_tools": map[string]any{"mode": mode, "tools": entries}}
	}
	names := func(converted []map[string]any) []string {
		var out []string
		for _, tool := range converted {
			out = append(out, tool["function"].(map[string]any)["name"].(string))
		}
		return out
	}

	converted, choice, err := toCohereTools(tools, allowed("required", "tool_c", "tool_a"))
	require.NoError(t, err)
	assert.Equal(t, []string{"tool_a", "tool_c"}, names(converted))
	assert.Equal(t, "REQUIRED", choice)

	converted, choice, err = toCohereTools(tools, allowed("auto", "tool_b"))
	require.NoError(t, err)
	assert.Equal(t, []string{"tool_b"}, names(converted))
	assert.Empty(t, choice)

	_, _, err = toCohereTools(tools, allowed("required", "unknown"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "tool_choice.allowed_tools.tools")
}

func TestProviderErrorsReportConfiguredInstanceName(t *testing.T) {
	newNamedProvider := func(t *testing.T, body string) *Provider {
		server, _ := providertest.JSONServer(t, http.StatusOK, body)
		opts := providertest.Options(llmclient.Hooks{})
		opts.HTTPClient = server.Client()
		opts.Name = "cohere-eu"
		return New(providers.ProviderConfig{APIKey: "key", BaseURL: server.URL}, opts).(*Provider)
	}
	for _, tc := range []struct {
		name string
		body string
		call func(*Provider) error
	}{
		{"chat generation failure", `{"finish_reason":"ERROR"}`, func(p *Provider) error {
			_, err := p.ChatCompletion(context.Background(), &core.ChatRequest{
				Model:    "command-a-03-2025",
				Messages: []core.Message{{Role: "user", Content: "hi"}},
			})
			return err
		}},
		{"embedding count mismatch", `{"embeddings":{"float":[[0.1]]}}`, func(p *Provider) error {
			_, err := p.Embeddings(context.Background(), &core.EmbeddingRequest{
				Model: "embed-v4.0",
				Input: []string{"one", "two"},
			})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gatewayErr *core.GatewayError
			require.ErrorAs(t, tc.call(newNamedProvider(t, tc.body)), &gatewayErr)
			assert.Equal(t, "cohere-eu", gatewayErr.Provider)
		})
	}
}

func TestChatCompletionToolResultContent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		withImage bool
	}{
		{name: "text only"},
		{name: "text and image", withImage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{"finish_reason":"COMPLETE"}`)
			provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})
			content := []core.ContentPart{{Type: "text", Text: "sunny"}}
			if tc.withImage {
				content = append(content, core.ContentPart{
					Type:     "image_url",
					ImageURL: &core.ImageURLContent{URL: "https://example.com/weather.png"},
				})
			}
			resp, err := provider.ChatCompletion(context.Background(), &core.ChatRequest{
				Model: "command-a-plus-05-2026",
				Messages: []core.Message{
					{Role: "tool", ToolCallID: "call-1", Content: content},
				},
			})

			if tc.withImage {
				assert.Zero(t, capture.Count())
				assert.Nil(t, resp)
				var gatewayErr *core.GatewayError
				require.ErrorAs(t, err, &gatewayErr)
				assert.Equal(t, http.StatusBadRequest, gatewayErr.HTTPStatusCode())
				assert.Contains(t, err.Error(), "messages[0]")
				assert.Contains(t, err.Error(), "only support text content")
				return
			}

			require.NoError(t, err)
			require.NotNil(t, resp)
			require.Equal(t, 1, capture.Count())
			var request struct {
				Messages []struct {
					Role       string `json:"role"`
					ToolCallID string `json:"tool_call_id"`
					Content    string `json:"content"`
				} `json:"messages"`
			}
			require.NoError(t, json.Unmarshal(capture.Last(t).Body, &request))
			require.Len(t, request.Messages, 1)
			assert.Equal(t, "tool", request.Messages[0].Role)
			assert.Equal(t, "call-1", request.Messages[0].ToolCallID)
			assert.JSONEq(t, `{"result":"sunny"}`, request.Messages[0].Content)
		})
	}
}

func TestChatCompletion_StopSequences(t *testing.T) {
	tests := []struct {
		name     string
		extra    string
		want     any
		wantOmit bool
	}{
		{
			name:  "stop within limit is kept",
			extra: `,"stop":["a","b","c","d","e"]`,
			want:  []any{"a", "b", "c", "d", "e"},
		},
		{
			name:  "stop over limit is truncated",
			extra: `,"stop":["a","b","c","d","e","f","g"]`,
			want:  []any{"a", "b", "c", "d", "e"},
		},
		{
			name:  "stop bare string is wrapped",
			extra: `,"stop":"END"`,
			want:  []any{"END"},
		},
		{
			name:     "stop null is omitted",
			extra:    `,"stop":null`,
			wantOmit: true,
		},
		{
			name:  "stop_sequences over limit is truncated",
			extra: `,"stop_sequences":["1","2","3","4","5","6"]`,
			want:  []any{"1", "2", "3", "4", "5"},
		},
		{
			name:     "stop_sequences null is omitted",
			extra:    `,"stop_sequences":null`,
			wantOmit: true,
		},
		{
			name:  "stop null falls back to stop_sequences",
			extra: `,"stop":null,"stop_sequences":["x","y"]`,
			want:  []any{"x", "y"},
		},
		{
			name:     "empty stop string is omitted",
			extra:    `,"stop":""`,
			wantOmit: true,
		},
		{
			name:  "empty stop list falls back to stop_sequences",
			extra: `,"stop":[],"stop_sequences":["x"]`,
			want:  []any{"x"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{"finish_reason":"COMPLETE"}`)
			provider := newTestProvider("key", server.URL, server.Client(), llmclient.Hooks{})

			var req core.ChatRequest
			body := `{"model":"command-a-03-2025","messages":[{"role":"user","content":"hi"}]` + tt.extra + `}`
			require.NoError(t, json.Unmarshal([]byte(body), &req))

			_, err := provider.ChatCompletion(context.Background(), &req)
			require.NoError(t, err)

			sent := capture.Last(t).JSON(t)
			if tt.wantOmit {
				_, exists := sent["stop_sequences"]
				assert.False(t, exists, "stop_sequences should be omitted when null")
				return
			}
			assert.Equal(t, tt.want, sent["stop_sequences"])
		})
	}
}
