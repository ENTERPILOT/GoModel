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

	// args is an object on the Gemini wire: anything else becomes {} instead
	// of being wrapped in a field the tool never declared.
	for _, part := range parts[2:] {
		require.NotNil(t, part.FunctionCall)
		assert.NotNil(t, part.FunctionCall.Args)
		assert.Empty(t, part.FunctionCall.Args)
	}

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
	// Gemini reports thoughts apart from candidates:
	// total = prompt + candidates + thoughts.
	require.Equal(t, 30, u.CandidatesTokenCount)
	require.Equal(t, 15, u.ThoughtsTokenCount)
	require.Equal(t, 80, u.CachedContentTokenCount)
	require.Equal(t, 165, u.TotalTokenCount)
	require.Equal(t, u.TotalTokenCount, u.PromptTokenCount+u.CandidatesTokenCount+u.ThoughtsTokenCount)
}

func TestFromChatResponseTextThoughtSignature(t *testing.T) {
	sigFields, err := (core.UnknownJSONFields{}).WithExtraContent(
		core.ExtraContentVendorGoogle,
		json.RawMessage(`{"thought_signature":"sig-text"}`),
	)
	require.NoError(t, err)

	resp := FromChatResponse(&core.ChatResponse{Choices: []core.Choice{{
		FinishReason: "stop",
		Message:      core.ResponseMessage{Role: "assistant", Content: "ok", ExtraFields: sigFields},
	}}})
	parts := resp.Candidates[0].Content.Parts
	require.Len(t, parts, 1)
	assert.Equal(t, "ok", parts[0].Text)
	assert.Equal(t, "sig-text", parts[0].ThoughtSignature)
}

func TestModelInfoSupportedGenerationMethods(t *testing.T) {
	generation := []string{"generateContent", "streamGenerateContent", "countTokens"}
	tests := []struct {
		name     string
		metadata *core.ModelMetadata
		want     []string
	}{
		{name: "no metadata", metadata: nil, want: generation},
		{name: "no modes", metadata: &core.ModelMetadata{}, want: generation},
		{name: "chat", metadata: &core.ModelMetadata{Modes: []string{"chat"}}, want: generation},
		{name: "responses", metadata: &core.ModelMetadata{Modes: []string{"responses"}}, want: generation},
		{name: "embedding only", metadata: &core.ModelMetadata{Modes: []string{"embedding"}}, want: []string{}},
		{name: "completion only", metadata: &core.ModelMetadata{Modes: []string{"completion"}}, want: []string{}},
		{name: "utility without modes", metadata: &core.ModelMetadata{Categories: []core.ModelCategory{core.CategoryUtility}}, want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := ModelInfoFromCore(core.Model{ID: "m", Metadata: tt.metadata})
			assert.Equal(t, tt.want, info.SupportedGenerationMethods)
		})
	}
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
		{"generic", errors.New("dial tcp 10.0.0.7:443: boom"), http.StatusInternalServerError, "INTERNAL"},
		{"request timeout", core.NewInvalidRequestErrorWithStatus(http.StatusRequestTimeout, "slow body", nil), http.StatusRequestTimeout, "DEADLINE_EXCEEDED"},
		{"conflict", core.NewInvalidRequestErrorWithStatus(http.StatusConflict, "busy", nil), http.StatusConflict, "ABORTED"},
		{"too large", core.NewInvalidRequestErrorWithStatus(http.StatusRequestEntityTooLarge, "big", nil), http.StatusRequestEntityTooLarge, "INVALID_ARGUMENT"},
		{"client closed", core.NewInvalidRequestErrorWithStatus(499, "request canceled", nil), 499, "CANCELLED"},
		{"not implemented", core.NewProviderError("p", http.StatusNotImplemented, "nope", nil), http.StatusNotImplemented, "UNIMPLEMENTED"},
		{"forbidden authentication error", &core.GatewayError{Type: core.ErrorTypeAuthentication, Message: "forbidden", StatusCode: http.StatusForbidden}, http.StatusForbidden, "PERMISSION_DENIED"},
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

	// The text of an error that is not a gateway error may name internals
	// and never reaches the client.
	_, generic := ErrorFromGateway(errors.New("dial tcp 10.0.0.7:443: boom"))
	assert.Equal(t, "an unexpected error occurred", generic.Error.Message)
	_, blank := ErrorFromGateway(core.NewInvalidRequestError("", nil))
	assert.Equal(t, http.StatusText(http.StatusBadRequest), blank.Error.Message)
}
