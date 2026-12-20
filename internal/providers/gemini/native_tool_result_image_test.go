package gemini

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	require.NoError(t, err)
	require.Len(t, out.Contents, 3, "parallel tool results share one turn")

	parts := out.Contents[2].Parts
	require.Len(t, parts, 4)
	for i, want := range []struct{ id, data string }{{"call_1", "AAAA"}, {"call_2", "BBBB"}} {
		response, blob := parts[2*i].FunctionResponse, parts[2*i+1].inlineData()
		require.NotNil(t, response, "part %d", 2*i)
		assert.Equal(t, want.id, response.ID)
		require.NotNil(t, blob, "part %d", 2*i+1)
		assert.Equal(t, "image/png", blob.MimeType)
		assert.Equal(t, want.data, blob.Data)
	}
}
