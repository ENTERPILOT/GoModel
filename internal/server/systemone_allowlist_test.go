package server

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/cache/modelcache"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/jev"
	"github.com/enterpilot/gomodel/internal/providers/openrouter"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

type jevAllowlistFixture struct {
	registry   *providers.ModelRegistry
	handler    *Handler
	internal   *InternalDecisionsExecutor
	mu         sync.Mutex
	failModels bool
	modelCalls int
	seenModels []string
}

func newJevAllowlistFixture(t *testing.T, models []string, mode config.ConfiguredProviderModelsMode, filter config.ModelFilter) *jevAllowlistFixture {
	t.Helper()
	f := &jevAllowlistFixture{}
	srv, _ := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/v1/models": func(w http.ResponseWriter, _ *http.Request) {
			f.mu.Lock()
			f.modelCalls++
			fail := f.failModels
			f.mu.Unlock()
			if fail {
				http.Error(w, "upstream down", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"models":[{"id":"clef-2:35b-a3b"},{"id":"clef:27b"}]}`)
		},
		"/v1/systemone": func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var payload struct{ Model string }
			_ = json.Unmarshal(raw, &payload)
			f.mu.Lock()
			f.seenModels = append(f.seenModels, payload.Model)
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"model":"`+payload.Model+`","answers":{"refund":{"type":"noul","noul":0.95}},"usage":{"input_tokens":20,"output_tokens":5}}`)
		},
	})

	registry := providers.NewModelRegistry()
	registry.RegisterProviderWithNameAndType(jev.New(providers.ProviderConfig{BaseURL: srv.URL}, providers.ProviderOptions{}), "jev", "jev")
	registry.SetProviderConfiguredModels("jev", models)
	registry.SetProviderModelsMode("jev", mode)
	registry.SetProviderModelFilter("jev", filter)
	require.NoError(t, registry.Initialize(context.Background()))

	router, err := providers.NewRouter(registry)
	require.NoError(t, err)
	f.registry = registry
	f.handler = NewHandler(router, nil, nil, nil)
	f.internal = NewInternalDecisionsExecutor(router, InternalChatCompletionExecutorConfig{})
	return f
}

func (f *jevAllowlistFixture) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seenModels...)
}

// Regression test for #1829: a jev provider with models_mode: allowlist (or
// default inherited allowlist) must reject unlisted models with 404
// model_not_found across /v1/systemone, /v1/decisions, internal decisions, and
// virtual models without forwarding upstream.
func TestJevProvider_RespectsModelsAllowlistAndModelFilter(t *testing.T) {
	t.Run("allowlist blocks unlisted across all decision surfaces", func(t *testing.T) {
		for _, mode := range []config.ConfiguredProviderModelsMode{config.ConfiguredProviderModelsModeAllowlist, ""} {
			f := newJevAllowlistFixture(t, []string{"clef-2:35b-a3b"}, mode, config.ModelFilter{})

			for _, model := range []string{"clef-2:35b-a3b", "jev/clef-2:35b-a3b"} {
				c, rec := echotest.Post(t, "/v1/systemone", systemOneRequest(model))
				require.NoError(t, f.handler.SystemOne(c))
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				c, rec = echotest.Post(t, "/v1/decisions", decisionBody(model))
				require.NoError(t, f.handler.Decisions(c))
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			}
			require.Len(t, f.calls(), 4)

			for _, model := range []string{"clef:27b", "jev/clef:27b", "jev-1.13.0"} {
				c, rec := echotest.Post(t, "/v1/systemone", systemOneRequest(model))
				require.NoError(t, f.handler.SystemOne(c))
				assert.Equal(t, http.StatusNotFound, rec.Code)
				assert.Contains(t, rec.Body.String(), `"code":"model_not_found"`)

				c, rec = echotest.Post(t, "/v1/decisions", decisionBody(model))
				require.NoError(t, f.handler.Decisions(c))
				assert.Equal(t, http.StatusNotFound, rec.Code)
				assert.Contains(t, rec.Body.String(), `"code":"model_not_found"`)

				_, err := f.internal.Decide(pluginContext(), []byte(decisionBody(model)))
				var gwErr *core.GatewayError
				require.ErrorAs(t, err, &gwErr)
				assert.Equal(t, http.StatusNotFound, gwErr.StatusCode)
				require.NotNil(t, gwErr.Code)
				assert.Equal(t, "model_not_found", *gwErr.Code)
			}
			assert.Len(t, f.calls(), 4, "disallowed unlisted models must never reach upstream")

			vmSvc, err := virtualmodels.NewService(newAliasesTestStore(), f.registry, true)
			require.NoError(t, err)
			err = vmSvc.Upsert(context.Background(), virtualmodels.VirtualModel{
				Source:  "disallowed-pinned",
				Targets: []virtualmodels.Target{{Model: "jev/clef:27b"}},
				Enabled: true,
			})
			require.ErrorContains(t, err, "clef:27b")
		}
	})

	t.Run("unrestricted modes preserve unlisted routing and model_filter blocks excluded", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			models []string
			mode   config.ConfiguredProviderModelsMode
			filter config.ModelFilter
			model  string
			want   int
		}{
			{"empty models keeps pinned versions", nil, "", config.ModelFilter{}, "jev-1.13.0", http.StatusOK},
			{"merge keeps pinned versions", []string{"clef-2:35b-a3b"}, config.ConfiguredProviderModelsModeMerge, config.ModelFilter{}, "jev-1.13.0", http.StatusOK},
			{"fallback keeps pinned versions", []string{"clef-2:35b-a3b"}, config.ConfiguredProviderModelsModeFallback, config.ModelFilter{}, "jev-1.13.0", http.StatusOK},
			{"model_filter excludes model", nil, "", config.ModelFilter{Exclude: []string{"clef:27b"}}, "clef:27b", http.StatusNotFound},
			{"model_filter allows non-excluded", nil, "", config.ModelFilter{Exclude: []string{"clef:27b"}}, "clef-2:35b-a3b", http.StatusOK},
			{"include filter emptying catalog still routes permitted pin", nil, "", config.ModelFilter{Include: []string{"jev-1.13.*"}}, "jev-1.13.0", http.StatusOK},
			{"include filter emptying catalog rejects bare non-matching", nil, "", config.ModelFilter{Include: []string{"jev-1.13.*"}}, "clef:27b", http.StatusNotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newJevAllowlistFixture(t, tc.models, tc.mode, tc.filter)
				c, rec := echotest.Post(t, "/v1/systemone", systemOneRequest(tc.model))
				require.NoError(t, f.handler.SystemOne(c))
				assert.Equal(t, tc.want, rec.Code, rec.Body.String())
				if tc.want == http.StatusNotFound {
					assert.Empty(t, f.calls())
				} else {
					assert.Equal(t, []string{tc.model}, f.calls())
				}
			})
		}
	})

	t.Run("qualified policy-excluded model returns 404 without calling upstream /models even when down", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			models []string
			mode   config.ConfiguredProviderModelsMode
			filter config.ModelFilter
		}{
			{"allowlist", []string{"clef-2:35b-a3b"}, config.ConfiguredProviderModelsModeAllowlist, config.ModelFilter{}},
			{"model_filter exclude", nil, "", config.ModelFilter{Exclude: []string{"clef:27b"}}},
			{"model_filter emptying catalog", nil, "", config.ModelFilter{Include: []string{"jev-1.13.*"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newJevAllowlistFixture(t, tc.models, tc.mode, tc.filter)
				f.mu.Lock()
				f.failModels = true
				before := f.modelCalls
				f.mu.Unlock()

				c, rec := echotest.Post(t, "/v1/systemone", systemOneRequest("jev/clef:27b"))
				require.NoError(t, f.handler.SystemOne(c))
				assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Body.String(), `"code":"model_not_found"`)
				f.mu.Lock()
				after := f.modelCalls
				f.mu.Unlock()
				assert.Equal(t, before, after, "policy rejection must not trigger an upstream /models refresh")
			})
		}
	})

	t.Run("filtered-empty cache restore routes permitted pins and 404s excluded models before network init", func(t *testing.T) {
		f := newJevAllowlistFixture(t, nil, "", config.ModelFilter{})
		cache := modelcache.NewLocalCache(filepath.Join(t.TempDir(), "models.json"))
		f.registry.SetCache(cache)
		require.NoError(t, f.registry.SaveToCache(context.Background()))

		srv, _ := providertest.RouteServer(t, map[string]http.HandlerFunc{
			"/v1/models": func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "upstream down", http.StatusServiceUnavailable)
			},
			"/v1/systemone": func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var payload struct{ Model string }
				_ = json.Unmarshal(raw, &payload)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"model":"`+payload.Model+`","answers":{"refund":{"type":"noul","noul":0.95}},"usage":{"input_tokens":20,"output_tokens":5}}`)
			},
		})

		restored := providers.NewModelRegistry()
		restored.SetCache(cache)
		restored.RegisterProviderWithNameAndType(jev.New(providers.ProviderConfig{BaseURL: srv.URL}, providers.ProviderOptions{}), "jev", "jev")
		restored.SetProviderModelFilter("jev", config.ModelFilter{Include: []string{"jev-1.13.*"}})
		loaded, err := restored.LoadFromCache(context.Background())
		require.NoError(t, err)
		require.Zero(t, loaded)
		require.False(t, restored.IsInitialized())

		router, err := providers.NewRouter(restored)
		require.NoError(t, err)
		h := NewHandler(router, nil, nil, nil)

		for _, model := range []string{"jev-1.13.0", "jev/jev-1.13.0"} {
			c, rec := echotest.Post(t, "/v1/systemone", systemOneRequest(model))
			require.NoError(t, h.SystemOne(c))
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		}
		for _, model := range []string{"clef:27b", "jev/clef:27b"} {
			c, rec := echotest.Post(t, "/v1/systemone", systemOneRequest(model))
			require.NoError(t, h.SystemOne(c))
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), `"code":"model_not_found"`)
		}
	})

	t.Run("openrouter allowlist with slash-prefixed model recovers empty startup catalog", func(t *testing.T) {
		srv, _ := providertest.RouteServer(t, map[string]http.HandlerFunc{
			"/models": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[{"id":"openrouter/auto"}]}`)
			},
		})

		registry := providers.NewModelRegistry()
		registry.RegisterProviderWithNameAndType(openrouter.New(providers.ProviderConfig{APIKey: "k", BaseURL: srv.URL}, providers.ProviderOptions{}), "openrouter", "openrouter")
		registry.SetProviderConfiguredModels("openrouter", []string{"openrouter/auto"})
		registry.SetProviderModelsMode("openrouter", config.ConfiguredProviderModelsModeAllowlist)

		router, err := providers.NewRouter(registry)
		require.NoError(t, err)
		require.Zero(t, router.ModelCount(), "precondition: catalog empty before startup discovery")

		res, err := gateway.ResolveRequestModelWithAuthorizer(
			context.Background(), router, nil, nil,
			core.NewRequestedModelSelector("openrouter/auto", ""),
		)
		require.NoError(t, err)
		assert.Equal(t, "openrouter/openrouter/auto", res.ResolvedQualifiedModel())
		assert.Equal(t, "openrouter", res.ProviderName)
	})
}
