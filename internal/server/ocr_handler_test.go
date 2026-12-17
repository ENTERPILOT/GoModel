package server

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/guardrails"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/edenai"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/enterpilot/gomodel/pluginapi"
)

func TestOCR(t *testing.T) {
	const model = "ocr/ocr/amazon"
	const result = `{"status":"success","output":{"text":"hello"},"cost":0.0015}`
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"virtual", `{"model":"reader","input":{"file":"id","language":"de"},"fallback_providers":["other"]}`, 200},
		{"qualified", `{"model":"east/ocr/ocr/amazon","input":{"file":"id","language":"de"}}`, 200},
		{"missing file", `{"model":"reader","input":{}}`, 400},
		{"missing model", `{"input":{"file":"id"}}`, 400},
		{"chat", `{"model":"east/chat","input":{"file":"id"}}`, 400},
		{"async", `{"model":"east/ocr/ocr_async/amazon","input":{"file":"id"}}`, 400},
		{"wrong provider", `{"model":"west/ocr/ocr/amazon","input":{"file":"id"}}`, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newScriptedDecisionsProvider(map[string]string{"east/" + model: "edenai", "east/chat": "edenai", "east/ocr/ocr_async/amazon": "edenai", "west/" + model: "openai"}).mockProvider
			p.passthroughResponse = &core.PassthroughResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(result))}
			aliases := systemOneAliasResolver{"reader": {Provider: "east", Model: model}}
			h := newHandlerWithAuthorizer(p, nil, nil, nil, aliases, nil, nil, nil, nil)
			c, rec := echotest.Post(t, "/v1/ocr", tc.body)
			require.NoError(t, h.OCR(c))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status != 200 {
				assert.Nil(t, p.lastPassthroughReq)
				return
			}
			require.NotNil(t, p.lastPassthroughReq)
			assert.Equal(t, "edenai", p.lastPassthroughProvider)
			assert.Equal(t, "east", p.lastPassthroughReq.ProviderName)
			assert.Equal(t, "universal-ai", p.lastPassthroughReq.Endpoint)
			data, err := io.ReadAll(p.lastPassthroughReq.Body)
			require.NoError(t, err)
			assert.JSONEq(t, `{"model":"ocr/ocr/amazon","input":{"file":"id","language":"de"}}`, string(data))
			assert.JSONEq(t, result, rec.Body.String())
		})
	}
}

func TestOCRConfiguredModel(t *testing.T) {
	const model = "ocr/ocr/amazon"
	const result = `{"status":"success","output":{"text":"hello"},"cost":0.0015}`
	server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/v3/models": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[]}`)
		},
		"/v3/universal-ai": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, result)
		},
	})
	p := edenai.New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL + "/v3"}, providers.ProviderOptions{HTTPClient: server.Client()})
	registry := providers.NewModelRegistry()
	registry.RegisterProviderWithNameAndType(p, "east", "edenai")
	registry.SetProviderConfiguredModels("east", []string{model, "ocr/ocr_async/amazon"})
	require.NoError(t, registry.Initialize(t.Context()))
	models := registry.ListModelsWithProviderByCategory(core.CategoryOCR)
	require.Len(t, models, 1)
	assert.Equal(t, model, models[0].Model.ID)
	layers, ok := registry.ModelMetadataLayers("east", model)
	require.True(t, ok)
	assert.Nil(t, layers.Provider)
	require.NotNil(t, layers.Effective)
	assert.Contains(t, layers.Effective.Categories, core.CategoryOCR)
	router, err := providers.NewRouter(registry)
	require.NoError(t, err)
	aliases := systemOneAliasResolver{"reader": {Provider: "east", Model: model}}
	before := capture.Count()
	for _, denied := range []bool{true, false} {
		h := newHandlerWithAuthorizer(router, nil, nil, nil, aliases, denyingAuthorizer{"east/" + model: denied}, nil, nil, nil)
		c, rec := echotest.Post(t, "/v1/ocr", `{"model":"reader","input":{"file":"id"}}`)
		require.NoError(t, h.OCR(c))
		if denied {
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Equal(t, before, capture.Count())
			continue
		}
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.JSONEq(t, result, rec.Body.String())
		sent := capture.Last(t)
		assert.Equal(t, "/v3/universal-ai", sent.Path)
		assert.JSONEq(t, `{"model":"ocr/ocr/amazon","input":{"file":"id"}}`, string(sent.Body))
	}
}

func TestOCRScopedAccess(t *testing.T) {
	const model = "ocr/ocr/amazon"
	for _, tc := range []struct {
		name, file string
		status     int
	}{
		{"untracked upload", "file-id", 404},
		{"missing host", "https:///file-id", 404},
		{"insecure link", "http://example.org/doc.pdf", 404},
		{"user info", "https://user:pass@example.org/doc.pdf", 404},
		{"direct link", "https://example.org/doc.pdf", 200},
		{"response guardrail", "https://example.org/doc.pdf", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newScriptedDecisionsProvider(map[string]string{"east/" + model: "edenai"}).mockProvider
			p.passthroughResponse = &core.PassthroughResponse{StatusCode: 200, Headers: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`))}
			h := NewHandler(p, nil, nil, nil)
			if tc.name == "response guardrail" {
				chains := phaseChains(t, map[string]string{"response": "warn"}, guardrails.StepReference{Ref: "phase", Phase: pluginapi.KindResponse, Step: 1})
				h.pluginChains = staticChainsResolver{chains: chains}
			}
			c, rec := echotest.Post(t, "/v1/ocr", `{"model":"east/ocr/ocr/amazon","input":{"file":"`+tc.file+`"}}`)
			c.SetRequest(c.Request().WithContext(core.WithAccessScope(c.Request().Context(), core.AccessScope{UserPath: "/team"})))
			require.NoError(t, h.OCR(c))
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			assert.Equal(t, tc.status == 200, p.lastPassthroughReq != nil)
		})
	}
}
