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
			name:   "flat image detail moves to image_url",
			output: `[{"type":"input_image","image_url":"` + image + `","detail":"low"}]`,
			want:   []core.ContentPart{{Type: "image_url", ImageURL: &core.ImageURLContent{URL: image, Detail: "low"}}},
		},
		{
			name:   "nested image detail wins without leaking flat detail to outer extras",
			output: `[{"type":"input_image","image_url":{"url":"` + image + `","detail":"high"},"detail":"low"}]`,
			want:   []core.ContentPart{{Type: "image_url", ImageURL: &core.ImageURLContent{URL: image, Detail: "high"}}},
		},
		{
			name:   "empty input_text beside image retains image",
			output: `[{"type":"input_text","text":""},{"type":"input_image","image_url":"` + image + `"}]`,
			want:   []core.ContentPart{{Type: "image_url", ImageURL: &core.ImageURLContent{URL: image}}},
		},
		{name: "empty input_text alone collapses to empty string", output: `[{"type":"input_text","text":""}]`, want: ""},
		{name: "text only collapses to string", output: `[{"type":"input_text","text":"sunny"}]`, want: "sunny"},
		{name: "plain string", output: `"sunny"`, want: "sunny"},
		{name: "string holding parts stays literal string", output: `"[{\"type\":\"input_text\",\"text\":\"a\"}]"`, want: `[{"type":"input_text","text":"a"}]`},
		{name: "empty array", output: `[]`, want: `[]`},
		{name: "arbitrary array", output: `[1,2]`, want: `[1,2]`},
		{name: "other typed objects", output: `[{"type":"text","text":"sunny"}]`, want: `[{"type":"text","text":"sunny"}]`},
		{name: "image by file id falls back to serialized JSON", output: `[{"type":"input_image","file_id":"file-1"}]`, want: `[{"file_id":"file-1","type":"input_image"}]`},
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

func TestConvertResponsesInputToMessages_ContainerShapesAndReplay(t *testing.T) {
	const image = "https://example.com/a.png"
	want := []core.ContentPart{{Type: "image_url", ImageURL: &core.ImageURLContent{URL: image}}}

	t.Run("map with interface slice", func(t *testing.T) {
		messages, err := ConvertResponsesInputToMessages([]any{map[string]any{
			"type":    "function_call_output",
			"call_id": "call_1",
			"output":  []any{map[string]any{"type": "input_image", "image_url": image}},
		}})
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, want, messages[0].Content)
	})

	t.Run("map with typed map slice", func(t *testing.T) {
		messages, err := ConvertResponsesInputToMessages([]any{map[string]any{
			"type":    "function_call_output",
			"call_id": "call_1",
			"output":  []map[string]any{{"type": "input_image", "image_url": image}},
		}})
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, want, messages[0].Content)
	})

	t.Run("typed element with ContentPart slice", func(t *testing.T) {
		messages, err := ConvertResponsesInputToMessages([]core.ResponsesInputElement{{
			Type:   "function_call_output",
			CallID: "call_1",
			Output: []core.ContentPart{{Type: "input_image", ImageURL: &core.ImageURLContent{URL: image}}},
		}})
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, want, messages[0].Content)
	})

	t.Run("typed slice with empty input_text beside image retains image", func(t *testing.T) {
		messages, err := ConvertResponsesInputToMessages([]core.ResponsesInputElement{{
			Type:   "function_call_output",
			CallID: "call_1",
			Output: []core.ContentPart{
				{Type: "input_text", Text: ""},
				{Type: "input_image", ImageURL: &core.ImageURLContent{URL: image}},
			},
		}})
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, want, messages[0].Content)
	})

	t.Run("map slice with empty input_text beside image retains image", func(t *testing.T) {
		messages, err := ConvertResponsesInputToMessages([]any{map[string]any{
			"type":    "function_call_output",
			"call_id": "call_1",
			"output": []map[string]any{
				{"type": "input_text", "text": ""},
				{"type": "input_image", "image_url": image},
			},
		}})
		require.NoError(t, err)
		require.Len(t, messages, 1)
		assert.Equal(t, want, messages[0].Content)
	})

	t.Run("replayed from saved JSON", func(t *testing.T) {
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
		assert.Equal(t, want, messages[0].Content)
	})
}

func TestCloneResponsesContentPart_ClonesFilePayload(t *testing.T) {
	orig := core.ContentPart{
		Type: "file",
		File: &core.FileContent{
			Filename:    "a.pdf",
			FileURL:     "https://example.com/a.pdf",
			ExtraFields: core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{"x_k": json.RawMessage(`"v"`)}),
		},
	}
	cloned := cloneResponsesContentPart(orig)
	require.NotNil(t, cloned.File)
	assert.NotSame(t, orig.File, cloned.File)
	cloned.File.Filename = "b.pdf"
	assert.Equal(t, "a.pdf", orig.File.Filename)
}

func BenchmarkConvertResponsesInputToMessages_ToolOutputParts(b *testing.B) {
	var req core.ResponsesRequest
	payload := []byte(`{
		"model":"gpt-5-mini",
		"input":[
			{"type":"message","role":"user","content":"inspect screenshot"},
			{"type":"function_call","call_id":"call_1","name":"take_screenshot","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":[
				{"type":"input_text","text":"Captured viewport."},
				{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB","detail":"high"}
			]}
		]
	}`)
	if err := json.Unmarshal(payload, &req); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		msgs, err := ConvertResponsesInputToMessages(req.Input)
		if err != nil {
			b.Fatal(err)
		}
		if len(msgs) != 3 {
			b.Fatalf("len(msgs) = %d, want 3", len(msgs))
		}
	}
}
