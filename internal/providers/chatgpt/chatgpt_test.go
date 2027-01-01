package chatgpt

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

// codexSSE is a minimal Codex-backend stream: one text delta and the terminal
// response.completed envelope.
const codexSSE = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","model":"gpt-5.6-terra"}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","delta":"ok"}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-5.6-terra","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":4,"output_tokens":1,"total_tokens":5}}}` + "\n\n" +
	"data: [DONE]\n\n"

// tokenWithAccount builds an unsigned JWT carrying the ChatGPT account claim.
func tokenWithAccount(t *testing.T, accountID string) string {
	return jwtWithExp(t, accountID, 1787235658)
}

// jwtWithExp builds an unsigned JWT carrying the ChatGPT account claim and the
// expiry a test needs.
func jwtWithExp(t *testing.T, accountID string, exp int64) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		accountIDClaim: map[string]string{"chatgpt_account_id": accountID},
		"exp":          exp,
	})
	require.NoError(t, err)

	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"none"}`)) + "." + enc(payload) + ".sig"
}

func TestRegistration_TypeIsChatGPT(t *testing.T) {
	assert.Equal(t, "chatgpt", Registration.Type)
	assert.NotNil(t, Registration.New)
	assert.Equal(t, defaultBaseURL, Registration.Discovery.DefaultBaseURL)
}

// TestStreamResponses_SendsCodexDialect locks the wire contract: the ChatGPT
// Codex backend requires stream/store pinned, rejects public Responses
// parameters it does not implement, and needs a list-shaped input.
func TestStreamResponses_SendsCodexDialect(t *testing.T) {
	srv, capture := providertest.SSEServer(t, codexSSE)
	token := tokenWithAccount(t, "acct-123")
	provider := newTestProvider(token, srv.URL, srv.Client(), llmclient.Hooks{})

	temperature := 0.7
	maxTokens := 128
	stream, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{
		Model:                "gpt-5.6-terra",
		Input:                "Reply with exactly ok",
		Instructions:         "You are Codex.",
		Temperature:          &temperature,
		MaxOutputTokens:      &maxTokens,
		PreviousResponseID:   "resp_prev",
		Truncation:           "auto",
		User:                 "someone",
		PromptCacheRetention: "24h",
		Metadata:             map[string]string{"a": "b"},
		Include:              []string{"reasoning.encrypted_content"},
		Reasoning:            &core.Reasoning{Effort: "low"},
	})
	require.NoError(t, err)

	defer func() { _ = stream.Close() }()
	_, err = io.ReadAll(stream)
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, "/responses", sent.Path)
	assert.Equal(t, "Bearer "+token, sent.Header.Get("Authorization"))
	assert.Equal(t, "acct-123", sent.Header.Get("chatgpt-account-id"))

	gotBody := sent.JSON(t)
	streamed, _ := gotBody["stream"].(bool)
	assert.True(t, streamed)
	require.Contains(t, gotBody, "store")
	stored, _ := gotBody["store"].(bool)
	assert.False(t, stored)
	assert.Equal(t, "You are Codex.", gotBody["instructions"])

	for _, field := range []string{"temperature", "max_output_tokens", "previous_response_id", "truncation", "user", "metadata", "top_p", "service_tier", "prompt_cache_retention"} {
		assert.NotContains(t, gotBody, field, "%s must not be sent to the Codex backend", field)
	}
	input, ok := gotBody["input"].([]any)
	require.True(t, ok)
	require.Len(t, input, 1)

	msg, _ := input[0].(map[string]any)
	assert.Equal(t, "user", msg["role"])
	assert.Equal(t, "message", msg["type"])

	// The Responses API spells input content "input_text"; core.ContentPart
	// would have rewritten it to the Chat Completions "text".
	parts, ok := msg["content"].([]any)
	require.True(t, ok)
	require.Len(t, parts, 1)

	part, _ := parts[0].(map[string]any)
	assert.Equal(t, "input_text", part["type"])
	assert.Equal(t, "Reply with exactly ok", part["text"])
}

func TestStreamResponses_PreservesEmptyToolOutput(t *testing.T) {
	srv, capture := providertest.SSEServer(t, codexSSE)
	provider := newTestProvider(tokenWithAccount(t, "acct-123"), srv.URL, srv.Client(), llmclient.Hooks{})

	var req core.ResponsesRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"model": "gpt-5.6-terra",
		"stream": true,
		"input": [
			{"type":"function_call","call_id":"call_test","name":"example_tool","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_test","output":""}
		]
	}`), &req))

	stream, err := provider.StreamResponses(t.Context(), &req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.Close() })
	body, err := io.ReadAll(stream)
	require.NoError(t, err)
	assert.Contains(t, string(body), "event: response.completed")

	input, ok := capture.Last(t).JSON(t)["input"].([]any)
	require.True(t, ok)
	require.Len(t, input, 2)
	assert.Equal(t, map[string]any{
		"type": "function_call_output", "call_id": "call_test", "output": "",
	}, input[1])
}

func TestStreamResponses_PreservesStructuredToolOutputParts(t *testing.T) {
	srv, capture := providertest.SSEServer(t, codexSSE)
	provider := newTestProvider(tokenWithAccount(t, "acct-123"), srv.URL, srv.Client(), llmclient.Hooks{})

	var req core.ResponsesRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"model": "gpt-6.1-terra",
		"stream": true,
		"input": [
			{"type":"message","role":"user","content":"What is written in the picture?"},
			{"type":"function_call","call_id":"call_1","name":"vision_analyze","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":[
				{"type":"input_text","text":"Image loaded."},
				{"type":"input_image","image_url":"data:image/jpeg;base64,/9j/4AAQ"}
			]}
		]
	}`), &req))

	stream, err := provider.StreamResponses(t.Context(), &req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.Close() })
	_, err = io.ReadAll(stream)
	require.NoError(t, err)

	input, ok := capture.Last(t).JSON(t)["input"].([]any)
	require.True(t, ok)
	require.Len(t, input, 3)
	toolOutput, ok := input[2].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "function_call_output", toolOutput["type"])
	assert.Equal(t, "call_1", toolOutput["call_id"])
	assert.Equal(t, []any{
		map[string]any{"type": "input_text", "text": "Image loaded."},
		map[string]any{"type": "input_image", "image_url": "data:image/jpeg;base64,/9j/4AAQ"},
	}, toolOutput["output"])
}

// TestStreamResponses_AdaptsReplayedReasoningItems covers a failover onto
// chatgpt mid-conversation: reasoning items produced by another provider
// carry reasoning_text content, which the Codex backend rejects (reasoning
// content is capped at length zero). A native item keeps its encrypted
// replay state on same-provider turns, strips foreign encrypted_content on
// cross-provider failover, keeps summary-backed items, and drops empty
// foreign echoes instead of failing the request.
func TestStreamResponses_AdaptsReplayedReasoningItems(t *testing.T) {
	srv, capture := providertest.SSEServer(t, codexSSE)
	provider := newTestProvider(tokenWithAccount(t, "acct-123"), srv.URL, srv.Client(), llmclient.Hooks{})

	var req core.ResponsesRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"model": "gpt-5.6-terra",
		"stream": true,
		"input": [
			{"id":"rs_foreign","type":"reasoning","summary":[],"content":[{"type":"reasoning_text","text":"thinking from another provider"}]},
			{"id":"rs_native","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"gAAA","content":[{"type":"reasoning_text","text":"raw"}],"extra_content":{"google":{"thought_signature":"sig"}}},
			{"id":"rs_summary","type":"reasoning","summary":[{"type":"summary_text","text":"summary only"}],"content":[{"type":"reasoning_text","text":"raw"}]},
			{"id":"rs_enc_only","type":"reasoning","summary":[],"encrypted_content":"gBBB"},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}
		]
	}`), &req))

	// Primary turn on chatgpt keeps own encrypted_content while stripping content & extra_content.
	stream, err := provider.StreamResponses(t.Context(), &req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stream.Close() })
	_, err = io.ReadAll(stream)
	require.NoError(t, err)

	input, ok := capture.Last(t).JSON(t)["input"].([]any)
	require.True(t, ok)
	require.Len(t, input, 5, "the empty foreign reasoning echo must be dropped, input = %v", input)

	native, _ := input[0].(map[string]any)
	assert.Equal(t, "reasoning", native["type"])
	assert.Equal(t, "rs_native", native["id"])
	assert.Equal(t, "gAAA", native["encrypted_content"])
	assert.NotContains(t, native, "content", "reasoning content must not reach the Codex backend")
	assert.NotContains(t, native, "extra_content", "foreign replay state must not reach the Codex backend")
	summary, _ := native["summary"].([]any)
	require.Len(t, summary, 1)
	assert.Equal(t, map[string]any{"type": "summary_text", "text": "plan"}, summary[0])

	summaryOnly, _ := input[1].(map[string]any)
	assert.Equal(t, "rs_summary", summaryOnly["id"])
	assert.NotContains(t, summaryOnly, "content")

	// Cross-provider failover onto chatgpt strips foreign encrypted_content proactively.
	failoverCtx := core.WithCrossProviderFailover(t.Context(), true)
	failoverStream, err := provider.StreamResponses(failoverCtx, &req)
	require.NoError(t, err)
	t.Cleanup(func() { _ = failoverStream.Close() })
	_, err = io.ReadAll(failoverStream)
	require.NoError(t, err)

	failoverInput, ok := capture.Last(t).JSON(t)["input"].([]any)
	require.True(t, ok)
	require.Len(t, failoverInput, 4, "rs_enc_only has no summary once encrypted_content is stripped")
	failoverReasoning, _ := failoverInput[0].(map[string]any)
	assert.Equal(t, "rs_native", failoverReasoning["id"])
	assert.NotContains(t, failoverReasoning, "encrypted_content")
	assert.NotContains(t, failoverReasoning, "content")

	// The caller's request is not mutated: adaptation happens on the copy
	// sent upstream, so a retry on another provider still sees the original.
	elements, ok := req.Input.([]core.ResponsesInputElement)
	require.True(t, ok)
	require.Len(t, elements, 6)
	assert.Contains(t, string(elements[1].Raw), `"reasoning_text"`)
}

func TestStreamResponses_RetriesOnInvalidEncryptedContent(t *testing.T) {
	calls := 0
	srv, capture := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"The encrypted content could not be verified.","type":"invalid_request_error","code":"invalid_encrypted_content"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, codexSSE)
	})

	provider := newTestProvider(tokenWithAccount(t, "acct-123"), srv.URL, srv.Client(), llmclient.Hooks{})
	var req core.ResponsesRequest
	require.NoError(t, json.Unmarshal([]byte(`{
		"model": "gpt-5.6-terra",
		"input": [
			{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"gFOREIGN"},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}
		]
	}`), &req))

	ctx := core.WithIdempotencyKey(t.Context(), "idem-chatgpt-1")
	resp, err := provider.Responses(ctx, &req)
	require.NoError(t, err)
	assert.Equal(t, "completed", resp.Status)

	recorded := capture.All()
	require.Len(t, recorded, 2)
	assert.Equal(t, "idem-chatgpt-1", recorded[0].Header.Get("Idempotency-Key"))
	assert.Empty(t, recorded[1].Header.Get("Idempotency-Key"), "body-changing retry must not reuse caller Idempotency-Key")

	firstInput := recorded[0].JSON(t)["input"].([]any)
	assert.Contains(t, firstInput[0].(map[string]any), "encrypted_content")
	secondInput := recorded[1].JSON(t)["input"].([]any)
	assert.NotContains(t, secondInput[0].(map[string]any), "encrypted_content")
}

func TestNormalizeInput_ZeroAllocOnCleanNativeHistory(t *testing.T) {
	var history any = []core.ResponsesInputElement{
		{Type: "message", Role: "user", Content: "first"},
		{Type: "reasoning", Raw: json.RawMessage(`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"gAAAAABm1234567890"}`)},
		{Type: "message", Role: "assistant", Content: "reply"},
		{Type: "message", Role: "user", Content: "second"},
	}
	allocs := testing.AllocsPerRun(100, func() {
		out, err := normalizeInput(history, false)
		if err != nil || out == nil {
			panic("unexpected error")
		}
	})
	assert.Zero(t, allocs)
}

func TestNewUpstreamRequest_ValidatesAndPassesThroughInput(t *testing.T) {
	_, err := newUpstreamRequest(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra"}, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "responses input is required")

	value := 42
	upstream, err := newUpstreamRequest(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: value}, false)
	require.NoError(t, err)
	assert.Equal(t, value, upstream.Input)
}

// TestStreamResponses_ForwardsPromptCacheAffinity covers the cache signals the
// Codex CLI sends: prompt_cache_key in the body and the session-id header.
// The backend routes its cache on the header, so a client key without a
// detected session must reach the header too.
func TestStreamResponses_ForwardsPromptCacheAffinity(t *testing.T) {
	longSession := strings.Repeat("s", maxPromptCacheKeyLength+1)
	tests := []struct {
		name       string
		session    string
		extras     map[string]json.RawMessage
		wantKey    string
		wantHeader string
	}{
		{
			name:       "client key wins over the session",
			session:    "sess-1",
			extras:     map[string]json.RawMessage{"prompt_cache_key": json.RawMessage(`"pck_client"`)},
			wantKey:    "pck_client",
			wantHeader: "sess-1",
		},
		{
			name:       "session stands in for a missing key",
			session:    "sess-1",
			wantKey:    "sess-1",
			wantHeader: "sess-1",
		},
		{
			name:       "null key counts as missing",
			session:    "sess-1",
			extras:     map[string]json.RawMessage{"prompt_cache_key": json.RawMessage(`null`)},
			wantKey:    "sess-1",
			wantHeader: "sess-1",
		},
		{
			name:       "session too long for a key is sent only as a header",
			session:    longSession,
			wantHeader: longSession,
		},
		{
			name:       "client key without a session is also the header",
			extras:     map[string]json.RawMessage{"prompt_cache_key": json.RawMessage(`"pck_client"`)},
			wantKey:    "pck_client",
			wantHeader: "pck_client",
		},
		{
			name:    "client key with a line break stays out of the header",
			extras:  map[string]json.RawMessage{"prompt_cache_key": json.RawMessage(`"pck\r\nX-Injected: 1"`)},
			wantKey: "pck\r\nX-Injected: 1",
		},
		{
			name: "no key and no session sends neither",
		},
		{
			name: "unlisted extras stay dropped",
			extras: map[string]json.RawMessage{
				"prompt_cache_key":        json.RawMessage(`"pck_client"`),
				"prompt_cache_options":    json.RawMessage(`{"mode":"explicit"}`),
				"some_future_param":       json.RawMessage(`true`),
				"prompt_cache_breakpoint": json.RawMessage(`{"mode":"explicit"}`),
			},
			wantKey:    "pck_client",
			wantHeader: "pck_client",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, capture := providertest.SSEServer(t, codexSSE)
			provider := newTestProvider(tokenWithAccount(t, "acct-123"), srv.URL, srv.Client(), llmclient.Hooks{})

			ctx := context.Background()
			if tt.session != "" {
				ctx = core.WithSessionID(ctx, tt.session)
			}
			stream, err := provider.StreamResponses(ctx, &core.ResponsesRequest{
				Model:       "gpt-5.6-terra",
				Input:       "hi",
				ExtraFields: core.UnknownJSONFieldsFromMap(tt.extras),
			})
			require.NoError(t, err)
			defer func() { _ = stream.Close() }()
			_, err = io.ReadAll(stream)
			require.NoError(t, err)

			sent := capture.Last(t)
			assert.Equal(t, tt.wantHeader, sent.Header.Get(sessionHeader))
			body := sent.JSON(t)
			if tt.wantKey == "" {
				assert.NotContains(t, body, "prompt_cache_key")
			} else {
				assert.Equal(t, tt.wantKey, body["prompt_cache_key"])
			}
			for _, field := range []string{"prompt_cache_options", "prompt_cache_breakpoint", "some_future_param"} {
				assert.NotContains(t, body, field)
			}
		})
	}
}

// TestResponses_CollapsesUpstreamStream covers the non-streaming path: the
// backend refuses stream:false, so GoModel streams and returns the final object.
func TestResponses_CollapsesUpstreamStream(t *testing.T) {
	srv, _ := providertest.SSEServer(t, codexSSE)
	provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})
	resp, err := provider.Responses(context.Background(), &core.ResponsesRequest{
		Model: "gpt-5.6-terra",
		Input: []core.ResponsesInputElement{{Type: "message", Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "completed", resp.Status)
	assert.Equal(t, "resp_1", resp.ID)
	require.Len(t, resp.Output, 1)
	require.Len(t, resp.Output[0].Content, 1)
	assert.Equal(t, "ok", resp.Output[0].Content[0].Text)
	require.NotNil(t, resp.Usage)
	assert.Equal(t, 5, resp.Usage.TotalTokens)
}

// TestResponses_FillsOutputFromStreamedItems covers the backend's real shape:
// response.completed carries an empty output list and the items arrive only as
// response.output_item.done events, which the collapsed response must keep in
// output_index order.
func TestResponses_FillsOutputFromStreamedItems(t *testing.T) {
	sse := "event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","annotations":[],"text":"QA_OK"}]}}` + "\n\n" +
		"event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"gAAA"}}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-5.6-luna","output":[],"usage":{"input_tokens":13,"output_tokens":8,"total_tokens":21}}}` + "\n\n" +
		"data: [DONE]\n\n"
	srv, _ := providertest.SSEServer(t, sse)
	provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})

	resp, err := provider.Responses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-luna", Input: "hi"})
	require.NoError(t, err)
	require.Len(t, resp.Output, 2)
	assert.Equal(t, "reasoning", resp.Output[0].Type)
	assert.Equal(t, "message", resp.Output[1].Type)
	require.Len(t, resp.Output[1].Content, 1)
	assert.Equal(t, "QA_OK", resp.Output[1].Content[0].Text)
	require.NotNil(t, resp.Usage)
	assert.Equal(t, 21, resp.Usage.TotalTokens)

	body, err := json.Marshal(resp.Output[0])
	require.NoError(t, err)
	assert.Contains(t, string(body), `"encrypted_content":"gAAA"`)
}

// TestResponses_KeepsEmptyOutputArray keeps a response with no output items
// serialized as "output":[], not null, so clients can iterate it.
func TestResponses_KeepsEmptyOutputArray(t *testing.T) {
	sse := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-5.6-luna","output":[]}}` + "\n\n" +
		"data: [DONE]\n\n"
	srv, _ := providertest.SSEServer(t, sse)
	provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})

	resp, err := provider.Responses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-luna", Input: "hi"})
	require.NoError(t, err)
	body, err := json.Marshal(resp)
	require.NoError(t, err)
	assert.Contains(t, string(body), `"output":[]`)
}

// TestResponses_ReportsCachedTokens keeps the backend's prompt-cache hits
// visible: usage records and the dashboard read cached_tokens from the
// collapsed response, so dropping it would hide a cache regression.
func TestResponses_ReportsCachedTokens(t *testing.T) {
	sse := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-5.6-terra","output":[],"usage":{"input_tokens":19228,"input_tokens_details":{"cached_tokens":18176},"output_tokens":1,"total_tokens":19229}}}` + "\n\n" +
		"data: [DONE]\n\n"
	srv, _ := providertest.SSEServer(t, sse)
	provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})

	resp, err := provider.Responses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
	require.NoError(t, err)
	require.NotNil(t, resp.Usage)
	require.NotNil(t, resp.Usage.PromptTokensDetails)
	assert.Equal(t, 19228, resp.Usage.InputTokens)
	assert.Equal(t, 18176, resp.Usage.PromptTokensDetails.CachedTokens)
}

// TestResponses_TruncatedStreamIsAnError guards the non-streaming path against
// serving a stream that stopped early as an empty but successful answer: only a
// terminal lifecycle event may produce a response. Not to be confused with the
// response.incomplete terminal event, which is a legitimate response.
func TestResponses_TruncatedStreamIsAnError(t *testing.T) {
	created := "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","model":"gpt-5.6-terra"}}` + "\n\n"

	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "no events at all", body: "data: [DONE]\n\n", want: "ended before completion"},
		{name: "stream cut after response.created", body: created, want: "ended before completion"},
		{
			name: "upstream error event",
			body: created + "event: error\n" +
				`data: {"type":"error","code":"server_error","message":"upstream exploded"}` + "\n\n",
			want: "upstream exploded",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := providertest.SSEServer(t, tc.body)
			provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})
			_, err := provider.Responses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// TestResponses_NonSuccessTerminalIsReturnedAsAResponse mirrors what the
// Responses API returns for a non-streaming call: a generation that failed or
// stopped short is a response whose status says so, not a transport error.
func TestResponses_NonSuccessTerminalIsReturnedAsAResponse(t *testing.T) {
	tests := []struct {
		name       string
		event      string
		payload    string
		wantStatus string
		wantError  string // upstream error message the response must carry, "" for none
	}{
		{
			name:       "failed",
			event:      "response.failed",
			payload:    `{"type":"response.failed","response":{"id":"resp_1","object":"response","status":"failed","model":"gpt-5.6-terra","error":{"code":"server_error","message":"boom"}}}`,
			wantStatus: "failed",
			wantError:  "boom",
		},
		{
			name:       "incomplete",
			event:      "response.incomplete",
			payload:    `{"type":"response.incomplete","response":{"id":"resp_1","object":"response","status":"incomplete","model":"gpt-5.6-terra","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`,
			wantStatus: "incomplete",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := providertest.SSEServer(t, "event: "+tc.event+"\ndata: "+tc.payload+"\n\n")
			provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})
			resp, err := provider.Responses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
			require.NoError(t, err)
			assert.Equal(t, tc.wantStatus, resp.Status)
			if tc.wantError == "" {
				assert.Nil(t, resp.Error)
				return
			}
			require.NotNil(t, resp.Error)
			assert.Equal(t, tc.wantError, resp.Error.Message)
		})
	}
}

func TestStreamResponses_RequiresToken(t *testing.T) {
	provider := newTestProvider("", "http://example.invalid", http.DefaultClient, llmclient.Hooks{})
	_, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CHATGPT_API_KEY")
}

func TestListModels(t *testing.T) {
	tests := []struct {
		name       string
		configured []string
		want       []string
	}{
		{name: "defaults", want: defaultModels},
		{name: "configured override", configured: []string{"gpt-5.6-terra"}, want: []string{"gpt-5.6-terra"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			provider := New(providers.ProviderConfig{APIKey: "token"}, providers.ProviderOptions{Models: tc.configured})
			resp, err := provider.ListModels(context.Background())
			require.NoError(t, err)
			require.Len(t, resp.Data, len(tc.want))
			for i, model := range resp.Data {
				assert.Equal(t, tc.want[i], model.ID, "model[%d]", i)
			}
		})
	}
}

// TestUnsupportedSurfaces checks that surfaces the Codex backend does not
// implement report a capability gap (501) rather than a malformed request.
func TestUnsupportedSurfaces(t *testing.T) {
	provider := New(providers.ProviderConfig{APIKey: "token"}, providers.ProviderOptions{}).(*Provider)
	calls := map[string]func() error{
		"Embeddings": func() error {
			_, err := provider.Embeddings(context.Background(), &core.EmbeddingRequest{Model: "gpt-5.6-terra"})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()
			require.Error(t, err)

			var gatewayErr *core.GatewayError
			require.ErrorAs(t, err, &gatewayErr)
			assert.Equal(t, http.StatusNotImplemented, gatewayErr.StatusCode)

			// The code is the programmatic half of the contract: callers
			// branch on it to tell a capability gap from a bad request.
			require.NotNil(t, gatewayErr.Code)
			assert.Equal(t, unsupportedOperationCode, *gatewayErr.Code)
		})
	}
}

// TestChatCompletion_ViaResponsesTranslation pins the wiring: the Codex
// backend has no chat endpoint, so a chat request must reach /responses
// through the OpenAI chat->Responses translation with the Codex dialect
// (stream/store) pinned, and come back as a chat completion.
func TestChatCompletion_ViaResponsesTranslation(t *testing.T) {
	srv, capture := providertest.SSEServer(t, codexSSE)
	provider := newTestProvider(tokenWithAccount(t, "acct-123"), srv.URL, srv.Client(), llmclient.Hooks{})

	resp, err := provider.ChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "gpt-5.6-terra",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, "/responses", sent.Path)
	gotBody := sent.JSON(t)
	streamed, _ := gotBody["stream"].(bool)
	assert.True(t, streamed)
	require.Contains(t, gotBody, "store")
	stored, _ := gotBody["store"].(bool)
	assert.False(t, stored)

	require.Len(t, resp.Choices, 1)
	assert.Equal(t, "ok", resp.Choices[0].Message.Content)
	assert.Equal(t, "stop", resp.Choices[0].FinishReason)
}

// TestStreamChatCompletion_ViaResponsesTranslation pins the streaming wiring:
// the translated request still targets /responses and the Codex event stream
// is served back to the client as chat completion chunks.
func TestStreamChatCompletion_ViaResponsesTranslation(t *testing.T) {
	srv, capture := providertest.SSEServer(t, codexSSE)
	provider := newTestProvider(tokenWithAccount(t, "acct-123"), srv.URL, srv.Client(), llmclient.Hooks{})

	stream, err := provider.StreamChatCompletion(context.Background(), &core.ChatRequest{
		Model:         "gpt-5.6-terra",
		Messages:      []core.Message{{Role: "user", Content: "hi"}},
		StreamOptions: &core.StreamOptions{IncludeUsage: true},
	})
	require.NoError(t, err)
	defer func() { _ = stream.Close() }()

	body, err := io.ReadAll(stream)
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, "/responses", sent.Path)

	out := string(body)
	assert.True(t, strings.HasPrefix(out, "data: {"), "stream must open with a chat chunk, got %q", out)
	assert.Contains(t, out, `"object":"chat.completion.chunk"`)
	assert.Contains(t, out, `"total_tokens":5`, "IncludeUsage request must surface the upstream usage, got %q", out)
	assert.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"), "stream must end with [DONE], got %q", out)
}

func TestAccountIDFromToken(t *testing.T) {
	tests := []struct {
		name  string
		token string
		want  string
	}{
		{name: "chatgpt token", token: tokenWithAccount(t, "acct-9"), want: "acct-9"},
		{name: "not a jwt", token: "sk-plain-key", want: ""},
		{name: "jwt without claim", token: "e30.e30.sig", want: ""},
		{name: "undecodable payload", token: "e30.!!!.sig", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, accountIDFromToken(tc.token))
		})
	}
}

func TestTokenSource_RefreshesExpiredAccessToken(t *testing.T) {
	expired := jwtWithExp(t, "acct-old", 1)
	refreshed := jwtWithExp(t, "acct-new", 1787235658)
	srv, capture := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"`+refreshed+`","refresh_token":"new-refresh"}`)
	})
	source := newTokenSource(providers.ProviderConfig{
		APIKey:       expired,
		RefreshToken: "old-refresh",
	}, providers.ProviderOptions{Name: "chatgpt"})
	source.endpoint = srv.URL + "/oauth/token"

	var updates []string
	source.tokenUpdate = func(_ context.Context, name, accessToken, refreshToken string) error {
		updates = append(updates, name+"\x1f"+accessToken+"\x1f"+refreshToken)
		return nil
	}

	token, err := source.Token(context.Background(), false)
	require.NoError(t, err)
	assert.Equal(t, refreshed, token)
	assert.Equal(t, refreshed, source.access)
	assert.Equal(t, "new-refresh", source.refresh)
	require.Len(t, updates, 1)
	assert.Equal(t, "chatgpt\x1f"+refreshed+"\x1fnew-refresh", updates[0])

	sent := capture.Last(t)
	assert.Equal(t, "/oauth/token", sent.Path)
	assert.Equal(t, codexOAuthClientID, sent.JSON(t)["client_id"])
	assert.Equal(t, "refresh_token", sent.JSON(t)["grant_type"])
	assert.Equal(t, "old-refresh", sent.JSON(t)["refresh_token"])
}

func TestStreamResponses_RefreshesAfterUnauthorized(t *testing.T) {
	valid := tokenWithAccount(t, "acct-old")
	refreshed := jwtWithExp(t, "acct-new", 1787235658)
	srv, capture := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"`+refreshed+`","refresh_token":"new-refresh"}`)
		case "/responses":
			if r.Header.Get("Authorization") == "Bearer "+valid {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"message":"expired"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, codexSSE)
		default:
			http.NotFound(w, r)
		}
	})
	provider := newTestProvider(valid, srv.URL, srv.Client(), llmclient.Hooks{})
	provider.tokens.refresh = "old-refresh"
	provider.tokens.endpoint = srv.URL + "/oauth/token"

	stream, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
	require.NoError(t, err)
	defer func() { _ = stream.Close() }()
	_, err = io.ReadAll(stream)
	require.NoError(t, err)

	require.Equal(t, 2, capture.Count())
	sent := capture.Last(t)
	assert.Equal(t, "/responses", sent.Path)
	assert.Equal(t, "Bearer "+refreshed, sent.Header.Get("Authorization"))
	assert.Equal(t, "acct-new", sent.Header.Get("chatgpt-account-id"))
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, io.ErrClosedPipe }

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func TestNewTokenSource_UsesFirstAPIKey(t *testing.T) {
	source := newTokenSource(
		providers.ProviderConfig{APIKeys: []string{"from-list", "second"}},
		providers.ProviderOptions{Name: "chatgpt", HTTPClient: &http.Client{}},
	)
	assert.Equal(t, "from-list", source.access)
	assert.NotNil(t, source.client)
}

func TestTokenSource_UsesExistingAccessWithoutRefresh(t *testing.T) {
	source := newTokenSource(providers.ProviderConfig{APIKey: "existing"}, providers.ProviderOptions{Name: "chatgpt"})
	token, err := source.Token(context.Background(), false)
	require.NoError(t, err)
	assert.Equal(t, "existing", token)
	assert.False(t, source.Refreshable())
}

func TestTokenSource_RequiresCredentials(t *testing.T) {
	source := newTokenSource(providers.ProviderConfig{}, providers.ProviderOptions{Name: "chatgpt"})
	_, err := source.Token(context.Background(), false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing ChatGPT access token")
	assert.False(t, source.Refreshable())
}

func TestTokenSource_RefreshTransportFails(t *testing.T) {
	source := newTokenSource(providers.ProviderConfig{RefreshToken: "refresh"}, providers.ProviderOptions{Name: "chatgpt"})
	source.client = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, io.ErrUnexpectedEOF
	})}
	token, err := source.Token(context.Background(), false)
	require.Error(t, err)
	assert.Empty(t, token)
	assert.Contains(t, err.Error(), "failed to refresh ChatGPT token")
}

func TestTokenSource_RefreshBodyReadFails(t *testing.T) {
	source := newTokenSource(providers.ProviderConfig{RefreshToken: "refresh"}, providers.ProviderOptions{Name: "chatgpt"})
	source.client = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(failingReader{})}, nil
	})}
	token, err := source.Token(context.Background(), false)
	require.Error(t, err)
	assert.Empty(t, token)
	assert.Contains(t, err.Error(), "failed to read ChatGPT token refresh response")
}

func TestTokenSource_RefreshErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{name: "upstream rejects token", status: http.StatusUnauthorized, body: `{"error":{"message":"expired"}}`, want: "ChatGPT token refresh failed"},
		{name: "invalid response", status: http.StatusOK, body: "not-json", want: "invalid ChatGPT token refresh response"},
		{name: "missing access token", status: http.StatusOK, body: `{"refresh_token":"new-refresh"}`, want: "returned no access token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			source := newTokenSource(providers.ProviderConfig{RefreshToken: "old-refresh"}, providers.ProviderOptions{Name: "chatgpt"})
			source.endpoint = srv.URL + "/oauth/token"
			token, err := source.Token(context.Background(), false)
			require.Error(t, err)
			assert.Empty(t, token)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestTokenSource_PersistErrorIsReturned(t *testing.T) {
	srv, _ := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"new-access","refresh_token":"new-refresh"}`)
	})
	source := newTokenSource(providers.ProviderConfig{RefreshToken: "old-refresh"}, providers.ProviderOptions{Name: "chatgpt"})
	source.endpoint = srv.URL + "/oauth/token"
	source.tokenUpdate = func(context.Context, string, string, string) error { return io.ErrClosedPipe }

	token, err := source.Token(context.Background(), false)
	require.Error(t, err)
	assert.Empty(t, token)
	assert.Contains(t, err.Error(), "persist refreshed ChatGPT tokens")
	assert.NotContains(t, err.Error(), "new-access")
}

func TestStreamResponses_NilRequest(t *testing.T) {
	provider := New(providers.ProviderConfig{APIKey: "token"}, providers.ProviderOptions{}).(*Provider)
	_, err := provider.StreamResponses(context.Background(), nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "responses request is required")
}

func TestStreamResponses_InputError(t *testing.T) {
	provider := New(providers.ProviderConfig{APIKey: "token"}, providers.ProviderOptions{}).(*Provider)
	_, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "responses input is required")
}

func TestStreamResponses_NonAuthenticationError(t *testing.T) {
	srv, _ := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "boom")
	})
	provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})
	_, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
}

func TestStreamResponses_UnauthorizedWithoutRefresh(t *testing.T) {
	srv, _ := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"expired"}}`)
	})
	provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})
	_, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "expired")
}

func TestStreamResponses_RefreshFailsAfterUnauthorized(t *testing.T) {
	srv, _ := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"refresh rejected"}}`)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"expired"}}`)
	})
	provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})
	provider.tokens.refresh = "old-refresh"
	provider.tokens.endpoint = srv.URL + "/oauth/token"

	_, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ChatGPT token refresh failed")
}

func TestStreamResponses_RetryFailsAfterRefresh(t *testing.T) {
	srv, _ := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"new-access","refresh_token":"new-refresh"}`)
		case "/responses":
			if r.Header.Get("Authorization") == "Bearer token" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"message":"expired"}}`)
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "still failing")
		default:
			http.NotFound(w, r)
		}
	})
	provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})
	provider.tokens.refresh = "old-refresh"
	provider.tokens.endpoint = srv.URL + "/oauth/token"

	_, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "still failing")
}

func TestResponses_StreamError(t *testing.T) {
	srv, _ := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "boom")
	})
	provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})
	_, err := provider.Responses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "boom")
}

func TestSetBaseURL(t *testing.T) {
	provider := New(providers.ProviderConfig{APIKey: "token"}, providers.ProviderOptions{}).(*Provider)
	provider.SetBaseURL("https://example.test/codex")
	assert.Equal(t, "https://example.test/codex", provider.client.BaseURL())
}

func TestAuthHeaders_RequiresToken(t *testing.T) {
	headers, err := authHeaders(" ")
	require.Error(t, err)
	assert.Nil(t, headers)
}

func TestExpFromToken(t *testing.T) {
	valid := expFromToken(tokenWithAccount(t, "acct-1"))
	assert.False(t, valid.IsZero())

	tests := []struct {
		name  string
		token string
	}{
		{name: "not a jwt", token: "sk-plain-key"},
		{name: "invalid payload", token: "e30.!!!.sig"},
		{name: "invalid json", token: base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." + base64.RawURLEncoding.EncodeToString([]byte("Y")) + ".sig"},
		{name: "zero expiry", token: jwtWithExp(t, "acct-1", 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			exp := expFromToken(tt.token)
			assert.True(t, exp.IsZero())
		})
	}
}

func TestAccountIDFromToken_InvalidJSON(t *testing.T) {
	token := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." + base64.RawURLEncoding.EncodeToString([]byte("Y")) + ".sig"
	assert.Empty(t, accountIDFromToken(token))
}

func TestTokenSource_InvalidRefreshEndpoint(t *testing.T) {
	source := newTokenSource(providers.ProviderConfig{RefreshToken: "refresh"}, providers.ProviderOptions{Name: "chatgpt"})
	source.endpoint = "http://invalid\x7f"
	_, err := source.Token(context.Background(), false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid control character")
}

func TestStreamResponses_BlankAccessToken(t *testing.T) {
	provider := newTestProvider("   ", "http://example.invalid", http.DefaultClient, llmclient.Hooks{})
	_, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing ChatGPT access token")
}

func TestStreamResponses_BlankRefreshedToken(t *testing.T) {
	srv, _ := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"   ","refresh_token":"new-refresh"}`)
		case "/responses":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"expired"}}`)
		default:
			http.NotFound(w, r)
		}
	})
	provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})
	provider.tokens.refresh = "old-refresh"
	provider.tokens.endpoint = srv.URL + "/oauth/token"

	_, err := provider.StreamResponses(context.Background(), &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing ChatGPT access token")
}

func TestStreamResponses_RetryKeepsPromptCacheKey(t *testing.T) {
	srv, capture := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"new-access","refresh_token":"new-refresh"}`)
		case "/responses":
			if r.Header.Get("Authorization") == "Bearer token" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"message":"expired"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, codexSSE)
		default:
			http.NotFound(w, r)
		}
	})
	provider := newTestProvider("token", srv.URL, srv.Client(), llmclient.Hooks{})
	provider.tokens.refresh = "old-refresh"
	provider.tokens.endpoint = srv.URL + "/oauth/token"

	request := &core.ResponsesRequest{Model: "gpt-5.6-terra", Input: "hi"}
	request.ExtraFields = core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
		"prompt_cache_key": json.RawMessage(`"pck_client"`),
	})
	stream, err := provider.StreamResponses(context.Background(), request)
	require.NoError(t, err)
	defer func() { _ = stream.Close() }()
	_, err = io.ReadAll(stream)
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, "pck_client", sent.Header.Get("session-id"))
}
