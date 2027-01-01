package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/providers"
)

func TestRefreshProviderModelsHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		status     int
		fail       bool
		noRegistry bool
		expired    bool
		fallback   bool
	}{
		{name: "encoded provider name", path: "open%3Aai", status: http.StatusOK},
		{name: "plain provider path", path: "open:ai", status: http.StatusOK},
		{name: "unknown provider", path: "missing", status: http.StatusNotFound},
		{name: "unavailable listing", path: "open:ai", status: http.StatusServiceUnavailable, fail: true},
		{name: "configured fallback", path: "open:ai", status: http.StatusOK, fail: true, fallback: true},
		{name: "no registry", path: "open:ai", status: http.StatusServiceUnavailable, noRegistry: true},
		{name: "already expired", path: "open:ai", status: http.StatusGatewayTimeout, expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var registry *providers.ModelRegistry
			if !tc.noRegistry {
				registry = providers.NewModelRegistry()
				provider := &handlerMockProvider{models: &core.ModelsResponse{Data: []core.Model{{ID: "before"}}}}
				registry.RegisterProviderWithNameAndType(provider, "open:ai", "openai")
				if tc.fallback {
					registry.SetProviderModelsMode("open:ai", config.ConfiguredProviderModelsModeFallback)
					registry.SetProviderConfiguredModels("open:ai", []string{"configured"})
				}
				require.NoError(t, registry.Initialize(t.Context()))
				provider.models = &core.ModelsResponse{Data: []core.Model{{ID: "after"}}}
				if tc.fail {
					provider.err = errors.New("synthetic provider error")
				}
			}
			e := echo.New()
			e.POST("/admin/providers/:name/refresh", NewHandler(nil, registry).RefreshProviderModels)
			req := httptest.NewRequest(http.MethodPost, "/admin/providers/"+tc.path+"/refresh", nil)
			if tc.expired {
				ctx, cancel := context.WithDeadline(req.Context(), time.Now().Add(-time.Second))
				defer cancel()
				req = req.WithContext(ctx)
			}
			rec := httptest.NewRecorder()
			writer := &writeDeadlineRecorder{ResponseWriter: rec}
			e.ServeHTTP(writer, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == http.StatusOK {
				assert.Equal(t, []time.Time{{}}, writer.deadlines, "provider refresh clears the write deadline exactly once")
				assert.Equal(t, providers.ProviderModelRefreshDelta{Added: 1, Removed: 1}, echotest.Decode[providers.ProviderModelRefreshDelta](t, rec))
				want := "after"
				if tc.fallback {
					want = "configured"
				}
				assert.True(t, registry.Supports("open:ai/"+want))
				assert.False(t, registry.Supports("open:ai/before"))
			} else if tc.fail {
				assert.True(t, registry.Supports("open:ai/before"))
				assert.NotContains(t, rec.Body.String(), "synthetic provider error")
			}
		})
	}
}

type pendingProviderRefresh struct {
	handlerMockProvider
	started chan struct{}
	release chan struct{}
}

func (p *pendingProviderRefresh) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	close(p.started)
	select {
	case <-p.release:
		return p.handlerMockProvider.ListModels(ctx)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestRefreshProviderModelsHTTPProviderChangedDuringFetch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace bool
		fail    bool
		status  int
	}{
		{name: "deleted", status: http.StatusNotFound},
		{name: "replaced", replace: true, status: http.StatusConflict},
		{name: "deleted while listing fails", fail: true, status: http.StatusNotFound},
		{name: "replaced while listing fails", replace: true, fail: true, status: http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := providers.NewModelRegistry()
			old := &pendingProviderRefresh{
				handlerMockProvider: handlerMockProvider{models: &core.ModelsResponse{Data: []core.Model{{ID: "old-result"}}}},
				started:             make(chan struct{}),
				release:             make(chan struct{}),
			}
			if tc.fail {
				old.err = errors.New("old listing failed")
			}
			registry.RegisterProviderWithNameAndType(old, "alpha", "openai")
			handler := NewHandler(nil, registry)
			c, rec := echotest.Request(t, http.MethodPost, "/admin/providers/alpha/refresh", nil, echotest.WithPathValue("name", "alpha"))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			c.SetRequest(c.Request().WithContext(ctx))
			done := make(chan error, 1)
			go func() { done <- handler.RefreshProviderModels(c) }()
			select {
			case <-old.started:
			case <-ctx.Done():
				require.NoError(t, ctx.Err(), "waiting for the upstream listing")
			}
			registry.UnregisterProvider("alpha")
			if tc.replace {
				current := &handlerMockProvider{models: &core.ModelsResponse{Data: []core.Model{{ID: "new-result"}}}}
				registry.RegisterProviderWithNameAndType(current, "alpha", "openai")
			}
			close(old.release)
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-ctx.Done():
				require.NoError(t, ctx.Err(), "waiting for the refresh to complete")
			}
			assert.Equal(t, tc.status, rec.Code, rec.Body.String())
			assert.False(t, registry.Supports("alpha/old-result"))
			assert.NotContains(t, registry.FailedProviderNames(), "alpha")
			if tc.replace {
				assert.Equal(t, "provider_changed", decodeErrorObject(t, rec)["code"])
				next, nextRec := echotest.Request(t, http.MethodPost, "/admin/providers/alpha/refresh", nil, echotest.WithPathValue("name", "alpha"))
				require.NoError(t, handler.RefreshProviderModels(next))
				require.Equal(t, http.StatusOK, nextRec.Code, nextRec.Body.String())
				assert.True(t, registry.Supports("alpha/new-result"))
			} else {
				assert.Zero(t, registry.ProviderCount())
			}
		})
	}
}

func TestRefreshAllProviderModelsHTTP(t *testing.T) {
	t.Run("refreshes all providers and reports delta", func(t *testing.T) {
		registry := providers.NewModelRegistry()
		alpha := &handlerMockProvider{models: &core.ModelsResponse{Data: []core.Model{{ID: "m1"}, {ID: "m2"}}}}
		beta := &handlerMockProvider{models: &core.ModelsResponse{Data: []core.Model{{ID: "b1"}}}}
		registry.RegisterProviderWithNameAndType(alpha, "alpha", "openai")
		registry.RegisterProviderWithNameAndType(beta, "beta", "openai")
		require.NoError(t, registry.Initialize(t.Context()))

		alpha.models = &core.ModelsResponse{Data: []core.Model{{ID: "m2"}, {ID: "m3"}}}
		beta.err = errors.New("beta offline")

		c, rec := echotest.Post(t, "/admin/providers/refresh", nil)
		require.NoError(t, NewHandler(nil, registry).RefreshAllProviderModels(c))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var got providers.AllProvidersModelRefreshResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, 1, got.Added)
		assert.Equal(t, 1, got.Removed)
		assert.Equal(t, 2, got.Providers)
		assert.Equal(t, 1, got.FailedProviders)
		assert.True(t, registry.Supports("alpha/m3"))
		assert.False(t, registry.Supports("alpha/m1"))
	})

	t.Run("all providers fail returns 503", func(t *testing.T) {
		registry := providers.NewModelRegistry()
		registry.RegisterProviderWithNameAndType(&handlerMockProvider{err: errors.New("offline")}, "alpha", "openai")

		c, rec := echotest.Post(t, "/admin/providers/refresh", nil)
		require.NoError(t, NewHandler(nil, registry).RefreshAllProviderModels(c))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	})

	t.Run("no providers returns 200 with zeros", func(t *testing.T) {
		registry := providers.NewModelRegistry()

		c, rec := echotest.Post(t, "/admin/providers/refresh", nil)
		require.NoError(t, NewHandler(nil, registry).RefreshAllProviderModels(c))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		var got providers.AllProvidersModelRefreshResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, providers.AllProvidersModelRefreshResult{}, got)
	})

	t.Run("no registry returns 503", func(t *testing.T) {
		c, rec := echotest.Post(t, "/admin/providers/refresh", nil)
		require.NoError(t, NewHandler(nil, nil).RefreshAllProviderModels(c))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	})

	t.Run("expired context returns 504", func(t *testing.T) {
		registry := providers.NewModelRegistry()
		c, rec := echotest.Post(t, "/admin/providers/refresh", nil)
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		c.SetRequest(c.Request().WithContext(ctx))
		require.NoError(t, NewHandler(nil, registry).RefreshAllProviderModels(c))
		assert.Equal(t, http.StatusGatewayTimeout, rec.Code, rec.Body.String())
	})
}
