package providers

import (
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestAdaptResponsesExtraContent_StripsRawBackedAndMixedItems(t *testing.T) {
	var decoded core.ResponsesRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"model": "gpt-5",
		"input": [
			{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"extra_content":{"google":{"thought_signature":"sig_g"},"anthropic":{"thinking_blocks":[]}}},
			{"id":"ig_1","type":"image_generation_call","status":"completed","result":"base64","extra_content":{"google":{"thought_signature":"sig_img"}}},
			{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}","extra_content":{"google":{"thought_signature":"sig_fc"}}},
			{"type":"message","role":"user","content":"continue"}
		]
	}`), &decoded))

	// Provider with no extra_content vendor strips extra_content from both Raw and ExtraFields.
	forOpenAI := adaptResponsesExtraContent(&decoded, "openai")
	require.NotSame(t, &decoded, forOpenAI)
	encodedOpenAI, err := json.Marshal(forOpenAI.Input)
	require.NoError(t, err)
	assert.NotContains(t, string(encodedOpenAI), "extra_content")

	// Gemini keeps only google vendor across both Raw-backed and ExtraFields-backed items.
	forGemini := adaptResponsesExtraContent(&decoded, "gemini")
	require.NotSame(t, &decoded, forGemini)
	encodedGemini, err := json.Marshal(forGemini.Input)
	require.NoError(t, err)
	assert.Contains(t, string(encodedGemini), `"google":{"thought_signature":"sig_g"}`)
	assert.Contains(t, string(encodedGemini), `"google":{"thought_signature":"sig_img"}`)
	assert.Contains(t, string(encodedGemini), `"google":{"thought_signature":"sig_fc"}`)
	assert.NotContains(t, string(encodedGemini), `"anthropic"`)

	// Original request remains untouched.
	origElements := decoded.Input.([]core.ResponsesInputElement)
	assert.Contains(t, string(origElements[0].Raw), `"anthropic"`)

	// Mixed []any slice (e.g. mergeConversationInput combining stored map[string]any
	// history with current-turn core.ResponsesInputElement items).
	mixed := &core.ResponsesRequest{
		Model: "gpt-5",
		Input: []any{
			map[string]any{
				"type":          "message",
				"role":          "assistant",
				"content":       "earlier",
				"extra_content": map[string]any{"google": map[string]any{"thought_signature": "sig_map"}},
			},
			origElements[0],
		},
	}
	adaptedMixed := adaptResponsesExtraContent(mixed, "openai")
	require.NotSame(t, mixed, adaptedMixed)
	encodedMixed, err := json.Marshal(adaptedMixed.Input)
	require.NoError(t, err)
	assert.NotContains(t, string(encodedMixed), "extra_content")
}

func TestAdaptResponsesExtraContent_ZeroAllocWhenClean(t *testing.T) {
	var clean core.ResponsesRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"model": "gpt-5",
		"input": [
			{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"gAAAAABm123456"},
			{"type":"message","role":"user","content":"hello"}
		]
	}`), &clean))

	allocs := testing.AllocsPerRun(100, func() {
		got := adaptResponsesExtraContent(&clean, "openai")
		if got != &clean {
			panic("expected identical pointer")
		}
	})
	assert.Zero(t, allocs)
}

func TestAdaptResponsesExtraContent_StripsLaterDuplicateExtraContentMember(t *testing.T) {
	var decoded core.ResponsesRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"model": "gemini-2.5-pro",
		"input": [
			{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}","extra_content":{"google":{"thought_signature":"sig_1"}},"extra_content":{"anthropic":{"is_error":true}}},
			{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"extra_content":{"google":{"thought_signature":"sig_2"}},"extra_content":{"anthropic":{"thinking_blocks":[]}}}
		]
	}`), &decoded))

	forGemini := adaptResponsesExtraContent(&decoded, "gemini")
	require.NotSame(t, &decoded, forGemini)
	encoded, err := json.Marshal(forGemini.Input)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "anthropic", "later duplicate extra_content must not smuggle foreign vendor state")
}
