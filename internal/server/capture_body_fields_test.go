package server

import (
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/usage"
)

func TestTakeBodyFields(t *testing.T) {
	big := `"` + strings.Repeat("x", maxCapturedFieldsBytes) + `"`
	deep := strings.Repeat("[", maxCapturedFieldDepth+1) + strings.Repeat("]", maxCapturedFieldDepth+1)
	deepest := strings.Repeat("[", maxCapturedFieldDepth) + strings.Repeat("]", maxCapturedFieldDepth)
	deepestScalar := strings.Repeat("[", maxCapturedFieldDepth) + "0" + strings.Repeat("]", maxCapturedFieldDepth)

	tests := []struct {
		name         string
		fields       []string
		body         string
		wantBody     string
		wantCaptured string
		wantDropped  []string
		wantChanged  bool
		wantErr      bool
	}{
		{name: "no listed field", fields: []string{"app"}, body: `{"model":"m","metadata":{"app":1}}`, wantBody: `{"model":"m","metadata":{"app":1}}`},
		{name: "object value", fields: []string{"app"}, body: `{"model":"m","app":{"session":"s1","step":2,"tags":["a"]}}`, wantBody: `{"model":"m"}`, wantCaptured: `{"app":{"session":"s1","step":2,"tags":["a"]}}`, wantChanged: true},
		{name: "several fields and value types", fields: []string{"app", "trace", "missing", "flag"}, body: `{"trace":"t-1","model":"m","flag":null,"app":[1,true]}`, wantBody: `{"model":"m"}`, wantCaptured: `{"app":[1,true],"trace":"t-1","flag":null}`, wantChanged: true},
		{name: "only top-level fields are taken", fields: []string{"app"}, body: `{"model":"m","metadata":{"app":1},"messages":[{"app":2}]}`, wantBody: `{"model":"m","metadata":{"app":1},"messages":[{"app":2}]}`},
		{name: "escaped key", fields: []string{"app"}, body: `{"model":"m","\u0061pp":1}`, wantBody: `{"model":"m"}`, wantCaptured: `{"app":1}`, wantChanged: true},
		{name: "repeated key is removed and keeps the last value", fields: []string{"app"}, body: `{"app":1,"model":"m","app":2}`, wantBody: `{"model":"m"}`, wantCaptured: `{"app":2}`, wantChanged: true},
		{name: "not an object", fields: []string{"app"}, body: `[{"app":1}]`, wantBody: `[{"app":1}]`},
		{name: "array index is not a field name", fields: []string{"0"}, body: `[1,2]`, wantBody: `[1,2]`},
		{name: "invalid JSON without a listed field is left for the handler", fields: []string{"app"}, body: `{"model":1,`, wantBody: `{"model":1,`},
		{name: "invalid JSON with a listed field", fields: []string{"app"}, body: `{"app":1,`, wantErr: true},
		{name: "malformed member before a listed field", fields: []string{"app"}, body: `{"x":,"app":1}`, wantErr: true},
		{name: "listed field inside a body that is not JSON", fields: []string{"app"}, body: "--b\r\nContent-Disposition: form-data; name=\"request\"\r\n\r\n{\"app\":1}\r\n--b--", wantErr: true},
		{name: "data after the object", fields: []string{"app"}, body: `{"app":1} x`, wantErr: true},
		{name: "sibling nested too deep to decode", fields: []string{"app"}, body: `{"app":1,"x":` + strings.Repeat("[", 11000) + strings.Repeat("]", 11000) + `}`, wantErr: true},
		{name: "HTML characters in the rest of the body are not escaped", fields: []string{"app"}, body: `{"messages":[{"content":"<b>&</b>"}],"app":1}`, wantBody: `{"messages":[{"content":"<b>&</b>"}]}`, wantCaptured: `{"app":1}`, wantChanged: true},
		{name: "oversized value is removed but not stored", fields: []string{"app"}, body: `{"model":"m","app":` + big + `}`, wantBody: `{"model":"m"}`, wantDropped: []string{"app"}, wantChanged: true},
		{name: "fields share one size limit in listed order", fields: []string{"small", "app", "other"}, body: `{"other":2,"app":` + big[:maxCapturedFieldsBytes-1] + `","small":1}`, wantBody: `{}`, wantCaptured: `{"small":1,"other":2}`, wantDropped: []string{"app"}, wantChanged: true},
		{name: "value at the depth limit", fields: []string{"app"}, body: `{"app":` + deepest + `}`, wantBody: `{}`, wantCaptured: `{"app":` + deepest + `}`, wantChanged: true},
		{name: "value past the depth limit", fields: []string{"app"}, body: `{"app":` + deep + `}`, wantBody: `{}`, wantDropped: []string{"app"}, wantChanged: true},
		{name: "NUL in a string", fields: []string{"app"}, body: `{"app":{"k":"a\u0000b"}}`, wantBody: `{}`, wantDropped: []string{"app"}, wantChanged: true},
		{name: "scalar inside the deepest array", fields: []string{"app"}, body: `{"app":` + deepestScalar + `}`, wantBody: `{}`, wantCaptured: `{"app":` + deepestScalar + `}`, wantChanged: true},
		{name: "invalid UTF-8", fields: []string{"app"}, body: "{\"app\":\"a\xffb\"}", wantBody: `{}`, wantDropped: []string{"app"}, wantChanged: true},
		{name: "number too small for a float64", fields: []string{"app"}, body: `{"app":[1e-400]}`, wantBody: `{}`, wantDropped: []string{"app"}, wantChanged: true},
		{name: "number PostgreSQL cannot store", fields: []string{"app"}, body: `{"app":1e-20000}`, wantBody: `{}`, wantDropped: []string{"app"}, wantChanged: true},
		{name: "number with an overlong literal", fields: []string{"app"}, body: `{"app":1.` + strings.Repeat("1", maxCapturedNumberBytes) + `}`, wantBody: `{}`, wantDropped: []string{"app"}, wantChanged: true},
		{name: "zero with an exponent PostgreSQL cannot store", fields: []string{"app"}, body: `{"app":0e-20000}`, wantBody: `{}`, wantDropped: []string{"app"}, wantChanged: true},
		{name: "zero in any spelling", fields: []string{"app"}, body: `{"app":[0,-0.0,0e5,0E-308]}`, wantBody: `{}`, wantCaptured: `{"app":[0,-0.0,0e5,0E-308]}`, wantChanged: true},
		{name: "number outside the float64 range", fields: []string{"app"}, body: `{"app":{"n":1e400}}`, wantBody: `{}`, wantDropped: []string{"app"}, wantChanged: true},
		{name: "NUL in a key", fields: []string{"app"}, body: `{"app":{"k\u0000":1}}`, wantBody: `{}`, wantDropped: []string{"app"}, wantChanged: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, captured, dropped, changed, err := takeBodyFields([]byte(tt.body), tt.fields)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantChanged, changed)
			assert.Equal(t, tt.wantDropped, dropped)
			if tt.wantChanged {
				assert.JSONEq(t, tt.wantBody, string(body))
			} else {
				assert.Equal(t, tt.wantBody, string(body))
			}
			if tt.wantCaptured == "" {
				assert.Empty(t, captured)
			} else {
				encoded, err := json.Marshal(captured)
				require.NoError(t, err)
				assert.JSONEq(t, tt.wantCaptured, string(encoded))
			}
			if tt.name == "HTML characters in the rest of the body are not escaped" {
				assert.Contains(t, string(body), `"<b>&</b>"`)
			}
		})
	}
}

const capturedFieldsChatBody = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}],"app_context":{"session":"s1","step":2},"trace":"t-1"}`

func newCaptureTestProvider() *capturingProvider {
	provider := newRewriteTestProvider()
	provider.response.Usage = core.Usage{PromptTokens: 3, CompletionTokens: 2, TotalTokens: 5}
	return provider
}

// A float64 holds about 15 digits, so numbers are stored as the client wrote
// them: a 19-digit id is not rounded and a decimal keeps its trailing zero.
func TestTakeBodyFields_KeepsNumbersAsSent(t *testing.T) {
	_, captured, _, changed, err := takeBodyFields([]byte(`{"model":"m","app":{"id":1234567890123456789,"price":0.10}}`), []string{"app"})
	require.NoError(t, err)
	require.True(t, changed)

	encoded, err := json.Marshal(captured)
	require.NoError(t, err)
	assert.Equal(t, `{"app":{"id":1234567890123456789,"price":0.10}}`, string(encoded))
}

func TestCaptureBodyFields_StoredAndRemovedBeforeProvider(t *testing.T) {
	provider := newCaptureTestProvider()
	// Bodies are not logged: the captured fields are stored all the same.
	requestLogger := &capturingRequestLogger{config: requestlog.Config{Enabled: true}}
	usageLogger := &collectingUsageLogger{config: usage.Config{Enabled: true}}
	srv := New(provider, &Config{
		RequestLogger:     requestLogger,
		UsageLogger:       usageLogger,
		CaptureBodyFields: []string{"app_context", "trace"},
	})

	rec := postJSON(t, srv, "/v1/chat/completions", capturedFieldsChatBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	want := core.CapturedFields{"app_context": map[string]any{"session": "s1", "step": json.Number("2")}, "trace": "t-1"}

	require.NotNil(t, provider.capturedChatReq)
	forwarded, err := json.Marshal(provider.capturedChatReq)
	require.NoError(t, err)
	assert.NotContains(t, string(forwarded), "app_context", "captured fields never reach the provider: %s", forwarded)
	assert.NotContains(t, string(forwarded), "trace")
	assert.Equal(t, want, core.CapturedFieldsFromContext(provider.capturedChatCtx))

	require.Len(t, requestLogger.entries, 1)
	require.NotNil(t, requestLogger.entries[0].Data)
	assert.Equal(t, want, requestLogger.entries[0].Data.CapturedFields)
	assert.Nil(t, requestLogger.entries[0].Data.RequestBody)

	require.Len(t, usageLogger.entries, 1)
	assert.Equal(t, want, usageLogger.entries[0].CapturedFields)
}

func TestCaptureBodyFields_RequestLogKeepsTheClientBody(t *testing.T) {
	provider := newCaptureTestProvider()
	requestLogger := &capturingRequestLogger{config: requestlog.Config{Enabled: true, LogBodies: true}}
	srv := New(provider, &Config{RequestLogger: requestLogger, CaptureBodyFields: []string{"app_context", "trace"}})

	rec := postJSON(t, srv, "/v1/chat/completions", capturedFieldsChatBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	require.Len(t, requestLogger.entries, 1)
	entry, err := json.Marshal(requestLogger.entries[0])
	require.NoError(t, err)
	assert.Contains(t, string(entry), `"request_body":`+capturedFieldsChatBody, "the request log entry keeps the body the client sent: %s", entry)
}

func TestCaptureBodyFields_Streaming(t *testing.T) {
	provider := newCaptureTestProvider()
	provider.streamData = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o-mini\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o-mini\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n" +
		"data: [DONE]\n\n"
	requestLogger := &capturingRequestLogger{config: requestlog.Config{Enabled: true}}
	usageLogger := &collectingUsageLogger{config: usage.Config{Enabled: true}}
	srv := New(provider, &Config{
		RequestLogger:     requestLogger,
		UsageLogger:       usageLogger,
		CaptureBodyFields: []string{"trace"},
	})

	rec := postJSON(t, srv, "/v1/chat/completions", `{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"hi"}],"trace":"t-1"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	want := core.CapturedFields{"trace": "t-1"}
	require.Len(t, requestLogger.entries, 1)
	require.NotNil(t, requestLogger.entries[0].Data)
	assert.Equal(t, want, requestLogger.entries[0].Data.CapturedFields)
	require.Len(t, usageLogger.entries, 1)
	assert.Equal(t, want, usageLogger.entries[0].CapturedFields)
}

// Without the setting a client field is forwarded as it always was.
func TestCaptureBodyFields_OffByDefault(t *testing.T) {
	provider := newCaptureTestProvider()
	requestLogger := &capturingRequestLogger{config: requestlog.Config{Enabled: true}}
	srv := New(provider, &Config{RequestLogger: requestLogger})

	rec := postJSON(t, srv, "/v1/chat/completions", capturedFieldsChatBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	forwarded, err := json.Marshal(provider.capturedChatReq)
	require.NoError(t, err)
	assert.Contains(t, string(forwarded), `"app_context":{"session":"s1","step":2}`)
	assert.Empty(t, core.CapturedFieldsFromContext(provider.capturedChatCtx))
	require.Len(t, requestLogger.entries, 1)
	assert.Empty(t, requestLogger.entries[0].Data.CapturedFields)
}

// LiteLLM tags are taken first: a captured "metadata" holds what is left.
func TestCaptureBodyFields_MetadataAfterLiteLLMTags(t *testing.T) {
	provider := newCaptureTestProvider()
	srv := New(provider, &Config{CaptureBodyFields: []string{"metadata"}})

	rec := postJSON(t, srv, "/v1/chat/completions", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}],"metadata":{"tags":["eu"],"env":"prod"}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Equal(t, []string{"eu"}, core.RequestLabelsFromContext(provider.capturedChatCtx))
	assert.Equal(t, core.CapturedFields{"metadata": map[string]any{"env": "prod"}}, core.CapturedFieldsFromContext(provider.capturedChatCtx))
	forwarded, err := json.Marshal(provider.capturedChatReq)
	require.NoError(t, err)
	assert.NotContains(t, string(forwarded), "metadata")
}

func TestCaptureBodyFields_Passthrough(t *testing.T) {
	const body = `{"model":"gpt-5","input":"hi","trace":"t-1"}`
	tests := []struct {
		name        string
		method      string
		contentType string
		sent        string
		wantStatus  int
		wantBody    string
		wantFields  core.CapturedFields
	}{
		{name: "JSON body", method: http.MethodPost, contentType: "application/json", wantBody: `{"model":"gpt-5","input":"hi"}`, wantFields: core.CapturedFields{"trace": "t-1"}},
		{name: "JSON body sent with PATCH", method: http.MethodPatch, contentType: "application/json", wantBody: `{"model":"gpt-5","input":"hi"}`, wantFields: core.CapturedFields{"trace": "t-1"}},
		{name: "JSON body sent with PUT", method: http.MethodPut, contentType: "application/json", wantBody: `{"model":"gpt-5","input":"hi"}`, wantFields: core.CapturedFields{"trace": "t-1"}},
		{name: "body not declared as JSON is forwarded as sent", method: http.MethodPost, contentType: "application/octet-stream", wantBody: body},
		{name: "body that cannot be rewritten is rejected", method: http.MethodPost, contentType: "application/json", sent: body + " x", wantStatus: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockProvider{passthroughResponse: &core.PassthroughResponse{
				StatusCode: http.StatusOK,
				Headers:    http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"id":"resp_1"}`)),
			}}
			requestLogger := &capturingRequestLogger{config: requestlog.Config{Enabled: true}}
			srv := New(mock, &Config{RequestLogger: requestLogger, CaptureBodyFields: []string{"trace"}})

			req := httptest.NewRequest(tt.method, "/p/openai/responses", strings.NewReader(cmp.Or(tt.sent, body)))
			req.Header.Set("Content-Type", tt.contentType)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			require.Equal(t, cmp.Or(tt.wantStatus, http.StatusOK), rec.Code, rec.Body.String())
			if tt.wantStatus != 0 {
				assert.Nil(t, mock.lastPassthroughReq)
				return
			}

			require.NotNil(t, mock.lastPassthroughReq)
			forwarded, err := io.ReadAll(mock.lastPassthroughReq.Body)
			require.NoError(t, err)
			assert.JSONEq(t, tt.wantBody, string(forwarded))
			require.Len(t, requestLogger.entries, 1)
			assert.Equal(t, tt.wantFields, requestLogger.entries[0].Data.CapturedFields)
		})
	}
}

func TestCarriesCapturableBody(t *testing.T) {
	tests := []struct {
		name        string
		method      string
		path        string
		contentType string
		want        bool
	}{
		{name: "chat", method: http.MethodPost, path: "/v1/chat/completions", contentType: "application/json", want: true},
		{name: "chat without a content type", method: http.MethodPost, path: "/v1/chat/completions", want: true},
		{name: "messages", method: http.MethodPost, path: "/v1/messages", contentType: "application/json", want: true},
		{name: "responses", method: http.MethodPost, path: "/v1/responses", contentType: "application/json", want: true},
		{name: "embeddings", method: http.MethodPost, path: "/v1/embeddings", contentType: "application/json", want: true},
		{name: "multipart upload", method: http.MethodPost, path: "/v1/audio/transcriptions", contentType: "multipart/form-data; boundary=x"},
		{name: "JSON endpoint whatever content type is declared", method: http.MethodPost, path: "/v1/chat/completions", contentType: "Multipart/Form-Data; boundary=x", want: true},
		{name: "passthrough JSON", method: http.MethodPost, path: "/p/openai/responses", contentType: "application/json; charset=utf-8", want: true},
		{name: "passthrough JSON sent with PATCH", method: http.MethodPatch, path: "/p/openai/responses/resp_1", contentType: "application/json", want: true},
		{name: "passthrough upload", method: http.MethodPost, path: "/p/openai/files", contentType: "multipart/form-data; boundary=x"},
		{name: "passthrough without a content type", method: http.MethodPost, path: "/p/openai/responses"},
		{name: "MCP", method: http.MethodPost, path: "/mcp", contentType: "application/json"},
		{name: "GET", method: http.MethodGet, path: "/v1/responses/resp_1"},
		{name: "admin API", method: http.MethodPost, path: "/admin/api/v1/auth-keys", contentType: "application/json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(tt.method, tt.path, http.NoBody)
			require.NoError(t, err)
			if tt.contentType != "" {
				req.Header.Set("Content-Type", tt.contentType)
			}
			assert.Equal(t, tt.want, carriesCapturableBody(req))
		})
	}
}
