package geminiapi

import (
	"net/http"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func mustDecodeGemini(t *testing.T, body string) *GenerateContentRequest {
	t.Helper()
	req, err := DecodeGenerateContentRequest([]byte(body))
	require.NoError(t, err)
	return req
}

func TestDecodeGenerateContentRequest(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{name: "valid camelCase", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
		{name: "valid snake_case", body: `{"system_instruction":{"parts":[{"text":"sys"}]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
		{name: "empty", body: "", wantErr: true},
		{name: "whitespace", body: "   \n\t ", wantErr: true},
		{name: "null", body: "null", wantErr: true},
		{name: "array", body: "[]", wantErr: true},
		{name: "malformed", body: `{"contents":[`, wantErr: true},
		{name: "trailing object", body: `{"contents":[]}{"extra":1}`, wantErr: true},
		{name: "trailing garbage", body: `{"contents":[]} trailing`, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeGenerateContentRequest([]byte(tc.body))
			if tc.wantErr {
				require.Error(t, err)
				var gwErr *core.GatewayError
				require.ErrorAs(t, err, &gwErr)
				require.Equal(t, http.StatusBadRequest, gwErr.HTTPStatusCode())
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestToChatRequestValidation(t *testing.T) {
	tests := []struct {
		name  string
		model string
		req   *GenerateContentRequest
	}{
		{name: "nil request", model: "m", req: nil},
		{name: "empty model", model: "", req: &GenerateContentRequest{Contents: []Content{{Role: "user", Parts: []Part{{Text: "hi"}}}}}},
		{name: "whitespace model", model: "   ", req: &GenerateContentRequest{Contents: []Content{{Role: "user", Parts: []Part{{Text: "hi"}}}}}},
		{name: "empty contents", model: "m", req: &GenerateContentRequest{Contents: []Content{}}},
		{name: "thought-only contents", model: "m", req: &GenerateContentRequest{Contents: []Content{{Role: "model", Parts: []Part{{Text: "secret", Thought: true}}}}}},
		{name: "invalid role", model: "m", req: &GenerateContentRequest{Contents: []Content{{Role: "moderator", Parts: []Part{{Text: "hi"}}}}}},
		{name: "missing functionCall name", model: "m", req: &GenerateContentRequest{Contents: []Content{{Role: "model", Parts: []Part{{FunctionCall: &FunctionCall{Name: " "}}}}}}},
		{name: "inlineData missing data", model: "m", req: &GenerateContentRequest{Contents: []Content{{Role: "user", Parts: []Part{{InlineData: &Blob{MimeType: "image/png"}}}}}}},
		{name: "inlineData unsupported mime", model: "m", req: &GenerateContentRequest{Contents: []Content{{Role: "user", Parts: []Part{{InlineData: &Blob{MimeType: "video/mp4", Data: "AAAA"}}}}}}},
		{name: "fileData missing uri", model: "m", req: &GenerateContentRequest{Contents: []Content{{Role: "user", Parts: []Part{{FileData: &FileData{MimeType: "image/png"}}}}}}},
		{name: "fileData unsupported gs uri", model: "m", req: &GenerateContentRequest{Contents: []Content{{Role: "user", Parts: []Part{{FileData: &FileData{MimeType: "image/png", FileURI: "gs://bucket/img.png"}}}}}}},
		{name: "fileData unsupported non-image", model: "m", req: &GenerateContentRequest{Contents: []Content{{Role: "user", Parts: []Part{{FileData: &FileData{MimeType: "application/pdf", FileURI: "https://example.com/a.pdf"}}}}}}},
		{name: "non-positive maxOutputTokens", model: "m", req: mustDecodeGemini(t, `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"maxOutputTokens":0}}`)},
		{name: "invalid responseSchema", model: "m", req: &GenerateContentRequest{Contents: []Content{{Role: "user", Parts: []Part{{Text: "hi"}}}}, GenerationConfig: &GenerationConfig{ResponseMimeType: "application/json", ResponseSchema: json.RawMessage(`["not-an-object"]`)}}},
		{name: "tool declaration missing name", model: "m", req: &GenerateContentRequest{Contents: []Content{{Role: "user", Parts: []Part{{Text: "hi"}}}}, Tools: []Tool{{FunctionDeclarations: []FunctionDeclaration{{Name: ""}}}}}},
		{name: "tool parameters non-object", model: "m", req: &GenerateContentRequest{Contents: []Content{{Role: "user", Parts: []Part{{Text: "hi"}}}}, Tools: []Tool{{FunctionDeclarations: []FunctionDeclaration{{Name: "f", Parameters: json.RawMessage(`"bad"`)}}}}}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ToChatRequest(tc.model, tc.req, false)
			require.Error(t, err)
			var gwErr *core.GatewayError
			require.ErrorAs(t, err, &gwErr)
			require.Equal(t, core.ErrorTypeInvalidRequest, gwErr.Type)
			require.Equal(t, http.StatusBadRequest, gwErr.HTTPStatusCode())
		})
	}
}

func TestToChatRequestBasicAndSnakeCase(t *testing.T) {
	body := `{
		"system_instruction": {
			"parts": [
				{"text": "hidden sys thought", "thought": true},
				{"text": "Be concise."},
				{"text": "Always cite."}
			]
		},
		"contents": [
			{"parts": [{"text": "Hello"}]},
			{"role": "model", "parts": [{"text": "internal thought", "thought": true}, {"text": "Hi there"}]},
			{"role": "user", "parts": [{"text": "Summarize"}]}
		],
		"generation_config": {
			"temperature": 0.4,
			"top_p": 0.9,
			"top_k": 40,
			"max_output_tokens": 512,
			"stop_sequences": ["END", "STOP"],
			"response_mime_type": "application/json",
			"response_schema": {
				"type": "OBJECT",
				"properties": {
					"summary": {"type": "STRING", "nullable": true}
				},
				"required": ["summary"]
			},
			"thinking_config": {
				"thinking_level": "HIGH"
			}
		}
	}`

	decoded := mustDecodeGemini(t, body)
	chat, err := ToChatRequest("deepseek-v4.1-flash-1017", decoded, true)
	require.NoError(t, err)

	assert.Equal(t, "deepseek-v4.1-flash-1017", chat.Model)
	assert.True(t, chat.Stream)
	require.NotNil(t, chat.StreamOptions)
	assert.True(t, chat.StreamOptions.IncludeUsage)
	require.NotNil(t, chat.Temperature)
	assert.Equal(t, 0.4, *chat.Temperature)
	require.NotNil(t, chat.TopP)
	assert.Equal(t, 0.9, *chat.TopP)
	require.NotNil(t, chat.MaxTokens)
	assert.Equal(t, 512, *chat.MaxTokens)
	require.NotNil(t, chat.Reasoning)
	assert.Equal(t, "high", chat.Reasoning.Effort)
	assert.Nil(t, chat.ExtraFields.Lookup("top_k"))
	assert.Nil(t, chat.ExtraFields.Lookup("topK"))

	var stops []string
	require.NoError(t, json.Unmarshal(chat.ExtraFields.Lookup("stop"), &stops))
	assert.Equal(t, []string{"END", "STOP"}, stops)

	var rf map[string]any
	require.NoError(t, json.Unmarshal(chat.ExtraFields.Lookup("response_format"), &rf))
	assert.Equal(t, "json_schema", rf["type"])
	js := rf["json_schema"].(map[string]any)
	schema := js["schema"].(map[string]any)
	assert.Equal(t, "object", schema["type"])
	props := schema["properties"].(map[string]any)
	summary := props["summary"].(map[string]any)
	assert.Equal(t, []any{"string", "null"}, summary["type"])
	_, hasNullable := summary["nullable"]
	assert.False(t, hasNullable)

	require.Len(t, chat.Messages, 4)
	assert.Equal(t, "system", chat.Messages[0].Role)
	assert.Equal(t, "Be concise.\nAlways cite.", chat.Messages[0].Content)
	assert.Equal(t, "user", chat.Messages[1].Role)
	assert.Equal(t, "Hello", chat.Messages[1].Content)
	assert.Equal(t, "assistant", chat.Messages[2].Role)
	assert.Equal(t, "Hi there", chat.Messages[2].Content)
	assert.Equal(t, "user", chat.Messages[3].Role)
	assert.Equal(t, "Summarize", chat.Messages[3].Content)
}

func TestToChatRequestResponseJSONObjectWithoutSchema(t *testing.T) {
	req := mustDecodeGemini(t, `{
		"contents": [{"role": "user", "parts": [{"text": "emit json"}]}],
		"generationConfig": {"responseMimeType": "application/json", "thinkingConfig": {"thinkingBudget": 12000}}
	}`)
	chat, err := ToChatRequest("m", req, false)
	require.NoError(t, err)

	var rf map[string]any
	require.NoError(t, json.Unmarshal(chat.ExtraFields.Lookup("response_format"), &rf))
	assert.Equal(t, "json_object", rf["type"])
	require.NotNil(t, chat.Reasoning)
	assert.Equal(t, "high", chat.Reasoning.Effort)
}

func TestToChatRequestThinkingConfig(t *testing.T) {
	tests := []struct {
		name     string
		thinking string
		want     string // "" means no reasoning setting is sent
	}{
		{name: "omitted", thinking: `{}`, want: ""},
		{name: "dynamic budget keeps the model default", thinking: `{"thinkingBudget": -1}`, want: ""},
		{name: "zero budget turns thinking off", thinking: `{"thinkingBudget": 0}`, want: "none"},
		{name: "snake_case zero budget", thinking: `{"thinking_budget": 0}`, want: "none"},
		{name: "small budget", thinking: `{"thinkingBudget": 1024}`, want: "low"},
		{name: "medium budget", thinking: `{"thinkingBudget": 8192}`, want: "medium"},
		{name: "large budget", thinking: `{"thinkingBudget": 24576}`, want: "high"},
		{name: "level wins over budget", thinking: `{"thinkingLevel": "LOW", "thinkingBudget": 0}`, want: "low"},
		{name: "minimal level", thinking: `{"thinkingLevel": "minimal"}`, want: "minimal"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := mustDecodeGemini(t, `{
				"contents": [{"parts": [{"text": "hi"}]}],
				"generationConfig": {"thinkingConfig": `+tt.thinking+`}
			}`)
			chat, err := ToChatRequest("m", req, false)
			require.NoError(t, err)
			if tt.want == "" {
				assert.Nil(t, chat.Reasoning)
				return
			}
			require.NotNil(t, chat.Reasoning)
			assert.Equal(t, tt.want, chat.Reasoning.Effort)
		})
	}
}

func TestToChatRequestRejectsUnsupportedOrAmbiguousInput(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantInMsg string
	}{
		{
			name:      "cachedContent",
			body:      `{"contents": [{"parts": [{"text": "hi"}]}], "cachedContent": "cachedContents/abc"}`,
			wantInMsg: "cachedContent is not supported",
		},
		{
			name: "both declaration schema forms",
			body: `{"contents": [{"parts": [{"text": "hi"}]}], "tools": [{"functionDeclarations": [{
				"name": "f", "parameters": {"type": "OBJECT"}, "parametersJsonSchema": {"type": "object"}}]}]}`,
			wantInMsg: "parameters and parametersJsonSchema are mutually exclusive",
		},
		{
			name: "both response schema forms",
			body: `{"contents": [{"parts": [{"text": "hi"}]}], "generationConfig": {
				"responseMimeType": "application/json",
				"responseSchema": {"type": "OBJECT"}, "response_json_schema": {"type": "object"}}}`,
			wantInMsg: "responseSchema and responseJsonSchema are mutually exclusive",
		},
		{
			name: "functionResponse in a model turn",
			body: `{"contents": [
				{"role": "user", "parts": [{"text": "Read smoke.txt"}]},
				{"role": "model", "parts": [{"functionCall": {"id": "call_1", "name": "read_file"}}]},
				{"role": "model", "parts": [{"functionResponse": {"id": "call_1", "name": "read_file", "response": {"output": "x"}}}]}
			]}`,
			wantInMsg: "contents[2].parts[0].functionResponse belongs in a user turn",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ToChatRequest("m", mustDecodeGemini(t, tt.body), false)
			var gatewayErr *core.GatewayError
			require.ErrorAs(t, err, &gatewayErr)
			assert.Equal(t, http.StatusBadRequest, gatewayErr.HTTPStatusCode())
			assert.Contains(t, gatewayErr.Message, tt.wantInMsg)
		})
	}
}

func TestToChatRequestResponseJSONSchemaSpellings(t *testing.T) {
	for _, field := range []string{"responseJsonSchema", "response_json_schema"} {
		t.Run(field, func(t *testing.T) {
			req := mustDecodeGemini(t, `{
				"contents": [{"parts": [{"text": "emit json"}]}],
				"generationConfig": {"responseMimeType": "application/json", "`+field+`": {"type": "object", "properties": {"a": {"type": "string"}}}}
			}`)
			chat, err := ToChatRequest("m", req, false)
			require.NoError(t, err)

			var rf map[string]any
			require.NoError(t, json.Unmarshal(chat.ExtraFields.Lookup("response_format"), &rf))
			require.Equal(t, "json_schema", rf["type"])
			schema := rf["json_schema"].(map[string]any)["schema"].(map[string]any)
			assert.Equal(t, "object", schema["type"])
		})
	}
}

func TestNormalizeSchemaKeepsNullability(t *testing.T) {
	tests := []struct {
		name   string
		schema string
		want   string
	}{
		{name: "typed", schema: `{"type": "STRING", "nullable": true}`, want: `{"type": ["string", "null"]}`},
		{name: "not nullable", schema: `{"type": "STRING", "nullable": false}`, want: `{"type": "string"}`},
		{name: "type list", schema: `{"type": ["STRING", "INTEGER"], "nullable": true}`, want: `{"type": ["string", "integer", "null"]}`},
		{name: "already null", schema: `{"type": ["STRING", "NULL"], "nullable": true}`, want: `{"type": ["string", "null"]}`},
		{
			name:   "anyOf without a type",
			schema: `{"anyOf": [{"type": "STRING"}, {"type": "INTEGER"}], "nullable": true}`,
			want:   `{"anyOf": [{"type": "string"}, {"type": "integer"}, {"type": "null"}]}`,
		},
		{
			name:   "enum lists null",
			schema: `{"type": "STRING", "enum": ["a", "b"], "nullable": true}`,
			want:   `{"type": ["string", "null"], "enum": ["a", "b", null]}`,
		},
		{
			name:   "nested property",
			schema: `{"type": "OBJECT", "properties": {"nullable": {"type": "BOOLEAN"}, "n": {"type": "NUMBER", "nullable": true}}}`,
			want:   `{"type": "object", "properties": {"nullable": {"type": "boolean"}, "n": {"type": ["number", "null"]}}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var schema map[string]any
			require.NoError(t, json.Unmarshal([]byte(tt.schema), &schema))
			got, err := json.Marshal(normalizeSchemaObject(schema))
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(got))
		})
	}
}

func TestToChatRequestAllowedFunctionSubset(t *testing.T) {
	body := func(mode string) string {
		return `{
			"contents": [{"parts": [{"text": "run"}]}],
			"tools": [{"functionDeclarations": [{"name": "read_x"}, {"name": "list_x"}, {"name": "delete_x"}]}],
			"toolConfig": {"functionCallingConfig": {"mode": "` + mode + `", "allowedFunctionNames": ["read_x", " ", "list_x"]}}
		}`
	}
	for mode, wantMode := range map[string]string{"ANY": "required", "AUTO": "auto", "VALIDATED": "auto"} {
		t.Run(mode, func(t *testing.T) {
			chat, err := ToChatRequest("m", mustDecodeGemini(t, body(mode)), false)
			require.NoError(t, err)

			names, required, ok := core.AllowedToolsChoice(chat.ToolChoice)
			require.True(t, ok, "ToolChoice = %#v", chat.ToolChoice)
			assert.Equal(t, []string{"read_x", "list_x"}, names)
			assert.Equal(t, wantMode == "required", required)

			// Providers without allowed_tools narrow the declarations with
			// this helper, so the excluded function is never offered.
			tools, choice, err := core.NarrowToAllowedTools(chat.Tools, chat.ToolChoice)
			require.NoError(t, err)
			require.Len(t, tools, 2)
			assert.Equal(t, wantMode, choice)
		})
	}
}

func TestToChatRequestGeneratedCallIDsNeverRepeatSuppliedOnes(t *testing.T) {
	req := mustDecodeGemini(t, `{
		"contents": [
			{"role": "model", "parts": [
				{"functionCall": {"name": "first"}},
				{"functionCall": {"id": "call_gemini_0_0", "name": "second"}}
			]},
			{"role": "user", "parts": [
				{"functionResponse": {"name": "first", "response": {"n": 1}}},
				{"functionResponse": {"id": "call_gemini_0_0", "name": "second", "response": {"n": 2}}}
			]}
		]
	}`)
	chat, err := ToChatRequest("m", req, false)
	require.NoError(t, err)
	require.Len(t, chat.Messages, 3)

	calls := chat.Messages[0].ToolCalls
	require.Len(t, calls, 2)
	assert.Equal(t, "call_gemini_0_0", calls[1].ID)
	assert.NotEqual(t, calls[0].ID, calls[1].ID)
	assert.Equal(t, calls[0].ID, chat.Messages[1].ToolCallID)
	assert.JSONEq(t, `{"n":1}`, chat.Messages[1].Content.(string))
	assert.Equal(t, "call_gemini_0_0", chat.Messages[2].ToolCallID)
	assert.JSONEq(t, `{"n":2}`, chat.Messages[2].Content.(string))
}

func TestToChatRequestMultimodal(t *testing.T) {
	req := mustDecodeGemini(t, `{
		"contents": [{
			"role": "user",
			"parts": [
				{"text": "Inspect these:"},
				{"inlineData": {"mimeType": "image/png", "data": "iVBORw0KGgo="}},
				{"inline_data": {"mime_type": "audio/wav", "data": "UklGRg=="}},
				{"fileData": {"mimeType": "image/jpeg", "fileUri": "https://example.com/pic.jpg"}}
			]
		}]
	}`)

	chat, err := ToChatRequest("m", req, false)
	require.NoError(t, err)
	require.Len(t, chat.Messages, 1)
	parts, ok := chat.Messages[0].Content.([]core.ContentPart)
	require.True(t, ok, "Content = %#v, want ContentParts slice", chat.Messages[0].Content)
	require.Len(t, parts, 4)

	assert.Equal(t, "text", parts[0].Type)
	assert.Equal(t, "Inspect these:", parts[0].Text)

	assert.Equal(t, "image_url", parts[1].Type)
	require.NotNil(t, parts[1].ImageURL)
	assert.Equal(t, "data:image/png;base64,iVBORw0KGgo=", parts[1].ImageURL.URL)

	assert.Equal(t, "input_audio", parts[2].Type)
	require.NotNil(t, parts[2].InputAudio)
	assert.Equal(t, "wav", parts[2].InputAudio.Format)
	assert.Equal(t, "UklGRg==", parts[2].InputAudio.Data)

	assert.Equal(t, "image_url", parts[3].Type)
	require.NotNil(t, parts[3].ImageURL)
	assert.Equal(t, "https://example.com/pic.jpg", parts[3].ImageURL.URL)
}

func TestToChatRequestMultiTurnToolCorrelation(t *testing.T) {
	req := mustDecodeGemini(t, `{
		"contents": [
			{"role": "user", "parts": [{"text": "Weather in NYC and LA, plus ping?"}]},
			{
				"role": "model",
				"parts": [
					{"text": "Checking weather...", "thought": true},
					{"functionCall": {"name": "get_weather", "args": {"city": "NYC"}}, "thoughtSignature": "sig-nyc"},
					{"function_call": {"name": "get_weather", "args": {"city": "LA"}}},
					{"functionCall": {"id": "explicit_ping", "name": "ping"}}
				]
			},
			{
				"role": "user",
				"parts": [
					{"functionResponse": {"id": "explicit_ping", "name": "ping", "response": {"ok": true}}},
					{"functionResponse": {"name": "get_weather", "response": {"temp": 72}}},
					{"function_response": {"name": "get_weather", "response": {"temp": 78}}},
					{"text": "Now summarize."}
				]
			}
		]
	}`)

	chat, err := ToChatRequest("m", req, false)
	require.NoError(t, err)
	require.Len(t, chat.Messages, 6)

	modelMsg := chat.Messages[1]
	assert.Equal(t, "assistant", modelMsg.Role)
	require.Len(t, modelMsg.ToolCalls, 3)
	assert.Equal(t, "call_gemini_1_1", modelMsg.ToolCalls[0].ID)
	assert.Equal(t, `{"city":"NYC"}`, modelMsg.ToolCalls[0].Function.Arguments)
	assert.Contains(t, string(modelMsg.ToolCalls[0].ExtraFields.ExtraContent(core.ExtraContentVendorGoogle)), `"sig-nyc"`)
	assert.Equal(t, "call_gemini_1_2", modelMsg.ToolCalls[1].ID)
	assert.Equal(t, `{"city":"LA"}`, modelMsg.ToolCalls[1].Function.Arguments)
	assert.Equal(t, "explicit_ping", modelMsg.ToolCalls[2].ID)
	assert.Equal(t, "{}", modelMsg.ToolCalls[2].Function.Arguments)

	// Tool results precede follow-up user text in the same user turn.
	assert.Equal(t, "tool", chat.Messages[2].Role)
	assert.Equal(t, "explicit_ping", chat.Messages[2].ToolCallID)
	assert.Equal(t, `{"ok":true}`, chat.Messages[2].Content)

	assert.Equal(t, "tool", chat.Messages[3].Role)
	assert.Equal(t, "call_gemini_1_1", chat.Messages[3].ToolCallID)
	assert.Equal(t, `{"temp":72}`, chat.Messages[3].Content)

	assert.Equal(t, "tool", chat.Messages[4].Role)
	assert.Equal(t, "call_gemini_1_2", chat.Messages[4].ToolCallID)
	assert.Equal(t, `{"temp":78}`, chat.Messages[4].Content)

	assert.Equal(t, "user", chat.Messages[5].Role)
	assert.Equal(t, "Now summarize.", chat.Messages[5].Content)
}

func TestToChatRequestToolSchemaNormalization(t *testing.T) {
	req := mustDecodeGemini(t, `{
		"contents": [{"role": "user", "parts": [{"text": "run"}]}],
		"tools": [{
			"functionDeclarations": [
				{
					"name": "complex_tool",
					"description": "Does things",
					"parameters": {
						"type": "OBJECT",
						"propertyOrdering": ["type", "items"],
						"required": [],
						"properties": {
							"type": {"type": "STRING", "nullable": true},
							"nullable": {"type": "BOOLEAN"},
							"count": {"type": "INTEGER"},
							"ratio": {"type": "NUMBER"},
							"tags": {
								"type": "ARRAY",
								"items": {
									"type": "OBJECT"
								}
							},
							"choice": {
								"anyOf": [
									{"type": "STRING"},
									{"type": "OBJECT", "properties": {"id": {"type": "INTEGER"}}}
								]
							}
						}
					}
				},
				{
					"name": "no_args"
				}
			]
		}],
		"toolConfig": {
			"functionCallingConfig": {
				"mode": "ANY",
				"allowedFunctionNames": ["complex_tool"]
			}
		}
	}`)

	chat, err := ToChatRequest("m", req, false)
	require.NoError(t, err)
	require.Len(t, chat.Tools, 2)

	fn0 := chat.Tools[0]["function"].(map[string]any)
	params := fn0["parameters"].(map[string]any)
	assert.Equal(t, "object", params["type"])
	_, hasOrdering := params["propertyOrdering"]
	assert.False(t, hasOrdering)
	_, hasReq := params["required"]
	assert.False(t, hasReq)
	props := params["properties"].(map[string]any)

	// Property literally named "type" and "nullable" must survive.
	typeProp := props["type"].(map[string]any)
	assert.Equal(t, []any{"string", "null"}, typeProp["type"])
	_, hasNullable := typeProp["nullable"]
	assert.False(t, hasNullable)
	nullableProp := props["nullable"].(map[string]any)
	assert.Equal(t, "boolean", nullableProp["type"])
	assert.Equal(t, "integer", props["count"].(map[string]any)["type"])
	assert.Equal(t, "number", props["ratio"].(map[string]any)["type"])

	tags := props["tags"].(map[string]any)
	assert.Equal(t, "array", tags["type"])
	items := tags["items"].(map[string]any)
	assert.Equal(t, "object", items["type"])
	_, hasEmptyProps := items["properties"]
	assert.True(t, hasEmptyProps)

	anyOf := props["choice"].(map[string]any)["anyOf"].([]any)
	assert.Equal(t, "string", anyOf[0].(map[string]any)["type"])
	assert.Equal(t, "object", anyOf[1].(map[string]any)["type"])

	// Tool choice ANY + single allowedFunctionName -> specific function object.
	tc, ok := chat.ToolChoice.(map[string]any)
	require.True(t, ok, "ToolChoice = %#v", chat.ToolChoice)
	require.Equal(t, "function", tc["type"])
	assert.Equal(t, "complex_tool", tc["function"].(map[string]any)["name"])

	// Modes without an allowed subset map onto the plain choices.
	for mode, want := range map[string]any{"AUTO": "auto", "VALIDATED": "auto", "NONE": "none", "ANY": "required", "": nil} {
		got := convertToolChoice(&ToolConfig{FunctionCallingConfig: &FunctionCallingConfig{Mode: mode}})
		assert.Equal(t, want, got, mode)
	}
}

func TestEstimateTokens(t *testing.T) {
	assert.Equal(t, 0, EstimateTokens(nil))
	assert.Equal(t, 0, EstimateTokens(&GenerateContentRequest{}))

	simple := mustDecodeGemini(t, `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	assert.GreaterOrEqual(t, EstimateTokens(simple), 1)

	// Deterministic across repeated calls and includes system + tools + media.
	rich := mustDecodeGemini(t, `{
		"systemInstruction": {"parts": [{"text": "You are helpful."}]},
		"contents": [
			{"role": "user", "parts": [{"text": "Xin chào 🌍"}, {"inlineData": {"mimeType": "image/png", "data": "`+strings.Repeat("A", 8000)+`"}}]},
			{"role": "model", "parts": [{"functionCall": {"name": "lookup", "args": {"q": "abc"}}}]},
			{"role": "user", "parts": [{"functionResponse": {"name": "lookup", "response": {"ok": true}}}]}
		],
		"tools": [{"functionDeclarations": [{"name": "lookup", "description": "search", "parameters": {"type": "OBJECT"}}]}]
	}`)
	first := EstimateTokens(rich)
	second := EstimateTokens(rich)
	require.Equal(t, first, second)
	require.GreaterOrEqual(t, first, 258)
	require.LessOrEqual(t, first, 600)
}

func TestToChatRequestNormalizesFunctionPartsAcrossRoles(t *testing.T) {
	req := mustDecodeGemini(t, `{
		"contents": [
			{"role": "assistant", "parts": [{"thought": true, "text": "hidden"}, {"functionCall": {"name": "step_one", "args": {"a": 1}}}]},
			{"parts": [
				{"functionResponse": {"name": "step_one", "response": {"ok": true}}},
				{"text": "Start"},
				{"functionCall": {"name": "inline_tool"}},
				{"functionResponse": {"name": "inline_tool", "response": {"n": 2}}},
				{"text": "End"}
			]}
		]
	}`)

	chat, err := ToChatRequest("m", req, false)
	require.NoError(t, err)
	wantRoles := []string{"assistant", "tool", "user", "assistant", "tool", "user"}
	require.Len(t, chat.Messages, len(wantRoles))
	for i, wantRole := range wantRoles {
		assert.Equal(t, wantRole, chat.Messages[i].Role)
	}
	assert.Equal(t, "call_gemini_0_1", chat.Messages[1].ToolCallID)
	assert.Equal(t, "Start", chat.Messages[2].Content)
	assert.Equal(t, "call_gemini_1_2", chat.Messages[4].ToolCallID)
	assert.Equal(t, "End", chat.Messages[5].Content)
}
