package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

// modelAllowlistAuthorizer allows the listed models and records every
// selector it is asked about.
type modelAllowlistAuthorizer struct {
	recordingModelAuthorizer
	allowed []string
	checked []core.ModelSelector
}

func (a *modelAllowlistAuthorizer) ValidateModelAccess(_ context.Context, _ core.RequestedModelSelector, selector core.ModelSelector) error {
	a.checked = append(a.checked, selector)
	if !slices.Contains(a.allowed, selector.Model) {
		return core.NewInvalidRequestError("requested model is not available for this API key", nil).WithCode("model_access_denied")
	}
	return nil
}

const (
	allowedModel  = "meta-llama/llama-3.2-1b-instruct"
	fallbackModel = "anthropic/claude-opus-4"
)

// OpenRouter may answer from any model in the body's "models" array when the
// one in "model" fails. The body is forwarded as written, so each fallback is
// checked like the model itself: a key limited to one model cannot reach
// another by listing it as a fallback.
func TestProviderPassthroughRoute_AuthorizesFallbackModels(t *testing.T) {
	const model = `"model":"` + allowedModel + `"`
	padding := `"padding":"` + strings.Repeat("x", 65*1024) + `"`
	tests := []struct {
		name          string
		body          string
		unknownLength bool
		allowed       []string
		wantStatus    int
	}{
		{name: "denied fallback", body: `{` + model + `,"models":["` + fallbackModel + `"]}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback before the model", body: `{"models":["` + fallbackModel + `"],` + model + `}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback of unknown length", body: `{` + model + `,"models":["` + fallbackModel + `"]}`, unknownLength: true, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback past the peek limit", body: `{` + padding + `,` + model + `,"models":["` + fallbackModel + `"]}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback after an allowed one", body: `{` + model + `,"models":["` + allowedModel + `","` + fallbackModel + `"]}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback in a repeated member", body: `{"models":["` + fallbackModel + `"],` + model + `,"models":["` + allowedModel + `"]}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback without a model", body: `{"models":["` + fallbackModel + `"]}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback as a bare string", body: `{` + model + `,"models":"` + fallbackModel + `"}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback in a nested array", body: `{` + model + `,"models":[["` + fallbackModel + `"]]}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback in an object entry", body: `{` + model + `,"models":[{"id":"` + fallbackModel + `"}]}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback under an escaped member name", body: `{` + model + `,"m\u006fdels":["` + fallbackModel + `"]}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback beside a repeated stream", body: `{` + model + `,"models":["` + fallbackModel + `"],"stream":true,"stream":true}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback beside a repeated stream of unknown length", body: `{` + model + `,"models":["` + fallbackModel + `"],"stream":true,"stream":true}`, unknownLength: true, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback beside a repeated provider", body: `{` + model + `,"provider":{},"models":["` + fallbackModel + `"],"provider":{}}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback with an escaped name", body: `{` + model + `,"models":["anthropic\/claude-\u006fpus-4"]}`, allowed: []string{allowedModel}, wantStatus: http.StatusBadRequest},
		{name: "allowed fallback", body: `{` + model + `,"models":["` + fallbackModel + `"],"stream":true}`, allowed: []string{allowedModel, fallbackModel}, wantStatus: http.StatusOK},
		{name: "allowed fallback of unknown length", body: `{` + model + `,"models":["` + fallbackModel + `"]}`, unknownLength: true, allowed: []string{allowedModel, fallbackModel}, wantStatus: http.StatusOK},
		{name: "allowed fallback past the peek limit", body: `{` + padding + `,` + model + `,"models":["` + fallbackModel + `"]}`, allowed: []string{allowedModel, fallbackModel}, wantStatus: http.StatusOK},
		{name: "allowed fallback with an escaped name", body: `{` + model + `,"models":["anthropic\/claude-\u006fpus-4"]}`, allowed: []string{allowedModel, fallbackModel}, wantStatus: http.StatusOK},
		{name: "no fallbacks", body: `{` + model + `}`, allowed: []string{allowedModel}, wantStatus: http.StatusOK},
		{name: "null fallbacks", body: `{` + model + `,"models":null}`, allowed: []string{allowedModel}, wantStatus: http.StatusOK},
		{name: "empty fallbacks", body: `{` + model + `,"models":[]}`, allowed: []string{allowedModel}, wantStatus: http.StatusOK},
		{name: "fallbacks that name no model", body: `{` + model + `,"models":[1,true,null,""]}`, allowed: []string{allowedModel}, wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockProvider{passthroughResponse: okPassthroughResponse()}
			authorizer := &modelAllowlistAuthorizer{allowed: tt.allowed}
			srv := New(mock, &Config{ModelAuthorizer: authorizer})
			req := httptest.NewRequest(http.MethodPost, "/p/openrouter/v1/chat/completions", strings.NewReader(tt.body))
			if tt.unknownLength {
				req.ContentLength = -1
			}
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			if tt.wantStatus != http.StatusOK {
				assert.Contains(t, rec.Body.String(), "model_access_denied")
				assert.Nil(t, mock.lastPassthroughReq, "a denied request must not reach the provider")
				return
			}
			require.NotNil(t, mock.lastPassthroughReq)
			forwarded, err := io.ReadAll(mock.lastPassthroughReq.Body)
			require.NoError(t, err)
			assert.Equal(t, tt.body, string(forwarded))
		})
	}
}

// A fallback is a model on the provider the request goes to, so it is checked
// against the same provider as the model beside it.
func TestProviderPassthroughRoute_ChecksFallbackModelsOnTheRouteProvider(t *testing.T) {
	mock := &mockProvider{passthroughResponse: okPassthroughResponse()}
	authorizer := &modelAllowlistAuthorizer{allowed: []string{allowedModel, fallbackModel}}
	srv := New(mock, &Config{ModelAuthorizer: authorizer})
	req := httptest.NewRequest(http.MethodPost, "/p/openrouter/v1/chat/completions", strings.NewReader(`{"model":"`+allowedModel+`","models":["`+fallbackModel+`"]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, authorizer.checked, 2)
	assert.Equal(t, allowedModel, authorizer.checked[0].Model)
	assert.Equal(t, core.ModelSelector{Provider: authorizer.checked[0].Provider, Model: fallbackModel}, authorizer.checked[1])
}

// A request with no model authorizer, as the master key's is, is forwarded
// with its fallbacks as before.
func TestProviderPassthroughRoute_ForwardsFallbackModelsWithoutAnAuthorizer(t *testing.T) {
	const body = `{"model":"` + allowedModel + `","models":["` + fallbackModel + `"]}`
	mock := &mockProvider{passthroughResponse: okPassthroughResponse()}
	srv := New(mock, &Config{})
	req := httptest.NewRequest(http.MethodPost, "/p/openrouter/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, mock.lastPassthroughReq)
	forwarded, err := io.ReadAll(mock.lastPassthroughReq.Body)
	require.NoError(t, err)
	assert.Equal(t, body, string(forwarded))
}

// The translated routes forward unknown members untouched, so OpenRouter's
// "models" array reaches the provider. Each fallback is checked as a model on
// the resolved provider before anything is sent.
func TestTranslatedRoutes_AuthorizeFallbackModels(t *testing.T) {
	routes := []struct {
		name     string
		path     string
		body     string
		captured func(*capturingProvider) (core.UnknownJSONFields, bool)
	}{
		{
			name: "chat completions",
			path: "/v1/chat/completions",
			body: `"messages":[{"role":"user","content":"hi"}]`,
			captured: func(p *capturingProvider) (core.UnknownJSONFields, bool) {
				if p.capturedChatReq == nil {
					return core.UnknownJSONFields{}, false
				}
				return p.capturedChatReq.ExtraFields, true
			},
		},
		{
			name: "responses",
			path: "/v1/responses",
			body: `"input":"hi"`,
			captured: func(p *capturingProvider) (core.UnknownJSONFields, bool) {
				if p.capturedResponsesReq == nil {
					return core.UnknownJSONFields{}, false
				}
				return p.capturedResponsesReq.ExtraFields, true
			},
		},
		{
			name: "embeddings",
			path: "/v1/embeddings",
			body: `"input":"hi"`,
			captured: func(p *capturingProvider) (core.UnknownJSONFields, bool) {
				if p.capturedEmbeddingReq == nil {
					return core.UnknownJSONFields{}, false
				}
				return p.capturedEmbeddingReq.ExtraFields, true
			},
		},
	}
	fallbacks := []struct {
		name       string
		models     string
		allowed    []string
		wantStatus int
	}{
		{name: "denied fallback", models: `"models":["big-model"]`, allowed: []string{"small-model"}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback after an allowed one", models: `"models":["small-model","big-model"]`, allowed: []string{"small-model"}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback in a repeated member", models: `"models":["big-model"],"models":["small-model"]`, allowed: []string{"small-model"}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback as a bare string", models: `"models":"big-model"`, allowed: []string{"small-model"}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback in a nested array", models: `"models":[["big-model"]]`, allowed: []string{"small-model"}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback with an escaped name", models: `"models":["big-m\u006fdel"]`, allowed: []string{"small-model"}, wantStatus: http.StatusBadRequest},
		{name: "denied fallback under an escaped member name", models: `"m\u006fdels":["big-model"]`, allowed: []string{"small-model"}, wantStatus: http.StatusBadRequest},
		{name: "allowed fallback", models: `"models":["big-model"]`, allowed: []string{"small-model", "big-model"}, wantStatus: http.StatusOK},
		{name: "fallbacks that name no model", models: `"models":[1,true,null,""]`, allowed: []string{"small-model"}, wantStatus: http.StatusOK},
	}
	for _, route := range routes {
		for _, tt := range fallbacks {
			t.Run(route.name+"/"+tt.name, func(t *testing.T) {
				provider := &capturingProvider{
					supportedModels: []string{"small-model"},
					response: &core.ChatResponse{ID: "chatcmpl-1", Object: "chat.completion", Model: "small-model", Choices: []core.Choice{
						{Message: core.ResponseMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"},
					}},
					responsesResponse: &core.ResponsesResponse{ID: "resp_1", Object: "response", Model: "small-model", Status: "completed"},
					embeddingResponse: &core.EmbeddingResponse{Object: "list", Model: "small-model"},
				}
				authorizer := &modelAllowlistAuthorizer{allowed: tt.allowed}
				srv := New(provider, &Config{ModelAuthorizer: authorizer})
				req := httptest.NewRequest(http.MethodPost, route.path, strings.NewReader(`{"model":"small-model",`+tt.models+`,`+route.body+`}`))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()

				srv.ServeHTTP(rec, req)

				require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
				extra, sent := route.captured(provider)
				if tt.wantStatus != http.StatusOK {
					assert.Contains(t, rec.Body.String(), "model_access_denied")
					assert.False(t, sent, "a denied request must not reach the provider")
					return
				}
				require.True(t, sent)
				assert.JSONEq(t, strings.TrimPrefix(tt.models, `"models":`), string(extra.Lookup("models")), "fallbacks are forwarded as written")
				for _, selector := range authorizer.checked {
					assert.Equal(t, authorizer.checked[0].Provider, selector.Provider, "a fallback is checked on the resolved provider")
				}
			})
		}
	}
}
