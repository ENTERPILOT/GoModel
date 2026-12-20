package gemini

import (
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestConvertChatRequestToGemini_ToolResultImages(t *testing.T) {
	image := func(data string) core.ContentPart {
		return core.ContentPart{Type: "image_url", ImageURL: &core.ImageURLContent{URL: "data:image/png;base64," + data}}
	}
	call := func(id string) core.ToolCall {
		return core.ToolCall{ID: id, Type: "function", Function: core.FunctionCall{Name: "screenshot", Arguments: "{}"}}
	}

	out, err := convertChatRequestToGemini(&core.ChatRequest{
		Model: "gemini-2.5-flash",
		Messages: []core.Message{
			{Role: "user", Content: "take two screenshots"},
			{Role: "assistant", ToolCalls: []core.ToolCall{call("call_1"), call("call_2")}},
			{Role: "tool", ToolCallID: "call_1", Content: []core.ContentPart{{Type: "text", Text: "first"}, image("AAAA")}},
			{Role: "tool", ToolCallID: "call_2", Content: []core.ContentPart{image("BBBB")}},
		},
	})
	if err != nil {
		t.Fatalf("convertChatRequestToGemini() error = %v", err)
	}
	if len(out.Contents) != 3 {
		t.Fatalf("contents = %d, want 3 (parallel tool results share one turn)", len(out.Contents))
	}

	parts := out.Contents[2].Parts
	if len(parts) != 4 {
		t.Fatalf("tool turn parts = %d, want 4", len(parts))
	}
	for i, want := range []struct{ id, data string }{{"call_1", "AAAA"}, {"call_2", "BBBB"}} {
		response, blob := parts[2*i].FunctionResponse, parts[2*i+1].inlineData()
		if response == nil || response.ID != want.id {
			t.Fatalf("part %d = %+v, want function response %s", 2*i, parts[2*i], want.id)
		}
		if blob == nil || blob.MimeType != "image/png" || blob.Data != want.data {
			t.Fatalf("part %d inline data = %+v, want image/png %s", 2*i+1, blob, want.data)
		}
	}
}
