package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/enterpilot/gomodel/internal/streaming"
)

const responsesJSON = `{"id":"resp_1","object":"response","created_at":1700000000,"model":"gpt-6-sol","status":"completed",
	"output":[{"type":"reasoning","id":"rs_1","summary":[]},
		{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"Checking.","annotations":[]}]},
		{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Paris\"}"}],
	"usage":{"input_tokens":1000,"output_tokens":50,"total_tokens":1050,
		"input_tokens_details":{"cached_tokens":800,"cache_write_tokens":150},"output_tokens_details":{"reasoning_tokens":20}}}`

var weatherTool = []map[string]any{{"type": "function", "function": map[string]any{
	"name": "get_weather", "parameters": map[string]any{"type": "object"},
}}}

func newRoutingProvider(t *testing.T) (*Provider, *providertest.Capture) {
	t.Helper()
	server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, providertest.ChatCompletionJSON)
		},
		"/responses": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, responsesJSON)
		},
	})
	provider := New(providers.ProviderConfig{APIKey: testAPIKey, BaseURL: server.URL}, providertest.Options(llmclient.Hooks{})).(*Provider)
	return provider, capture
}

func toolMessages(content any) []core.Message {
	return []core.Message{
		{Role: "user", Content: "Take a screenshot"},
		{Role: "assistant", ToolCalls: []core.ToolCall{{ID: "call_1", Type: "function", Function: core.FunctionCall{Name: "screenshot", Arguments: "{}"}}}},
		{Role: "tool", ToolCallID: "call_1", Content: content},
	}
}

// A chat request goes to the Responses API only when Chat Completions would
// reject it or hide part of it from the model, and only when it translates
// exactly.
func TestChatCompletion_RoutesToResponsesOnlyWhenChatCannotServe(t *testing.T) {
	image := []core.ContentPart{
		{Type: "text", Text: "done"},
		{Type: "image_url", ImageURL: &core.ImageURLContent{URL: "data:image/png;base64,AAAA"}},
	}
	tests := []struct {
		name     string
		req      core.ChatRequest
		wantPath string
	}{
		{name: "tools without effort stay on chat", wantPath: "/chat/completions",
			req: core.ChatRequest{Model: "gpt-6-luna", Tools: weatherTool}},
		{name: "tools with effort on gpt-6", wantPath: "/responses",
			req: core.ChatRequest{Model: "gpt-6-luna", Tools: weatherTool, Reasoning: &core.Reasoning{Effort: "low"}}},
		{name: "tools with flat effort on gpt-5.6", wantPath: "/responses",
			req: core.ChatRequest{Model: "gpt-5.6-terra", Tools: weatherTool,
				ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"high"`)})}},
		{name: "tools with effort none stay on chat", wantPath: "/chat/completions",
			req: core.ChatRequest{Model: "gpt-6-luna", Tools: weatherTool, Reasoning: &core.Reasoning{Effort: "none"}}},
		{name: "tools on astra", wantPath: "/responses",
			req: core.ChatRequest{Model: "gpt-6-astra", Tools: weatherTool}},
		{name: "tools on gpt-6.1", wantPath: "/responses",
			req: core.ChatRequest{Model: "gpt-6.1-sol", Tools: weatherTool}},
		{name: "gpt-5.5 keeps tools with effort on chat", wantPath: "/chat/completions",
			req: core.ChatRequest{Model: "gpt-5.5", Tools: weatherTool, Reasoning: &core.Reasoning{Effort: "high"}}},
		{name: "effort without tools stays on chat", wantPath: "/chat/completions",
			req: core.ChatRequest{Model: "gpt-6-luna", Reasoning: &core.Reasoning{Effort: "high"}}},
		{name: "tool result with an image", wantPath: "/responses",
			req: core.ChatRequest{Model: "gpt-5.6-terra", Messages: toolMessages(image)}},
		{name: "text tool result stays on chat", wantPath: "/chat/completions",
			req: core.ChatRequest{Model: "gpt-5.6-terra", Messages: toolMessages("done")}},
		{name: "file by URL", wantPath: "/responses",
			req: core.ChatRequest{Model: "gpt-6-luna", Messages: []core.Message{{Role: "user", Content: []core.ContentPart{
				{Type: "file", File: &core.FileContent{FileURL: "https://example.com/a.pdf"}},
			}}}}},
		{name: "gpt-4o tool result with an image", wantPath: "/responses",
			req: core.ChatRequest{Model: "gpt-4o", Messages: toolMessages(image)}},
		{name: "custom model name stays on chat", wantPath: "/chat/completions",
			req: core.ChatRequest{Model: "llama-3.3-70b", Messages: toolMessages(image)}},
		{name: "untranslatable field stays on chat", wantPath: "/chat/completions",
			req: core.ChatRequest{Model: "gpt-6-astra", Tools: weatherTool,
				ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"n": json.RawMessage(`2`)})}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, capture := newRoutingProvider(t)
			req := tt.req
			if req.Messages == nil {
				req.Messages = []core.Message{{Role: "user", Content: "Weather in Paris?"}}
			}
			_, err := provider.ChatCompletion(context.Background(), &req)
			require.NoError(t, err)
			assert.Equal(t, "/"+strings.TrimPrefix(tt.wantPath, "/"), capture.Last(t).Path)
		})
	}
}

// The translated body carries every chat member in its Responses form: roles
// and content parts, assistant tool calls and tool results (attachments kept),
// non-strict function tools, the named tool choice, token limit, effort,
// structured output and pass-through fields. Temperature is dropped as on the
// reasoning chat path, and nothing is stored on OpenAI's side.
func TestChatToResponsesRequest_TranslatesEveryMember(t *testing.T) {
	maxTokens := 500
	temperature := 0.3
	req := &core.ChatRequest{
		Model:       "gpt-6-astra",
		MaxTokens:   &maxTokens,
		Temperature: &temperature,
		User:        "user-1",
		Reasoning:   &core.Reasoning{Effort: "low"},
		Tools:       weatherTool,
		ToolChoice:  map[string]any{"type": "function", "function": map[string]any{"name": "get_weather"}},
		Messages: []core.Message{
			{Role: "system", Content: "Be brief."},
			{Role: "user", Content: []core.ContentPart{
				{Type: "text", Text: "Look"},
				{Type: "image_url", ImageURL: &core.ImageURLContent{URL: "https://example.com/a.png", Detail: "original"}},
				{Type: "file", File: &core.FileContent{FileData: "data:application/pdf;base64,AAAA", Filename: "a.pdf"}},
			}},
			{Role: "assistant", Content: "Checking.", ToolCalls: []core.ToolCall{
				{ID: "call_1", Type: "function", Function: core.FunctionCall{Name: "get_weather", Arguments: `{"city":"Paris"}`}},
			}},
			{Role: "tool", ToolCallID: "call_1", Content: "Sunny"},
			{Role: "tool", ToolCallID: "call_2", Content: []core.ContentPart{
				{Type: "image_url", ImageURL: &core.ImageURLContent{URL: "data:image/png;base64,BBBB"}},
			}},
		},
		ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
			"prompt_cache_key": json.RawMessage(`"k1"`),
			"verbosity":        json.RawMessage(`"low"`),
			"response_format":  json.RawMessage(`{"type":"json_schema","json_schema":{"name":"p","strict":true,"schema":{"type":"object"}}}`),
		}),
	}

	got, err := chatToResponsesRequest(req)
	require.NoError(t, err)
	body, err := json.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"model": "gpt-6-astra",
		"input": [
			{"role": "system", "content": [{"type": "input_text", "text": "Be brief."}]},
			{"role": "user", "content": [
				{"type": "input_text", "text": "Look"},
				{"type": "input_image", "image_url": "https://example.com/a.png", "detail": "original"},
				{"type": "input_file", "file_data": "data:application/pdf;base64,AAAA", "filename": "a.pdf"}]},
			{"role": "assistant", "content": [{"type": "output_text", "text": "Checking."}]},
			{"type": "function_call", "call_id": "call_1", "name": "get_weather", "arguments": "{\"city\":\"Paris\"}"},
			{"type": "function_call_output", "call_id": "call_1", "output": "Sunny"},
			{"type": "function_call_output", "call_id": "call_2", "output": [
				{"type": "input_image", "image_url": "data:image/png;base64,BBBB", "detail": "auto"}]}
		],
		"tools": [{"type": "function", "name": "get_weather", "parameters": {"type": "object"}, "strict": false}],
		"tool_choice": {"type": "function", "name": "get_weather"},
		"max_output_tokens": 500,
		"reasoning": {"effort": "low", "summary": "auto"},
		"text": {"verbosity": "low", "format": {"type": "json_schema", "name": "p", "strict": true, "schema": {"type": "object"}}},
		"store": false,
		"user": "user-1",
		"prompt_cache_key": "k1"
	}`, string(body))
}

// OpenAI rejects inline file data without a filename, so a file that arrives
// without one is named for its media type.
func TestChatToResponsesRequest_NamesUnnamedInlineFiles(t *testing.T) {
	got, err := chatToResponsesRequest(&core.ChatRequest{Model: "gpt-6-astra", Messages: toolMessages([]core.ContentPart{
		{Type: "file", File: &core.FileContent{FileData: "data:application/pdf;base64,AAAA"}},
	})})
	require.NoError(t, err)
	items := got.Input.([]any)
	output := items[len(items)-1].(map[string]any)["output"].([]any)
	assert.Equal(t, map[string]any{"type": "input_file", "file_data": "data:application/pdf;base64,AAAA", "filename": "document.pdf"}, output[0])
}

func TestChatToResponsesRequest_RejectsWhatItCannotCarry(t *testing.T) {
	tests := []struct {
		name string
		req  core.ChatRequest
	}{
		{name: "unknown member", req: core.ChatRequest{Model: "gpt-6-astra",
			ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"logprobs": json.RawMessage(`true`)})}},
		{name: "audio input", req: core.ChatRequest{Model: "gpt-6-astra", Messages: []core.Message{{Role: "user", Content: []core.ContentPart{
			{Type: "input_audio", InputAudio: &core.InputAudioContent{Data: "AAAA", Format: "wav"}},
		}}}}},
		{name: "custom tool", req: core.ChatRequest{Model: "gpt-6-astra",
			Tools: []map[string]any{{"type": "custom", "custom": map[string]any{"name": "grep"}}}}},
		{name: "unknown role", req: core.ChatRequest{Model: "gpt-6-astra", Messages: []core.Message{{Role: "function", Content: "x"}}}},
		{name: "speaker name", req: core.ChatRequest{Model: "gpt-6-astra", Messages: []core.Message{{Role: "user", Content: "x",
			ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"name": json.RawMessage(`"ada"`)})}}}},
		{name: "part member", req: core.ChatRequest{Model: "gpt-6-astra", Messages: []core.Message{{Role: "user", Content: []core.ContentPart{
			{Type: "text", Text: "x", ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"x_note": json.RawMessage(`1`)})},
		}}}}},
		{name: "image member", req: core.ChatRequest{Model: "gpt-6-astra", Messages: []core.Message{{Role: "user", Content: []core.ContentPart{
			{Type: "image_url", ImageURL: &core.ImageURLContent{URL: "https://example.com/a.png",
				ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"x_crop": json.RawMessage(`1`)})}},
		}}}}},
		{name: "file member", req: core.ChatRequest{Model: "gpt-6-astra", Messages: []core.Message{{Role: "user", Content: []core.ContentPart{
			{Type: "file", File: &core.FileContent{FileURL: "https://example.com/a.pdf",
				ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"x_pages": json.RawMessage(`2`)})}},
		}}}}},
		{name: "assistant image without text", req: core.ChatRequest{Model: "gpt-6-astra", Messages: []core.Message{{Role: "assistant", Content: []core.ContentPart{
			{Type: "image_url", ImageURL: &core.ImageURLContent{URL: "https://example.com/a.png"}},
		}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := chatToResponsesRequest(&tt.req)
			require.ErrorIs(t, err, errNotTranslatable)
		})
	}
}

// A client replays the assistant turns it received, including the reasoning
// text the gateway itself wrote. Those members have no place in the Responses
// API, but they must not fail the request: rejecting them broke every follow-up
// turn of a Responses-only model as soon as the client echoed the history.
func TestChatToResponsesRequest_DropsReplayedReasoning(t *testing.T) {
	req := &core.ChatRequest{
		Model: "muse-spark-1.3-contributor",
		Messages: []core.Message{
			{Role: "user", Content: "hagamos un plan"},
			{Role: "assistant", Content: "ok", ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
				"reasoning_content": json.RawMessage(`"pense el plan"`),
			})},
			{Role: "assistant", Content: "ok", ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
				"reasoning": json.RawMessage(`{"effort":"high"}`),
			})},
		},
	}
	got, err := chatToResponsesRequest(req)
	require.NoError(t, err)
	body, err := json.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(body), "reasoning_content")
	assert.NotContains(t, string(body), "pense el plan")
}

// The reasoning exemption is scoped to assistant messages: they are the ones
// the converter itself produced. On any other role the same members are
// foreign and must still be rejected instead of silently dropped.
func TestChatToResponsesRequest_DropsReplayedReasoningOnlyForAssistant(t *testing.T) {
	fields := func() core.UnknownJSONFields {
		return core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
			"reasoning_content": json.RawMessage(`"pense el plan"`),
		})
	}
	tests := []struct {
		name string
		role string
	}{
		{name: "user", role: "user"},
		{name: "system", role: "system"},
		{name: "tool", role: "tool"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := chatToResponsesRequest(&core.ChatRequest{
				Model:    "muse-spark-1.3-contributor",
				Messages: []core.Message{{Role: tt.role, Content: "x", ExtraFields: fields()}},
			})
			require.ErrorIs(t, err, errNotTranslatable)
		})
	}
}

func TestChatCompletion_ViaResponsesRendersChatCompletion(t *testing.T) {
	provider, capture := newRoutingProvider(t)
	resp, err := provider.ChatCompletion(context.Background(), &core.ChatRequest{
		Model: "gpt-6-sol", Tools: weatherTool, Reasoning: &core.Reasoning{Effort: "low"},
		Messages: []core.Message{{Role: "user", Content: "Weather in Paris?"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "/responses", capture.Last(t).Path)

	require.Len(t, resp.Choices, 1)
	choice := resp.Choices[0]
	assert.Equal(t, "tool_calls", choice.FinishReason)
	assert.Equal(t, "Checking.", choice.Message.Content)
	require.Len(t, choice.Message.ToolCalls, 1)
	assert.Equal(t, core.ToolCall{ID: "call_1", Type: "function",
		Function: core.FunctionCall{Name: "get_weather", Arguments: `{"city":"Paris"}`}}, choice.Message.ToolCalls[0])
	assert.Equal(t, "chat.completion", resp.Object)
	assert.Equal(t, int64(1700000000), resp.Created)
	assert.Equal(t, 1000, resp.Usage.PromptTokens)
	assert.Equal(t, 50, resp.Usage.CompletionTokens)
	require.NotNil(t, resp.Usage.PromptTokensDetails)
	assert.Equal(t, 800, resp.Usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, 150, resp.Usage.PromptTokensDetails.CacheWriteTokens)
	require.NotNil(t, resp.Usage.CompletionTokensDetails)
	assert.Equal(t, 20, resp.Usage.CompletionTokensDetails.ReasoningTokens)
}

func TestChatResponseFromResponses_StatusMapping(t *testing.T) {
	t.Run("max output tokens is length", func(t *testing.T) {
		resp, err := chatResponseFromResponses(&core.ResponsesResponse{Status: "incomplete",
			IncompleteDetails: &core.ResponsesIncompleteDetails{Reason: "max_output_tokens"}}, "openai")
		require.NoError(t, err)
		assert.Equal(t, "length", resp.Choices[0].FinishReason)
		assert.Empty(t, resp.Choices[0].Message.Content)
	})
	t.Run("refusal is the refusal member", func(t *testing.T) {
		var resp core.ResponsesResponse
		require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_1","status":"completed","output":[{"type":"message","id":"m1","role":"assistant",
			"content":[{"type":"refusal","refusal":"I can't help with that."}]}]}`), &resp))
		chat, err := chatResponseFromResponses(&resp, "openai")
		require.NoError(t, err)
		body, err := json.Marshal(chat.Choices[0].Message)
		require.NoError(t, err)
		assert.JSONEq(t, `{"role":"assistant","content":"","refusal":"I can't help with that."}`, string(body))
		assert.Equal(t, "stop", chat.Choices[0].FinishReason)
	})
	t.Run("interrupted turn is an error", func(t *testing.T) {
		_, err := chatResponseFromResponses(&core.ResponsesResponse{Status: "incomplete",
			IncompleteDetails: &core.ResponsesIncompleteDetails{Reason: "interrupted"},
			Output:            []core.ResponsesOutputItem{{Type: "function_call", CallID: "call_1", Name: "f", Arguments: "{"}}}, "openai")
		var gwErr *core.GatewayError
		require.ErrorAs(t, err, &gwErr)
		assert.Contains(t, gwErr.Message, "interrupted")
	})
	t.Run("failed is an error with the upstream message", func(t *testing.T) {
		_, err := chatResponseFromResponses(&core.ResponsesResponse{Status: "failed",
			Error: &core.ResponsesError{Code: "server_error", Message: "boom"}}, "openai")
		var gwErr *core.GatewayError
		require.ErrorAs(t, err, &gwErr)
		assert.Contains(t, gwErr.Message, "boom")
	})
}

// sse renders events as Responses SSE data lines, compacting each so a
// fixture written across lines stays one line, as on the wire.
func sse(events ...string) string {
	var b strings.Builder
	for _, event := range events {
		var compact bytes.Buffer
		if err := json.Compact(&compact, []byte(event)); err != nil {
			panic(err)
		}
		b.WriteString("event: x\ndata: " + compact.String() + "\n\n")
	}
	return b.String()
}

func readChatChunks(t *testing.T, stream io.ReadCloser) ([]map[string]any, string, error) {
	t.Helper()
	defer func() { _ = stream.Close() }()
	body, err := io.ReadAll(stream)
	var chunks []map[string]any
	for line := range strings.SplitSeq(string(body), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		var chunk map[string]any
		require.NoError(t, json.Unmarshal([]byte(data), &chunk))
		chunks = append(chunks, chunk)
	}
	return chunks, string(body), err
}

func TestStreamChatCompletion_ViaResponsesStreamsChatChunks(t *testing.T) {
	upstream := sse(
		`{"type":"response.created","response":{"id":"resp_1","created_at":1700000000,"model":"gpt-6-astra","status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","delta":"Check"}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","delta":"ing."}`,
		`{"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"{\"city\":"}`,
		`{"type":"response.output_item.added","output_index":3,"item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"get_weather","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_2","delta":"{\"city\":\"Oslo\"}"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_1","delta":"\"Paris\"}"}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],
			"usage":{"input_tokens":1000,"output_tokens":50,"total_tokens":1050,"input_tokens_details":{"cached_tokens":800,"cache_write_tokens":150}}}}`,
	)
	server, capture := providertest.SSEServer(t, upstream)
	provider := New(providers.ProviderConfig{APIKey: testAPIKey, BaseURL: server.URL}, providertest.Options(llmclient.Hooks{})).(*Provider)

	stream, err := provider.StreamChatCompletion(context.Background(), &core.ChatRequest{
		Model: "gpt-6-astra", Tools: weatherTool, StreamOptions: &core.StreamOptions{IncludeUsage: true},
		Messages: []core.Message{{Role: "user", Content: "Weather in Paris and Oslo?"}},
	})
	require.NoError(t, err)
	chunks, body, err := readChatChunks(t, stream)
	require.NoError(t, err)
	assert.Equal(t, "/responses", capture.Last(t).Path)
	assert.Equal(t, true, capture.Last(t).JSON(t)["stream"])
	assert.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"), "stream must end with [DONE]")

	var text string
	args := map[float64]string{}
	ids := map[float64]string{}
	var finish any
	var usage map[string]any
	for _, chunk := range chunks {
		assert.Equal(t, "resp_1", chunk["id"])
		assert.Equal(t, "gpt-6-astra", chunk["model"])
		choice := chunk["choices"].([]any)[0].(map[string]any)
		delta := choice["delta"].(map[string]any)
		if content, ok := delta["content"].(string); ok {
			text += content
		}
		for _, call := range asSlice(delta["tool_calls"]) {
			call := call.(map[string]any)
			index := call["index"].(float64)
			if id, ok := call["id"].(string); ok {
				ids[index] = id
			}
			args[index] += call["function"].(map[string]any)["arguments"].(string)
		}
		if choice["finish_reason"] != nil {
			finish = choice["finish_reason"]
		}
		if u, ok := chunk["usage"].(map[string]any); ok {
			usage = u
		}
	}
	assert.Equal(t, "Checking.", text)
	assert.Equal(t, map[float64]string{0: "call_1", 1: "call_2"}, ids)
	assert.Equal(t, map[float64]string{0: `{"city":"Paris"}`, 1: `{"city":"Oslo"}`}, args)
	assert.Equal(t, "tool_calls", finish)
	require.NotNil(t, usage)
	assert.Equal(t, float64(1000), usage["prompt_tokens"])
	assert.Equal(t, map[string]any{"cached_tokens": float64(800), "cache_write_tokens": float64(150),
		"audio_tokens": float64(0), "text_tokens": float64(0), "image_tokens": float64(0)}, usage["prompt_tokens_details"])
}

func asSlice(value any) []any {
	items, _ := value.([]any)
	return items
}

func TestResponsesChatStream_EndsWithUpstreamErrorOrTruncation(t *testing.T) {
	created := `{"type":"response.created","response":{"id":"resp_1","model":"gpt-6-astra","status":"in_progress","output":[]}}`
	tests := []struct {
		name      string
		upstream  string
		wantError string // message of the final error chunk
		wantCode  string
		wantTrunc bool
	}{
		{name: "error event", upstream: sse(created, `{"type":"error","code":"server_error","message":"The server had an error"}`),
			wantError: "The server had an error", wantCode: "server_error"},
		{name: "failed response", upstream: sse(created, `{"type":"response.failed","response":{"id":"resp_1","status":"failed","output":[],"error":{"code":"server_error","message":"boom"}}}`),
			wantError: "boom", wantCode: "server_error"},
		{name: "failed response rate limit", upstream: sse(created, `{"type":"response.failed","response":{"id":"resp_1","status":"failed","output":[],"error":{"code":"rate_limit_exceeded","message":"too many requests"}}}`),
			wantError: "too many requests", wantCode: "rate_limit_exceeded"},
		{name: "interrupted response", upstream: sse(created, `{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","output":[],"incomplete_details":{"reason":"interrupted"}}}`),
			wantError: "the response is incomplete: interrupted"},
		{name: "truncated", upstream: sse(created, `{"type":"response.output_text.delta","delta":"Hel"}`), wantTrunc: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream := newResponsesChatStream(io.NopCloser(strings.NewReader(tt.upstream)), "openai", "gpt-6-astra", true)
			chunks, body, err := readChatChunks(t, stream)
			assert.NotContains(t, body, "[DONE]")
			if tt.wantTrunc {
				require.ErrorIs(t, err, streaming.ErrStreamIncomplete)
				return
			}
			require.NoError(t, err)
			last := chunks[len(chunks)-1]
			errObj := last["error"].(map[string]any)
			assert.Equal(t, tt.wantError, errObj["message"])
			if tt.wantCode != "" {
				assert.Equal(t, tt.wantCode, errObj["code"])
			} else {
				assert.NotContains(t, errObj, "code")
			}
		})
	}
}

// OpenAI rejects inline file data without a filename on Chat Completions too,
// so the chat path names such files without changing the caller's request.
func TestChatCompletion_NamesUnnamedInlineFiles(t *testing.T) {
	provider, capture := newRoutingProvider(t)
	file := &core.FileContent{FileData: "data:application/pdf;base64,AAAA"}
	req := &core.ChatRequest{Model: "gpt-5.5", Messages: []core.Message{{Role: "user", Content: []core.ContentPart{
		{Type: "file", File: file}, {Type: "text", Text: "Summarize"},
	}}}}

	_, err := provider.ChatCompletion(context.Background(), req)
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, "/chat/completions", sent.Path)
	parts := sent.JSON(t)["messages"].([]any)[0].(map[string]any)["content"].([]any)
	assert.Equal(t, "document.pdf", parts[0].(map[string]any)["file"].(map[string]any)["filename"])
	assert.Empty(t, file.Filename, "the caller's request must not change")
}

// Field-level mapping of the translation: each case lists the Responses
// members it must produce, or that it cannot be translated at all.
func TestChatToResponsesRequest_MapsFields(t *testing.T) {
	extra := func(name, raw string) core.UnknownJSONFields {
		return core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{name: json.RawMessage(raw)})
	}
	type typedChoice struct {
		Type     string            `json:"type"`
		Function map[string]string `json:"function"`
	}
	tests := []struct {
		name   string
		req    core.ChatRequest
		want   map[string]any // members that must be present with these values
		reject bool
	}{
		{name: "max_completion_tokens", req: core.ChatRequest{ExtraFields: extra("max_completion_tokens", `700`)},
			want: map[string]any{"max_output_tokens": float64(700)}},
		{name: "caller stores the response", req: core.ChatRequest{ExtraFields: extra("store", `true`)},
			want: map[string]any{"store": true}},
		{name: "response_format text", req: core.ChatRequest{ExtraFields: extra("response_format", `{"type":"text"}`)},
			want: map[string]any{"text": map[string]any{"format": map[string]any{"type": "text"}}}},
		{name: "response_format json_object", req: core.ChatRequest{ExtraFields: extra("response_format", `{"type":"json_object"}`)},
			want: map[string]any{"text": map[string]any{"format": map[string]any{"type": "json_object"}}}},
		{name: "tool_choice mode", req: core.ChatRequest{Tools: weatherTool, ToolChoice: "required"},
			want: map[string]any{"tool_choice": "required"}},
		{name: "typed tool_choice", req: core.ChatRequest{Tools: weatherTool,
			ToolChoice: typedChoice{Type: "function", Function: map[string]string{"name": "get_weather"}}},
			want: map[string]any{"tool_choice": map[string]any{"type": "function", "name": "get_weather"}}},
		{name: "text-only tool output keeps its parts", req: core.ChatRequest{Messages: toolMessages([]core.ContentPart{
			{Type: "text", Text: "Sunny"}, {Type: "text", Text: "31C"}})}},
		{name: "invalid store", req: core.ChatRequest{ExtraFields: extra("store", `"yes"`)}, reject: true},
		{name: "invalid max_completion_tokens", req: core.ChatRequest{ExtraFields: extra("max_completion_tokens", `"many"`)}, reject: true},
		{name: "invalid verbosity", req: core.ChatRequest{ExtraFields: extra("verbosity", `3`)}, reject: true},
		{name: "unknown response_format", req: core.ChatRequest{ExtraFields: extra("response_format", `{"type":"grammar"}`)}, reject: true},
		{name: "malformed response_format", req: core.ChatRequest{ExtraFields: extra("response_format", `"json"`)}, reject: true},
		{name: "allowed_tools tool_choice", req: core.ChatRequest{Tools: weatherTool,
			ToolChoice: map[string]any{"type": "allowed_tools", "allowed_tools": map[string]any{"mode": "auto"}}}, reject: true},
		{name: "non-object typed tool_choice", req: core.ChatRequest{Tools: weatherTool, ToolChoice: []string{"auto"}}, reject: true},
		{name: "tool call member", req: core.ChatRequest{Messages: []core.Message{{Role: "assistant", ToolCalls: []core.ToolCall{{
			ID: "call_1", Type: "function", Function: core.FunctionCall{Name: "f", Arguments: "{}"},
			ExtraFields: extra("x_trace", `1`)}}}}}, reject: true},
		{name: "malformed tool message", req: core.ChatRequest{Messages: []core.Message{{Role: "tool", ToolCallID: "c", Content: 42}}}, reject: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.req
			req.Model = "gpt-6-astra"
			if req.Messages == nil {
				req.Messages = []core.Message{{Role: "user", Content: "hi"}}
			}
			got, err := chatToResponsesRequest(&req)
			if tt.reject {
				require.ErrorIs(t, err, errNotTranslatable)
				return
			}
			require.NoError(t, err)
			body, err := json.Marshal(got)
			require.NoError(t, err)
			var sent map[string]any
			require.NoError(t, json.Unmarshal(body, &sent))
			for key, want := range tt.want {
				assert.Equal(t, want, sent[key], key)
			}
			if tt.name == "text-only tool output keeps its parts" {
				items := sent["input"].([]any)
				assert.Equal(t, []any{
					map[string]any{"type": "input_text", "text": "Sunny"},
					map[string]any{"type": "input_text", "text": "31C"},
				}, items[len(items)-1].(map[string]any)["output"])
			}
		})
	}
}

// An upstream error on the Responses route reaches the caller as the
// provider's error, both blocking and streaming.
func TestChatCompletion_ViaResponsesReturnsUpstreamErrors(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusBadRequest,
		`{"error":{"message":"Invalid schema for function 'get_weather'","type":"invalid_request_error","param":"tools[0].parameters"}}`)
	provider := New(providers.ProviderConfig{APIKey: testAPIKey, BaseURL: server.URL}, providertest.Options(llmclient.Hooks{})).(*Provider)
	req := &core.ChatRequest{Model: "gpt-6-astra", Tools: weatherTool, Messages: []core.Message{{Role: "user", Content: "hi"}}}

	_, err := provider.ChatCompletion(context.Background(), req)
	var gwErr *core.GatewayError
	require.ErrorAs(t, err, &gwErr)
	assert.Equal(t, http.StatusBadRequest, gwErr.HTTPStatusCode())
	assert.Contains(t, gwErr.Message, "Invalid schema")

	_, err = provider.StreamChatCompletion(context.Background(), req)
	require.ErrorAs(t, err, &gwErr)
	assert.Equal(t, http.StatusBadRequest, gwErr.HTTPStatusCode())
}

// Refusal deltas, content-filter stops and events the converter does not use.
func TestResponsesChatStream_RefusalFilterAndUnusedEvents(t *testing.T) {
	upstream := sse(
		`{"type":"response.created","response":{"id":"resp_1","model":"gpt-6-astra","status":"in_progress","output":[]}}`,
		`{"type":"response.in_progress"}`,
		`{"type":"response.function_call_arguments.delta","item_id":"fc_unknown","delta":"{"}`,
		`{"type":"response.refusal.delta","delta":"I can't"}`,
		`{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","output":[],"incomplete_details":{"reason":"content_filter"}}}`,
	) + "data: {not json\n\n"
	chunks, body, err := readChatChunks(t, newResponsesChatStream(io.NopCloser(strings.NewReader(upstream)), "openai", "gpt-6-astra", false))
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(body, "data: [DONE]\n\n"))

	var refusal string
	var finish any
	for _, chunk := range chunks {
		assert.NotContains(t, chunk, "usage", "usage is sent only when the caller asked for it")
		choice := chunk["choices"].([]any)[0].(map[string]any)
		delta := choice["delta"].(map[string]any)
		assert.NotContains(t, delta, "tool_calls", "arguments for an unknown item are dropped")
		if r, ok := delta["refusal"].(string); ok {
			refusal += r
		}
		if choice["finish_reason"] != nil {
			finish = choice["finish_reason"]
		}
	}
	assert.Equal(t, "I can't", refusal)
	assert.Equal(t, "content_filter", finish)
}

// Reasoning output items surface as the reasoning_content extension, which
// the chat dialects render as thinking (Anthropic thinking blocks, the
// streaming codec's reasoning member).
func TestChatResponseFromResponses_ReasoningBecomesReasoningContent(t *testing.T) {
	t.Run("summaries join in output order", func(t *testing.T) {
		var resp core.ResponsesResponse
		require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_1","status":"completed","output":[
			{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"First step."}]},
			{"type":"reasoning","id":"rs_2","summary":[{"type":"summary_text","text":"Second"},{"type":"summary_text","text":"thought."}]},
			{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"Answer."}]}]}`), &resp))
		chat, err := chatResponseFromResponses(&resp, "openai")
		require.NoError(t, err)
		msg := chat.Choices[0].Message
		var reasoning string
		require.NoError(t, json.Unmarshal(msg.ExtraFields.Lookup("reasoning_content"), &reasoning))
		assert.Equal(t, "First step.\n\nSecond\n\nthought.", reasoning)
		assert.Equal(t, "Answer.", msg.Content)
	})
	t.Run("no reasoning item, no member", func(t *testing.T) {
		var resp core.ResponsesResponse
		require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_1","status":"completed","output":[
			{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"Answer."}]}]}`), &resp))
		chat, err := chatResponseFromResponses(&resp, "openai")
		require.NoError(t, err)
		assert.Empty(t, chat.Choices[0].Message.ExtraFields.Lookup("reasoning_content"))
	})
	t.Run("empty item between non-empty items adds no separator", func(t *testing.T) {
		var resp core.ResponsesResponse
		require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_1","status":"completed","output":[
			{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"a"}]},
			{"type":"reasoning","id":"rs_2","summary":[]},
			{"type":"reasoning","id":"rs_3","summary":[{"type":"summary_text","text":"b"}]},
			{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"x"}]}]}`), &resp))
		chat, err := chatResponseFromResponses(&resp, "openai")
		require.NoError(t, err)
		var reasoning string
		require.NoError(t, json.Unmarshal(chat.Choices[0].Message.ExtraFields.Lookup("reasoning_content"), &reasoning))
		assert.Equal(t, "a\n\nb", reasoning)
	})
	t.Run("refusal and reasoning coexist", func(t *testing.T) {
		var resp core.ResponsesResponse
		require.NoError(t, json.Unmarshal([]byte(`{"id":"resp_1","status":"completed","output":[
			{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"Weighing it."}]},
			{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"refusal","refusal":"No."}]}]}`), &resp))
		chat, err := chatResponseFromResponses(&resp, "openai")
		require.NoError(t, err)
		fields := chat.Choices[0].Message.ExtraFields
		var reasoning, refusal string
		require.NoError(t, json.Unmarshal(fields.Lookup("reasoning_content"), &reasoning))
		require.NoError(t, json.Unmarshal(fields.Lookup("refusal"), &refusal))
		assert.Equal(t, "Weighing it.", reasoning)
		assert.Equal(t, "No.", refusal)
	})
}

func TestReasoningSummaryText(t *testing.T) {
	item := func(summary string) core.ResponsesOutputItem {
		if summary == "" {
			return core.ResponsesOutputItem{Type: "reasoning"}
		}
		fields := core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"summary": json.RawMessage(summary)})
		return core.ResponsesOutputItem{Type: "reasoning", ExtraFields: fields}
	}
	assert.Empty(t, reasoningSummaryText(item("")))
	assert.Empty(t, reasoningSummaryText(item("null")))
	assert.Empty(t, reasoningSummaryText(item("123")))
	assert.Empty(t, reasoningSummaryText(item(`[{"type":"summary_text","text":""},{"type":"other","text":"skip"}]`)))
	assert.Equal(t, "a\n\nb", reasoningSummaryText(item(`[{"type":"summary_text","text":"a"},{"type":"summary_text","text":"b"}]`)))
}

// Reasoning summary and reasoning text deltas stream as reasoning_content.
// Summary parts (summary_index) are distinct summaries: an advancing index
// emits the separator the non-streaming converter joins parts with.
func TestResponsesChatStream_ReasoningDeltas(t *testing.T) {
	upstream := sse(
		`{"type":"response.created","response":{"id":"resp_1","model":"gpt-6-astra","status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","summary_index":0,"delta":"Thinking"}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","summary_index":0,"delta":" hard."}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","summary_index":1,"delta":"Second part."}`,
		`{"type":"response.reasoning_text.delta","item_id":"rs_1","delta":" Raw."}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","delta":"Answer."}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`,
	)
	chunks, _, err := readChatChunks(t, newResponsesChatStream(io.NopCloser(strings.NewReader(upstream)), "openai", "gpt-6-astra", false))
	require.NoError(t, err)

	var reasoning, text string
	for _, chunk := range chunks {
		delta := chunk["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
		if r, ok := delta["reasoning_content"].(string); ok {
			reasoning += r
		}
		if c, ok := delta["content"].(string); ok {
			text += c
		}
	}
	assert.Equal(t, "Thinking hard.\n\nSecond part. Raw.", reasoning)
	assert.Equal(t, "Answer.", text)
}

// Item and index state combine: a second reasoning item gets the item
// separator, and an omitted index forwards the delta without touching the
// tracked index.
func TestResponsesChatStream_ReasoningDeltas_IndexEdges(t *testing.T) {
	upstream := sse(
		`{"type":"response.created","response":{"id":"resp_1","model":"gpt-6-astra","status":"in_progress","output":[]}}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","summary_index":0,"delta":"a"}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","summary_index":1,"delta":"b"}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_2","summary_index":0,"delta":"c"}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","delta":"d"}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","summary_index":1,"delta":"e"}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`,
	)
	chunks, _, err := readChatChunks(t, newResponsesChatStream(io.NopCloser(strings.NewReader(upstream)), "openai", "gpt-6-astra", false))
	require.NoError(t, err)

	var reasoning string
	for _, chunk := range chunks {
		delta := chunk["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
		if r, ok := delta["reasoning_content"].(string); ok {
			reasoning += r
		}
	}
	// a → b: index advances, separator. b → c: new item, item separator.
	// c → d: back to rs_1 with no index — item boundary, separator.
	// d → e: index still tracked as 1, unchanged, no separator.
	assert.Equal(t, "a\n\nb\n\nc\n\nde", reasoning)
}

// Empty summary deltas carry no text: they never emit a separator and never
// advance the tracked index, matching the non-streaming converter, which
// joins only non-empty parts.
func TestResponsesChatStream_ReasoningDeltas_EmptyDeltas(t *testing.T) {
	upstream := sse(
		`{"type":"response.created","response":{"id":"resp_1","model":"gpt-6-astra","status":"in_progress","output":[]}}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","summary_index":0,"delta":""}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","summary_index":1,"delta":"b"}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","summary_index":1,"delta":""}`,
		`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","summary_index":2,"delta":"c"}`,
		`{"type":"response.reasoning_text.delta","item_id":"rs_1","delta":""}`,
		`{"type":"response.reasoning_text.delta","item_id":"rs_1","delta":" raw"}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`,
	)
	chunks, _, err := readChatChunks(t, newResponsesChatStream(io.NopCloser(strings.NewReader(upstream)), "openai", "gpt-6-astra", false))
	require.NoError(t, err)

	var reasoning string
	for _, chunk := range chunks {
		delta := chunk["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
		if r, ok := delta["reasoning_content"].(string); ok {
			reasoning += r
		}
	}
	assert.Equal(t, "b\n\nc raw", reasoning)
}

// A client that echoes an assistant message carrying reasoning_content back
// must still translate: reasoning_content is this converter's own output, so
// it is dropped on the way upstream like extra_content, not treated as a
// chat-only field.
func TestChatToResponsesRequest_DropsEchoedReasoningContent(t *testing.T) {
	msg := core.Message{
		Role:    "assistant",
		Content: "The answer is 391.",
		ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
			"reasoning_content": json.RawMessage(`"Let me compute: 17 * 23."`),
		}),
	}
	input, err := responsesInput([]core.Message{
		{Role: "user", Content: "What is 17 * 23?"},
		msg,
		{Role: "user", Content: "Thanks. And 18 * 23?"},
	})
	require.NoError(t, err)
	// Assistant turn survives with its text; the reasoning field is gone.
	assert.Len(t, input, 3)
	assistant, ok := input[1].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "assistant", assistant["role"])
	assert.Equal(t, []any{map[string]any{"type": "output_text", "text": "The answer is 391."}}, assistant["content"])
	assert.NotContains(t, assistant, "reasoning_content")
}

func TestChatToResponsesRequest_RejectsUserReasoningContent(t *testing.T) {
	user := core.Message{
		Role:    "user",
		Content: "Continue this reasoning.",
		ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
			"reasoning_content": json.RawMessage(`"user supplied"`),
		}),
	}
	_, err := responsesInput([]core.Message{user})
	assert.ErrorIs(t, err, errNotTranslatable)
}

// A request that asks for reasoning must also ask for the summary: the
// Responses API emits reasoning summaries only when reasoning.summary is set,
// and the chat rendering has no reasoning text without them. An explicit
// off effort ("none") adds no summary. The serialized request carries exactly
// one reasoning member.
func TestChatToResponsesRequest_ReasoningRequestsSummary(t *testing.T) {
	extra := func(name, raw string) core.UnknownJSONFields {
		return core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{name: json.RawMessage(raw)})
	}
	base := func() core.ChatRequest {
		// gpt-5.5 supports "none" natively, so an off effort stays "none"
		// (supportedEffort only maps levels the model lacks).
		return core.ChatRequest{Model: "gpt-5.5", Messages: []core.Message{{Role: "user", Content: "hi"}}}
	}

	t.Run("nested reasoning effort", func(t *testing.T) {
		req := base()
		req.Reasoning = &core.Reasoning{Effort: "low"}
		got, err := chatToResponsesRequest(&req)
		require.NoError(t, err)
		body, err := json.Marshal(got)
		require.NoError(t, err)
		assert.JSONEq(t, `{"effort":"low","summary":"auto"}`, string(reasoningMember(t, body)))
	})
	t.Run("flat reasoning_effort", func(t *testing.T) {
		req := base()
		req.ExtraFields = extra("reasoning_effort", `"high"`)
		got, err := chatToResponsesRequest(&req)
		require.NoError(t, err)
		body, err := json.Marshal(got)
		require.NoError(t, err)
		assert.JSONEq(t, `{"effort":"high","summary":"auto"}`, string(reasoningMember(t, body)))
	})
	t.Run("off effort adds no summary", func(t *testing.T) {
		req := base()
		req.Reasoning = &core.Reasoning{Effort: "none"}
		got, err := chatToResponsesRequest(&req)
		require.NoError(t, err)
		body, err := json.Marshal(got)
		require.NoError(t, err)
		assert.JSONEq(t, `{"effort":"none"}`, string(reasoningMember(t, body)))
	})
	t.Run("no reasoning, no member", func(t *testing.T) {
		req := base()
		got, err := chatToResponsesRequest(&req)
		require.NoError(t, err)
		body, err := json.Marshal(got)
		require.NoError(t, err)
		assert.NotContains(t, string(body), `"reasoning"`)
	})
	t.Run("passthrough fields keep the summary", func(t *testing.T) {
		req := base()
		req.Reasoning = &core.Reasoning{Effort: "low"}
		req.ExtraFields = extra("prompt_cache_key", `"k"`)
		got, err := chatToResponsesRequest(&req)
		require.NoError(t, err)
		body, err := json.Marshal(got)
		require.NoError(t, err)
		assert.JSONEq(t, `{"effort":"low","summary":"auto"}`, string(reasoningMember(t, body)))
		assert.Contains(t, string(body), `"prompt_cache_key"`)
	})
}

// reasoningMember extracts the single reasoning member of a serialized
// request, failing on duplicates.
func reasoningMember(t *testing.T, body []byte) json.RawMessage {
	t.Helper()
	assert.Equal(t, 1, bytes.Count(body, []byte(`"reasoning"`)), "exactly one reasoning member")
	var sent map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &sent))
	return sent["reasoning"]
}

func TestChatToResponsesRequest_KeepsClientReasoningSummary(t *testing.T) {
	tests := []struct {
		name      string
		reasoning *core.Reasoning
		want      *core.Reasoning
	}{
		{name: "client summary kept", reasoning: &core.Reasoning{Effort: "low", Summary: "detailed"}, want: &core.Reasoning{Effort: "low", Summary: "detailed"}},
		{name: "no summary asks for auto", reasoning: &core.Reasoning{Effort: "low"}, want: &core.Reasoning{Effort: "low", Summary: "auto"}},
		{name: "a summary without an effort is kept", reasoning: &core.Reasoning{Summary: "detailed"}, want: &core.Reasoning{Summary: "detailed"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := chatToResponsesRequest(&core.ChatRequest{
				Model:     "gpt-6-astra",
				Messages:  []core.Message{{Role: "user", Content: "hi"}},
				Reasoning: tt.reasoning,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.Reasoning)
		})
	}
}

// DisableModelPolicy lets a caller with its own effort policy translate without
// OpenAI's model-name heuristics: the effort travels unchanged, sampling fields
// are kept, and an explicit summary is emitted even for a non-OpenAI model name.
func TestChatToResponsesRequest_DisableModelPolicy(t *testing.T) {
	temperature := 0.3
	topP := 0.9
	t.Run("effort is forwarded without supportedEffort", func(t *testing.T) {
		got, err := chatToResponsesRequestWithOptions(&core.ChatRequest{
			Model:       "gpt-5.6-luna",
			Messages:    []core.Message{{Role: "user", Content: "hi"}},
			Temperature: &temperature,
			TopP:        &topP,
			Reasoning:   &core.Reasoning{Effort: "max"},
		}, ChatViaResponsesOptions{DisableModelPolicy: true})
		require.NoError(t, err)
		assert.Equal(t, &core.Reasoning{Effort: "max", Summary: "auto"}, got.Reasoning)
		assert.Same(t, &temperature, got.Temperature, "sampling fields are not filtered by OpenAI model-name heuristics")
		assert.Same(t, &topP, got.TopP)
	})
	t.Run("summary-only reasoning is kept for any model", func(t *testing.T) {
		got, err := chatToResponsesRequestWithOptions(&core.ChatRequest{
			Model:     "muse-spark-1.3-contributor",
			Messages:  []core.Message{{Role: "user", Content: "hi"}},
			Reasoning: &core.Reasoning{Summary: "detailed"},
		}, ChatViaResponsesOptions{DisableModelPolicy: true})
		require.NoError(t, err)
		assert.Equal(t, &core.Reasoning{Summary: "detailed"}, got.Reasoning)
	})
	t.Run("default model policy still remaps", func(t *testing.T) {
		got, err := chatToResponsesRequest(&core.ChatRequest{
			Model:     "gpt-5.6-luna",
			Messages:  []core.Message{{Role: "user", Content: "hi"}},
			Reasoning: &core.Reasoning{Effort: "max"},
		})
		require.NoError(t, err)
		assert.Equal(t, &core.Reasoning{Effort: "xhigh", Summary: "auto"}, got.Reasoning)
	})
}
