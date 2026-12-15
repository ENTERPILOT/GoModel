package providers

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func codexNamespaceTools() []map[string]any {
	return []map[string]any{
		{
			"type":        "namespace",
			"name":        "multi_agent_v1",
			"description": "Use these tools to manage sub-agents.",
			"tools": []any{
				map[string]any{
					"type":        "function",
					"name":        "spawn_agent",
					"description": "Spawns an agent.",
					"strict":      false,
					"parameters":  map[string]any{"type": "object", "properties": map[string]any{"task_name": map[string]any{"type": "string"}}},
				},
				map[string]any{
					"type":       "function",
					"name":       "wait_agent",
					"parameters": map[string]any{"type": "object"},
				},
			},
		},
		{
			"type": "namespace",
			"name": "mcp__t3_code",
			"tools": []any{
				map[string]any{
					"type":        "function",
					"name":        "run",
					"description": "Run a T3 tool.",
					"parameters":  map[string]any{"type": "object"},
				},
			},
		},
		{
			"type":        "function",
			"name":        "exec_command",
			"description": "Run a command.",
			"parameters":  map[string]any{"type": "object"},
		},
		{"type": "web_search"},
	}
}

func chatToolNames(tools []map[string]any) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if fn, ok := tool["function"].(map[string]any); ok {
			if name, ok := fn["name"].(string); ok {
				names = append(names, name)
			}
		}
	}
	return names
}

func TestConvertResponsesRequestToChat_ExpandsNamespaceTools(t *testing.T) {
	req := &core.ResponsesRequest{
		Model: "test-model",
		Input: "Hello",
		Tools: codexNamespaceTools(),
	}

	chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(req)
	require.NoError(t, err)

	assert.Equal(t, []string{
		"multi_agent_v1__spawn_agent",
		"multi_agent_v1__wait_agent",
		"mcp__t3_code__run",
		"exec_command",
	}, chatToolNames(chatReq.Tools))

	// Namespace metadata is restored for every expanded tool.
	decoded, ok := toolNames.Decode("multi_agent_v1__spawn_agent")
	require.True(t, ok)
	assert.Equal(t, ResponsesToolName{Namespace: "multi_agent_v1", Name: "spawn_agent"}, decoded)

	// Flat function tools stay untouched and are not decoded.
	_, ok = toolNames.Decode("exec_command")
	assert.False(t, ok)

	spawn := chatReq.Tools[0]["function"].(map[string]any)
	assert.Equal(t, "Spawns an agent.\n\nUse these tools to manage sub-agents.\n\n(Namespace: multi_agent_v1)", spawn["description"])
	require.NotNil(t, spawn["parameters"])
	_, hasStrict := spawn["strict"]
	assert.True(t, hasStrict)
	_, hasName := spawn["name"]
	assert.True(t, hasName)
	_, hasNamespace := spawn["namespace"]
	assert.False(t, hasNamespace)

	wait := chatReq.Tools[1]["function"].(map[string]any)
	assert.Equal(t, "Use these tools to manage sub-agents.\n\n(Namespace: multi_agent_v1)", wait["description"])
}

func TestNamespacedToolName_DeterministicLongAndCharsetSafe(t *testing.T) {
	namespace := "very_long_namespace_name_with.many/special chars"
	name := "a_very_long_tool_function_name_that_would_exceed_the_limit_by_itself"
	flat := deterministicNamespacedToolNameForTest(namespace, name)
	assert.Equal(t, flat, deterministicNamespacedToolNameForTest(namespace, name))
	assert.LessOrEqual(t, len(flat), maxChatToolNameLength)
	assert.Regexp(t, `^[A-Za-z0-9_-]+$`, flat)
	assert.Contains(t, flat, "_")

	other := deterministicNamespacedToolNameForTest(namespace, name+"_other")
	assert.NotEqual(t, flat, other)
}

func deterministicNamespacedToolNameForTest(namespace, name string) string {
	return (&ResponsesToolNameMap{}).Encode(namespace, name)
}

func TestConvertResponsesRequestToChat_NamespaceNameCollisions(t *testing.T) {
	// Two namespaces that sanitize to the same base collide, and a flat
	// function owning the same base also forces a hashed suffix.
	req := &core.ResponsesRequest{
		Model: "test-model",
		Input: "Hello",
		Tools: []map[string]any{
			{
				"type": "namespace",
				"name": "a.b",
				"tools": []any{
					map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}},
				},
			},
			{
				"type": "namespace",
				"name": "a.b",
				"tools": []any{
					map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}},
				},
			},
			{
				"type": "namespace",
				"name": "a-b",
				"tools": []any{
					map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}},
				},
			},
			{
				"type": "namespace",
				"name": "a_b",
				"tools": []any{
					map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}},
				},
			},
			{
				"type":       "function",
				"name":       "a-b__run",
				"parameters": map[string]any{"type": "object"},
			},
		},
	}

	chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(req)
	require.NoError(t, err)

	names := chatToolNames(chatReq.Tools)
	require.Len(t, names, 4, "tools = %#v", names)
	unique := make(map[string]struct{}, len(names))
	for _, name := range names {
		assert.LessOrEqual(t, len(name), maxChatToolNameLength)
		assert.Regexp(t, `^[A-Za-z0-9_-]+$`, name)
		_, duplicate := unique[name]
		assert.False(t, duplicate, "duplicate flat tool name %q in %v", name, names)
		unique[name] = struct{}{}
	}

	// The flat function keeps its exact name and is never decoded.
	_, ok := toolNames.Decode("a-b__run")
	assert.False(t, ok)
	for _, name := range names {
		if name == "a-b__run" {
			continue
		}
		decoded, ok := toolNames.Decode(name)
		require.True(t, ok, "flat tool %q missing from map", name)
		assert.Equal(t, "run", decoded.Name)
	}
}

func TestResponsesViaChat_NamespaceCallRoundTrip(t *testing.T) {
	var captured *core.ChatRequest
	provider := &funcChatProvider{
		chat: func(req *core.ChatRequest) (*core.ChatResponse, error) {
			captured = req
			return &core.ChatResponse{
				ID:      "chatcmpl-1",
				Model:   "test-model",
				Created: 1,
				Choices: []core.Choice{{
					Message: core.ResponseMessage{
						Role: "assistant",
						ToolCalls: []core.ToolCall{{
							ID:       "call_1",
							Type:     "function",
							Function: core.FunctionCall{Name: "multi_agent_v1__spawn_agent", Arguments: `{"task_name":"t"}`},
						}},
					},
					FinishReason: "tool_calls",
				}},
			}, nil
		},
	}

	resp, err := ResponsesViaChat(context.Background(), provider, &core.ResponsesRequest{
		Model: "test-model",
		Input: "Hello",
		Tools: codexNamespaceTools(),
	}, "minimax")
	require.NoError(t, err)
	require.NotNil(t, captured)
	require.Len(t, resp.Output, 1)
	assert.Equal(t, "function_call", resp.Output[0].Type)
	assert.Equal(t, "spawn_agent", resp.Output[0].Name)
	assert.Equal(t, "multi_agent_v1", resp.Output[0].Namespace)
	assert.Equal(t, "call_1", resp.Output[0].CallID)

	encoded, err := json.Marshal(resp.Output[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"fc_call_1","type":"function_call","status":"completed","call_id":"call_1","name":"spawn_agent","namespace":"multi_agent_v1","arguments":"{\"task_name\":\"t\"}"}`, string(encoded))
}

func TestConvertChatResponseToResponses_DoesNotRewriteGenuineFlatFunctions(t *testing.T) {
	provider := &funcChatProvider{
		chat: func(_ *core.ChatRequest) (*core.ChatResponse, error) {
			return &core.ChatResponse{
				ID: "chatcmpl-1",
				Choices: []core.Choice{{
					Message: core.ResponseMessage{
						Role: "assistant",
						ToolCalls: []core.ToolCall{{
							ID:       "call_1",
							Type:     "function",
							Function: core.FunctionCall{Name: "multi_agent_v1__spawn_agent", Arguments: "{}"},
						}},
					},
					FinishReason: "tool_calls",
				}},
			}, nil
		},
	}

	// This request declares no namespace tool of that name, so the model's
	// name is a genuine flat function and must not be rewritten.
	resp, err := ResponsesViaChat(context.Background(), provider, &core.ResponsesRequest{
		Model: "test-model",
		Input: "Hello",
		Tools: []map[string]any{{
			"type":       "function",
			"name":       "multi_agent_v1__spawn_agent",
			"parameters": map[string]any{"type": "object"},
		}},
	}, "minimax")
	require.NoError(t, err)
	require.Len(t, resp.Output, 1)
	assert.Equal(t, "multi_agent_v1__spawn_agent", resp.Output[0].Name)
	assert.Empty(t, resp.Output[0].Namespace)
}

func TestConvertResponsesRequestToChat_ReplaysNamespacedFunctionCallHistory(t *testing.T) {
	const replay = `[
		{"type":"message","role":"user","content":"spawn it"},
		{"type":"function_call","id":"fc_1","call_id":"call_1","name":"spawn_agent","namespace":"multi_agent_v1","arguments":"{\"task_name\":\"t\"}"},
		{"type":"function_call_output","call_id":"call_1","output":"{\"id\":\"agent_1\"}"}
	]`

	var typed []core.ResponsesInputElement
	require.NoError(t, json.Unmarshal([]byte(replay), &typed))
	var maps []any
	require.NoError(t, json.Unmarshal([]byte(replay), &maps))

	for name, input := range map[string]any{"typed": typed, "map": maps} {
		t.Run(name, func(t *testing.T) {
			chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
				Model: "test-model",
				Input: input,
				Tools: codexNamespaceTools(),
			})
			require.NoError(t, err)
			require.Len(t, chatReq.Messages, 3)

			assistant := chatReq.Messages[1]
			require.Equal(t, "assistant", assistant.Role)
			require.Len(t, assistant.ToolCalls, 1)
			assert.Equal(t, "multi_agent_v1__spawn_agent", assistant.ToolCalls[0].Function.Name)
			assert.Equal(t, "call_1", assistant.ToolCalls[0].ID)
			assert.Nil(t, assistant.ToolCalls[0].ExtraFields.Lookup("namespace"))

			tool := chatReq.Messages[2]
			require.Equal(t, "tool", tool.Role)
			assert.Equal(t, "call_1", tool.ToolCallID)
			assert.Equal(t, `{"id":"agent_1"}`, tool.Content)
		})
	}
}

func TestConvertResponsesRequestToChat_MapsNamespacedToolChoice(t *testing.T) {
	parallelToolCalls := true
	tests := []struct {
		name       string
		choice     any
		wantChoice any
	}{
		{
			name:       "function choice with namespace field",
			choice:     map[string]any{"type": "function", "name": "spawn_agent", "namespace": "multi_agent_v1"},
			wantChoice: map[string]any{"type": "function", "function": map[string]any{"name": "multi_agent_v1__spawn_agent"}},
		},
		{
			name:       "function choice nested namespace",
			choice:     map[string]any{"type": "function", "function": map[string]any{"name": "spawn_agent", "namespace": "multi_agent_v1"}},
			wantChoice: map[string]any{"type": "function", "function": map[string]any{"name": "multi_agent_v1__spawn_agent"}},
		},
		{
			name:       "bare namespace member name resolves uniquely",
			choice:     map[string]any{"type": "function", "name": "spawn_agent"},
			wantChoice: map[string]any{"type": "function", "function": map[string]any{"name": "multi_agent_v1__spawn_agent"}},
		},
		{
			name:       "bare namespace member name in another namespace resolves",
			choice:     map[string]any{"type": "function", "name": "run"},
			wantChoice: map[string]any{"type": "function", "function": map[string]any{"name": "mcp__t3_code__run"}},
		},
		{
			name:       "flat function choice beats namespace member bare name",
			choice:     map[string]any{"type": "function", "name": "exec_command"},
			wantChoice: map[string]any{"type": "function", "function": map[string]any{"name": "exec_command"}},
		},
		{
			name:   "unmapped namespace member is dropped",
			choice: map[string]any{"type": "function", "name": "missing", "namespace": "multi_agent_v1"},
		},
		{
			name: "allowed tools maps namespaced entries",
			choice: map[string]any{
				"type": "allowed_tools",
				"mode": "required",
				"tools": []any{
					map[string]any{"type": "function", "name": "spawn_agent", "namespace": "multi_agent_v1"},
					map[string]any{"type": "function", "name": "exec_command"},
				},
			},
			wantChoice: map[string]any{
				"type": "allowed_tools",
				"allowed_tools": map[string]any{
					"mode": "required",
					"tools": []any{
						map[string]any{"type": "function", "function": map[string]any{"name": "multi_agent_v1__spawn_agent"}},
						map[string]any{"type": "function", "function": map[string]any{"name": "exec_command"}},
					},
				},
			},
		},
		{
			name: "allowed tools drops unmapped namespaced entries",
			choice: map[string]any{
				"type": "allowed_tools",
				"tools": []any{
					map[string]any{"type": "function", "name": "missing", "namespace": "multi_agent_v1"},
					map[string]any{"type": "function", "name": "run", "namespace": "mcp__t3_code"},
				},
			},
			wantChoice: map[string]any{
				"type": "allowed_tools",
				"allowed_tools": map[string]any{"tools": []any{
					map[string]any{"type": "function", "function": map[string]any{"name": "mcp__t3_code__run"}},
				}},
			},
		},
		{
			name: "allowed tools maps nested function namespace",
			choice: map[string]any{
				"type": "allowed_tools",
				"tools": []any{
					map[string]any{"type": "function", "function": map[string]any{"name": "spawn_agent", "namespace": "multi_agent_v1"}},
				},
			},
			wantChoice: map[string]any{
				"type": "allowed_tools",
				"allowed_tools": map[string]any{"tools": []any{
					map[string]any{"type": "function", "function": map[string]any{"name": "multi_agent_v1__spawn_agent"}},
				}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
				Model:             "test-model",
				Input:             "Hello",
				Tools:             codexNamespaceTools(),
				ToolChoice:        tt.choice,
				ParallelToolCalls: &parallelToolCalls,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.wantChoice, chatReq.ToolChoice)
			require.NotNil(t, chatReq.ParallelToolCalls)
			assert.True(t, *chatReq.ParallelToolCalls)
		})
	}
}

func TestConvertResponsesRequestToChat_DropsAmbiguousBareNamespaceToolChoice(t *testing.T) {
	chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
		Model: "test-model",
		Input: "Hello",
		Tools: []map[string]any{
			{
				"type": "namespace",
				"name": "agents_a",
				"tools": []any{
					map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}},
				},
			},
			{
				"type": "namespace",
				"name": "agents_b",
				"tools": []any{
					map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}},
				},
			},
		},
		ToolChoice: map[string]any{"type": "function", "name": "run"},
	})
	require.NoError(t, err)
	assert.Nil(t, chatReq.ToolChoice)
}

func TestConvertResponsesRequestToChat_DropsAmbiguousBareAliasToolChoice(t *testing.T) {
	tools := []map[string]any{
		{
			"type": "namespace",
			"name": "a",
			"tools": []any{
				map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}},
			},
		},
		{
			"type": "namespace",
			"name": "b",
			"tools": []any{
				map[string]any{"type": "function", "name": "a__run", "parameters": map[string]any{"type": "object"}},
			},
		},
		{
			"type": "namespace",
			"name": "c",
			"tools": []any{
				map[string]any{"type": "function", "name": "a__run", "parameters": map[string]any{"type": "object"}},
			},
		},
		{"type": "function", "name": "keep", "parameters": map[string]any{"type": "object"}},
	}

	chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
		Model:      "test-model",
		Input:      "Hello",
		Tools:      tools,
		ToolChoice: map[string]any{"type": "function", "name": "a__run"},
	})
	require.NoError(t, err)
	assert.Nil(t, chatReq.ToolChoice)

	chatReq, err = ConvertResponsesRequestToChat(&core.ResponsesRequest{
		Model: "test-model",
		Input: "Hello",
		Tools: tools,
		ToolChoice: map[string]any{
			"type": "allowed_tools",
			"tools": []any{
				map[string]any{"type": "function", "name": "a__run"},
				map[string]any{"type": "function", "name": "keep"},
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"type": "allowed_tools",
		"allowed_tools": map[string]any{"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "keep"}},
		}},
	}, chatReq.ToolChoice)
}

func TestResponsesToolNameMapEncode_ReservesDeclaredNames(t *testing.T) {
	_, toolNames, err := ConvertResponsesRequestToChatWithToolNames(&core.ResponsesRequest{
		Model: "test-model",
		Input: "Hello",
		Tools: []map[string]any{
			{"type": "function", "name": "a__run", "parameters": map[string]any{"type": "object"}},
			{
				"type": "namespace",
				"name": "a.b",
				"tools": []any{
					map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}},
				},
			},
		},
	})
	require.NoError(t, err)

	assert.Equal(t, "a_b__run", toolNames.Encode("a.b", "run"))
	for _, pair := range []ResponsesToolName{{Namespace: "a", Name: "run"}, {Namespace: "a-b", Name: "run"}} {
		flat := toolNames.Encode(pair.Namespace, pair.Name)
		assert.LessOrEqual(t, len(flat), maxChatToolNameLength)
		assert.NotEqual(t, "a__run", flat)
		assert.NotEqual(t, "a_b__run", flat)
	}
	assert.Equal(t, " padded ", (&ResponsesToolNameMap{}).Encode("  ", " padded "))
	var nilMap *ResponsesToolNameMap
	assert.Equal(t, "multi_agent_v1__spawn_agent", nilMap.Encode("multi_agent_v1", "spawn_agent"))
	assert.Equal(t, " padded ", nilMap.Encode("", " padded "))
}

func TestConvertResponsesRequestToChat_PreservesFlatFunctionCallNamesInHistory(t *testing.T) {
	chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
		Model: "test-model",
		Input: []map[string]any{{
			"type": "function_call", "call_id": "call_1", "name": " padded ", "arguments": "{}",
		}},
		Tools: []map[string]any{{
			"type": "function", "name": " padded ", "parameters": map[string]any{"type": "object"},
		}},
	})
	require.NoError(t, err)
	require.Len(t, chatReq.Messages, 1)
	require.Len(t, chatReq.Messages[0].ToolCalls, 1)
	assert.Equal(t, " padded ", chatReq.Messages[0].ToolCalls[0].Function.Name)
}

func TestConvertResponsesRequestToChat_PreservesFlatToolChoiceNames(t *testing.T) {
	tools := []map[string]any{
		{"type": "function", "name": " padded ", "parameters": map[string]any{"type": "object"}},
		{
			"type": "namespace",
			"name": "ns",
			"tools": []any{
				map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}},
			},
		},
	}

	chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
		Model:      "test-model",
		Input:      "Hello",
		Tools:      tools,
		ToolChoice: map[string]any{"type": "function", "name": " padded "},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"type":     "function",
		"function": map[string]any{"name": " padded "},
	}, chatReq.ToolChoice)

	chatReq, err = ConvertResponsesRequestToChat(&core.ResponsesRequest{
		Model: "test-model",
		Input: "Hello",
		Tools: tools,
		ToolChoice: map[string]any{
			"type":  "allowed_tools",
			"tools": []any{map[string]any{"type": "function", "name": " padded "}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"type": "allowed_tools",
		"allowed_tools": map[string]any{"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": " padded "}},
		}},
	}, chatReq.ToolChoice)
}

func TestConvertResponsesRequestToChat_ReservesHistoricalNamespaceAliases(t *testing.T) {
	history := []map[string]any{
		{"type": "function_call", "call_id": "call_1", "namespace": "a", "name": "b__run", "arguments": "{}"},
		{"type": "function_call", "call_id": "call_2", "namespace": "a__b", "name": "run", "arguments": "{}"},
		{"type": "function_call", "call_id": "call_3", "namespace": "a", "name": "b__run", "arguments": "{}"},
	}
	for name, tools := range map[string][]map[string]any{
		"no tools": nil,
		"flat tool": {
			{"type": "function", "name": "keep", "parameters": map[string]any{"type": "object"}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(&core.ResponsesRequest{
				Model: "test-model",
				Input: history,
				Tools: tools,
			})
			require.NoError(t, err)
			require.Len(t, chatReq.Messages, 1)
			require.Len(t, chatReq.Messages[0].ToolCalls, 3)

			first := chatReq.Messages[0].ToolCalls[0].Function.Name
			second := chatReq.Messages[0].ToolCalls[1].Function.Name
			third := chatReq.Messages[0].ToolCalls[2].Function.Name
			assert.Equal(t, "a__b__run", first)
			assert.NotEqual(t, first, second)
			assert.Equal(t, first, third)

			decoded, ok := toolNames.Decode(first)
			require.True(t, ok)
			assert.Equal(t, ResponsesToolName{Namespace: "a", Name: "b__run"}, decoded)
			decoded, ok = toolNames.Decode(second)
			require.True(t, ok)
			assert.Equal(t, ResponsesToolName{Namespace: "a__b", Name: "run"}, decoded)
		})
	}

	assert.Equal(t, "a__b", (&ResponsesToolNameMap{}).Encode("a", "b"))
}

func TestConvertResponsesRequestToChat_ReservesFlatHistoricalNames(t *testing.T) {
	flatCall := map[string]any{"type": "function_call", "call_id": "call_flat", "name": "a__run", "arguments": "{}"}
	namespaceCall := map[string]any{"type": "function_call", "call_id": "call_ns", "namespace": "a", "name": "run", "arguments": "{}"}
	flatElement := core.ResponsesInputElement{Type: "function_call", CallID: "call_flat", Name: "a__run", Arguments: "{}"}
	namespaceElement := core.ResponsesInputElement{Type: "function_call", CallID: "call_ns", Namespace: "a", Name: "run", Arguments: "{}"}

	declaredNamespaceTool := map[string]any{
		"type": "namespace",
		"name": "a",
		"tools": []any{
			map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}},
		},
	}

	for name, tc := range map[string]struct {
		input any
		tools []map[string]any
	}{
		"map flat first":               {input: []map[string]any{flatCall, namespaceCall}},
		"map namespace first":          {input: []map[string]any{namespaceCall, flatCall}},
		"any flat first":               {input: []any{flatCall, namespaceCall}},
		"element flat first":           {input: []core.ResponsesInputElement{flatElement, namespaceElement}},
		"element namespace first":      {input: []core.ResponsesInputElement{namespaceElement, flatElement}},
		"declared namespace collision": {input: []map[string]any{namespaceCall, flatCall}, tools: []map[string]any{declaredNamespaceTool}},
	} {
		t.Run(name, func(t *testing.T) {
			chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(&core.ResponsesRequest{
				Model: "test-model",
				Input: tc.input,
				Tools: tc.tools,
			})
			require.NoError(t, err)

			namesByCallID := make(map[string]string)
			for _, message := range chatReq.Messages {
				for _, call := range message.ToolCalls {
					namesByCallID[call.ID] = call.Function.Name
				}
			}
			assert.Equal(t, "a__run", namesByCallID["call_flat"])
			namespaceName := namesByCallID["call_ns"]
			require.NotEmpty(t, namespaceName)
			assert.NotEqual(t, "a__run", namespaceName)

			decoded, ok := toolNames.Decode(namespaceName)
			require.True(t, ok)
			assert.Equal(t, ResponsesToolName{Namespace: "a", Name: "run"}, decoded)
			_, ok = toolNames.Decode("a__run")
			assert.False(t, ok)
			assert.Equal(t, namespaceName, toolNames.byName[ResponsesToolName{Namespace: "a", Name: "run"}])

			if tc.tools != nil {
				assert.Equal(t, []string{namespaceName}, chatToolNames(chatReq.Tools))
			}
		})
	}
}

func TestConvertResponsesRequestToChat_HistoricalFlatDoesNotShadowToolChoice(t *testing.T) {
	chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
		Model: "test-model",
		Input: []map[string]any{
			{"type": "function_call", "call_id": "call_previous", "name": "run", "arguments": "{}"},
		},
		Tools: []map[string]any{{
			"type": "namespace",
			"name": "a",
			"tools": []any{
				map[string]any{"type": "function", "name": "run", "parameters": map[string]any{"type": "object"}},
			},
		}},
		ToolChoice: map[string]any{"type": "function", "name": "run"},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{
		"type":     "function",
		"function": map[string]any{"name": "a__run"},
	}, chatReq.ToolChoice)
}

func TestResponsesToolChoiceSelectsNamespaceTool(t *testing.T) {
	tools := codexNamespaceTools()
	assert.False(t, ResponsesToolChoiceSelectsNamespaceTool("auto", tools))
	assert.False(t, ResponsesToolChoiceSelectsNamespaceTool(map[string]any{
		"type": "allowed_tools",
		"tools": []any{
			map[string]any{"type": "function", "name": "spawn_agent", "namespace": "multi_agent_v1"},
		},
	}, tools))
	assert.False(t, ResponsesToolChoiceSelectsNamespaceTool(map[string]any{
		"type": "function", "name": "exec_command",
	}, tools))
	assert.True(t, ResponsesToolChoiceSelectsNamespaceTool(map[string]any{
		"type": "function", "name": "spawn_agent", "namespace": "multi_agent_v1",
	}, tools))
	assert.True(t, ResponsesToolChoiceSelectsNamespaceTool(map[string]any{
		"type": "function", "name": "run",
	}, tools))
	assert.False(t, ResponsesToolChoiceSelectsNamespaceTool(map[string]any{
		"type": "function", "name": "spawn_agent", "namespace": "multi_agent_v1",
	}, nil))
}

func TestOpenAIResponsesStreamConverter_NamespaceToolCallRoundTrip(t *testing.T) {
	stream := `data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"content":"Spawning."},"finish_reason":null}]}

data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"multi_agent_v1__spawn_agent","arguments":"{\"task_name\":"}}]},"finish_reason":null}]}

data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"t\"}"}}]},"finish_reason":null}]}

data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]
`

	chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(&core.ResponsesRequest{
		Model: "test-model",
		Input: "Hello",
		Tools: codexNamespaceTools(),
	})
	require.NoError(t, err)
	require.Len(t, chatReq.Tools, 4)

	converter := NewOpenAIResponsesStreamConverter(io.NopCloser(strings.NewReader(stream)), "test-model", "minimax", toolNames)
	raw, err := io.ReadAll(converter)
	require.NoError(t, err)

	events := parseTestSSEEvents(t, string(raw))
	var addedIndex, doneIndex float64
	var finalOutput []any
	for _, event := range events {
		if event.Done {
			continue
		}
		switch event.Name {
		case "response.output_item.added":
			item, _ := event.Payload["item"].(map[string]any)
			if item["type"] == "function_call" {
				addedIndex, _ = event.Payload["output_index"].(float64)
				assert.Equal(t, "spawn_agent", item["name"])
				assert.Equal(t, "multi_agent_v1", item["namespace"])
				_, leaked := item["multi_agent_v1__spawn_agent"]
				assert.False(t, leaked)
			}
		case "response.output_item.done":
			item, _ := event.Payload["item"].(map[string]any)
			if item["type"] == "function_call" {
				doneIndex, _ = event.Payload["output_index"].(float64)
				assert.Equal(t, "spawn_agent", item["name"])
				assert.Equal(t, "multi_agent_v1", item["namespace"])
				assert.Equal(t, `{"task_name":"t"}`, item["arguments"])
			}
		case "response.function_call_arguments.done":
			assert.Equal(t, `{"task_name":"t"}`, event.Payload["arguments"])
		case "response.completed":
			response, _ := event.Payload["response"].(map[string]any)
			finalOutput, _ = response["output"].([]any)
		}
	}

	require.Len(t, finalOutput, 2)
	require.Equal(t, float64(1), addedIndex)
	require.Equal(t, float64(1), doneIndex)

	message, _ := finalOutput[0].(map[string]any)
	assert.Equal(t, "message", message["type"])
	toolCall, _ := finalOutput[1].(map[string]any)
	assert.Equal(t, "function_call", toolCall["type"])
	assert.Equal(t, "spawn_agent", toolCall["name"])
	assert.Equal(t, "multi_agent_v1", toolCall["namespace"])
	assert.Equal(t, "call_1", toolCall["call_id"])
}

// funcChatProvider adapts function closures to ChatProvider for namespace tests.
type funcChatProvider struct {
	chat   func(*core.ChatRequest) (*core.ChatResponse, error)
	stream func(*core.ChatRequest) (io.ReadCloser, error)
}

func (p *funcChatProvider) ChatCompletion(_ context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	return p.chat(req)
}

func (p *funcChatProvider) StreamChatCompletion(_ context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	if p.stream == nil {
		return io.NopCloser(strings.NewReader("data: [DONE]\n\n")), nil
	}
	return p.stream(req)
}

func TestConvertResponsesRequestToChatWithToolNames_NilRequest(t *testing.T) {
	chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(nil)
	require.Error(t, err)
	assert.Nil(t, chatReq)
	assert.Nil(t, toolNames)
}

func TestConvertResponsesRequestToChat_PropagatesTextMergeError(t *testing.T) {
	_, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
		Model:       "test-model",
		Input:       "Hello",
		ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"bad": json.RawMessage("{")}),
		Text:        map[string]any{"verbosity": "low"},
	})
	require.Error(t, err)
}

func TestConvertResponsesRequestToChat_SupportsMapInputHistory(t *testing.T) {
	chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
		Model: "test-model",
		Input: []map[string]any{
			{"type": "message", "role": "user", "content": "Hello"},
		},
		Tools: codexNamespaceTools(),
	})
	require.NoError(t, err)
	require.Len(t, chatReq.Messages, 1)
	assert.Equal(t, "user", chatReq.Messages[0].Role)
}

func TestConvertResponsesRequestToChat_NamespaceEdgeCases(t *testing.T) {
	chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(&core.ResponsesRequest{
		Model: "test-model",
		Input: "Hello",
		Tools: []map[string]any{
			{
				"type": "namespace",
				"name": "multi_agent_v1",
				"tools": []map[string]any{
					{"name": "untyped_member", "parameters": map[string]any{"type": "object"}},
					{},
					{"type": "custom", "name": "ignored_custom"},
					{"type": 7, "name": "non_string_type"},
				},
			},
			{
				"type": "namespace",
				"name": "empty_namespace",
				"tools": []any{
					map[string]any{"type": "function", "name": "   "},
					map[string]any{"type": "function", "name": "ok"},
				},
			},
			{
				"type":  "namespace",
				"name":  "   ",
				"tools": []any{map[string]any{"type": "function", "name": "ignored"}},
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"multi_agent_v1__untyped_member", "empty_namespace__ok"}, chatToolNames(chatReq.Tools))
	decoded, ok := toolNames.Decode("multi_agent_v1__untyped_member")
	require.True(t, ok)
	assert.Equal(t, ResponsesToolName{Namespace: "multi_agent_v1", Name: "untyped_member"}, decoded)
}

func TestConvertResponsesRequestToChat_NamespaceNameCollisionFallback(t *testing.T) {
	const namespace, name = "multi_agent_v1", "spawn_agent"
	base := namespace + "__" + name
	firstHash := base + "_" + toolNameHash(namespace, name)
	want := firstHash + "1"

	chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(&core.ResponsesRequest{
		Model: "test-model",
		Input: "Hello",
		Tools: []map[string]any{
			{"type": "function", "name": base, "parameters": map[string]any{"type": "object"}},
			{"type": "function", "name": firstHash, "parameters": map[string]any{"type": "object"}},
			{
				"type": "namespace",
				"name": namespace,
				"tools": []any{
					map[string]any{"type": "function", "name": name, "parameters": map[string]any{"type": "object"}},
				},
			},
		},
	})
	require.NoError(t, err)
	assert.Contains(t, chatToolNames(chatReq.Tools), want)
	decoded, ok := toolNames.Decode(want)
	require.True(t, ok)
	assert.Equal(t, ResponsesToolName{Namespace: namespace, Name: name}, decoded)
}
