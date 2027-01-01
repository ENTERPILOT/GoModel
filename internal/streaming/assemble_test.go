package streaming

import (
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func chatFixtureResponses() map[string]*core.ChatResponse {
	return map[string]*core.ChatResponse{
		"text": {
			ID: "chatcmpl-1", Object: "chat.completion", Model: "gpt-4o", Provider: "openai", SystemFingerprint: "fp_1", Created: 1700000000,
			Choices: []core.Choice{{Index: 0, Message: core.ResponseMessage{Role: "assistant", Content: "Hello \"world\"\nline two"}, FinishReason: "stop"}},
			Usage:   core.Usage{PromptTokens: 5, CompletionTokens: 7, TotalTokens: 12},
		},
		"tool call": {
			ID: "chatcmpl-2", Object: "chat.completion", Model: "gpt-4o", Provider: "openai", Created: 1700000001,
			Choices: []core.Choice{{Index: 0, Message: core.ResponseMessage{Role: "assistant", ToolCalls: []core.ToolCall{
				{ID: "call_1", Type: "function", Function: core.FunctionCall{Name: "get_weather", Arguments: `{"city":"Paris"}`}},
				{ID: "call_2", Type: "function", Function: core.FunctionCall{Name: "get_time", Arguments: `{}`}},
			}}, FinishReason: "tool_calls"}},
			Usage: core.Usage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3},
		},
		"multi choice with reasoning": {
			ID: "chatcmpl-3", Object: "chat.completion", Model: "r1", Provider: "deepseek", Created: 1700000002,
			Choices: []core.Choice{
				{Index: 0, Message: core.ResponseMessage{Role: "assistant", Content: "A", ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"reasoning_content": json.RawMessage(`"because"`)})}, FinishReason: "stop"},
				{Index: 1, Message: core.ResponseMessage{Role: "assistant", Content: "B"}, FinishReason: "length"},
			},
			Usage: core.Usage{PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3},
		},
	}
}

func TestChatStreamRoundTrip(t *testing.T) {
	for name, resp := range chatFixtureResponses() {
		t.Run(name, func(t *testing.T) {
			stream := SynthesizeChatStream(resp, true)
			require.True(t, strings.HasSuffix(string(stream), "data: [DONE]\n\n"), "stream must end with [DONE]:\n%s", stream)

			got, err := AssembleChatResponse(decodeChatEvents(t, stream))
			require.NoError(t, err)

			wantJSON, _ := json.Marshal(resp)
			gotJSON, _ := json.Marshal(got)
			assert.Equal(t, decodeMap(t, gotJSON), decodeMap(t, wantJSON), "round trip mismatch:\n got %s\nwant %s", gotJSON, wantJSON)
		})
	}
}

func TestSynthesizeChatStream_Shape(t *testing.T) {
	resp := chatFixtureResponses()["tool call"]
	events := decodeStreamEvents(t, SynthesizeChatStream(resp, false))
	// role, two tool calls, finish; no usage chunk.
	require.Len(t, events, 4)

	for i, ev := range events {
		assert.Equal(t, "chat.completion.chunk", ev["object"])
		assert.Equal(t, "chatcmpl-2", ev["id"])
		assert.Equal(t, "openai", ev["provider"], "chunk %d envelope = %v", i, ev)
		_, ok := ev["usage"]
		assert.False(t, ok, "chunk %d carries usage without include_usage", i)
	}
	first := events[0]["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	assert.Equal(t, "assistant", first["role"], "first chunk delta = %v", first)

	last := events[3]["choices"].([]any)[0].(map[string]any)
	assert.Equal(t, "tool_calls", last["finish_reason"], "last chunk = %v", last)
}

// A truncated stream carries the same chunks without what ends a stream: no
// finish chunk, not even for a choice that has a finish_reason, and no [DONE].
func TestSynthesizeTruncatedChatStream_OmitsFinishAndDone(t *testing.T) {
	for name, resp := range chatFixtureResponses() {
		t.Run(name, func(t *testing.T) {
			for _, includeUsage := range []bool{false, true} {
				var want []string
				for event := range strings.SplitAfterSeq(string(SynthesizeChatStream(resp, includeUsage)), "\n\n") {
					if !strings.Contains(event, "[DONE]") && !strings.Contains(event, `"finish_reason":"`) {
						want = append(want, event)
					}
				}
				got := string(SynthesizeTruncatedChatStream(resp, includeUsage))
				assert.Equal(t, strings.Join(want, ""), got)
				assert.Equal(t, includeUsage, strings.Contains(got, `"usage"`))
			}
		})
	}
}

func TestAssembleChatResponse_ProviderShapes(t *testing.T) {
	tests := []struct {
		name    string
		stream  string
		want    string
		finish  string
		wantErr bool
	}{
		{
			name: "content with finish on the same chunk and missing index",
			stream: `data: {"id":"x","choices":[{"delta":{"content":"a"}}]}` + "\n\n" +
				`data: {"id":"x","choices":[{"delta":{"content":"b"},"finish_reason":"stop"}]}` + "\n\n",
			want:   "ab",
			finish: "stop",
		},
		{
			name:    "no decodable payload",
			stream:  "data: [DONE]\n\n",
			wantErr: true,
		},
		{
			name:   "unparseable chunks are skipped",
			stream: "data: nope\n\n" + `data: {"choices":[{"index":0,"delta":{"content":"ok"}}]}` + "\n\n",
			want:   "ok",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := AssembleChatResponse(decodeChatEvents(t, []byte(tt.stream)))
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, resp.Choices[0].Message.Content)
			assert.Equal(t, tt.finish, resp.Choices[0].FinishReason, "choice = %+v", resp.Choices[0])
		})
	}
}

func responsesFixtures() map[string]*core.ResponsesResponse {
	return map[string]*core.ResponsesResponse{
		"text": {
			ID: "resp_1", Object: "response", CreatedAt: 1700000000, Model: "gpt-4.1", Provider: "openai", Status: "completed",
			Output: []core.ResponsesOutputItem{{ID: "msg_1", Type: "message", Role: "assistant", Status: "completed",
				Content: []core.ResponsesContentItem{{Type: "output_text", Text: "Hello there"}}}},
			Usage: &core.ResponsesUsage{InputTokens: 3, OutputTokens: 4, TotalTokens: 7},
		},
		"function call and reasoning": {
			ID: "resp_2", Object: "response", CreatedAt: 1700000001, Model: "o4-mini", Provider: "openai", Status: "completed",
			Output: []core.ResponsesOutputItem{
				{ID: "rs_1", Type: "reasoning", Status: "completed", ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"summary": json.RawMessage(`[]`)})},
				{ID: "fc_1", Type: "function_call", Status: "completed", CallID: "call_1", Name: "lookup", Arguments: `{"q":"x"}`},
			},
		},
		"incomplete": {
			ID: "resp_3", Object: "response", CreatedAt: 1, Model: "m", Provider: "p", Status: "incomplete",
			Output: []core.ResponsesOutputItem{{ID: "msg", Type: "message", Role: "assistant", Status: "incomplete",
				Content: []core.ResponsesContentItem{{Type: "output_text", Text: "partial"}}}},
		},
	}
}

func TestResponsesStreamRoundTrip(t *testing.T) {
	for name, resp := range responsesFixtures() {
		t.Run(name, func(t *testing.T) {
			stream := SynthesizeResponsesStream(resp)
			got, err := AssembleResponsesResponse(decodeResponsesEvents(t, stream))
			require.NoError(t, err)

			wantJSON, _ := json.Marshal(resp)
			gotJSON, _ := json.Marshal(got)
			assert.Equal(t, decodeMap(t, gotJSON), decodeMap(t, wantJSON), "round trip mismatch:\n got %s\nwant %s", gotJSON, wantJSON)
		})
	}
}

func TestSynthesizeResponsesStream_Shape(t *testing.T) {
	resp := responsesFixtures()["text"]
	stream := SynthesizeResponsesStream(resp)
	require.True(t, strings.HasSuffix(string(stream), "data: [DONE]\n\n"), "stream must end with [DONE]:\n%s", stream)

	events := decodeStreamEvents(t, stream)
	var types []string
	for i, ev := range events {
		types = append(types, ev["type"].(string))
		assert.Equal(t, float64(i), ev["sequence_number"], "event %d", i)
	}
	want := []string{
		"response.created", "response.in_progress",
		"response.output_item.added", "response.content_part.added",
		"response.output_text.delta", "response.output_text.done",
		"response.content_part.done", "response.output_item.done",
		"response.completed",
	}
	assert.Equal(t, want, types)
	assert.Equal(t, "Hello there", events[4]["delta"], "delta event = %v", events[4])

	created := events[0]["response"].(map[string]any)
	assert.Equal(t, "in_progress", created["status"])
	assert.Empty(t, created["output"].([]any), "response.created = %v", created)

	for _, raw := range scanAll(t, &EventScanner{}, string(stream)) {
		if raw.Comment || string(raw.Data) == "[DONE]" {
			continue
		}
		assert.NotEmpty(t, raw.Name, "event without event: line: %s", raw.Raw)
	}
}

func TestAssembleResponsesResponse_FromDeltasOnly(t *testing.T) {
	tests := []struct {
		name   string
		stream string
		text   string
		status string
	}{
		{
			name: "items without a terminal event",
			stream: "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r\",\"model\":\"m\",\"created_at\":5}}\n\n" +
				"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"msg\",\"type\":\"message\",\"role\":\"assistant\"}}\n\n" +
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"ab\"}\n\n" +
				"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"cd\"}\n\n",
			text:   "abcd",
			status: "incomplete",
		},
		{
			name:   "bare deltas become one message item",
			stream: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"y\"}\n\n",
			text:   "xy",
			status: "incomplete",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, err := AssembleResponsesResponse(decodeResponsesEvents(t, []byte(tt.stream)))
			require.NoError(t, err)
			assert.Equal(t, tt.status, resp.Status)
			require.Len(t, resp.Output, 1)
			assert.Equal(t, tt.text, resp.Output[0].Content[0].Text, "assembled = %+v", resp)
		})
	}
	_, err := AssembleResponsesResponse(nil)
	assert.Equal(t, ErrNoEvents, err)
}

// content_index is provider JSON: a negative value must not panic and a huge
// one must not drive allocation; the text lands in the nearest part.
func TestAppendOutputText_BoundsContentIndex(t *testing.T) {
	item := &core.ResponsesOutputItem{Type: "message"}
	appendOutputText(item, -1, "neg")
	require.Len(t, item.Content, 1)
	require.Equal(t, "neg", item.Content[0].Text)

	appendOutputText(item, 1<<30, "far")
	require.Len(t, item.Content, maxAssembledContentParts)
	require.Equal(t, "far", item.Content[len(item.Content)-1].Text)

	appendOutputText(item, 1, "one")
	require.Equal(t, "one", item.Content[1].Text, "after index 1: %+v", item.Content[:2])
}

// A synthesized stream is indistinguishable from a real one to the client, so
// it must carry the provider replay state the response holds; without it an
// Anthropic thinking turn cannot be continued.
func TestSynthesizeChatStream_CarriesReplayState(t *testing.T) {
	const replay = `{"anthropic":{"thinking_blocks":[{"type":"thinking","thinking":"hm","signature":"sig-1"}]}}`
	resp := &core.ChatResponse{
		ID:    "chatcmpl-3",
		Model: "claude-sonnet-4-5",
		Choices: []core.Choice{{
			Index: 0,
			Message: core.ResponseMessage{
				Role:    "assistant",
				Content: "done",
				ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
					"reasoning_content":    json.RawMessage(`"hm"`),
					core.ExtraContentField: json.RawMessage(replay),
				}),
			},
			FinishReason: "stop",
		}},
	}

	var got string
	extraAt, textAt := -1, -1
	for i, event := range decodeStreamEvents(t, SynthesizeChatStream(resp, false)) {
		delta := event["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
		if extra, ok := delta[core.ExtraContentField]; ok {
			encoded, _ := json.Marshal(extra)
			got = string(encoded)
			if extraAt < 0 {
				extraAt = i
			}
		}
		if _, ok := delta["content"]; ok && textAt < 0 {
			textAt = i
		}
	}
	require.NotEmpty(t, got)

	// The Anthropic Messages converter closes the thinking block when the
	// first text arrives, so a signature that came after it would be dropped.
	if textAt >= 0 {
		assert.LessOrEqual(t, extraAt, textAt, "extra_content at chunk %d, first content at %d; want the replay state first", extraAt, textAt)
	}
	var want, have any
	err := json.Unmarshal([]byte(replay), &want)
	require.NoError(t, err)
	err = json.Unmarshal([]byte(got), &have)
	require.NoError(t, err)
	assert.Equal(t, want, have)
}

// A buffered plugin run assembles the stream, hands the response to the
// plugin, and re-synthesizes it. Replay state has to survive that round trip
// or a response-phase plugin silently strips the Anthropic thinking signature
// from an otherwise untouched turn.
func TestAssembleChatResponse_KeepsReplayState(t *testing.T) {
	const replay = `{"anthropic":{"thinking_blocks":[{"type":"thinking","thinking":"hm","signature":"sig-1"}]}}`
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-4","model":"claude-sonnet-4-5","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"hm"}}]}`,
		`data: {"choices":[{"index":0,"delta":{"extra_content":` + replay + `}}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`,
		"",
	}, "\n\n")

	resp, err := AssembleChatResponse(decodeChatEvents(t, []byte(stream)))
	require.NoError(t, err)

	got := resp.Choices[0].Message.ExtraFields.Lookup(core.ExtraContentField)
	require.NotEmpty(t, got)

	var want, have any
	err = json.Unmarshal([]byte(replay), &want)
	require.NoError(t, err)
	err = json.Unmarshal(got, &have)
	require.NoError(t, err)
	assert.Equal(t, want, have)
	reasoning := resp.Choices[0].Message.ExtraFields.Lookup("reasoning_content")
	assert.Equal(t, `"hm"`, string(reasoning))
}

// A buffered replay keeps reasoning under the member it came in.
func TestSynthesizeChatStream_VendorReasoningMember(t *testing.T) {
	resp := &core.ChatResponse{
		ID: "chatcmpl-4",
		Choices: []core.Choice{{
			Message: core.ResponseMessage{
				Role:        "assistant",
				Content:     "done",
				ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"reasoning": json.RawMessage(`"hm"`)}),
			},
			FinishReason: "stop",
		}},
	}
	assembled, err := AssembleChatResponse(decodeChatEvents(t, SynthesizeChatStream(resp, false)))
	require.NoError(t, err)
	assert.Equal(t, `"hm"`, string(assembled.Choices[0].Message.ExtraFields.Lookup("reasoning")))
	assert.Nil(t, assembled.Choices[0].Message.ExtraFields.Lookup("reasoning_content"))
}

// An empty or null reasoning_content must not hide the vendor "reasoning"
// member: the real stream codec skips it the same way.
func TestSynthesizeChatStream_SkipsEmptyReasoningContent(t *testing.T) {
	for _, empty := range []string{`null`, `""`} {
		t.Run(empty, func(t *testing.T) {
			resp := &core.ChatResponse{
				ID: "chatcmpl-6",
				Choices: []core.Choice{{
					Message: core.ResponseMessage{
						Role:    "assistant",
						Content: "done",
						ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
							"reasoning_content": json.RawMessage(empty),
							"reasoning":         json.RawMessage(`"hm"`),
						}),
					},
					FinishReason: "stop",
				}},
			}
			assembled, err := AssembleChatResponse(decodeChatEvents(t, SynthesizeChatStream(resp, false)))
			require.NoError(t, err)
			assert.Equal(t, "hm", core.ChatReasoningText(assembled.Choices[0].Message.ExtraFields))
		})
	}
}

// Generated images arrive as their own deltas and carry thought signatures;
// a buffered replay must hand all of them back, and a malformed images member
// must not cost the chunk its text.
func TestChatStreamRoundTrip_KeepsImages(t *testing.T) {
	const one = `{"type":"image_url","image_url":{"url":"data:image/png;base64,b25l","extra_content":{"google":{"thought_signature":"sig-a"}}}}`
	const two = `{"type":"image_url","image_url":{"url":"data:image/png;base64,dHdv"}}`
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-5","model":"gemini-2.5-flash-image","choices":[{"index":0,"delta":{"role":"assistant","content":"Here: "}}]}`,
		`data: {"choices":[{"index":0,"delta":{"images":[` + one + `]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"content":"and ","images":{"not":"a list"}}}]}`,
		`data: {"choices":[{"index":0,"delta":{"images":[` + two + `]},"finish_reason":"stop"}]}`,
		"",
	}, "\n\n")

	resp, err := AssembleChatResponse(decodeChatEvents(t, []byte(stream)))
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "Here: and ", resp.Choices[0].Message.Content)
	want := `[` + one + `,` + two + `]`
	assert.JSONEq(t, want, string(resp.Choices[0].Message.ExtraFields.Lookup(core.ChatImagesField)))

	replayed, err := AssembleChatResponse(decodeChatEvents(t, SynthesizeChatStream(resp, false)))
	require.NoError(t, err)
	require.Len(t, replayed.Choices, 1)
	assert.Equal(t, "Here: and ", replayed.Choices[0].Message.Content)
	assert.JSONEq(t, want, string(replayed.Choices[0].Message.ExtraFields.Lookup(core.ChatImagesField)))
}

// One malformed entry must not cost the turn its valid images: downstream
// readers decode the images member as a whole, so the assembler keeps only
// image_url parts with a URL.
func TestAssembleChatResponse_SkipsMalformedImageEntries(t *testing.T) {
	const one = `{"type":"image_url","image_url":{"url":"data:image/png;base64,b25l","extra_content":{"google":{"thought_signature":"sig-a"}}}}`
	const two = `{"type":"image_url","image_url":{"url":"data:image/png;base64,dHdv"}}`
	malformed := []string{
		`{"type":"image_url"}`,
		`{"type":"image_url","image_url":{"url":""}}`,
		`{"type":"image_url","image_url":42}`,
		`{"type":"text","text":"not an image"}`,
		`{"type":"mystery"}`,
		`42`,
		`"str"`,
		`null`,
	}
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-6","choices":[{"index":0,"delta":{"role":"assistant","images":[` + one + `,` + strings.Join(malformed, ",") + `,` + two + `]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"images":[` + strings.Join(malformed, ",") + `]},"finish_reason":"stop"}]}`,
		"",
	}, "\n\n")

	resp, err := AssembleChatResponse(decodeChatEvents(t, []byte(stream)))
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	fields := resp.Choices[0].Message.ExtraFields
	assert.JSONEq(t, `[`+one+`,`+two+`]`, string(fields.Lookup(core.ChatImagesField)))
	images, err := core.ChatImages(fields)
	require.NoError(t, err)
	assert.Len(t, images, 2)
}

func TestAssembleChatResponse_OnlyMalformedImagesLeavesNoMember(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"content":"hi","images":[{"type":"image_url"},null]},"finish_reason":"stop"}]}`,
		"",
	}, "\n\n")

	resp, err := AssembleChatResponse(decodeChatEvents(t, []byte(stream)))
	require.NoError(t, err)
	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "hi", resp.Choices[0].Message.Content)
	assert.Nil(t, resp.Choices[0].Message.ExtraFields.Lookup(core.ChatImagesField))
}

func TestAssembleChatResponse_ReusedToolCallIndex(t *testing.T) {
	var events []Event
	for _, call := range []string{
		`"id":"call_1","function":{"name":"get_weather","arguments":"{}"}`,
		`"id":"call_2","function":{"name":"get_time","arguments":"{\"tz\":"}`,
		`"function":{"arguments":"\"CET\"}"}`,
	} {
		events = append(events, Event{Data: []byte(`{"choices":[{"delta":{"tool_calls":[{"index":0,` + call + `}]}}]}`)})
	}

	resp, err := AssembleChatResponse(events)
	require.NoError(t, err)

	var calls []string
	for _, call := range resp.Choices[0].Message.ToolCalls {
		calls = append(calls, call.ID+" "+call.Function.Name+" "+call.Function.Arguments)
	}
	assert.Equal(t, []string{`call_1 get_weather {}`, `call_2 get_time {"tz":"CET"}`}, calls)
}
