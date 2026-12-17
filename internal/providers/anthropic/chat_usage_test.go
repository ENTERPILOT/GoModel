package anthropic

import (
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConvertFromAnthropicResponse_NormalizesUsageDetails(t *testing.T) {
	resp := convertFromAnthropicResponse(&anthropicResponse{
		ID:         "msg_1",
		Model:      "claude-sonnet-4-5",
		StopReason: "end_turn",
		Content:    []anthropicContent{{Type: "text", Text: "ok"}},
		Usage: anthropicUsage{
			InputTokens:              100,
			OutputTokens:             20,
			CacheReadInputTokens:     40,
			CacheCreationInputTokens: 10,
			OutputTokensDetails:      anthropicOutputTokensDetails{ThinkingTokens: 12},
		},
	})

	assert.Equal(t, 100, resp.Usage.PromptTokens)
	assert.Equal(t, 20, resp.Usage.CompletionTokens)
	assert.Equal(t, 120, resp.Usage.TotalTokens)
	require.NotNil(t, resp.Usage.PromptTokensDetails)
	assert.Equal(t, 40, resp.Usage.PromptTokensDetails.CachedTokens)
	require.NotNil(t, resp.Usage.CompletionTokensDetails)
	assert.Equal(t, 12, resp.Usage.CompletionTokensDetails.ReasoningTokens)
	assert.Equal(t, 10, resp.Usage.RawUsage["cache_creation_input_tokens"])
	assert.Equal(t, 40, resp.Usage.RawUsage["cache_read_input_tokens"])
	assert.Equal(t, 12, resp.Usage.RawUsage["completion_reasoning_tokens"])

	encoded, err := json.Marshal(resp.Usage)
	require.NoError(t, err)

	var wire map[string]any
	require.NoError(t, json.Unmarshal(encoded, &wire))

	promptDetails, ok := wire["prompt_tokens_details"].(map[string]any)
	require.True(t, ok, "expected prompt_tokens_details in marshaled usage")
	assert.Equal(t, float64(40), promptDetails["cached_tokens"])

	completionDetails, ok := wire["completion_tokens_details"].(map[string]any)
	require.True(t, ok, "expected completion_tokens_details in marshaled usage")
	assert.Equal(t, float64(12), completionDetails["reasoning_tokens"])
}

func TestConvertFromAnthropicResponse_OmitsZeroUsageDetails(t *testing.T) {
	resp := convertFromAnthropicResponse(&anthropicResponse{
		ID:         "msg_2",
		Model:      "claude-sonnet-4-5",
		StopReason: "end_turn",
		Content:    []anthropicContent{{Type: "text", Text: "ok"}},
		Usage: anthropicUsage{
			InputTokens:  10,
			OutputTokens: 5,
		},
	})

	assert.Nil(t, resp.Usage.PromptTokensDetails)
	assert.Nil(t, resp.Usage.CompletionTokensDetails)
	assert.Nil(t, resp.Usage.RawUsage)
}
