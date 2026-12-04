//go:build e2e

package e2e

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptMockToolCall makes the shared mock answer a non-streaming chat
// completion with one tool call.
func scriptMockToolCall(t *testing.T, name, args string) {
	t.Helper()
	mockServer.SetCustomHandler(func(w http.ResponseWriter, r *http.Request) bool {
		req, ok := decodeMockChat(r)
		if !ok || req.Stream {
			return false
		}
		msg := map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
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

// toolArgsOf joins the streamed argument chunks of the first tool call.
func toolArgsOf(chunks []StreamChunk) string {
	args := ""
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			delta, _ := choice["delta"].(map[string]any)
			calls, _ := delta["tool_calls"].([]any)
			for _, c := range calls {
				call, _ := c.(map[string]any)
				fn, _ := call["function"].(map[string]any)
				v, _ := fn["arguments"].(string)
				args += v
			}
		}
	}
	return args
}

// A client runs tool-call arguments, so the rules apply to them as they do
// to the assistant text — in every on_match mode, streamed or not.
func TestPlugins_StringReplaceToolArgs_E2E(t *testing.T) {
	fx := setupPluginServer(t)
	leak := map[string]any{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [leak]", "on_match": "block", "block_status": 502,
		"message": "Placeholder leak: the reply still contained an unresolved placeholder"}
	replace := map[string]any{"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace"}

	t.Run("a placeholder in tool-call arguments is blocked", func(t *testing.T) {
		t.Cleanup(func() { fx.reset(t) })
		scriptMockToolCall(t, "lookup", `{"q":"<PERSON_1>"}`)
		fx.mustPutGuardrail(t, guardrailDef("leak-guard", "string_replace", leak, nil))
		fx.activate(t, workflowStep{Ref: "leak-guard", Phase: "response", Step: 1})
		readError(t, fx.chat(t, "Look something up.", false), http.StatusBadGateway)
	})

	t.Run("a clean tool call passes untouched", func(t *testing.T) {
		t.Cleanup(func() { fx.reset(t) })
		scriptMockToolCall(t, "lookup", `{"q":"ACME"}`)
		fx.mustPutGuardrail(t, guardrailDef("leak-guard", "string_replace", leak, nil))
		fx.activate(t, workflowStep{Ref: "leak-guard", Phase: "response", Step: 1})
		resp := fx.chat(t, "Look something up.", false)
		chat, _ := readChat(t, resp)
		require.Len(t, chat.Choices[0].Message.ToolCalls, 1)
		assert.JSONEq(t, `{"q":"ACME"}`, chat.Choices[0].Message.ToolCalls[0].Function.Arguments)
	})

	t.Run("replace rewrites tool-call arguments", func(t *testing.T) {
		t.Cleanup(func() { fx.reset(t) })
		scriptMockToolCall(t, "lookup", `{"q":"<PERSON_1>","n":7}`)
		fx.mustPutGuardrail(t, guardrailDef("fix", "string_replace", replace, nil))
		fx.activate(t, workflowStep{Ref: "fix", Phase: "response", Step: 1})
		resp := fx.chat(t, "Look something up.", false)
		chat, _ := readChat(t, resp)
		assert.JSONEq(t, `{"q":"[Name]","n":7}`, chat.Choices[0].Message.ToolCalls[0].Function.Arguments)
	})

	t.Run("a streamed replacement keeps the arguments valid JSON", func(t *testing.T) {
		t.Cleanup(func() { fx.reset(t) })
		scriptMockToolStream(t, "lookup", []string{`{"q":"ACME","n":7,"k":"ACME"}`})
		fx.mustPutGuardrail(t, guardrailDef("fix", "string_replace", map[string]any{
			"mode": "regex", "rules": "ACME => \"x\"\\n", "on_match": "replace"}, nil))
		fx.activate(t, workflowStep{Ref: "fix", Phase: "stream", Step: 1})
		resp := fx.chat(t, "Look something up.", true)
		defer closeBody(resp)
		chunks := readStreamingResponse(t, resp.Body)
		require.NotEmpty(t, chunks)
		args := toolArgsOf(chunks)
		assert.Equal(t, `{"q":"\"x\"\n","n":7,"k":"\"x\"\n"}`, args, "escaped inside the literals, the number untouched")
		assert.JSONEq(t, `{"q":"\"x\"\n","n":7,"k":"\"x\"\n"}`, args, "still valid JSON")
	})

	t.Run("a placeholder in streamed tool-call arguments is blocked", func(t *testing.T) {
		t.Cleanup(func() { fx.reset(t) })
		scriptMockToolStream(t, "lookup", []string{`{"q":"<PER`, `SON_1>"}`})
		fx.mustPutGuardrail(t, guardrailDef("leak-guard", "string_replace", leak, nil))
		fx.activate(t, workflowStep{Ref: "leak-guard", Phase: "stream", Step: 1})
		resp := fx.chat(t, "Look something up.", true)
		// The stream is buffered, so nothing of the arguments reaches the
		// client; the headers are already sent, the block comes as an
		// in-stream error event.
		require.Equal(t, http.StatusOK, resp.StatusCode)
		body := readBody(t, resp)
		assert.Contains(t, body, "string_replace_match")
		assert.NotContains(t, body, "PERSON_1>")
	})

	t.Run("replace rewrites streamed tool-call arguments in flight", func(t *testing.T) {
		t.Cleanup(func() { fx.reset(t) })
		scriptMockToolStream(t, "lookup", []string{`{"q":"<PER`, `SON_1>","n":7}`})
		fx.mustPutGuardrail(t, guardrailDef("fix", "string_replace", map[string]any{
			"mode": "regex", "rules": "<[A-Z_]+_[0-9]+> => [Name]", "on_match": "replace", "stream_lookbehind": 16}, nil))
		fx.activate(t, workflowStep{Ref: "fix", Phase: "stream", Step: 1})
		resp := fx.chat(t, "Look something up.", true)
		defer closeBody(resp)
		chunks := readStreamingResponse(t, resp.Body)
		require.NotEmpty(t, chunks)
		assert.JSONEq(t, `{"q":"[Name]","n":7}`, toolArgsOf(chunks))
	})
}
