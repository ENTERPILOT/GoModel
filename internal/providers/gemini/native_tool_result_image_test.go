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

func TestConvertChatRequestToGemini_ToolResultFiles(t *testing.T) {
	call := core.ToolCall{ID: "call_1", Type: "function", Function: core.FunctionCall{Name: "read_pdf", Arguments: "{}"}}

	t.Run("forwards inline data URL file", func(t *testing.T) {
		out, err := convertChatRequestToGemini(&core.ChatRequest{
			Model: "gemini-2.5-flash",
			Messages: []core.Message{
				{Role: "user", Content: "read the report"},
				{Role: "assistant", ToolCalls: []core.ToolCall{call}},
				{Role: "tool", ToolCallID: "call_1", Content: []core.ContentPart{{
					Type: "file",
					File: &core.FileContent{FileData: "data:application/pdf;base64,JVBERi0=", Filename: "report.pdf"},
				}}},
			},
		})
		require.NoError(t, err)
		require.Len(t, out.Contents, 3)
		require.Len(t, out.Contents[2].Parts, 2)
		require.NotNil(t, out.Contents[2].Parts[0].FunctionResponse)
		blob := out.Contents[2].Parts[1].inlineData()
		require.NotNil(t, blob)
		assert.Equal(t, "application/pdf", blob.MimeType)
		assert.Equal(t, "JVBERi0=", blob.Data)
	})

	t.Run("rejects unsupported file_id reference instead of dropping", func(t *testing.T) {
		_, err := convertChatRequestToGemini(&core.ChatRequest{
			Model: "gemini-2.5-flash",
			Messages: []core.Message{
				{Role: "user", Content: "read the report"},
				{Role: "assistant", ToolCalls: []core.ToolCall{call}},
				{Role: "tool", ToolCallID: "call_1", Content: []core.ContentPart{{
					Type: "file",
					File: &core.FileContent{FileID: "file_123"},
				}}},
			},
		})
		var gwErr *core.GatewayError
		require.ErrorAs(t, err, &gwErr)
		assert.Equal(t, 400, gwErr.HTTPStatusCode())
	})
}
