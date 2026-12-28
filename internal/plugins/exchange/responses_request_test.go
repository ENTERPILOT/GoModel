package exchange

import (
	"encoding/base64"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/pluginapi"
)

const responsesFixture = `{
  "model": "gpt-5",
  "instructions": "be kind",
  "input": [
    {"type": "message", "role": "user", "content": [
      {"type": "input_text", "text": "hi"},
      {"type": "input_image", "image_url": "https://x/y.png", "detail": "low"}
    ]},
    {"type": "function_call", "call_id": "call_1", "name": "lookup", "arguments": "{\"q\":1}", "status": "completed"},
    {"type": "function_call_output", "call_id": "call_1", "output": "found"},
    {"type": "reasoning", "id": "rs_1", "summary": [], "encrypted_content": "abc"},
    {"role": "assistant", "content": "ok", "meta": {"k": "v"}}
  ],
  "max_output_tokens": 50,
  "store": true,
  "custom_field": 123
}`

func responsesPrompt(t *testing.T) (*core.ResponsesRequest, *pluginapi.Prompt) {
	t.Helper()
	req := decodeResponses(t, responsesFixture)
	p, err := FromResponsesRequest(req)
	require.NoError(t, err)

	return req, p
}

func TestFromResponsesRequestMapping(t *testing.T) {
	_, p := responsesPrompt(t)
	require.Len(t, p.Messages, 6)

	ins, m0, m1, m2, m3, m4 := p.Messages[0], p.Messages[1], p.Messages[2], p.Messages[3], p.Messages[4], p.Messages[5]
	assert.Equal(t, InstructionsMessageID, ins.ID)
	assert.Equal(t, pluginapi.RoleSystem, ins.Role)
	assert.Equal(t, "be kind", ins.Text())
	assert.Equal(t, "m0", m0.ID)
	assert.Equal(t, pluginapi.RoleUser, m0.Role)
	require.Len(t, m0.Parts, 2)
	assert.Equal(t, "hi", m0.Parts[0].Text)
	assert.Equal(t, pluginapi.PartImage, m0.Parts[1].Kind)
	assert.Equal(t, "https://x/y.png", m0.Parts[1].URL)
	assert.NotEmpty(t, m0.Parts[1].Raw)
	assert.Equal(t, pluginapi.RoleAssistant, m1.Role)
	assert.Equal(t, pluginapi.PartToolCall, m1.Parts[0].Kind)
	assert.Equal(t, "call_1", m1.Parts[0].ToolCall.ID)
	assert.Equal(t, `{"q":1}`, string(m1.Parts[0].ToolCall.Arguments))
	assert.Equal(t, pluginapi.RoleTool, m2.Role)
	assert.Equal(t, "call_1", m2.ToolCallID)
	assert.Equal(t, "found", m2.Text())
	assert.Equal(t, pluginapi.RoleAssistant, m3.Role)
	require.Len(t, m3.Parts, 1)
	assert.Equal(t, pluginapi.PartOpaque, m3.Parts[0].Kind)
	assert.Contains(t, string(m3.Parts[0].Raw), "encrypted_content", "m3 = %+v", m3)
	assert.Equal(t, pluginapi.RoleAssistant, m4.Role)
	assert.Equal(t, "ok", m4.Text())
	assert.Equal(t, 50, *p.Params.MaxTokens)
	assert.Equal(t, "gpt-5", p.Params.Model)
	assert.Equal(t, true, p.Params.Extra["store"])
	assert.Equal(t, float64(123), p.Params.Extra["custom_field"])
}

func TestResponsesRoundTripNoEdits(t *testing.T) {
	req, p := responsesPrompt(t)
	applied, err := ApplyToResponsesRequest(req, p)
	require.NoError(t, err)

	assertJSONEqual(t, req, applied)
}

func TestResponsesEditStructuredTextPart(t *testing.T) {
	req, p := responsesPrompt(t)
	err := p.SetText("m0", 0, "hello")
	require.NoError(t, err)

	applied, err := ApplyToResponsesRequest(req, p)
	require.NoError(t, err)

	elements := applied.Input.([]core.ResponsesInputElement)
	var want, got any
	err = json.Unmarshal([]byte(`{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"},{"type":"input_image","image_url":"https://x/y.png","detail":"low"}]}`), &want)
	require.NoError(t, err)
	err = json.Unmarshal(mustJSON(t, elements[0]), &got)
	require.NoError(t, err)

	assertJSONEqual(t, want, got)
	orig := req.Input.([]core.ResponsesInputElement)
	for i := 1; i < len(orig); i++ {
		assertJSONEqual(t, orig[i], elements[i])
	}
	assert.Equal(t, "be kind", applied.Instructions)
}

func TestResponsesInstructions(t *testing.T) {
	t.Run("edit", func(t *testing.T) {
		req, p := responsesPrompt(t)
		err := p.SetText(InstructionsMessageID, 0, "be strict")
		require.NoError(t, err)

		applied, err := ApplyToResponsesRequest(req, p)
		require.NoError(t, err)
		assert.Equal(t, "be strict", applied.Instructions)

		assertJSONEqual(t, req.Input, applied.Input)
	})
	t.Run("remove", func(t *testing.T) {
		req, p := responsesPrompt(t)
		err := p.Remove(InstructionsMessageID)
		require.NoError(t, err)

		applied, err := ApplyToResponsesRequest(req, p)
		require.NoError(t, err)
		assert.Empty(t, applied.Instructions)

		assertJSONEqual(t, req.Input, applied.Input)
	})
	t.Run("insert system at 0 without instructions", func(t *testing.T) {
		req := decodeResponses(t, `{"model":"m","input":[{"role":"user","content":"hi"}]}`)
		p, err := FromResponsesRequest(req)
		require.NoError(t, err)

		p.Insert(0, pluginapi.TextMessage(pluginapi.RoleSystem, "guard"))
		applied, err := ApplyToResponsesRequest(req, p)
		require.NoError(t, err)
		assert.Equal(t, "guard", applied.Instructions)

		assertJSONEqual(t, req.Input, applied.Input)
	})
	t.Run("insert system elsewhere becomes an input item", func(t *testing.T) {
		req, p := responsesPrompt(t)
		p.Append(pluginapi.TextMessage(pluginapi.RoleSystem, "tail"))
		applied, err := ApplyToResponsesRequest(req, p)
		require.NoError(t, err)

		elements := applied.Input.([]core.ResponsesInputElement)
		got := messageJSON(t, elements[len(elements)-1])
		assert.Equal(t, `{"type":"message","role":"system","content":"tail"}`, got)
	})
}

func TestResponsesStringInput(t *testing.T) {
	tests := []struct {
		name string
		edit func(p *pluginapi.Prompt)
		want any
	}{
		{name: "untouched", edit: func(*pluginapi.Prompt) {}, want: "hello"},
		{name: "edited stays a string", edit: func(p *pluginapi.Prompt) { _ = p.SetText("m0", 0, "bye") }, want: "bye"},
		{name: "removed", edit: func(p *pluginapi.Prompt) { _ = p.Remove("m0") }, want: ""},
		{
			name: "append becomes an array",
			edit: func(p *pluginapi.Prompt) { p.Append(pluginapi.TextMessage(pluginapi.RoleUser, "more")) },
			want: []core.ResponsesInputElement{
				{Type: "message", Role: "user", Content: "hello"},
				{Type: "message", Role: "user", Content: "more"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := decodeResponses(t, `{"model":"m","input":"hello"}`)
			p, err := FromResponsesRequest(req)
			require.NoError(t, err)
			require.Equal(t, "m0", p.Messages[0].ID)
			require.Equal(t, "hello", p.Messages[0].Text())

			tt.edit(p)
			applied, err := ApplyToResponsesRequest(req, p)
			require.NoError(t, err)

			assertJSONEqual(t, tt.want, applied.Input)
		})
	}
}

func TestResponsesInputEnvelopeShapes(t *testing.T) {
	items := []map[string]any{
		{"type": "message", "role": "user", "content": "hi", "meta": map[string]any{"k": "v"}},
		{"type": "reasoning", "id": "rs_1", "encrypted_content": "abc"},
		{"type": "function_call_output", "call_id": "c1", "output": map[string]any{"ok": true}},
	}
	asAny := make([]any, len(items))
	for i, m := range items {
		asAny[i] = m
	}
	tests := []struct {
		name  string
		input any
	}{
		{name: "map slice", input: items},
		{name: "interface slice", input: asAny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &core.ResponsesRequest{Model: "m", Input: tt.input}
			p, err := FromResponsesRequest(req)
			require.NoError(t, err)
			err = p.SetText("m0", 0, "hello")
			require.NoError(t, err)

			applied, err := ApplyToResponsesRequest(req, p)
			require.NoError(t, err)

			var got []any
			switch out := applied.Input.(type) {
			case []map[string]any:
				require.Equal(t, "map slice", tt.name, "container changed to %T", applied.Input)
				for _, m := range out {
					got = append(got, m)
				}
			case []any:
				require.Equal(t, "interface slice", tt.name, "container changed to %T", applied.Input)
				got = out
			default:
				t.Fatalf("container changed to %T", applied.Input)
			}
			first := got[0].(map[string]any)
			assert.Equal(t, "hello", first["content"])
			assert.Equal(t, "v", first["meta"].(map[string]any)["k"], "edited item = %v", first)

			assertJSONEqual(t, items[1], got[1])
			assertJSONEqual(t, items[2], got[2])
		})
	}
}

func TestResponsesOpaqueItemsPreserved(t *testing.T) {
	req, p := responsesPrompt(t)
	err := p.SetText("m4", 0, "fine")
	require.NoError(t, err)
	require.Error(t, p.SetText("m3", 0, "x"))

	applied, err := ApplyToResponsesRequest(req, p)
	require.NoError(t, err)

	orig := req.Input.([]core.ResponsesInputElement)
	elements := applied.Input.([]core.ResponsesInputElement)
	assertJSONEqual(t, orig[3], elements[3])
	got := messageJSON(t, elements[4])
	assert.Equal(t, `{"role":"assistant","content":"fine","meta":{"k":"v"}}`, got)
}

func TestResponsesToolEditsAndRemoval(t *testing.T) {
	req, p := responsesPrompt(t)
	err := p.SetToolArguments("m1", "call_1", json.RawMessage(`{"q":2}`))
	require.NoError(t, err)
	err = p.SetToolResult("m2", "call_1", []pluginapi.Part{{Kind: pluginapi.PartText, Text: "[redacted]"}})
	require.NoError(t, err)

	applied, err := ApplyToResponsesRequest(req, p)
	require.NoError(t, err)

	elements := applied.Input.([]core.ResponsesInputElement)
	got := messageJSON(t, elements[1])
	assert.Equal(t, `{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":2}","status":"completed"}`, got)
	got = messageJSON(t, elements[2])
	assert.Equal(t, `{"type":"function_call_output","call_id":"call_1","output":"[redacted]"}`, got)

	req, p = responsesPrompt(t)
	_ = p.Remove("m2")
	err = p.Remove("m1")
	require.NoError(t, err)

	applied, err = ApplyToResponsesRequest(req, p)
	require.NoError(t, err)

	orig := req.Input.([]core.ResponsesInputElement)
	elements = applied.Input.([]core.ResponsesInputElement)
	require.Len(t, elements, 3)

	assertJSONEqual(t, orig[0], elements[0])
	assertJSONEqual(t, orig[3], elements[1])
	assertJSONEqual(t, orig[4], elements[2])
}

func TestResponsesInsertedToolMessages(t *testing.T) {
	req, p := responsesPrompt(t)
	p.Append(pluginapi.Message{Role: pluginapi.RoleAssistant, Parts: []pluginapi.Part{
		{Kind: pluginapi.PartText, Text: "calling"},
		{Kind: pluginapi.PartToolCall, ToolCall: &pluginapi.ToolCall{ID: "call_2", Name: "f", Arguments: json.RawMessage(`{}`)}},
	}})
	p.Append(pluginapi.Message{Role: pluginapi.RoleTool, ToolCallID: "call_2", Parts: []pluginapi.Part{
		{Kind: pluginapi.PartToolResult, ToolResult: &pluginapi.ToolResult{CallID: "call_2", Parts: []pluginapi.Part{{Kind: pluginapi.PartText, Text: "done"}}}},
	}})
	applied, err := ApplyToResponsesRequest(req, p)
	require.NoError(t, err)

	elements := applied.Input.([]core.ResponsesInputElement)
	tail := elements[len(elements)-3:]
	got := messageJSON(t, tail[0])
	assert.Equal(t, `{"type":"message","role":"assistant","content":"calling"}`, got)
	got = messageJSON(t, tail[1])
	assert.Equal(t, `{"type":"function_call","call_id":"call_2","name":"f","arguments":"{}"}`, got)
	got = messageJSON(t, tail[2])
	assert.Equal(t, `{"type":"function_call_output","call_id":"call_2","output":"done"}`, got)
}

func TestResponsesParams(t *testing.T) {
	req, p := responsesPrompt(t)
	p.SetParam("max_tokens", 7)
	p.SetParam("metadata", map[string]any{"team": "a"})
	p.SetParam("custom", 1)
	applied, err := ApplyToResponsesRequest(req, p)
	require.NoError(t, err)
	assert.Equal(t, 7, *applied.MaxOutputTokens)
	assert.Equal(t, "a", applied.Metadata["team"])
	assert.Equal(t, "1", string(applied.ExtraFields.Lookup("custom")), "applied = %+v extra=%s", applied, applied.ExtraFields.Lookup("custom"))
	assert.Equal(t, "123", string(applied.ExtraFields.Lookup("custom_field")))
	require.NotNil(t, applied.Store)
	assert.True(t, *applied.Store)

	assertJSONEqual(t, req.Input, applied.Input)

	req, p = responsesPrompt(t)
	p.SetParam("model", "other")
	_, err = ApplyToResponsesRequest(req, p)
	assert.Error(t, err)
}

func TestResponsesSetMediaReencodesImage(t *testing.T) {
	req, p := responsesPrompt(t)
	redacted := []byte("redacted-png")
	err := p.SetMedia("m0", 1, "image/png", redacted)
	require.NoError(t, err)

	applied, err := ApplyToResponsesRequest(req, p)
	require.NoError(t, err)

	elements := applied.Input.([]core.ResponsesInputElement)
	wantURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(redacted)
	var want, got any
	err = json.Unmarshal([]byte(`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"},{"type":"input_image","image_url":"`+wantURL+`","detail":"low"}]}`), &want)
	require.NoError(t, err)
	err = json.Unmarshal(mustJSON(t, elements[0]), &got)
	require.NoError(t, err)

	assertJSONEqual(t, want, got)
	orig := req.Input.([]core.ResponsesInputElement)
	for i := 1; i < len(orig); i++ {
		assertJSONEqual(t, orig[i], elements[i])
	}

	// An image block whose image_url is an object keeps the object.
	objReq := decodeResponses(t, `{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":{"url":"https://x/y.png","detail":"auto"}}]}]}`)
	p, err = FromResponsesRequest(objReq)
	require.NoError(t, err)
	err = p.SetMedia("m0", 0, "image/png", redacted)
	require.NoError(t, err)

	applied, err = ApplyToResponsesRequest(objReq, p)
	require.NoError(t, err)
	err = json.Unmarshal([]byte(`{"type":"message","role":"user","content":[{"type":"input_image","image_url":{"url":"`+wantURL+`","detail":"auto"}}]}`), &want)
	require.NoError(t, err)
	err = json.Unmarshal(mustJSON(t, applied.Input.([]core.ResponsesInputElement)[0]), &got)
	require.NoError(t, err)

	assertJSONEqual(t, want, got)
	var original any
	err = json.Unmarshal(mustJSON(t, objReq.Input.([]core.ResponsesInputElement)[0]), &original)
	require.NoError(t, err)
	require.NotContains(t, string(mustJSON(t, original)), wantURL, "original request was mutated")
}

func TestResponsesStructuredToolOutputEdits(t *testing.T) {
	const rawBody = `{
		"model": "gpt-5",
		"input": [
			{"type":"function_call","call_id":"call_1","name":"vision_analyze","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":[
				{"type":"input_text","text":"Loaded secret@example.com"},
				{"type":"input_image","image_url":"data:image/png;base64,AAAA","detail":"high"}
			]}
		]
	}`

	t.Run("exposes text and image separately and preserves image on text edit", func(t *testing.T) {
		req := decodeResponses(t, rawBody)
		p, err := FromResponsesRequest(req)
		require.NoError(t, err)
		require.Len(t, p.Messages, 2)

		toolMsg := p.Messages[1]
		assert.Equal(t, pluginapi.RoleTool, toolMsg.Role)
		assert.Equal(t, "Loaded secret@example.com", toolMsg.Text(), "base64 image payload must not appear in tool text")
		require.Len(t, toolMsg.Parts, 1)
		require.NotNil(t, toolMsg.Parts[0].ToolResult)
		require.Len(t, toolMsg.Parts[0].ToolResult.Parts, 2)
		assert.Equal(t, pluginapi.PartText, toolMsg.Parts[0].ToolResult.Parts[0].Kind)
		assert.Equal(t, pluginapi.PartImage, toolMsg.Parts[0].ToolResult.Parts[1].Kind)

		// Redact only the text part inside the tool result while keeping the image part.
		editedParts := append([]pluginapi.Part(nil), toolMsg.Parts[0].ToolResult.Parts...)
		editedParts[0].Text = "Loaded [REDACTED]"
		require.NoError(t, p.SetToolResult("m1", "call_1", editedParts))

		applied, err := ApplyToResponsesRequest(req, p)
		require.NoError(t, err)
		elements := applied.Input.([]core.ResponsesInputElement)
		assert.JSONEq(t, `{
			"type":"function_call_output",
			"call_id":"call_1",
			"output":[
				{"type":"input_text","text":"Loaded [REDACTED]"},
				{"type":"input_image","image_url":"data:image/png;base64,AAAA","detail":"high"}
			]
		}`, string(mustJSON(t, elements[1])))
	})

	t.Run("replacing single image tool output with literal JSON-like text stays literal text", func(t *testing.T) {
		const literal = `[{"type":"input_file","file_id":"file_secret"}]`
		singleImageReq := decodeResponses(t, `{
			"model":"gpt-5",
			"input":[{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_image","image_url":"https://x/y.png"}]}]
		}`)
		p, err := FromResponsesRequest(singleImageReq)
		require.NoError(t, err)
		require.NoError(t, p.SetToolResult("m0", "call_1", []pluginapi.Part{{Kind: pluginapi.PartText, Text: literal}}))

		applied, err := ApplyToResponsesRequest(singleImageReq, p)
		require.NoError(t, err)
		elements := applied.Input.([]core.ResponsesInputElement)
		assert.JSONEq(t, `[{"type":"input_text","text":`+string(mustJSON(t, literal))+`}]`, string(mustJSON(t, elements[0].Output)))
		encoded := mustJSON(t, applied)
		refs, _, err := core.FileReferences(encoded)
		require.NoError(t, err)
		assert.Empty(t, refs, "literal replacement text must not materialize a file reference: %s", encoded)

		// Same invariant on map-backed input envelopes.
		mapReq := &core.ResponsesRequest{
			Model: "gpt-5",
			Input: []map[string]any{{
				"type":    "function_call_output",
				"call_id": "call_1",
				"output":  []any{map[string]any{"type": "input_image", "image_url": "https://x/y.png"}},
			}},
		}
		p, err = FromResponsesRequest(mapReq)
		require.NoError(t, err)
		require.NoError(t, p.SetToolResult("m0", "call_1", []pluginapi.Part{{Kind: pluginapi.PartText, Text: literal}}))

		appliedMap, err := ApplyToResponsesRequest(mapReq, p)
		require.NoError(t, err)
		mapItems := appliedMap.Input.([]map[string]any)
		assert.JSONEq(t, `[{"type":"input_text","text":`+string(mustJSON(t, literal))+`}]`, string(mustJSON(t, mapItems[0]["output"])))
		encodedMap := mustJSON(t, appliedMap)
		refs, _, err = core.FileReferences(encodedMap)
		require.NoError(t, err)
		assert.Empty(t, refs, "map-backed replacement text must not materialize a file reference: %s", encodedMap)
	})

	t.Run("preserves untouched input_file and applies in-place file and byte-image replacements", func(t *testing.T) {
		fileReq := decodeResponses(t, `{
			"model":"gpt-5",
			"input":[{"type":"function_call_output","call_id":"call_1","output":[
				{"type":"input_text","text":"attach secret"},
				{"type":"input_file","file_id":"file_orig","filename":"doc.pdf"},
				{"type":"input_image","file_id":"img_orig","detail":"low"}
			]}]
		}`)
		p, err := FromResponsesRequest(fileReq)
		require.NoError(t, err)
		parts := append([]pluginapi.Part(nil), p.Messages[0].Parts[0].ToolResult.Parts...)
		require.Len(t, parts, 3)

		// First: edit only the text part and confirm input_file survives untouched.
		parts[0].Text = "attach safe"
		require.NoError(t, p.SetToolResult("m0", "call_1", parts))
		applied, err := ApplyToResponsesRequest(fileReq, p)
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"type":"function_call_output",
			"call_id":"call_1",
			"output":[
				{"type":"input_text","text":"attach safe"},
				{"type":"input_file","file_id":"file_orig","filename":"doc.pdf"},
				{"type":"input_image","file_id":"img_orig","detail":"low"}
			]
		}`, string(mustJSON(t, applied.Input.([]core.ResponsesInputElement)[0])))

		// Second: replace both file and image in-place (clearing Raw) and confirm
		// original file_id references are stripped while unrelated metadata stays.
		p2, err := FromResponsesRequest(fileReq)
		require.NoError(t, err)
		imgBytes := []byte("safe-png")
		wantImgURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(imgBytes)
		require.NoError(t, p2.SetToolResult("m0", "call_1", []pluginapi.Part{
			{Kind: pluginapi.PartText, Text: "redacted"},
			{Kind: pluginapi.PartFile, Data: []byte("data:application/pdf;base64,U0FGRQ==")},
			{Kind: pluginapi.PartImage, MediaType: "image/png", Data: imgBytes},
		}))
		applied2, err := ApplyToResponsesRequest(fileReq, p2)
		require.NoError(t, err)
		encoded2 := mustJSON(t, applied2.Input.([]core.ResponsesInputElement)[0])
		assert.JSONEq(t, `{
			"type":"function_call_output",
			"call_id":"call_1",
			"output":[
				{"type":"input_text","text":"redacted"},
				{"type":"input_file","file_data":"data:application/pdf;base64,U0FGRQ==","filename":"doc.pdf"},
				{"type":"input_image","image_url":"`+wantImgURL+`","detail":"low"}
			]
		}`, string(encoded2))
		refs, _, err := core.FileReferences(encoded2)
		require.NoError(t, err)
		assert.Empty(t, refs, "replaced file and image blocks must not retain original file_id: %s", encoded2)

		// Replacing an input_file that had no filename derives DefaultFilename for inline file_data.
		namelessFileReq := decodeResponses(t, `{
			"model":"gpt-5",
			"input":[{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_file","file_id":"file_orig"}]}]
		}`)
		p3, err := FromResponsesRequest(namelessFileReq)
		require.NoError(t, err)
		require.NoError(t, p3.SetToolResult("m0", "call_1", []pluginapi.Part{
			{Kind: pluginapi.PartFile, Data: []byte("data:application/pdf;base64,U0FGRQ==")},
		}))
		applied3, err := ApplyToResponsesRequest(namelessFileReq, p3)
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"type":"function_call_output",
			"call_id":"call_1",
			"output":[{"type":"input_file","file_data":"data:application/pdf;base64,U0FGRQ==","filename":"document.pdf"}]
		}`, string(mustJSON(t, applied3.Input.([]core.ResponsesInputElement)[0])))

		// Replacing an input_file carrying a nested file object clears the nested file too.
		nestedFileReq := decodeResponses(t, `{
			"model":"gpt-5",
			"input":[{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_file","file":{"file_id":"file_nested_orig"}}]}]
		}`)
		p4, err := FromResponsesRequest(nestedFileReq)
		require.NoError(t, err)
		require.NoError(t, p4.SetToolResult("m0", "call_1", []pluginapi.Part{
			{Kind: pluginapi.PartFile, Data: []byte("data:text/plain;base64,U0FGRQ==")},
		}))
		applied4, err := ApplyToResponsesRequest(nestedFileReq, p4)
		require.NoError(t, err)
		encoded4 := mustJSON(t, applied4.Input.([]core.ResponsesInputElement)[0])
		assert.JSONEq(t, `{
			"type":"function_call_output",
			"call_id":"call_1",
			"output":[{"type":"input_file","file_data":"data:text/plain;base64,U0FGRQ==","filename":"document.txt"}]
		}`, string(encoded4))

		// Reordering or duplicating Raw-backed parts in an equal-length SetToolResult
		// emits the moved parts rather than leaving the old block at that index.
		twoImagesReq := decodeResponses(t, `{
			"model":"gpt-5",
			"input":[{"type":"function_call_output","call_id":"call_1","output":[
				{"type":"input_image","image_url":"https://x/unsafe.png","detail":"low"},
				{"type":"input_image","image_url":"https://x/safe.png","detail":"high"}
			]}]
		}`)
		p5, err := FromResponsesRequest(twoImagesReq)
		require.NoError(t, err)
		imgParts := p5.Messages[0].Parts[0].ToolResult.Parts
		require.Len(t, imgParts, 2)
		require.NoError(t, p5.SetToolResult("m0", "call_1", []pluginapi.Part{imgParts[1], imgParts[1]}))
		applied5, err := ApplyToResponsesRequest(twoImagesReq, p5)
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"type":"function_call_output",
			"call_id":"call_1",
			"output":[
				{"type":"input_image","image_url":"https://x/safe.png","detail":"high"},
				{"type":"input_image","image_url":"https://x/safe.png","detail":"high"}
			]
		}`, string(mustJSON(t, applied5.Input.([]core.ResponsesInputElement)[0])))

		// Mutating Data on an existing decoded PartImage (whose URL and Raw are still set)
		// prefers the new Data bytes over the stale URL.
		p6, err := FromResponsesRequest(twoImagesReq)
		require.NoError(t, err)
		mutatedParts := append([]pluginapi.Part(nil), p6.Messages[0].Parts[0].ToolResult.Parts...)
		mutatedParts[0].MediaType = "image/png"
		mutatedParts[0].Data = []byte("inline-replacement")
		require.NoError(t, p6.SetToolResult("m0", "call_1", mutatedParts))
		applied6, err := ApplyToResponsesRequest(twoImagesReq, p6)
		require.NoError(t, err)
		wantReplacedURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("inline-replacement"))
		assert.JSONEq(t, `{
			"type":"function_call_output",
			"call_id":"call_1",
			"output":[
				{"type":"input_image","image_url":"`+wantReplacedURL+`","detail":"low"},
				{"type":"input_image","image_url":"https://x/safe.png","detail":"high"}
			]
		}`, string(mustJSON(t, applied6.Input.([]core.ResponsesInputElement)[0])))
	})
}
