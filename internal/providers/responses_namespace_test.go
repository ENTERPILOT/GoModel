package providers

import (
	"context"
	"encoding/json"
	"io"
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
					"type":          "function",
					"name":          "spawn_agent",
					"description":   "Spawns an agent.",
					"strict":        false,
					"defer_loading": true,
					"parameters":    map[string]any{"type": "object", "properties": map[string]any{"task_name": map[string]any{"type": "string"}}},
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
			"type":          "function",
			"name":          "exec_command",
			"description":   "Run a command.",
			"defer_loading": true,
			"cache_control": map[string]any{"type": "ephemeral"},
			"parameters":    map[string]any{"type": "object"},
		},
		{"type": "tool_search"},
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

func TestNamespaceToolExpansion(t *testing.T) {
	t.Run("expands codex namespaces and strips defer_loading", func(t *testing.T) {
		chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(&core.ResponsesRequest{
			Model: "test-model",
			Input: "Hello",
			Tools: codexNamespaceTools(),
		})
		require.NoError(t, err)
		assert.Equal(t, []string{
			"multi_agent_v1__spawn_agent",
			"multi_agent_v1__wait_agent",
			"mcp__t3_code__run",
			"exec_command",
		}, chatToolNames(chatReq.Tools))

		decoded, ok := toolNames.Decode("multi_agent_v1__spawn_agent")
		require.True(t, ok)
		assert.Equal(t, ResponsesToolName{Namespace: "multi_agent_v1", Name: "spawn_agent"}, decoded)
		_, ok = toolNames.Decode("exec_command")
		assert.False(t, ok)

		spawn := chatReq.Tools[0]["function"].(map[string]any)
		assert.Equal(t, "Spawns an agent.\n\nUse these tools to manage sub-agents.\n\n(Namespace: multi_agent_v1)", spawn["description"])
		require.NotNil(t, spawn["parameters"])
		assert.Contains(t, spawn, "strict")
		assert.NotContains(t, spawn, "namespace")
		assert.NotContains(t, chatReq.Tools[0], "defer_loading")

		wait := chatReq.Tools[1]["function"].(map[string]any)
		assert.Equal(t, "Use these tools to manage sub-agents.\n\n(Namespace: multi_agent_v1)", wait["description"])

		run := chatReq.Tools[2]["function"].(map[string]any)
		assert.Equal(t, "Run a T3 tool.\n\n(Namespace: mcp__t3_code)", run["description"])

		execTool := chatReq.Tools[3]
		assert.NotContains(t, execTool, "defer_loading")
		assert.Contains(t, execTool, "cache_control")
	})

	t.Run("strips defer_loading from chat-shaped function tools", func(t *testing.T) {
		chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
			Model: "test-model",
			Input: "Hello",
			Tools: []map[string]any{{
				"type":          "function",
				"defer_loading": true,
				"function":      map[string]any{"name": "fn", "defer_loading": true, "parameters": map[string]any{"type": "object"}},
			}},
		})
		require.NoError(t, err)
		require.Len(t, chatReq.Tools, 1)
		assert.NotContains(t, chatReq.Tools[0], "defer_loading")
		assert.NotContains(t, chatReq.Tools[0]["function"].(map[string]any), "defer_loading")
	})

	t.Run("synthesizes fallback and deduplicates identical descriptions", func(t *testing.T) {
		chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
			Model: "test-model",
			Input: "Hello",
			Tools: []map[string]any{
				{
					"type": "namespace",
					"name": "bare_ns",
					"tools": []any{
						map[string]any{"type": "function", "name": "ping", "parameters": map[string]any{"type": "object"}},
					},
				},
				{
					"type":        "namespace",
					"name":        "same_desc",
					"description": "Shared text.",
					"tools": []any{
						map[string]any{"type": "function", "name": "pong", "description": "Shared text.", "parameters": map[string]any{"type": "object"}},
					},
				},
			},
		})
		require.NoError(t, err)
		require.Len(t, chatReq.Tools, 2)
		assert.Equal(t, "Tools in the bare_ns namespace.", chatReq.Tools[0]["function"].(map[string]any)["description"])
		assert.Equal(t, "Shared text.\n\n(Namespace: same_desc)", chatReq.Tools[1]["function"].(map[string]any)["description"])
	})

	t.Run("skips malformed and non-function members", func(t *testing.T) {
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
					"name": "partial_ns",
					"tools": []any{
						"not_a_map",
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
		assert.Equal(t, []string{"multi_agent_v1__untyped_member", "partial_ns__ok"}, chatToolNames(chatReq.Tools))
		decoded, ok := toolNames.Decode("multi_agent_v1__untyped_member")
		require.True(t, ok)
		assert.Equal(t, ResponsesToolName{Namespace: "multi_agent_v1", Name: "untyped_member"}, decoded)
	})

	t.Run("deterministic charset-safe truncation and collision hashing", func(t *testing.T) {
		var nilMap *ResponsesToolNameMap
		longNS := "very_long_namespace_name_with.many/special chars"
		longFn := "a_very_long_tool_function_name_that_would_exceed_the_limit_by_itself"
		flat := nilMap.encode(longNS, longFn)
		assert.Equal(t, flat, nilMap.encode(longNS, longFn))
		assert.LessOrEqual(t, len(flat), maxChatToolNameLength)
		assert.Regexp(t, `^[A-Za-z0-9_-]+$`, flat)
		assert.NotEqual(t, flat, nilMap.encode(longNS, longFn+"_other"))
		assert.Equal(t, " padded ", nilMap.encode("  ", " padded "))
		_, ok := nilMap.Decode(flat)
		assert.False(t, ok)

		const ns, fn = "multi_agent_v1", "spawn_agent"
		base := ns + "__" + fn
		firstHash := base + "_" + toolNameHash(ns, fn)

		chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(&core.ResponsesRequest{
			Model: "test-model",
			Input: "Hello",
			Tools: []map[string]any{
				{"type": "namespace", "name": "a.b", "tools": []any{map[string]any{"type": "function", "name": "run"}}},
				{"type": "namespace", "name": "a.b", "tools": []any{map[string]any{"type": "function", "name": "run"}}},
				{"type": "namespace", "name": "a-b", "tools": []any{map[string]any{"type": "function", "name": "run"}}},
				{"type": "namespace", "name": "a_b", "tools": []any{map[string]any{"type": "function", "name": "run"}}},
				{"type": "function", "name": "a-b__run", "parameters": map[string]any{"type": "object"}},
				{"type": "function", "name": base, "parameters": map[string]any{"type": "object"}},
				{"type": "function", "name": firstHash, "parameters": map[string]any{"type": "object"}},
				{"type": "namespace", "name": ns, "tools": []any{map[string]any{"type": "function", "name": fn}}},
			},
		})
		require.NoError(t, err)

		names := chatToolNames(chatReq.Tools)
		require.Len(t, names, 7)
		seen := make(map[string]struct{}, len(names))
		for _, name := range names {
			assert.LessOrEqual(t, len(name), maxChatToolNameLength)
			assert.Regexp(t, `^[A-Za-z0-9_-]+$`, name)
			_, dup := seen[name]
			assert.False(t, dup, "duplicate flat tool name %q", name)
			seen[name] = struct{}{}
		}
		_, ok = toolNames.Decode("a-b__run")
		assert.False(t, ok)
		decoded, ok := toolNames.Decode(firstHash + "1")
		require.True(t, ok)
		assert.Equal(t, ResponsesToolName{Namespace: ns, Name: fn}, decoded)
	})
}

func TestNamespaceToolChoice(t *testing.T) {
	ambiguousTools := []map[string]any{
		{"type": "namespace", "name": "a", "tools": []any{map[string]any{"type": "function", "name": "run"}}},
		{"type": "namespace", "name": "b", "tools": []any{map[string]any{"type": "function", "name": "run"}, map[string]any{"type": "function", "name": "a__run"}}},
		{"type": "namespace", "name": "c", "tools": []any{map[string]any{"type": "function", "name": "a__run"}}},
		{"type": "function", "name": "keep", "parameters": map[string]any{"type": "object"}},
		{"type": "function", "name": " padded ", "parameters": map[string]any{"type": "object"}},
	}

	tests := []struct {
		name       string
		tools      []map[string]any
		input      any
		choice     any
		wantChoice any
	}{
		{
			name:       "function choice with top-level namespace",
			tools:      codexNamespaceTools(),
			choice:     map[string]any{"type": "function", "name": "spawn_agent", "namespace": "multi_agent_v1"},
			wantChoice: map[string]any{"type": "function", "function": map[string]any{"name": "multi_agent_v1__spawn_agent"}},
		},
		{
			name:       "function choice with nested namespace",
			tools:      codexNamespaceTools(),
			choice:     map[string]any{"type": "function", "function": map[string]any{"name": "spawn_agent", "namespace": "multi_agent_v1"}},
			wantChoice: map[string]any{"type": "function", "function": map[string]any{"name": "multi_agent_v1__spawn_agent"}},
		},
		{
			name:       "bare unique namespace member resolves",
			tools:      codexNamespaceTools(),
			choice:     map[string]any{"type": "function", "name": "run"},
			wantChoice: map[string]any{"type": "function", "function": map[string]any{"name": "mcp__t3_code__run"}},
		},
		{
			name:       "whitespace-padded choice matches trimmed declared flat function",
			tools:      codexNamespaceTools(),
			choice:     map[string]any{"type": "function", "name": " exec_command "},
			wantChoice: map[string]any{"type": "function", "function": map[string]any{"name": "exec_command"}},
		},
		{
			name:       "declared padded flat function preserves exact name",
			tools:      ambiguousTools,
			choice:     map[string]any{"type": "function", "name": " padded "},
			wantChoice: map[string]any{"type": "function", "function": map[string]any{"name": " padded "}},
		},
		{
			name:   "unmapped namespace member is dropped",
			tools:  codexNamespaceTools(),
			choice: map[string]any{"type": "function", "name": "missing", "namespace": "multi_agent_v1"},
		},
		{
			name:   "blank name with explicit namespace is dropped",
			tools:  codexNamespaceTools(),
			choice: map[string]any{"type": "function", "name": "  ", "namespace": "multi_agent_v1"},
		},
		{
			name:       "malformed function choice without name passes through",
			tools:      codexNamespaceTools(),
			choice:     map[string]any{"type": "function"},
			wantChoice: map[string]any{"type": "function"},
		},
		{
			name:   "ambiguous bare namespace member is dropped",
			tools:  ambiguousTools,
			choice: map[string]any{"type": "function", "name": "run"},
		},
		{
			name:   "ambiguous bare alias across namespaces is dropped",
			tools:  ambiguousTools,
			choice: map[string]any{"type": "function", "name": "a__run"},
		},
		{
			name: "historical flat or namespaced calls do not shadow or pollute tool_choice",
			tools: []map[string]any{{
				"type": "namespace", "name": "a",
				"tools": []any{map[string]any{"type": "function", "name": "run"}},
			}},
			input: []map[string]any{
				{"type": "function_call", "call_id": "c1", "name": "run", "arguments": "{}"},
				{"type": "function_call", "call_id": "c2", "namespace": "old_ns", "name": "run", "arguments": "{}"},
			},
			choice:     map[string]any{"type": "function", "name": "run"},
			wantChoice: map[string]any{"type": "function", "function": map[string]any{"name": "a__run"}},
		},
		{
			name:  "allowed_tools maps namespaced and flat entries and drops unmapped",
			tools: codexNamespaceTools(),
			choice: map[string]any{
				"type": "allowed_tools",
				"mode": "required",
				"tools": []any{
					map[string]any{"type": "function", "name": "spawn_agent", "namespace": "multi_agent_v1"},
					map[string]any{"type": "function", "function": map[string]any{"name": "run", "namespace": "mcp__t3_code"}},
					map[string]any{"type": "function", "name": "missing", "namespace": "multi_agent_v1"},
					map[string]any{"type": "function", "name": " exec_command "},
				},
			},
			wantChoice: map[string]any{
				"type": "allowed_tools",
				"allowed_tools": map[string]any{
					"mode": "required",
					"tools": []any{
						map[string]any{"type": "function", "function": map[string]any{"name": "multi_agent_v1__spawn_agent"}},
						map[string]any{"type": "function", "function": map[string]any{"name": "mcp__t3_code__run"}},
						map[string]any{"type": "function", "function": map[string]any{"name": "exec_command"}},
					},
				},
			},
		},
		{
			name:  "chat-shaped allowed_tools also resolves namespaced entries and drops ambiguous",
			tools: ambiguousTools,
			choice: map[string]any{
				"type": "allowed_tools",
				"allowed_tools": map[string]any{
					"mode": "auto",
					"tools": []any{
						map[string]any{"type": "function", "function": map[string]any{"name": "run", "namespace": "a"}},
						map[string]any{"type": "function", "function": map[string]any{"name": "a__run"}},
						map[string]any{"type": "function", "function": map[string]any{"name": " padded "}},
					},
				},
			},
			wantChoice: map[string]any{
				"type": "allowed_tools",
				"allowed_tools": map[string]any{
					"mode": "auto",
					"tools": []any{
						map[string]any{"type": "function", "function": map[string]any{"name": "a__run"}},
						map[string]any{"type": "function", "function": map[string]any{"name": " padded "}},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parallel := true
			input := tt.input
			if input == nil {
				input = "Hello"
			}
			chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
				Model:             "test-model",
				Input:             input,
				Tools:             tt.tools,
				ToolChoice:        tt.choice,
				ParallelToolCalls: &parallel,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.wantChoice, chatReq.ToolChoice)
			require.NotNil(t, chatReq.ParallelToolCalls)
			assert.True(t, *chatReq.ParallelToolCalls)
		})
	}

	var nilMap *ResponsesToolNameMap
	_, ok := nilMap.resolveChoice("multi_agent_v1", "spawn_agent")
	assert.False(t, ok)

	tools := codexNamespaceTools()
	assert.False(t, ResponsesToolChoiceSelectsNamespaceTool("auto", tools))
	assert.False(t, ResponsesToolChoiceSelectsNamespaceTool(map[string]any{
		"type":  "allowed_tools",
		"tools": []any{map[string]any{"type": "function", "name": "spawn_agent", "namespace": "multi_agent_v1"}},
	}, tools))
	assert.False(t, ResponsesToolChoiceSelectsNamespaceTool(map[string]any{"type": "function", "name": "exec_command"}, tools))
	assert.True(t, ResponsesToolChoiceSelectsNamespaceTool(map[string]any{"type": "function", "name": "spawn_agent", "namespace": "multi_agent_v1"}, tools))
	assert.True(t, ResponsesToolChoiceSelectsNamespaceTool(map[string]any{"type": "function", "name": "run"}, tools))
	assert.False(t, ResponsesToolChoiceSelectsNamespaceTool(map[string]any{"type": "function", "name": "spawn_agent", "namespace": "multi_agent_v1"}, nil))
}

func TestNamespaceHistoryReplay(t *testing.T) {
	t.Run("replays namespaced function_call history across JSON and map shapes", func(t *testing.T) {
		const replay = `[
			{"type":"message","role":"user","content":"spawn it"},
			{"type":"function_call","id":"fc_1","call_id":"call_1","name":"spawn_agent","namespace":"multi_agent_v1","arguments":"{\"task_name\":\"t\"}"},
			{"type":"function_call_output","call_id":"call_1","output":"{\"id\":\"agent_1\"}"}
		]`
		var typed []core.ResponsesInputElement
		require.NoError(t, json.Unmarshal([]byte(replay), &typed))
		var untyped []any
		require.NoError(t, json.Unmarshal([]byte(replay), &untyped))
		var mapSlice []map[string]any
		require.NoError(t, json.Unmarshal([]byte(replay), &mapSlice))

		for name, input := range map[string]any{"typed": typed, "any": untyped, "maps": mapSlice} {
			t.Run(name, func(t *testing.T) {
				chatReq, err := ConvertResponsesRequestToChat(&core.ResponsesRequest{
					Model: "test-model",
					Input: input,
					Tools: codexNamespaceTools(),
				})
				require.NoError(t, err)
				require.Len(t, chatReq.Messages, 3)

				assistant := chatReq.Messages[1]
				require.Len(t, assistant.ToolCalls, 1)
				assert.Equal(t, "multi_agent_v1__spawn_agent", assistant.ToolCalls[0].Function.Name)
				assert.Equal(t, "call_1", assistant.ToolCalls[0].ID)
				assert.Nil(t, assistant.ToolCalls[0].ExtraFields.Lookup("namespace"))
				assert.Equal(t, `{"id":"agent_1"}`, chatReq.Messages[2].Content)
			})
		}
	})

	t.Run("preserves whitespace-padded flat function names over JSON and map inputs", func(t *testing.T) {
		var fromJSON core.ResponsesRequest
		require.NoError(t, json.Unmarshal([]byte(`{
			"model":"test-model",
			"input":[{"type":"function_call","call_id":"call_1","name":" padded ","arguments":"{}"}],
			"tools":[{"type":"function","name":" padded ","parameters":{"type":"object"}}]
		}`), &fromJSON))

		fromMaps := core.ResponsesRequest{
			Model: "test-model",
			Input: []map[string]any{{"type": "function_call", "call_id": "call_1", "name": " padded ", "arguments": "{}"}},
			Tools: []map[string]any{{"type": "function", "name": " padded ", "parameters": map[string]any{"type": "object"}}},
		}

		for name, req := range map[string]*core.ResponsesRequest{"json": &fromJSON, "map": &fromMaps} {
			t.Run(name, func(t *testing.T) {
				chatReq, err := ConvertResponsesRequestToChat(req)
				require.NoError(t, err)
				require.Len(t, chatReq.Messages, 1)
				require.Len(t, chatReq.Messages[0].ToolCalls, 1)
				assert.Equal(t, " padded ", chatReq.Messages[0].ToolCalls[0].Function.Name)
			})
		}
	})

	t.Run("reserves flat historical names and deduplicates colliding historical namespaces", func(t *testing.T) {
		flatMap := map[string]any{"type": "function_call", "call_id": "call_flat", "name": "a__run", "arguments": "{}"}
		nsMap := map[string]any{"type": "function_call", "call_id": "call_ns", "namespace": "a", "name": "run", "arguments": "{}"}
		flatElem := core.ResponsesInputElement{Type: "function_call", CallID: "call_flat", Name: "a__run", Arguments: "{}"}
		nsElem := core.ResponsesInputElement{Type: "function_call", CallID: "call_ns", Namespace: "a", Name: "run", Arguments: "{}"}
		declaredNS := []map[string]any{{"type": "namespace", "name": "a", "tools": []any{map[string]any{"type": "function", "name": "run"}}}}

		cases := map[string]struct {
			input any
			tools []map[string]any
		}{
			"map flat first":          {input: []map[string]any{flatMap, nsMap}},
			"map namespace first":     {input: []map[string]any{nsMap, flatMap}},
			"any namespace first":     {input: []any{nsMap, flatMap}},
			"element flat first":      {input: []core.ResponsesInputElement{flatElem, nsElem}},
			"element namespace first": {input: []core.ResponsesInputElement{nsElem, flatElem}},
			"with declared namespace": {input: []map[string]any{nsMap, flatMap}, tools: declaredNS},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				chatReq, toolNames, err := ConvertResponsesRequestToChatWithToolNames(&core.ResponsesRequest{
					Model: "test-model",
					Input: tc.input,
					Tools: tc.tools,
				})
				require.NoError(t, err)

				byID := map[string]string{}
				for _, msg := range chatReq.Messages {
					for _, call := range msg.ToolCalls {
						byID[call.ID] = call.Function.Name
					}
				}
				assert.Equal(t, "a__run", byID["call_flat"])
				nsFlat := byID["call_ns"]
				require.NotEmpty(t, nsFlat)
				assert.NotEqual(t, "a__run", nsFlat)

				decoded, ok := toolNames.Decode(nsFlat)
				require.True(t, ok)
				assert.Equal(t, ResponsesToolName{Namespace: "a", Name: "run"}, decoded)
				_, ok = toolNames.Decode("a__run")
				assert.False(t, ok)
				if tc.tools != nil {
					assert.Equal(t, []string{nsFlat}, chatToolNames(chatReq.Tools))
				}
			})
		}

		// Standalone ConvertResponsesInputToMessages also reserves flat calls and separates colliding pairs.
		msgs, err := ConvertResponsesInputToMessages([]map[string]any{
			nsMap,
			flatMap,
			{"type": "function_call", "call_id": "c1", "namespace": "a", "name": "b__run", "arguments": "{}"},
			{"type": "function_call", "call_id": "c2", "namespace": "a__b", "name": "run", "arguments": "{}"},
			{"type": "function_call", "call_id": "c3", "namespace": "a", "name": "b__run", "arguments": "{}"},
		})
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		require.Len(t, msgs[0].ToolCalls, 5)
		assert.NotEqual(t, "a__run", msgs[0].ToolCalls[0].Function.Name)
		assert.Equal(t, "a__run", msgs[0].ToolCalls[1].Function.Name)
		assert.Equal(t, "a__b__run", msgs[0].ToolCalls[2].Function.Name)
		assert.NotEqual(t, msgs[0].ToolCalls[2].Function.Name, msgs[0].ToolCalls[3].Function.Name)
		assert.Equal(t, msgs[0].ToolCalls[2].Function.Name, msgs[0].ToolCalls[4].Function.Name)
	})
}

func TestNamespaceResponseRoundTrip(t *testing.T) {
	t.Run("restores namespaced call and leaves genuine flat function untouched", func(t *testing.T) {
		chatResp := &core.ChatResponse{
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
		}
		provider := &capturingChatProvider{chatResp: chatResp}

		resp, err := ResponsesViaChat(context.Background(), provider, &core.ResponsesRequest{
			Model: "test-model",
			Input: "Hello",
			Tools: codexNamespaceTools(),
		}, "minimax")
		require.NoError(t, err)
		require.NotNil(t, provider.capturedReq)
		require.Len(t, resp.Output, 1)
		assert.Equal(t, "spawn_agent", resp.Output[0].Name)
		assert.Equal(t, "multi_agent_v1", resp.Output[0].Namespace)

		encoded, err := json.Marshal(resp.Output[0])
		require.NoError(t, err)
		assert.JSONEq(t, `{"id":"fc_call_1","type":"function_call","status":"completed","call_id":"call_1","name":"spawn_agent","namespace":"multi_agent_v1","arguments":"{\"task_name\":\"t\"}"}`, string(encoded))

		flatResp, err := ResponsesViaChat(context.Background(), provider, &core.ResponsesRequest{
			Model: "test-model",
			Input: "Hello",
			Tools: []map[string]any{{"type": "function", "name": "multi_agent_v1__spawn_agent", "parameters": map[string]any{"type": "object"}}},
		}, "minimax")
		require.NoError(t, err)
		require.Len(t, flatResp.Output, 1)
		assert.Equal(t, "multi_agent_v1__spawn_agent", flatResp.Output[0].Name)
		assert.Empty(t, flatResp.Output[0].Namespace)
	})

	t.Run("restores namespaced call across streaming events and terminal output", func(t *testing.T) {
		const stream = "data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Spawning.\"},\"finish_reason\":null}]}\n\n" +
			"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"multi_agent_v1__spawn_agent\",\"arguments\":\"{\\\"task_name\\\":\"}}]},\"finish_reason\":null}]}\n\n" +
			"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"t\\\"}\"}}]},\"finish_reason\":null}]}\n\n" +
			"data: {\"id\":\"chatcmpl-1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
			"data: [DONE]\n\n"

		provider := &capturingChatProvider{streamData: stream}
		reader, err := StreamResponsesViaChat(context.Background(), provider, &core.ResponsesRequest{
			Model: "test-model",
			Input: "Hello",
			Tools: codexNamespaceTools(),
		}, "minimax")
		require.NoError(t, err)
		raw, err := io.ReadAll(reader)
		require.NoError(t, err)

		var addedIndex, doneIndex float64
		var finalOutput []any
		for _, event := range parseTestSSEEvents(t, string(raw)) {
			if event.Done {
				continue
			}
			switch event.Name {
			case "response.output_item.added":
				if item, _ := event.Payload["item"].(map[string]any); item["type"] == "function_call" {
					addedIndex, _ = event.Payload["output_index"].(float64)
					assert.Equal(t, "spawn_agent", item["name"])
					assert.Equal(t, "multi_agent_v1", item["namespace"])
				}
			case "response.output_item.done":
				if item, _ := event.Payload["item"].(map[string]any); item["type"] == "function_call" {
					doneIndex, _ = event.Payload["output_index"].(float64)
					assert.Equal(t, "spawn_agent", item["name"])
					assert.Equal(t, "multi_agent_v1", item["namespace"])
					assert.Equal(t, `{"task_name":"t"}`, item["arguments"])
				}
			case "response.completed":
				response, _ := event.Payload["response"].(map[string]any)
				finalOutput, _ = response["output"].([]any)
			}
		}

		require.Len(t, finalOutput, 2)
		assert.Equal(t, float64(1), addedIndex)
		assert.Equal(t, float64(1), doneIndex)
		toolCall, _ := finalOutput[1].(map[string]any)
		assert.Equal(t, "spawn_agent", toolCall["name"])
		assert.Equal(t, "multi_agent_v1", toolCall["namespace"])
		assert.Equal(t, "call_1", toolCall["call_id"])
	})
}
