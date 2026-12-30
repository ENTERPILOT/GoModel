package anthropicapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFromChatResponseText(t *testing.T) {
	resp := FromChatResponse(&core.ChatResponse{
		ID:    "abc123",
		Model: "claude-test",
		Choices: []core.Choice{{
			Message:      core.ResponseMessage{Role: "assistant", Content: "hello there"},
			FinishReason: "stop",
		}},
		Usage: core.Usage{PromptTokens: 12, CompletionTokens: 7},
	})
	assert.Equal(t, "msg_abc123", resp.ID)
	assert.Equal(t, "message", resp.Type)
	assert.Equal(t, "assistant", resp.Role, "envelope = %+v", resp)
	require.Len(t, resp.Content, 1)
	require.Equal(t, "text", resp.Content[0].Type)
	require.Equal(t, "hello there", resp.Content[0].Text)
	assert.Equal(t, "end_turn", resp.StopReason)
	assert.Equal(t, 12, resp.Usage.InputTokens)
	assert.Equal(t, 7, resp.Usage.OutputTokens, "usage = %+v", resp.Usage)
}

func TestFromChatResponseToolCalls(t *testing.T) {
	resp := FromChatResponse(&core.ChatResponse{
		ID:    "msg_x",
		Model: "m",
		Choices: []core.Choice{{
			Message: core.ResponseMessage{
				Role: "assistant",
				ToolCalls: []core.ToolCall{{
					ID:       "tu_1",
					Type:     "function",
					Function: core.FunctionCall{Name: "get_weather", Arguments: `{"city":"paris"}`},
				}},
			},
			FinishReason: "tool_calls",
		}},
	})
	require.Len(t, resp.Content, 1)
	require.Equal(t, "tool_use", resp.Content[0].Type)

	block := resp.Content[0]
	assert.Equal(t, "tu_1", block.ID)
	assert.Equal(t, "get_weather", block.Name, "tool_use block = %+v", block)
	assert.Equal(t, `{"city":"paris"}`, string(block.Input), "input = %s", block.Input)
	assert.Equal(t, "tool_use", resp.StopReason)
	assert.Empty(t, block.ExtraContent)
}

func TestFromChatResponseToolCallExtraContent(t *testing.T) {
	extra := json.RawMessage(`{"google":{"thought_signature":"sig"}}`)
	resp := FromChatResponse(&core.ChatResponse{
		Choices: []core.Choice{{
			Message: core.ResponseMessage{
				Role: "assistant",
				ToolCalls: []core.ToolCall{{
					ID:          "tu_1",
					Type:        "function",
					Function:    core.FunctionCall{Name: "get_weather", Arguments: `{}`},
					ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{core.ExtraContentField: extra}),
				}},
			},
			FinishReason: "tool_calls",
		}},
	})
	require.Len(t, resp.Content, 1)
	require.Equal(t, string(extra), string(resp.Content[0].ExtraContent))

	encoded, err := json.Marshal(resp.Content[0])
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"extra_content":{"google":{"thought_signature":"sig"}}`, "encoded block = %s", encoded)
}

func TestFromChatResponseThinking(t *testing.T) {
	thinking, _ := json.Marshal("let me think")
	resp := FromChatResponse(&core.ChatResponse{
		ID:    "msg_x",
		Model: "m",
		Choices: []core.Choice{{
			Message: core.ResponseMessage{
				Role:    "assistant",
				Content: "answer",
				ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
					"reasoning_content": thinking,
				}),
			},
			FinishReason: "stop",
		}},
	})
	require.Len(t, resp.Content, 2)
	assert.Equal(t, "thinking", resp.Content[0].Type)
	assert.Equal(t, "let me think", resp.Content[0].Thinking, "thinking block = %+v", resp.Content[0])
	assert.Equal(t, "text", resp.Content[1].Type, "text block = %+v", resp.Content[1])
}

func TestFromChatResponseStopReasons(t *testing.T) {
	tests := []struct {
		name      string
		finish    string
		toolCalls bool
		want      string
	}{
		{name: "stop", finish: "stop", want: "end_turn"},
		{name: "length", finish: "length", want: "max_tokens"},
		{name: "tool_calls", finish: "tool_calls", want: "tool_use"},
		{name: "content_filter", finish: "content_filter", want: "refusal"},
		{name: "empty", finish: "", want: "end_turn"},
		// Tool calls report "tool_use" unless the finish reason is "length" or
		// "content_filter". OpenAI-family providers can report finish_reason
		// "stop" when a tool is forced via tool_choice.
		{name: "stop_with_tool_calls", finish: "stop", toolCalls: true, want: "tool_use"},
		{name: "empty_with_tool_calls", finish: "", toolCalls: true, want: "tool_use"},
		// A truncated or filtered reply keeps its own reason: the tool call may
		// be incomplete, so the client must not treat it as ready to run.
		{name: "length_with_tool_calls", finish: "length", toolCalls: true, want: "max_tokens"},
		{name: "content_filter_with_tool_calls", finish: "content_filter", toolCalls: true, want: "refusal"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			message := core.ResponseMessage{Content: "x"}
			if tc.toolCalls {
				message.ToolCalls = []core.ToolCall{{
					ID:       "tu_1",
					Type:     "function",
					Function: core.FunctionCall{Name: "get_weather", Arguments: `{"city":"paris"}`},
				}}
			}
			resp := FromChatResponse(&core.ChatResponse{
				Choices: []core.Choice{{
					Message:      message,
					FinishReason: tc.finish,
				}},
			})
			assert.Equal(t, tc.want, resp.StopReason)
		})
	}
}

func TestFromChatResponseCacheUsage(t *testing.T) {
	resp := FromChatResponse(&core.ChatResponse{
		Usage: core.Usage{
			PromptTokens:     100,
			CompletionTokens: 20,
			RawUsage: map[string]any{
				"cache_creation_input_tokens": float64(30),
				"cache_read_input_tokens":     float64(40),
			},
		},
	})
	assert.Equal(t, 30, resp.Usage.CacheCreationInputTokens)
	assert.Equal(t, 40, resp.Usage.CacheReadInputTokens, "cache usage = %+v", resp.Usage)
}

func TestFromChatResponseNil(t *testing.T) {
	resp := FromChatResponse(nil)
	require.NotNil(t, resp)
	require.Equal(t, "message", resp.Type)
	require.NotNil(t, resp.Content)
}

func TestFromChatResponseStopSequence(t *testing.T) {
	resp := &core.ChatResponse{
		ID:    "abc",
		Model: "claude",
		Choices: []core.Choice{{
			Message:      core.ResponseMessage{Role: "assistant", Content: "1 2 3 "},
			FinishReason: "stop",
			StopSequence: "7",
		}},
	}
	out := FromChatResponse(resp)
	assert.Equal(t, "stop_sequence", out.StopReason)
	require.NotNil(t, out.StopSequence)
	assert.Equal(t, "7", *out.StopSequence)
}

func TestFromChatResponseStopSequenceDoesNotOverrideToolUse(t *testing.T) {
	resp := &core.ChatResponse{
		Choices: []core.Choice{{
			Message: core.ResponseMessage{
				Role:      "assistant",
				ToolCalls: []core.ToolCall{{ID: "t1", Type: "function", Function: core.FunctionCall{Name: "f", Arguments: "{}"}}},
			},
			FinishReason: "tool_calls",
			StopSequence: "7",
		}},
	}
	out := FromChatResponse(resp)
	assert.Equal(t, "tool_use", out.StopReason)
	assert.Nil(t, out.StopSequence)
}

// FromChatResponse renders thinking from the replay state a provider attached
// when it has one, and falls back to plain reasoning_content text otherwise —
// a provider with no thinking protocol of its own (DeepSeek, Cohere, …) still
// has its reasoning surfaced, with the empty signature the Anthropic schema
// requires on every thinking block.
func TestFromChatResponseThinkingBlocks(t *testing.T) {
	tests := []struct {
		name   string
		fields map[string]json.RawMessage
		want   string
	}{
		{
			name: "signed blocks are rendered verbatim",
			fields: map[string]json.RawMessage{
				"reasoning_content": json.RawMessage(`"Let me think."`),
				core.ExtraContentField: json.RawMessage(
					`{"anthropic":{"thinking_blocks":[{"type":"thinking","thinking":"Let me think.","signature":"sig-1"},{"type":"redacted_thinking","data":"opaque"}]}}`),
			},
			want: `[{"type":"thinking","thinking":"Let me think.","signature":"sig-1"},{"type":"redacted_thinking","data":"opaque"},{"type":"text","text":"Hi"}]`,
		},
		{
			name:   "reasoning_content alone still renders a thinking block",
			fields: map[string]json.RawMessage{"reasoning_content": json.RawMessage(`"Let me think."`)},
			want:   `[{"type":"thinking","thinking":"Let me think.","signature":""},{"type":"text","text":"Hi"}]`,
		},
		{
			name:   "the reasoning member alone still renders a thinking block",
			fields: map[string]json.RawMessage{"reasoning": json.RawMessage(`"Let me think."`)},
			want:   `[{"type":"thinking","thinking":"Let me think.","signature":""},{"type":"text","text":"Hi"}]`,
		},
		{
			name: "reasoning_content wins over reasoning",
			fields: map[string]json.RawMessage{
				"reasoning_content": json.RawMessage(`"Canonical."`),
				"reasoning":         json.RawMessage(`"Vendor."`),
			},
			want: `[{"type":"thinking","thinking":"Canonical.","signature":""},{"type":"text","text":"Hi"}]`,
		},
		{
			name: "a non-string reasoning member is ignored",
			fields: map[string]json.RawMessage{
				"reasoning": json.RawMessage(`{"effort":"high"}`),
			},
			want: `[{"type":"text","text":"Hi"}]`,
		},
		{
			name: "another vendor's replay state is not thinking",
			fields: map[string]json.RawMessage{
				core.ExtraContentField: json.RawMessage(`{"google":{"thought_signature":"sig"}}`),
			},
			want: `[{"type":"text","text":"Hi"}]`,
		},
		{
			name: "a malformed member falls back to the reasoning text",
			fields: map[string]json.RawMessage{
				"reasoning_content":    json.RawMessage(`"Let me think."`),
				core.ExtraContentField: json.RawMessage(`{"anthropic":{"thinking_blocks":"nope"}}`),
			},
			want: `[{"type":"thinking","thinking":"Let me think.","signature":""},{"type":"text","text":"Hi"}]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &core.ChatResponse{Choices: []core.Choice{{
				Message: core.ResponseMessage{
					Role:        "assistant",
					Content:     "Hi",
					ExtraFields: core.UnknownJSONFieldsFromMap(tt.fields),
				},
				FinishReason: "stop",
			}}}
			got, err := json.Marshal(FromChatResponse(resp).Content)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got))
		})
	}
}

func TestFromModelsPage(t *testing.T) {
	models := []core.Model{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}, {ID: "e"}}
	ids := func(list *ModelsList) []string {
		out := []string{}
		for _, m := range list.Data {
			out = append(out, m.ID)
		}
		return out
	}
	tests := []struct {
		name     string
		page     ModelsPage
		want     []string
		wantMore bool
	}{
		{name: "no paging returns everything", page: ModelsPage{}, want: []string{"a", "b", "c", "d", "e"}},
		{name: "first page", page: ModelsPage{Limit: 2}, want: []string{"a", "b"}, wantMore: true},
		{name: "after_id", page: ModelsPage{Limit: 2, AfterID: "b"}, want: []string{"c", "d"}, wantMore: true},
		{name: "last page", page: ModelsPage{Limit: 2, AfterID: "d"}, want: []string{"e"}},
		{name: "before_id", page: ModelsPage{Limit: 2, BeforeID: "e"}, want: []string{"c", "d"}, wantMore: true},
		{name: "before_id reaching the start", page: ModelsPage{Limit: 5, BeforeID: "c"}, want: []string{"a", "b"}},
		{name: "after_id without limit", page: ModelsPage{AfterID: "c"}, want: []string{"d", "e"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FromModelsPage(models, tt.page)
			require.NoError(t, err)
			assert.Equal(t, tt.want, ids(got))
			assert.Equal(t, tt.wantMore, got.HasMore)
			if len(tt.want) > 0 {
				assert.Equal(t, tt.want[0], *got.FirstID)
				assert.Equal(t, tt.want[len(tt.want)-1], *got.LastID)
			}
		})
	}
}

// A cursor that names no listed model (removed by a refresh between pages) is
// a 400, never an empty last page that would end the client's paging early.
func TestFromModelsPage_UnknownCursor(t *testing.T) {
	models := []core.Model{{ID: "a"}, {ID: "b"}}
	for _, page := range []ModelsPage{{Limit: 1, AfterID: "gone"}, {Limit: 1, BeforeID: "gone"}} {
		_, err := FromModelsPage(models, page)
		var gwErr *core.GatewayError
		require.ErrorAs(t, err, &gwErr)
		assert.Equal(t, http.StatusBadRequest, gwErr.HTTPStatusCode())
	}
}

func TestFromChatResponseRefusal(t *testing.T) {
	refusalRaw, err := json.Marshal("I cannot assist with that request.")
	require.NoError(t, err)

	t.Run("refusal only", func(t *testing.T) {
		resp := FromChatResponse(&core.ChatResponse{
			ID:    "chatcmpl-refusal",
			Model: "gpt-4o",
			Choices: []core.Choice{{
				Message: core.ResponseMessage{
					Role: "assistant",
					ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
						"refusal": refusalRaw,
					}),
				},
				FinishReason: "stop",
			}},
		})
		require.Len(t, resp.Content, 1)
		assert.Equal(t, "text", resp.Content[0].Type)
		assert.Equal(t, "I cannot assist with that request.", resp.Content[0].Text)
		assert.Equal(t, "refusal", resp.StopReason)
	})

	t.Run("content and refusal", func(t *testing.T) {
		resp := FromChatResponse(&core.ChatResponse{
			ID:    "chatcmpl-both",
			Model: "gpt-4o",
			Choices: []core.Choice{{
				Message: core.ResponseMessage{
					Role:    "assistant",
					Content: "Partial answer.",
					ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
						"refusal": refusalRaw,
					}),
				},
				FinishReason: "stop",
			}},
		})
		require.Len(t, resp.Content, 2)
		assert.Equal(t, "Partial answer.", resp.Content[0].Text)
		assert.Equal(t, "I cannot assist with that request.", resp.Content[1].Text)
		assert.Equal(t, "refusal", resp.StopReason)
	})

	t.Run("truncated refusal keeps max_tokens", func(t *testing.T) {
		resp := FromChatResponse(&core.ChatResponse{
			ID:    "chatcmpl-len",
			Model: "gpt-4o",
			Choices: []core.Choice{{
				Message: core.ResponseMessage{
					Role: "assistant",
					ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
						"refusal": refusalRaw,
					}),
				},
				FinishReason: "length",
			}},
		})
		require.Len(t, resp.Content, 1)
		assert.Equal(t, "I cannot assist with that request.", resp.Content[0].Text)
		assert.Equal(t, "max_tokens", resp.StopReason)
	})

	t.Run("refusal with matched stop_sequence preserves stop_sequence", func(t *testing.T) {
		resp := FromChatResponse(&core.ChatResponse{
			ID:    "chatcmpl-ref-stop",
			Model: "gpt-4o",
			Choices: []core.Choice{{
				Message: core.ResponseMessage{
					Role: "assistant",
					ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
						"refusal": refusalRaw,
					}),
				},
				FinishReason: "stop",
				StopSequence: "END",
			}},
		})
		require.Len(t, resp.Content, 1)
		assert.Equal(t, "I cannot assist with that request.", resp.Content[0].Text)
		assert.Equal(t, "stop_sequence", resp.StopReason)
		require.NotNil(t, resp.StopSequence)
		assert.Equal(t, "END", *resp.StopSequence)
	})

	t.Run("null or empty refusal ignored", func(t *testing.T) {
		for _, raw := range []json.RawMessage{json.RawMessage(`null`), json.RawMessage(`""`)} {
			resp := FromChatResponse(&core.ChatResponse{
				ID:    "chatcmpl-ok",
				Model: "gpt-4o",
				Choices: []core.Choice{{
					Message: core.ResponseMessage{
						Role:    "assistant",
						Content: "hello",
						ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
							"refusal": raw,
						}),
					},
					FinishReason: "stop",
				}},
			})
			require.Len(t, resp.Content, 1)
			assert.Equal(t, "hello", resp.Content[0].Text)
			assert.Equal(t, "end_turn", resp.StopReason)
		}
	})
}
