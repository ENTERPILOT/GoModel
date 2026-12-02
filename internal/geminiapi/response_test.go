package geminiapi

import (
	"errors"
	"net/http"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestFromChatResponseTextAndFinishReasons(t *testing.T) {
	empty := FromChatResponse(nil)
	require.Empty(t, empty.Candidates)

	reasons := []struct {
		in   string
		want string
	}{
		{"stop", "STOP"},
		{"length", "MAX_TOKENS"},
		{"tool_calls", "STOP"},
		{"function_call", "STOP"},
		{"content_filter", "SAFETY"},
		{"", "STOP"},
		{"unknown_reason", "STOP"},
	}

	for _, tc := range reasons {
		t.Run("finish_"+tc.in, func(t *testing.T) {
			resp := FromChatResponse(&core.ChatResponse{
				ID:    "chatcmpl-1",
				Model: "deepseek-v4.1-flash-1017",
				Choices: []core.Choice{{
					Index:        0,
					FinishReason: tc.in,
					Message: core.ResponseMessage{
						Role:    "assistant",
						Content: "hello",
					},
				}},
			})
			require.Len(t, resp.Candidates, 1)
			c := resp.Candidates[0]
			assert.Equal(t, tc.want, c.FinishReason)
			assert.Equal(t, "model", c.Content.Role)
			require.Len(t, c.Content.Parts, 1)
			assert.Equal(t, "hello", c.Content.Parts[0].Text)
			assert.Equal(t, "deepseek-v4.1-flash-1017", resp.ModelVersion)
			assert.Equal(t, "chatcmpl-1", resp.ResponseID)
		})
	}
}

func TestFromChatResponseReasoning(t *testing.T) {
	t.Run("reasoning_content", func(t *testing.T) {
		resp := FromChatResponse(&core.ChatResponse{
			ID:    "resp-r1",
			Model: "deepseek-r1",
			Choices: []core.Choice{{
				FinishReason: "stop",
				Message: core.ResponseMessage{
					Role:    "assistant",
					Content: "Final answer.",
					ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
						"reasoning_content": json.RawMessage(`"Step by step"`),
						"reasoning":         json.RawMessage(`"Ignored fallback"`),
					}),
				},
			}},
		})
		parts := resp.Candidates[0].Content.Parts
		require.Len(t, parts, 2)
		assert.True(t, parts[0].Thought)
		assert.Equal(t, "Step by step", parts[0].Text)
		assert.False(t, parts[1].Thought)
		assert.Equal(t, "Final answer.", parts[1].Text)
	})

	t.Run("bare reasoning fallback", func(t *testing.T) {
		resp := FromChatResponse(&core.ChatResponse{
			Choices: []core.Choice{{
				FinishReason: "stop",
				Message: core.ResponseMessage{
					Role:    "assistant",
					Content: "Done",
					ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
						"reasoning": json.RawMessage(`"Fallback thought"`),
					}),
				},
			}},
		})
		parts := resp.Candidates[0].Content.Parts
		require.Len(t, parts, 2)
		require.True(t, parts[0].Thought)
		require.Equal(t, "Fallback thought", parts[0].Text)
	})
}

func TestFromChatResponseToolCalls(t *testing.T) {
	sigFields, err := (core.UnknownJSONFields{}).WithExtraContent(
		core.ExtraContentVendorGoogle,
		json.RawMessage(`{"thought_signature":"sig-123"}`),
	)
	require.NoError(t, err)

	resp := FromChatResponse(&core.ChatResponse{
		ID:    "resp-tc",
		Model: "m",
		Choices: []core.Choice{{
			FinishReason: "tool_calls",
			Message: core.ResponseMessage{
				Role: "assistant",
				ToolCalls: []core.ToolCall{
					{
						ID:          "call_1",
						Type:        "function",
						Function:    core.FunctionCall{Name: "weather", Arguments: `{"city":"Hanoi"}`},
						ExtraFields: sigFields,
					},
					{
						ID:       "call_2",
						Type:     "function",
						Function: core.FunctionCall{Name: "ping", Arguments: ""},
					},
					{
						ID:       "call_3",
						Type:     "function",
						Function: core.FunctionCall{Name: "broken", Arguments: `{not-json`},
					},
					{
						ID:       "call_4",
						Type:     "function",
						Function: core.FunctionCall{Name: "arr", Arguments: `[1,2]`},
					},
				},
			},
		}},
	})

	parts := resp.Candidates[0].Content.Parts
	require.Len(t, parts, 4)

	require.NotNil(t, parts[0].FunctionCall)
	assert.Equal(t, "call_1", parts[0].FunctionCall.ID)
	assert.Equal(t, "Hanoi", parts[0].FunctionCall.Args["city"])
	assert.Equal(t, "sig-123", parts[0].ThoughtSignature)

	require.NotNil(t, parts[1].FunctionCall)
	assert.NotNil(t, parts[1].FunctionCall.Args)
	assert.Empty(t, parts[1].FunctionCall.Args)

	require.NotNil(t, parts[2].FunctionCall)
	assert.Equal(t, "{not-json", parts[2].FunctionCall.Args["_raw"])

	require.NotNil(t, parts[3].FunctionCall)
	assert.NotNil(t, parts[3].FunctionCall.Args["value"])

	// Ensure empty Args marshals explicitly as "args":{} in JSON.
	rawJSON, err := json.Marshal(resp)
	require.NoError(t, err)
	assert.Contains(t, string(rawJSON), `"name":"ping","args":{}`)
}

func TestFromChatResponseUsageMetadata(t *testing.T) {
	resp := FromChatResponse(&core.ChatResponse{
		ID:    "resp-u",
		Model: "m",
		Choices: []core.Choice{{
			FinishReason: "stop",
			Message:      core.ResponseMessage{Role: "assistant", Content: "ok"},
		}},
		Usage: core.Usage{
			PromptTokens:     120,
			CompletionTokens: 45,
			TotalTokens:      165,
			PromptTokensDetails: &core.PromptTokensDetails{
				CachedTokens: 80,
			},
			CompletionTokensDetails: &core.CompletionTokensDetails{
				ReasoningTokens: 15,
			},
		},
	})

	u := resp.UsageMetadata
	require.NotNil(t, u)
	require.Equal(t, 120, u.PromptTokenCount)
	require.Equal(t, 45, u.CandidatesTokenCount)
	require.Equal(t, 15, u.ThoughtsTokenCount)
	require.Equal(t, 80, u.CachedContentTokenCount)
	require.Equal(t, 165, u.TotalTokenCount)
}

func TestFromModels(t *testing.T) {
	ctxWin := 128000
	maxOut := 8192
	list := FromModels([]core.Model{
		{
			ID: "deepseek-v4.1-flash-1017",
			Metadata: &core.ModelMetadata{
				DisplayName:     "DeepSeek V4.1 Flash",
				Description:     "Fast model",
				ContextWindow:   &ctxWin,
				MaxOutputTokens: &maxOut,
			},
		},
		{ID: "plain-model"},
	})
	require.Len(t, list.Models, 2)
	assert.Equal(t, "models/deepseek-v4.1-flash-1017", list.Models[0].Name)
	assert.Equal(t, "DeepSeek V4.1 Flash", list.Models[0].DisplayName)
	assert.Equal(t, 128000, list.Models[0].InputTokenLimit)
	assert.Equal(t, 8192, list.Models[0].OutputTokenLimit)
	assert.Equal(t, "models/plain-model", list.Models[1].Name)
	assert.Equal(t, "plain-model", list.Models[1].DisplayName)
}

func TestErrorFromGateway(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantCode   int
		wantStatus string
	}{
		{"nil", nil, http.StatusInternalServerError, "INTERNAL"},
		{"generic", errors.New("boom"), http.StatusInternalServerError, "INTERNAL"},
		{"bad request", core.NewInvalidRequestError("bad arg", nil), http.StatusBadRequest, "INVALID_ARGUMENT"},
		{"unauthorized", core.NewAuthenticationError("", "no key"), http.StatusUnauthorized, "UNAUTHENTICATED"},
		{"forbidden", core.NewPermissionError("denied"), http.StatusForbidden, "PERMISSION_DENIED"},
		{"not found", core.NewModelNotFoundError("x"), http.StatusNotFound, "NOT_FOUND"},
		{"rate limit", core.NewRateLimitError("p", "slow"), http.StatusTooManyRequests, "RESOURCE_EXHAUSTED"},
		{"bad gateway", core.NewProviderError("p", http.StatusBadGateway, "down", nil), http.StatusBadGateway, "UNAVAILABLE"},
		{"unavailable", core.NewProviderError("p", http.StatusServiceUnavailable, "busy", nil), http.StatusServiceUnavailable, "UNAVAILABLE"},
		{"timeout", core.NewProviderError("p", http.StatusGatewayTimeout, "slow", nil), http.StatusGatewayTimeout, "DEADLINE_EXCEEDED"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, env := ErrorFromGateway(tc.err)
			assert.Equal(t, tc.wantCode, code)
			assert.Equal(t, tc.wantCode, env.Error.Code)
			assert.Equal(t, tc.wantStatus, env.Error.Status)
		})
	}

	sse := string(FormatSSEError(core.NewInvalidRequestError("alt=sse required", nil)))
	require.True(t, len(sse) > 0)
	require.Contains(t, sse, `"INVALID_ARGUMENT"`)
	require.NotContains(t, sse, "[DONE]")
	require.Equal(t, "data: ", sse[:6])
	require.Equal(t, "\n\n", sse[len(sse)-2:])
}
