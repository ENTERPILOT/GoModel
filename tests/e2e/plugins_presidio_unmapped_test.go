//go:build e2e

package e2e

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptMockToolCallArgs makes the shared mock answer a non-streaming chat
// completion with one tool call (the shared helper lands with #1685).
func scriptMockToolCallArgs(t *testing.T, name, args string) {
	t.Helper()
	mockServer.SetCustomHandler(func(w http.ResponseWriter, r *http.Request) bool {
		req, ok := decodeMockChat(r)
		if !ok || req.Stream {
			return false
		}
		msg := map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
			"id": "call_1", "type": "function", "function": map[string]any{"name": name, "arguments": args}}}}
		data, _ := json.Marshal(map[string]any{"id": "chatcmpl-tool", "object": "chat.completion", "model": req.Model, "created": 1,
			"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": "tool_calls"}}})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return true
	})
	t.Cleanup(resetMock)
}

// A placeholder the restore cannot resolve — one the model made up, or one
// the response phase allocated for a value the request never mapped —
// reaches the client as it is by default. unmapped decides otherwise, in
// the reply and in tool-call arguments, streamed or not.
func TestPlugins_PresidioUnmapped_E2E(t *testing.T) {
	fx := setupPluginServer(t)
	analyzer := fakeAnalyzer(t)
	const userText = "I am Ann Lee, greet me"

	put := func(t *testing.T, extra map[string]any, phase string) {
		t.Cleanup(func() { fx.reset(t) })
		fx.mustPutGuardrail(t, guardrailDef("pii-in", "presidio", presidioConfig(analyzer.URL, nil), nil))
		fx.mustPutGuardrail(t, guardrailDef("pii-out", "presidio", presidioConfig(analyzer.URL, extra), nil))
		fx.activate(t, workflowStep{Ref: "pii-in", Phase: "prompt", Step: 1}, workflowStep{Ref: "pii-out", Phase: phase, Step: 1})
	}

	t.Run("default: the client sees the placeholder", func(t *testing.T) {
		put(t, nil, "response")
		scriptMockChat(t, "Hi <PERSON_7>.", nil)
		resp := fx.chat(t, userText, false)
		_, text := readChat(t, resp)
		assert.Equal(t, "Hi <PERSON_7>.", text)
	})

	t.Run("block rejects the response with its own code", func(t *testing.T) {
		put(t, map[string]any{"unmapped": "block", "message": "unresolved placeholder"}, "response")
		scriptMockChat(t, "Hi <PERSON_1> and <PERSON_7>.", nil)
		envelope := readError(t, fx.chat(t, userText, false), http.StatusBadGateway)
		assert.Equal(t, "presidio_unmapped", envelope.Error.Code)
		assert.Equal(t, "unresolved placeholder", envelope.Error.Message)
	})

	t.Run("replace swaps it and still restores the mapped one", func(t *testing.T) {
		put(t, map[string]any{"unmapped": "replace", "unmapped_text": "[Name]"}, "response")
		scriptMockChat(t, "Hi <PERSON_1> and <PERSON_7>.", nil)
		resp := fx.chat(t, userText, false)
		_, text := readChat(t, resp)
		assert.Equal(t, "Hi Ann Lee and [Name].", text)
	})

	t.Run("replace covers tool-call arguments", func(t *testing.T) {
		put(t, map[string]any{"unmapped": "replace", "unmapped_text": "[Name]"}, "response")
		scriptMockToolCallArgs(t, "lookup", `{"q":"<PERSON_1>","other":"<PERSON_7>"}`)
		resp := fx.chat(t, userText, false)
		chat, _ := readChat(t, resp)
		require.Len(t, chat.Choices[0].Message.ToolCalls, 1)
		assert.JSONEq(t, `{"q":"Ann Lee","other":"[Name]"}`, chat.Choices[0].Message.ToolCalls[0].Function.Arguments)
	})

	t.Run("a value the response phase anonymizes anew is unmapped too", func(t *testing.T) {
		// bob@example.com is in the reply only: the response phase allocates
		// <EMAIL_ADDRESS_n> for it, and nothing can restore that.
		put(t, map[string]any{"unmapped": "replace", "unmapped_text": "[hidden]"}, "response")
		scriptMockChat(t, "Write to bob@example.com", nil)
		resp := fx.chat(t, userText, false)
		_, text := readChat(t, resp)
		assert.Equal(t, "Write to [hidden]", text)
	})

	t.Run("stream: block comes as an in-stream error, replace in flight", func(t *testing.T) {
		put(t, map[string]any{"unmapped": "block"}, "stream")
		scriptMockChat(t, "", []string{"Hi <PERSON_1> and <PERS", "ON_7>."})
		resp := fx.chat(t, userText, true)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		body := readBody(t, resp)
		assert.Contains(t, body, "presidio_unmapped")
		assert.NotContains(t, body, "PERSON_7")

		put(t, map[string]any{"unmapped": "replace", "unmapped_text": "[Name]"}, "stream")
		scriptMockChat(t, "", []string{"Hi <PERSON_1> and <PERS", "ON_7>."})
		resp = fx.chat(t, userText, true)
		defer closeBody(resp)
		chunks := readStreamingResponse(t, resp.Body)
		require.NotEmpty(t, chunks)
		assert.Equal(t, "Hi Ann Lee and [Name].", extractStreamContent(chunks), "a placeholder split across deltas is replaced when its window closes")
	})

	t.Run("the prompt phase never decides", func(t *testing.T) {
		put(t, map[string]any{"unmapped": "block"}, "response")
		// The user carries a stale placeholder; the provider sees it, the
		// prompt passes, and the reply has none left.
		scriptMockChat(t, "fine", nil)
		resp := fx.chat(t, "Note <PERSON_7>: greet me", false)
		_, text := readChat(t, resp)
		assert.Equal(t, "fine", text)
		upstream := lastUpstreamChat(t)
		assert.Contains(t, core.ExtractTextContent(upstream.Messages[0].Content), "<PERSON_7>")
	})
}
