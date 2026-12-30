package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/guardrails"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/enterpilot/gomodel/internal/streaming"
	"github.com/enterpilot/gomodel/pluginapi"
)

// multiEntityAnalyzer fakes a Presidio analyzer that recognizes exact strings
// mapped to their entity types.
func multiEntityAnalyzer(t *testing.T, entities map[string]string) string {
	t.Helper()
	srv, _ := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		results := []map[string]any{}
		for value, entityType := range entities {
			for i := 0; ; {
				idx := strings.Index(req.Text[i:], value)
				if idx < 0 {
					break
				}
				start := utf8.RuneCountInString(req.Text[:i+idx])
				results = append(results, map[string]any{
					"entity_type": entityType,
					"start":       start,
					"end":         start + utf8.RuneCountInString(value),
					"score":       0.95,
				})
				i += idx + len(value)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(results)
	})
	return srv.URL
}

func decodeChatSSE(t *testing.T, body string) *core.ChatResponse {
	t.Helper()
	codec := streaming.ChatCodec()
	var scanner streaming.EventScanner
	var events []streaming.Event
	seq := 0
	for _, raw := range append(scanner.Feed([]byte(body)), scanner.Flush()...) {
		if raw.Comment {
			continue
		}
		events = append(events, codec.Decode(raw, seq))
		seq++
	}
	resp, err := streaming.AssembleChatResponse(events)
	require.NoError(t, err)
	return resp
}

// Regression test for GHSA-5f73-68j7-9rg4: with default Presidio settings in
// prompt and stream phases, a non-text chunk arriving in the middle of a
// split placeholder or PII value must neither prevent restoring the
// placeholder nor allow new PII to leak unmasked.
func TestChatStreamPresidioWithInterleavedNonTextChunks(t *testing.T) {
	analyzerURL := multiEntityAnalyzer(t, map[string]string{
		"John Smith":             "PERSON",
		"peter.king@example.org": "EMAIL_ADDRESS",
	})
	cfg, err := json.Marshal(map[string]any{
		"analyzer_url": analyzerURL,
		"restore":      true,
		"entities":     []string{"PERSON", "EMAIL_ADDRESS"},
	})
	require.NoError(t, err)

	azureFilter := `data: {"id":"","object":"","created":0,"model":"","choices":[{"index":0,"finish_reason":null,"content_filter_results":{"hate":{"filtered":false,"severity":"safe"}},"content_filter_offsets":{"check_offset":44,"start_offset":44,"end_offset":198}}],"usage":null}` + "\n\n"
	interleaved := []struct {
		name  string
		chunk string
	}{
		{name: "azure content filter annotation", chunk: azureFilter},
		{name: "empty content chunk", chunk: `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":""},"finish_reason":null}]}` + "\n\n"},
		{name: "usage only chunk", chunk: `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":5,"total_tokens":10}}` + "\n\n"},
		{name: "mistral inline citation chunk", chunk: `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"mistral-large","choices":[{"index":0,"delta":{"content":"","mistral_content_chunks":[{"type":"reference","reference_ids":[0]}]},"finish_reason":null}]}` + "\n\n"},
		{name: "google extra_content chunk", chunk: `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gemini-2.5-pro","choices":[{"index":0,"delta":{"content":"","extra_content":{"google":{}}},"finish_reason":null}]}` + "\n\n"},
		{name: "other choice finish", chunk: `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":1,"delta":{"content":"Done."},"finish_reason":null}]}` + "\n\n" +
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":1,"delta":{},"finish_reason":"stop"}]}` + "\n\n"},
	}

	for _, tc := range interleaved {
		t.Run("content/"+tc.name, func(t *testing.T) {
			chains := newGuardrailChains(t, nil, []guardrails.StepReference{
				{Ref: "pii-prompt", Phase: pluginapi.KindPrompt, Step: 1},
				{Ref: "pii-stream", Phase: pluginapi.KindStream, Step: 1},
			}, nil,
				guardrails.Definition{Name: "pii-prompt", Type: "presidio", Config: cfg},
				guardrails.Definition{Name: "pii-stream", Type: "presidio", Config: cfg})

			streamData := `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"Dear <PERS"},"finish_reason":null}]}` + "\n\n" +
				tc.chunk +
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"ON_1>, hello. Ask peter.king@exam"},"finish_reason":null}]}` + "\n\n" +
				tc.chunk +
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"content":"ple.org."},"finish_reason":null}]}` + "\n\n" +
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
				"data: [DONE]\n\n"

			inner := &capturingProvider{
				supportedModels: []string{"gpt-4o"},
				streamData:      streamData,
			}
			handler := phaseHandler(t, inner, chains)
			rec := doChat(t, handler, `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"Write to John Smith."}]}`)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			require.NotNil(t, inner.capturedChatReq)
			assert.Equal(t, "Write to <PERSON_1>.", core.ExtractTextContent(inner.capturedChatReq.Messages[0].Content))

			rawOut := rec.Body.String()
			assert.NotContains(t, rawOut, "<PERSON_1>")
			assert.NotContains(t, rawOut, "peter.king@example.org")

			resp := decodeChatSSE(t, rawOut)
			assert.Equal(t, "Dear John Smith, hello. Ask <EMAIL_ADDRESS_1>.", resp.Choices[0].Message.Content)
		})

		t.Run("tool_calls/"+tc.name, func(t *testing.T) {
			chains := newGuardrailChains(t, nil, []guardrails.StepReference{
				{Ref: "pii-prompt", Phase: pluginapi.KindPrompt, Step: 1},
				{Ref: "pii-stream", Phase: pluginapi.KindStream, Step: 1},
			}, nil,
				guardrails.Definition{Name: "pii-prompt", Type: "presidio", Config: cfg},
				guardrails.Definition{Name: "pii-stream", Type: "presidio", Config: cfg})

			streamData := `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"email","arguments":"{\"recipient\":\"<PERS"}}]},"finish_reason":null}]}` + "\n\n" +
				tc.chunk +
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ON_1>\",\"cc\":\"peter.king@exam"}}]},"finish_reason":null}]}` + "\n\n" +
				tc.chunk +
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ple.org\"}"}}]},"finish_reason":null}]}` + "\n\n" +
				`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
				"data: [DONE]\n\n"

			inner := &capturingProvider{
				supportedModels: []string{"gpt-4o"},
				streamData:      streamData,
			}
			handler := phaseHandler(t, inner, chains)
			rec := doChat(t, handler, `{"model":"gpt-4o","stream":true,"messages":[{"role":"user","content":"Write to John Smith."}]}`)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			rawOut := rec.Body.String()
			assert.NotContains(t, rawOut, "<PERSON_1>")
			assert.NotContains(t, rawOut, "peter.king@example.org")

			resp := decodeChatSSE(t, rawOut)
			require.Len(t, resp.Choices[0].Message.ToolCalls, 1)
			assert.Equal(t, `{"recipient":"John Smith","cc":"<EMAIL_ADDRESS_1>"}`, resp.Choices[0].Message.ToolCalls[0].Function.Arguments)
		})
	}
}

func TestMessagesStreamPresidioMultiToolCallOrdering(t *testing.T) {
	analyzerURL := multiEntityAnalyzer(t, map[string]string{
		"John Smith":             "PERSON",
		"peter.king@example.org": "EMAIL_ADDRESS",
	})
	cfg, err := json.Marshal(map[string]any{
		"analyzer_url": analyzerURL,
		"restore":      true,
		"entities":     []string{"PERSON", "EMAIL_ADDRESS"},
	})
	require.NoError(t, err)

	chains := newGuardrailChains(t, nil, []guardrails.StepReference{
		{Ref: "pii-prompt", Phase: pluginapi.KindPrompt, Step: 1},
		{Ref: "pii-stream", Phase: pluginapi.KindStream, Step: 1},
	}, nil,
		guardrails.Definition{Name: "pii-prompt", Type: "presidio", Config: cfg},
		guardrails.Definition{Name: "pii-stream", Type: "presidio", Config: cfg})

	streamData := `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"claude-test","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"email","arguments":""}}]},"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"claude-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"to\":\"<PERSON_1>\"}"}}]},"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"claude-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"cc","arguments":""}}]},"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"claude-test","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"addr\":\"peter.king@example.org\"}"}}]},"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"claude-test","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}` + "\n\n" +
		"data: [DONE]\n\n"

	inner := &capturingProvider{
		supportedModels: []string{"claude-test"},
		providerTypes:   map[string]string{"claude-test": "openai"},
		streamData:      streamData,
	}
	handler := phaseHandler(t, inner, chains)
	c, rec := echotest.Post(t, "/v1/messages", `{"model":"claude-test","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"Write to John Smith."}]}`)
	require.NoError(t, handler.Messages(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	stopped := map[int]bool{}
	openIndex := -1
	inputs := map[int]string{}
	for line := range strings.SplitSeq(rec.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var ev struct {
			Type  string            `json:"type"`
			Index int               `json:"index"`
			Delta map[string]string `json:"delta"`
		}
		require.NoError(t, json.Unmarshal([]byte(data), &ev), data)
		switch ev.Type {
		case "content_block_start":
			require.Equal(t, -1, openIndex)
			require.False(t, stopped[ev.Index])
			openIndex = ev.Index
		case "content_block_delta":
			require.Equal(t, openIndex, ev.Index, "delta emitted for closed or inactive block: %s", rec.Body.String())
			require.False(t, stopped[ev.Index])
			inputs[ev.Index] += ev.Delta["partial_json"]
		case "content_block_stop":
			require.Equal(t, openIndex, ev.Index)
			stopped[ev.Index] = true
			openIndex = -1
		}
	}
	assert.Equal(t, -1, openIndex)
	assert.Equal(t, `{"to":"John Smith"}`, inputs[0])
	assert.Equal(t, `{"addr":"<EMAIL_ADDRESS_1>"}`, inputs[1])
}
