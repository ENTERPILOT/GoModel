package providers

import (
	"net/http"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestSanitizeResponsesReasoningInput_ElementAndMapVariants(t *testing.T) {
	tests := []struct {
		name           string
		raw            string
		stripEncrypted bool
		wantKeep       bool
		wantNotContain []string
		wantContain    []string
	}{
		{
			name:     "drops foreign reasoning_text echo without summary or encrypted_content",
			raw:      `{"id":"rs_1","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"nim thought"}]}`,
			wantKeep: false,
		},
		{
			name:           "keeps encrypted_content and strips content and extra_content on normal dispatch",
			raw:            `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"gAAA","content":[{"type":"reasoning_text","text":"raw"}],"extra_content":{"google":{"thought_signature":"sig"}}}`,
			wantKeep:       true,
			wantContain:    []string{`"encrypted_content":"gAAA"`},
			wantNotContain: []string{`"content"`, `"extra_content"`},
		},
		{
			name:           "drops encrypted-only item when stripEncrypted is true",
			raw:            `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"gAAA"}`,
			stripEncrypted: true,
			wantKeep:       false,
		},
		{
			name:           "keeps summary-backed item when stripEncrypted removes encrypted_content",
			raw:            `{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"gAAA","content":[{"type":"reasoning_text","text":"raw"}]}`,
			stripEncrypted: true,
			wantKeep:       true,
			wantContain:    []string{`"summary_text"`},
			wantNotContain: []string{`"encrypted_content"`, `"content"`},
		},
		{
			name:     "drops whitespace-only summary array without encrypted_content",
			raw:      `{"id":"rs_1","type":"reasoning","summary":[   ]}`,
			wantKeep: false,
		},
		{
			name:     "drops empty encrypted_content string without summary",
			raw:      `{"id":"rs_1","type":"reasoning","encrypted_content":""}`,
			wantKeep: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			el := core.ResponsesInputElement{Type: "reasoning", Raw: json.RawMessage(tc.raw)}
			out, _, err := SanitizeResponsesReasoningInput([]core.ResponsesInputElement{el}, tc.stripEncrypted, "openai")
			require.NoError(t, err)
			items := out.([]core.ResponsesInputElement)
			if !tc.wantKeep {
				assert.Empty(t, items)
				return
			}
			require.Len(t, items, 1)
			encoded, err := json.Marshal(items[0])
			require.NoError(t, err)
			for _, sub := range tc.wantContain {
				assert.Contains(t, string(encoded), sub)
			}
			for _, sub := range tc.wantNotContain {
				assert.NotContains(t, string(encoded), sub)
			}
		})
	}
}

func TestSanitizeResponsesReasoningInput_GenericSlicesAndMalformedRaw(t *testing.T) {
	reasoning := map[string]any{
		"type":              "reasoning",
		"id":                "rs_1",
		"summary":           []map[string]any{{"type": "summary_text", "text": "plan"}},
		"encrypted_content": "gAAA",
		"content":           []any{map[string]any{"type": "reasoning_text", "text": "raw"}},
	}
	unusable := map[string]any{
		"type":    "reasoning",
		"id":      "rs_2",
		"summary": []any{},
		"content": []any{map[string]any{"type": "reasoning_text", "text": "raw"}},
	}
	message := map[string]any{"type": "message", "role": "user", "content": "hi"}

	adaptedAny, changed, err := SanitizeResponsesReasoningInput([]any{unusable, reasoning, message}, true, "openai")
	require.NoError(t, err)
	assert.True(t, changed)
	anyItems := adaptedAny.([]any)
	require.Len(t, anyItems, 2)
	keptMap := anyItems[0].(map[string]any)
	assert.NotContains(t, keptMap, "content")
	assert.NotContains(t, keptMap, "encrypted_content")
	assert.Contains(t, reasoning, "encrypted_content", "caller map must not be mutated")

	adaptedMaps, changed, err := SanitizeResponsesReasoningInput([]map[string]any{reasoning}, false, "openai")
	require.NoError(t, err)
	assert.True(t, changed)
	mapItems := adaptedMaps.([]map[string]any)
	require.Len(t, mapItems, 1)
	assert.Equal(t, "gAAA", mapItems[0]["encrypted_content"])
	assert.NotContains(t, mapItems[0], "content")

	_, _, err = SanitizeResponsesReasoningInput([]core.ResponsesInputElement{{
		Type: "reasoning",
		Raw:  json.RawMessage(`{"type":"reasoning","summary":`),
	}}, false, "openai")
	require.Error(t, err)
}

func TestSanitizeResponsesReasoningInput_ZeroAllocOnCleanNativeHistory(t *testing.T) {
	var history any = []core.ResponsesInputElement{
		{Type: "message", Role: "user", Content: "first"},
		{Type: "reasoning", Raw: json.RawMessage(`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"gAAAAABm1234567890"}`)},
		{Type: "message", Role: "assistant", Content: "reply"},
		{Type: "message", Role: "user", Content: "second"},
	}
	allocs := testing.AllocsPerRun(100, func() {
		out, changed, err := SanitizeResponsesReasoningInput(history, false, "openai")
		if err != nil || changed || out == nil {
			panic("unexpected adaptation on clean history")
		}
	})
	assert.Zero(t, allocs)
}

func TestIsInvalidEncryptedContentError_AndInputDetection(t *testing.T) {
	assert.True(t, IsInvalidEncryptedContentError(
		core.NewInvalidRequestError("The encrypted content could not be verified.", nil).WithCode("invalid_encrypted_content"),
	))
	assert.True(t, IsInvalidEncryptedContentError(
		core.ParseProviderError("openai", http.StatusBadRequest, []byte(`{"error":{"message":"Encrypted content organization_id did not match the target organization."}}`), nil),
	))
	assert.False(t, IsInvalidEncryptedContentError(
		core.NewInvalidRequestError("Invalid parameter: temperature", nil),
	))
	assert.False(t, IsInvalidEncryptedContentError(
		core.NewProviderError("openai", http.StatusBadGateway, "invalid_encrypted_content", nil),
	))

	withEnc := []core.ResponsesInputElement{
		{Type: "reasoning", Raw: json.RawMessage(`{"type":"reasoning","encrypted_content":"gAAA"}`)},
	}
	withoutEnc := []core.ResponsesInputElement{
		{Type: "reasoning", Raw: json.RawMessage(`{"type":"reasoning","summary":[{"type":"summary_text","text":"s"}]}`)},
	}
	assert.True(t, InputHasEncryptedReasoning(withEnc))
	assert.False(t, InputHasEncryptedReasoning(withoutEnc))
	assert.True(t, InputHasEncryptedReasoning([]any{map[string]any{"type": "reasoning", "encrypted_content": "gAAA"}}))
	assert.False(t, InputHasEncryptedReasoning([]map[string]any{{"type": "reasoning", "encrypted_content": ""}}))
}
