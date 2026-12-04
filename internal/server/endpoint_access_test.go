package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

// A key with allowed_endpoints reaches only those endpoints. Every other
// request is refused before the body is read or a provider is called,
// whichever route, method or mode it tries.
func TestAuthKeyAllowedEndpoints_ConfineTheKey(t *testing.T) {
	const chatBody = `{"model":"gpt-5-mini","messages":[{"role":"user","content":"hi"}]}`
	authenticator := mockAuthenticator{
		enabled:          true,
		tokenToID:        map[string]string{"sk_gom_seat": "key-seat", "sk_gom_translated": "key-translated", "sk_gom_open": "key-open"},
		tokenPassthrough: map[string]bool{"sk_gom_seat": true, "sk_gom_open": true},
		tokenEndpoints: map[string][]string{
			"sk_gom_seat":       {"POST /p/openai/v1/chat/completions"},
			"sk_gom_translated": {"POST /v1/chat/completions", "/v1/models"},
		},
	}
	tests := []struct {
		name       string
		token      string
		method     string
		target     string
		body       string
		wantStatus int
	}{
		{name: "seat calls its endpoint", token: "sk_gom_seat", method: http.MethodPost, target: "/p/openai/v1/chat/completions", body: chatBody, wantStatus: http.StatusOK},
		{name: "seat with a query string", token: "sk_gom_seat", method: http.MethodPost, target: "/p/openai/v1/chat/completions?trace=1", body: chatBody, wantStatus: http.StatusOK},
		{name: "seat on another passthrough endpoint", token: "sk_gom_seat", method: http.MethodPost, target: "/p/openai/v1/responses", body: chatBody, wantStatus: http.StatusForbidden},
		{name: "seat with another method", token: "sk_gom_seat", method: http.MethodGet, target: "/p/openai/v1/chat/completions", wantStatus: http.StatusForbidden},
		{name: "seat without the v1 alias", token: "sk_gom_seat", method: http.MethodPost, target: "/p/openai/chat/completions", body: chatBody, wantStatus: http.StatusForbidden},
		{name: "seat on another provider", token: "sk_gom_seat", method: http.MethodPost, target: "/p/anthropic/v1/chat/completions", body: chatBody, wantStatus: http.StatusForbidden},
		{name: "seat crossing over to the translated route", token: "sk_gom_seat", method: http.MethodPost, target: "/v1/chat/completions", body: chatBody, wantStatus: http.StatusForbidden},
		{name: "seat listing models", token: "sk_gom_seat", method: http.MethodGet, target: "/v1/models", wantStatus: http.StatusForbidden},
		{name: "seat with dot segments", token: "sk_gom_seat", method: http.MethodPost, target: "/p/openai/v1/chat/completions/../responses", body: chatBody, wantStatus: http.StatusForbidden},
		{name: "seat with an encoded slash", token: "sk_gom_seat", method: http.MethodPost, target: "/p/openai/v1/chat%2Fcompletions", body: chatBody, wantStatus: http.StatusForbidden},
		{name: "translated key calls its endpoint", token: "sk_gom_translated", method: http.MethodPost, target: "/v1/chat/completions", body: chatBody, wantStatus: http.StatusOK},
		{name: "translated key on a path listed without a method", token: "sk_gom_translated", method: http.MethodGet, target: "/v1/models", wantStatus: http.StatusOK},
		{name: "translated key on responses", token: "sk_gom_translated", method: http.MethodPost, target: "/v1/responses", body: `{"model":"gpt-5-mini","input":"hi"}`, wantStatus: http.StatusForbidden},
		{name: "translated key crossing over to passthrough", token: "sk_gom_translated", method: http.MethodPost, target: "/p/openai/v1/chat/completions", body: chatBody, wantStatus: http.StatusForbidden},
		{name: "key without a list is not confined", token: "sk_gom_open", method: http.MethodPost, target: "/p/openai/v1/responses", body: chatBody, wantStatus: http.StatusOK},
		{name: "master key is not confined", token: "master", method: http.MethodPost, target: "/v1/chat/completions", body: chatBody, wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &capturingProvider{
				supportedModels:     []string{"gpt-5-mini"},
				passthroughResponse: okPassthroughResponse(),
				response: &core.ChatResponse{ID: "chatcmpl-1", Object: "chat.completion", Model: "gpt-5-mini", Choices: []core.Choice{
					{Message: core.ResponseMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"},
				}}}
			srv := New(provider, &Config{MasterKey: "master", Authenticator: authenticator})
			req := httptest.NewRequest(tt.method, tt.target, strings.NewReader(tt.body))
			req.Header.Set("Authorization", "Bearer "+tt.token)
			if tt.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			if tt.wantStatus == http.StatusForbidden {
				assert.Contains(t, rec.Body.String(), "endpoint_access_denied")
				assert.Nil(t, provider.lastPassthroughReq, "a denied request must not reach the provider")
				assert.Nil(t, provider.capturedChatReq, "a denied request must not reach the provider")
				assert.Nil(t, provider.capturedResponsesReq, "a denied request must not reach the provider")
			}
		})
	}
}
