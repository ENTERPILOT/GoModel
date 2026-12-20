package providers

import (
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestConvertResponsesRequestToChat_ToolOutputContentParts(t *testing.T) {
	const image = "data:image/png;base64,iVBORw0KGgo="
	const pdf = "data:application/pdf;base64,JVBERi0="

	tests := []struct {
		name   string
		output string
		want   any
	}{
		{
			name:   "text and image",
			output: `[{"type":"input_text","text":"screenshot"},{"type":"input_image","image_url":"` + image + `"}]`,
			want: []core.ContentPart{
				{Type: "text", Text: "screenshot"},
				{Type: "image_url", ImageURL: &core.ImageURLContent{URL: image}},
			},
		},
		{
			name:   "file",
			output: `[{"type":"input_file","file_data":"` + pdf + `","filename":"a.pdf"}]`,
			want:   []core.ContentPart{{Type: "file", File: &core.FileContent{FileData: pdf, Filename: "a.pdf"}}},
		},
		{
			name:   "image detail",
			output: `[{"type":"input_image","image_url":"` + image + `","detail":"low"}]`,
			want:   []core.ContentPart{{Type: "image_url", ImageURL: &core.ImageURLContent{URL: image, Detail: "low"}}},
		},
		{name: "text only", output: `[{"type":"input_text","text":"sunny"}]`, want: "sunny"},
		{name: "plain string", output: `"sunny"`, want: "sunny"},
		{name: "string holding parts", output: `"[{\"type\":\"input_text\",\"text\":\"a\"}]"`, want: `[{"type":"input_text","text":"a"}]`},
		{name: "empty array", output: `[]`, want: `[]`},
		{name: "arbitrary array", output: `[1,2]`, want: `[1,2]`},
		{name: "other typed objects", output: `[{"type":"text","text":"sunny"}]`, want: `[{"type":"text","text":"sunny"}]`},
		{name: "image by file id", output: `[{"type":"input_image","file_id":"file-1"}]`, want: `[{"type":"input_image","file_id":"file-1"}]`},
		{name: "object", output: `{"temp":18}`, want: `{"temp":18}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req core.ResponsesRequest
			require.NoError(t, json.Unmarshal([]byte(
				`{"model":"m","input":[{"type":"function_call_output","call_id":"call_1","output":`+tt.output+`}]}`), &req))

			chat, err := ConvertResponsesRequestToChat(&req)
			require.NoError(t, err)
			require.Len(t, chat.Messages, 1)
			assert.Equal(t, "tool", chat.Messages[0].Role)
			assert.Equal(t, "call_1", chat.Messages[0].ToolCallID)
			assert.Equal(t, tt.want, chat.Messages[0].Content)
		})
	}
}

func TestConvertResponsesInputToMessages_MapToolOutputContentParts(t *testing.T) {
	messages, err := ConvertResponsesInputToMessages([]any{map[string]any{
		"type":    "function_call_output",
		"call_id": "call_1",
		"output":  []any{map[string]any{"type": "input_image", "image_url": "https://example.com/a.png"}},
	}})
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, []core.ContentPart{
		{Type: "image_url", ImageURL: &core.ImageURLContent{URL: "https://example.com/a.png"}},
	}, messages[0].Content)
}

func TestConvertResponsesInputToMessages_TypedMapSliceToolOutput(t *testing.T) {
	messages, err := ConvertResponsesInputToMessages([]any{map[string]any{
		"type":    "function_call_output",
		"call_id": "call_1",
		"output":  []map[string]any{{"type": "input_image", "image_url": "https://example.com/a.png"}},
	}})
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, []core.ContentPart{
		{Type: "image_url", ImageURL: &core.ImageURLContent{URL: "https://example.com/a.png"}},
	}, messages[0].Content)
}

// A chained request replays input items from their saved JSON.
func TestConvertResponsesRequestToChat_ReplayedToolOutputContentParts(t *testing.T) {
	const image = "data:image/png;base64,iVBORw0KGgo="

	var item core.ResponsesInputElement
	require.NoError(t, json.Unmarshal([]byte(
		`{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_image","image_url":"`+image+`"}]}`), &item))

	saved, err := json.Marshal(item)
	require.NoError(t, err)
	var replayed map[string]any
	require.NoError(t, json.Unmarshal(saved, &replayed))

	messages, err := ConvertResponsesInputToMessages([]any{replayed})
	require.NoError(t, err)
	require.Len(t, messages, 1)
	assert.Equal(t, []core.ContentPart{
		{Type: "image_url", ImageURL: &core.ImageURLContent{URL: image}},
	}, messages[0].Content)
}
