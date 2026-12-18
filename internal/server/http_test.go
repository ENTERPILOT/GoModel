package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/admin"
	"github.com/enterpilot/gomodel/internal/admin/dashboard"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/usage"

	"github.com/labstack/echo/v5"
)

func TestRequestIDMiddleware(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, nil)

	t.Run("generates request ID when missing", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		rec := httptest.NewRecorder()

		srv.ServeHTTP(rec, req)

		got := rec.Header().Get("X-Request-ID")
		require.NotEmpty(t, got)

		// Validate UUID format (8-4-4-4-12 hex digits)
		assert.Len(t, got, 36)
	})

	t.Run("preserves existing request ID", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		req.Header.Set("X-Request-ID", "my-custom-id")
		rec := httptest.NewRecorder()

		srv.ServeHTTP(rec, req)

		// Request header must not be overwritten
		got := req.Header.Get("X-Request-ID")
		assert.Equal(t, "my-custom-id", got)

		// Response header must echo the client-provided ID back
		respID := rec.Header().Get("X-Request-ID")
		assert.Equal(t, "my-custom-id", respID)
	})
}

func TestServerUsesDirectIPExtractorByDefault(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, nil)
	srv.echo.GET("/debug/ip", func(c *echo.Context) error {
		return c.String(http.StatusOK, c.RealIP())
	})

	req := httptest.NewRequest(http.MethodGet, "/debug/ip", nil)
	req.RemoteAddr = "203.0.113.7:4321"
	req.Header.Set("X-Forwarded-For", "198.51.100.8")
	req.Header.Set("X-Real-IP", "198.51.100.9")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	got := rec.Body.String()
	require.Equal(t, "203.0.113.7", got)
}

func TestServerAllowsTrustedProxyIPExtractorOverride(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, &Config{
		IPExtractor: echo.ExtractIPFromXFFHeader(),
	})
	srv.echo.GET("/debug/ip", func(c *echo.Context) error {
		return c.String(http.StatusOK, c.RealIP())
	})

	req := httptest.NewRequest(http.MethodGet, "/debug/ip", nil)
	req.RemoteAddr = "10.0.0.10:4321"
	req.Header.Set("X-Forwarded-For", "198.51.100.8")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	got := rec.Body.String()
	require.Equal(t, "198.51.100.8", got)
}

func TestStartWithListener(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, nil)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- srv.StartWithListener(ctx, listener)
	}()

	client := &http.Client{Timeout: 200 * time.Millisecond}
	url := "http://" + listener.Addr().String() + "/health"
	require.Eventually(t, func() bool {
		resp, err := client.Get(url)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 2*time.Second, 10*time.Millisecond, "health check never succeeded")

	cancel()
	err = <-done
	require.NoError(t, err)
}

func TestMetricsEndpoint(t *testing.T) {
	tests := []struct {
		name           string
		config         *Config
		requestPath    string
		expectedStatus int
		expectBody     string // substring to check in response body
	}{
		{
			name: "metrics enabled - default endpoint accessible",
			config: &Config{
				MetricsEnabled:  true,
				MetricsEndpoint: "/metrics",
			},
			requestPath:    "/metrics",
			expectedStatus: http.StatusOK,
			expectBody:     "go_goroutines", // Standard Go runtime metric
		},
		{
			name: "metrics enabled - empty endpoint defaults to /metrics",
			config: &Config{
				MetricsEnabled:  true,
				MetricsEndpoint: "",
			},
			requestPath:    "/metrics",
			expectedStatus: http.StatusOK,
			expectBody:     "go_goroutines",
		},
		{
			name: "metrics disabled - endpoint returns 404",
			config: &Config{
				MetricsEnabled:  false,
				MetricsEndpoint: "/metrics",
			},
			requestPath:    "/metrics",
			expectedStatus: http.StatusNotFound,
		},
		{
			name:           "nil config - metrics disabled by default",
			config:         nil,
			requestPath:    "/metrics",
			expectedStatus: http.StatusNotFound,
		},
		{
			name: "custom metrics endpoint path",
			config: &Config{
				MetricsEnabled:  true,
				MetricsEndpoint: "/custom-metrics",
			},
			requestPath:    "/custom-metrics",
			expectedStatus: http.StatusOK,
			expectBody:     "go_goroutines",
		},
		{
			name: "custom endpoint - default path returns 404",
			config: &Config{
				MetricsEnabled:  true,
				MetricsEndpoint: "/custom-metrics",
			},
			requestPath:    "/metrics",
			expectedStatus: http.StatusNotFound,
		},
		{
			name: "metrics endpoint with nested path",
			config: &Config{
				MetricsEnabled:  true,
				MetricsEndpoint: "/api/v1/metrics",
			},
			requestPath:    "/api/v1/metrics",
			expectedStatus: http.StatusOK,
			expectBody:     "go_goroutines",
		},
		{
			name: "metrics endpoint conflicting with passthrough route falls back to default",
			config: &Config{
				MetricsEnabled:  true,
				MetricsEndpoint: "/p/internal-metrics",
			},
			requestPath:    "/metrics",
			expectedStatus: http.StatusOK,
			expectBody:     "go_goroutines",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockProvider{}
			srv := New(mock, tt.config)

			req := httptest.NewRequest(http.MethodGet, tt.requestPath, nil)
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			assert.Equal(t, tt.expectedStatus, rec.Code)

			if tt.expectBody != "" {
				assert.Contains(t, rec.Body.String(), tt.expectBody)
			}
		})
	}
}

func TestMetricsEndpointDoesNotCollideWithPprof(t *testing.T) {
	srv := New(&mockProvider{}, &Config{
		MetricsEnabled:  true,
		MetricsEndpoint: "/debug/pprof/goroutine",
		PprofEnabled:    true,
	})

	metricsReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	metricsRec := httptest.NewRecorder()
	srv.ServeHTTP(metricsRec, metricsReq)
	require.Equal(t, http.StatusOK, metricsRec.Code)
	require.Contains(t, metricsRec.Body.String(), "go_goroutines")

	pprofReq := httptest.NewRequest(http.MethodGet, "/debug/pprof/goroutine", nil)
	pprofRec := httptest.NewRecorder()
	srv.ServeHTTP(pprofRec, pprofReq)
	require.Equal(t, http.StatusOK, pprofRec.Code)
	require.NotContains(t, pprofRec.Body.String(), "# HELP go_")
}

// The metrics path skips authentication, so a metrics endpoint inside an
// authenticated route tree must not open that route to anonymous callers.
func TestMetricsEndpointDoesNotOpenAuthenticatedRoutes(t *testing.T) {
	for _, endpoint := range []string{"/admin/access", "/mcp"} {
		t.Run(endpoint, func(t *testing.T) {
			srv := New(&mockProvider{}, &Config{
				MasterKey:             "master",
				MetricsEnabled:        true,
				MetricsEndpoint:       endpoint,
				AdminEndpointsEnabled: true,
				AdminHandler:          admin.NewHandler(nil, nil),
			})

			req := httptest.NewRequest(http.MethodGet, endpoint, nil)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code)

			metricsReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			metricsRec := httptest.NewRecorder()
			srv.ServeHTTP(metricsRec, metricsReq)
			assert.Equal(t, http.StatusOK, metricsRec.Code)
		})
	}
}

func TestOuterMiddlewarePanicIsRecovered(t *testing.T) {
	srv := New(&mockProvider{}, &Config{
		OuterMiddleware: []echo.MiddlewareFunc{
			func(next echo.HandlerFunc) echo.HandlerFunc {
				return func(*echo.Context) error {
					panic("outer middleware panic")
				}
			},
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestBasePathStripsPrefixBeforeRouting(t *testing.T) {
	mock := &mockProvider{
		modelsResponse: &core.ModelsResponse{
			Object: "list",
			Data: []core.Model{
				{ID: "llama3.2", Object: "model", OwnedBy: "ollama"},
			},
		},
	}
	srv := New(mock, &Config{
		BasePath:        "g/",
		MetricsEnabled:  true,
		MetricsEndpoint: "/metrics",
	})

	tests := []struct {
		name           string
		method         string
		path           string
		expectedStatus int
		expectBody     string
	}{
		{
			name:           "prefixed health route",
			method:         http.MethodGet,
			path:           "/g/health",
			expectedStatus: http.StatusOK,
		},
		{
			name:           "unprefixed health route is not exposed",
			method:         http.MethodGet,
			path:           "/health",
			expectedStatus: http.StatusNotFound,
		},
		{
			name:           "prefixed models route sees canonical internal path",
			method:         http.MethodGet,
			path:           "/g/v1/models",
			expectedStatus: http.StatusOK,
			expectBody:     "llama3.2",
		},
		{
			name:           "prefixed metrics route",
			method:         http.MethodGet,
			path:           "/g/metrics",
			expectedStatus: http.StatusOK,
			expectBody:     "go_goroutines",
		},
		{
			name:           "prefix overmatch is rejected",
			method:         http.MethodGet,
			path:           "/gopher/health",
			expectedStatus: http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			require.Equal(t, tt.expectedStatus, rec.Code, rec.Body.String())

			if tt.expectBody != "" {
				assert.Contains(t, rec.Body.String(), tt.expectBody)
			}
		})
	}
}

func TestBasePathPreservesEscapedPathParamsBeforeRouting(t *testing.T) {
	srv := New(&mockProvider{}, &Config{BasePath: "/g"})
	srv.echo.PUT("/probe/:user_path/:period", func(c *echo.Context) error {
		return c.String(
			http.StatusOK,
			c.Param("user_path")+"|"+c.Param("period")+"|"+c.Request().URL.RawPath+"|"+c.Request().RequestURI,
		)
	})

	tests := []struct {
		name     string
		path     string
		rawPath  string
		expected string
	}{
		{
			name:     "root user path",
			path:     "/g/probe/%2F/86400",
			expected: "%2F|86400|/probe/%2F/86400|/probe/%2F/86400",
		},
		{
			name:     "nested user path",
			path:     "/g/probe/%2Fteam%2Fbeta/604800",
			expected: "%2Fteam%2Fbeta|604800|/probe/%2Fteam%2Fbeta/604800|/probe/%2Fteam%2Fbeta/604800",
		},
		{
			name:     "encoded base path raw prefix",
			path:     "/g/probe/%2F/86400",
			rawPath:  "/%67/probe/%2F/86400",
			expected: "%2F|86400|/probe/%2F/86400|/probe/%2F/86400",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, tt.path, nil)
			if tt.rawPath != "" {
				req.URL.RawPath = tt.rawPath
			}
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			got := rec.Body.String()
			require.Equal(t, tt.expected, got)
		})
	}
}

func TestBasePathRejectsInvalidRawPathPrefix(t *testing.T) {
	srv := New(&mockProvider{}, &Config{BasePath: "/g"})
	srv.echo.PUT("/probe/:user_path/:period", func(c *echo.Context) error {
		return c.NoContent(http.StatusOK)
	})

	tests := []struct {
		name    string
		rawPath string
	}{
		{
			name:    "decoded raw path does not match base path",
			rawPath: "/%2Fg/probe/%2F/86400",
		},
		{
			name:    "encoded slash in raw base path segment",
			rawPath: "/%67%2Fprobe/%2F/86400",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/g/probe/%2F/86400", nil)
			req.URL.RawPath = tt.rawPath
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		})
	}
}

func TestMetricsEndpointReturnsPrometheusFormat(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, &Config{
		MetricsEnabled:  true,
		MetricsEndpoint: "/metrics",
	})

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)

	body := rec.Body.String()

	// Check for Prometheus text format indicators
	// Prometheus metrics should contain HELP and TYPE comments
	assert.Contains(t, body, "# HELP")
	assert.Contains(t, body, "# TYPE")

	// Check for standard Go runtime metrics that are always present
	standardMetrics := []string{
		"go_goroutines",
		"go_gc_duration_seconds",
		"go_memstats_alloc_bytes",
		"process_cpu_seconds_total",
	}

	for _, metric := range standardMetrics {
		assert.Contains(t, body, metric)
	}

	// Check Content-Type header
	contentType := rec.Header().Get("Content-Type")
	assert.Contains(t, contentType, "text/plain")
}

func TestServerWithMasterKeyAndMetrics(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, &Config{
		MasterKey:       "test-secret-key",
		MetricsEnabled:  true,
		MetricsEndpoint: "/metrics",
	})

	t.Run("metrics endpoint is public even when master key is set", func(t *testing.T) {
		// Metrics endpoint should be accessible without auth for Prometheus scraping
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		rec := httptest.NewRecorder()

		srv.ServeHTTP(rec, req)

		// Should return 200 - metrics is public for load balancers and monitoring
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("health endpoint is public even when master key is set", func(t *testing.T) {
		// Health endpoint should be accessible without auth for load balancer health checks
		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		rec := httptest.NewRecorder()

		srv.ServeHTTP(rec, req)

		// Should return 200 - health is public for load balancers
		assert.Equal(t, http.StatusOK, rec.Code)
	})

	t.Run("API endpoints require auth when master key is set", func(t *testing.T) {
		// API endpoints should require auth
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		rec := httptest.NewRecorder()

		srv.ServeHTTP(rec, req)

		// Should return 401 - API requires auth
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("API endpoints accessible with valid auth", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer test-secret-key")
		rec := httptest.NewRecorder()

		srv.ServeHTTP(rec, req)

		// Should return 200 with valid auth
		assert.Equal(t, http.StatusOK, rec.Code)
	})
}

// METRICS_REQUIRE_AUTH keeps the metrics endpoint behind bearer auth, even
// when another exemption covers its path; the default leaves it public for
// unauthenticated scrapers. It does not turn authentication on by itself.
func TestMetricsEndpointRequireAuth(t *testing.T) {
	const masterKey = "test-secret-key"
	managedKeys := mockAuthenticator{enabled: true, tokenToID: map[string]string{"managed-token": "key-prometheus"}}
	tests := []struct {
		name          string
		requireAuth   bool
		noMasterKey   bool
		authenticator BearerTokenAuthenticator
		extraSkip     []string
		endpoint      string
		requestPath   string // defaults to endpoint
		token         string
		want          int
	}{
		{name: "default: public without a credential", want: http.StatusOK},
		{name: "required: refused without a credential", requireAuth: true, want: http.StatusUnauthorized},
		{name: "required: refused with a wrong credential", requireAuth: true, token: "wrong", want: http.StatusUnauthorized},
		{name: "required: served with the master key", requireAuth: true, token: masterKey, want: http.StatusOK},
		{name: "required: served with a managed key and no master key", requireAuth: true, noMasterKey: true, authenticator: managedKeys, token: "managed-token", want: http.StatusOK},
		{name: "required: refused without a credential when only managed keys exist", requireAuth: true, noMasterKey: true, authenticator: managedKeys, want: http.StatusUnauthorized},
		{name: "required: a route pattern falls back to /metrics", requireAuth: true, extraSkip: []string{"/open/*"}, endpoint: "/open/*", requestPath: "/open/anything", want: http.StatusNotFound},
		{name: "required: custom endpoint refused without a credential", requireAuth: true, endpoint: "/internal/prometheus", want: http.StatusUnauthorized},
		{name: "required: custom endpoint served with the master key", requireAuth: true, endpoint: "/internal/prometheus", token: masterKey, want: http.StatusOK},
		{name: "required: refused under another exempt prefix", requireAuth: true, extraSkip: []string{"/internal/*"}, endpoint: "/internal/prometheus", want: http.StatusUnauthorized},
		{name: "required: refused when the path itself is exempt", requireAuth: true, extraSkip: []string{"/internal/prometheus"}, endpoint: "/internal/prometheus", want: http.StatusUnauthorized},
		{name: "default: public under another exempt prefix", extraSkip: []string{"/internal/*"}, endpoint: "/internal/prometheus", want: http.StatusOK},
		{name: "required: no effect on a gateway without authentication", requireAuth: true, noMasterKey: true, want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := tt.endpoint
			if endpoint == "" {
				endpoint = "/metrics"
			}
			cfg := &Config{
				MasterKey:          masterKey,
				Authenticator:      tt.authenticator,
				MetricsEnabled:     true,
				MetricsEndpoint:    endpoint,
				MetricsRequireAuth: tt.requireAuth,
				ExtraAuthSkipPaths: tt.extraSkip,
			}
			if tt.noMasterKey {
				cfg.MasterKey = ""
			}
			srv := New(&mockProvider{}, cfg)
			requestPath := tt.requestPath
			if requestPath == "" {
				requestPath = endpoint
			}
			req := httptest.NewRequest(http.MethodGet, requestPath, nil)
			if tt.token != "" {
				req.Header.Set("Authorization", "Bearer "+tt.token)
			}
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			assert.Equal(t, tt.want, rec.Code)
		})
	}
}

func TestServer_ManagedAuthKeyUserPathOverridesHeaderBeforeWorkflowResolution(t *testing.T) {
	mock := &mockProvider{
		supportedModels: []string{"gpt-5-mini"},
		providerTypes:   map[string]string{"gpt-5-mini": "openai"},
		response: &core.ChatResponse{
			ID:       "chatcmpl-test",
			Object:   "chat.completion",
			Model:    "gpt-5-mini",
			Provider: "openai",
			Choices: []core.Choice{
				{
					Index:        0,
					FinishReason: "stop",
					Message: core.ResponseMessage{
						Role:    "assistant",
						Content: "ok",
					},
				},
			},
		},
	}

	var capturedSelector core.WorkflowSelector
	srv := New(mock, &Config{
		Authenticator: mockAuthenticator{
			enabled:   true,
			tokenToID: map[string]string{"managed-token": "key-123"},
			tokenPath: map[string]string{"managed-token": "/team/from-key"},
		},
		WorkflowPolicyResolver: requestWorkflowPolicyResolverFunc(func(selector core.WorkflowSelector) (*core.ResolvedWorkflowPolicy, error) {
			capturedSelector = selector
			return nil, nil
		}),
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5-mini","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer managed-token")
	req.Header.Set(core.UserPathHeader, "/team/from-header")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "/team/from-key", capturedSelector.UserPath)
}

func newDashboardHandler(t *testing.T) *dashboard.Handler {
	t.Helper()
	h, err := dashboard.NewWithBasePath("/")
	require.NoError(t, err)

	return h
}

type pricingRecalculatorStub struct {
	calls int
}

func (s *pricingRecalculatorStub) RecalculatePricing(context.Context, usage.RecalculatePricingParams, usage.PricingResolver) (usage.RecalculatePricingResult, error) {
	s.calls++
	return usage.RecalculatePricingResult{Status: "ok", Matched: 1, Recalculated: 1, WithPricing: 1}, nil
}

func TestAdminEndpoints_Enabled(t *testing.T) {
	mock := &mockProvider{}
	adminHandler := admin.NewHandler(nil, nil)
	srv := New(mock, &Config{
		AdminEndpointsEnabled: true,
		AdminHandler:          adminHandler,
	})

	for _, path := range []string{"/admin/models", "/admin/providers/status", "/admin/request-logs", "/admin/request-logs/conversation?log_id=abc"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code, "expected 200 for %s, got %d", path, rec.Code)
	}
}

func TestAdminWorkflowEndpoints_AreRegistered(t *testing.T) {
	mock := &mockProvider{}
	adminHandler := admin.NewHandler(nil, nil)
	srv := New(mock, &Config{
		AdminEndpointsEnabled: true,
		AdminHandler:          adminHandler,
	})

	for _, tc := range []struct {
		method string
		path   string
	}{
		{method: http.MethodGet, path: "/admin/runtime/config"},
		{method: http.MethodGet, path: "/admin/providers/status"},
		{method: http.MethodPost, path: "/admin/runtime/refresh"},
		{method: http.MethodGet, path: "/admin/auth-keys"},
		{method: http.MethodPost, path: "/admin/auth-keys"},
		{method: http.MethodPost, path: "/admin/auth-keys/test-key/deactivate"},
		{method: http.MethodGet, path: "/admin/workflows"},
		{method: http.MethodGet, path: "/admin/workflows/guardrails"},
		{method: http.MethodPost, path: "/admin/workflows"},
		{method: http.MethodPost, path: "/admin/workflows/test-workflow/deactivate"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		require.NotEqual(t, http.StatusNotFound, rec.Code)
		require.NotEqual(t, http.StatusMethodNotAllowed, rec.Code, "%s %s returned %d, want registered route and method", tc.method, tc.path, rec.Code)
	}
}

func TestAdminDashboardConfigEndpoint_ReturnsHandlerResponse(t *testing.T) {
	mock := &mockProvider{}
	adminHandler := admin.NewHandler(nil, nil, admin.WithDashboardRuntimeConfig(admin.DashboardConfigResponse{
		FailoverEnabled: "on",
	}))
	srv := New(mock, &Config{
		AdminEndpointsEnabled: true,
		AdminHandler:          adminHandler,
	})

	req := httptest.NewRequest(http.MethodGet, "/admin/runtime/config", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, "expected 200, got %d body=%s", rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"FAILOVER_ENABLED":"on"`)
}

func TestAdminLegacyAlias_Deprecation(t *testing.T) {
	mock := &mockProvider{}
	adminHandler := admin.NewHandler(nil, nil, admin.WithDashboardRuntimeConfig(admin.DashboardConfigResponse{
		FailoverEnabled: "on",
	}))
	srv := New(mock, &Config{
		AdminEndpointsEnabled: true,
		AdminHandler:          adminHandler,
	})

	cases := []struct {
		name           string
		path           string
		wantDeprecated bool
	}{
		{name: "legacy alias serves request", path: "/admin/api/v1/models", wantDeprecated: true},
		{name: "legacy dashboard/config alias preserved", path: "/admin/api/v1/dashboard/config", wantDeprecated: true},
		{name: "new path has no deprecation header", path: "/admin/models", wantDeprecated: false},
		{name: "new runtime/config path has no deprecation header", path: "/admin/runtime/config", wantDeprecated: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, "%s returned %d, want 200; body=%s", tc.path, rec.Code, rec.Body.String())

			gotDeprecation := rec.Header().Get("Deprecation")
			gotSunset := rec.Header().Get("Sunset")
			gotLink := rec.Header().Get("Link")
			if tc.wantDeprecated {
				assert.Equal(t, "true", gotDeprecation)
				assert.NotEmpty(t, gotSunset)
				assert.Contains(t, gotLink, `rel="successor-version"`)

			} else {
				assert.Empty(t, gotDeprecation)
				assert.Empty(t, gotSunset)
				assert.Empty(t, gotLink)
			}
		})
	}
}

func TestAdminEndpoints_Disabled(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, &Config{
		AdminEndpointsEnabled: false,
	})

	req := httptest.NewRequest(http.MethodGet, "/admin/models", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestAdminUI_Enabled(t *testing.T) {
	mock := &mockProvider{}
	dashHandler := newDashboardHandler(t)
	adminHandler := admin.NewHandler(nil, nil)
	srv := New(mock, &Config{
		AdminEndpointsEnabled: true,
		AdminUIEnabled:        true,
		AdminHandler:          adminHandler,
		DashboardHandler:      dashHandler,
	})

	req := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	contentType := rec.Header().Get("Content-Type")
	assert.Contains(t, contentType, "text/html")
}

func TestAdminUI_Disabled(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, &Config{
		AdminEndpointsEnabled: true,
		AdminUIEnabled:        false,
		AdminHandler:          admin.NewHandler(nil, nil),
	})

	req := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestAdminDashboard_SkipsAuth(t *testing.T) {
	mock := &mockProvider{}
	dashHandler := newDashboardHandler(t)
	adminHandler := admin.NewHandler(nil, nil)
	srv := New(mock, &Config{
		MasterKey:             "test-secret-key",
		AdminEndpointsEnabled: true,
		AdminUIEnabled:        true,
		AdminHandler:          adminHandler,
		DashboardHandler:      dashHandler,
	})

	// Dashboard should be accessible without auth
	req := httptest.NewRequest(http.MethodGet, "/admin/dashboard", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

// A browser opening the root or /admin lands on the dashboard, without a key
// and behind a temporary redirect that BASE_PATH prefixes.
func TestDashboardRedirects(t *testing.T) {
	serve := func(t *testing.T, cfg *Config, method, target string) *httptest.ResponseRecorder {
		t.Helper()
		srv := New(&mockProvider{}, cfg)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
		return rec
	}
	enabled := func(t *testing.T, basePath string) *Config {
		return &Config{
			MasterKey:             "test-secret-key",
			BasePath:              basePath,
			AdminEndpointsEnabled: true,
			AdminUIEnabled:        true,
			AdminHandler:          admin.NewHandler(nil, nil),
			DashboardHandler:      newDashboardHandler(t),
		}
	}

	tests := []struct {
		name, basePath, method, target, location string
	}{
		{name: "root", method: http.MethodGet, target: "/", location: "/admin/dashboard"},
		{name: "admin", method: http.MethodGet, target: "/admin", location: "/admin/dashboard"},
		{name: "admin with slash", method: http.MethodGet, target: "/admin/", location: "/admin/dashboard"},
		{name: "head", method: http.MethodHead, target: "/", location: "/admin/dashboard"},
		{name: "base path root", basePath: "/g", method: http.MethodGet, target: "/g/", location: "/g/admin/dashboard"},
		{name: "base path without slash", basePath: "/g", method: http.MethodGet, target: "/g", location: "/g/admin/dashboard"},
		{name: "base path admin", basePath: "/g", method: http.MethodGet, target: "/g/admin", location: "/g/admin/dashboard"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := serve(t, enabled(t, tt.basePath), tt.method, tt.target)
			assert.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
			assert.Equal(t, tt.location, rec.Header().Get("Location"))
		})
	}

	t.Run("API calls to the root are not redirected", func(t *testing.T) {
		rec := serve(t, enabled(t, ""), http.MethodPost, "/")
		assert.NotEqual(t, http.StatusFound, rec.Code)
		assert.Empty(t, rec.Header().Get("Location"))
	})

	t.Run("the admin API stays behind auth", func(t *testing.T) {
		rec := serve(t, enabled(t, ""), http.MethodGet, "/admin/models")
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})

	t.Run("no redirect without the dashboard", func(t *testing.T) {
		cfg := enabled(t, "")
		cfg.AdminUIEnabled = false
		rec := serve(t, cfg, http.MethodGet, "/")
		assert.NotEqual(t, http.StatusFound, rec.Code)
		assert.Empty(t, rec.Header().Get("Location"))
	})

	// The redirects skip auth by route: a handler an extension registers at the
	// same path, for the redirect's method or another, keeps requiring a key.
	t.Run("an extension route at the root stays behind auth", func(t *testing.T) {
		cfg := enabled(t, "")
		cfg.ExtraRoutes = []func(*echo.Echo){func(e *echo.Echo) {
			e.GET("/", func(c *echo.Context) error { return c.String(http.StatusOK, "extension") })
			e.POST("/admin", func(c *echo.Context) error { return c.String(http.StatusOK, "extension") })
		}}
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			target := "/"
			if method == http.MethodPost {
				target = "/admin"
			}
			rec := serve(t, cfg, method, target)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s: %s", method, target, rec.Body.String())

			srv := New(&mockProvider{}, cfg)
			req := httptest.NewRequest(method, target, nil)
			req.Header.Set("Authorization", "Bearer test-secret-key")
			rec = httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusOK, rec.Code, "%s %s with a key", method, target)
			assert.Equal(t, "extension", rec.Body.String())
		}
	})

	t.Run("a metrics endpoint at the root keeps it", func(t *testing.T) {
		cfg := enabled(t, "")
		cfg.MetricsEnabled = true
		cfg.MetricsEndpoint = "/"
		rec := serve(t, cfg, http.MethodGet, "/")
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, rec.Body.String(), "go_goroutines")
		// The metrics route registers GET only, so HEAD answers 405 as it does
		// on any metrics path; it is not redirected away from what GET serves.
		rec = serve(t, cfg, http.MethodHead, "/")
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
		assert.Empty(t, rec.Header().Get("Location"))
		rec = serve(t, cfg, http.MethodGet, "/admin")
		assert.Equal(t, http.StatusFound, rec.Code, "the other paths still redirect")
	})
}

func TestAdminAPI_RequiresAuth(t *testing.T) {
	mock := &mockProvider{}
	adminHandler := admin.NewHandler(nil, nil)
	srv := New(mock, &Config{
		MasterKey:             "test-secret-key",
		AdminEndpointsEnabled: true,
		AdminHandler:          adminHandler,
	})

	// Admin API should require auth
	req := httptest.NewRequest(http.MethodGet, "/admin/models", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestMCPOAuthCallback_SkipsAuth(t *testing.T) {
	srv := New(&mockProvider{}, &Config{
		MasterKey:             "test-secret-key",
		AdminEndpointsEnabled: true,
		AdminHandler:          admin.NewHandler(nil, nil),
	})

	// The browser arrives from the authorization server without the bearer
	// token; the handler answers (here 503: no MCP gateway) instead of 401.
	req := httptest.NewRequest(http.MethodGet, admin.MCPOAuthCallbackPath+"?state=s&code=c", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())

	// Starting a sign-in stays behind admin authentication.
	req = httptest.NewRequest(http.MethodPost, "/admin/mcp-servers/notion/oauth/start", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestAdminAPI_SkipsAuthWithoutMasterKey(t *testing.T) {
	mock := &mockProvider{}
	adminHandler := admin.NewHandler(nil, nil)
	srv := New(mock, &Config{
		Authenticator:         mockAuthenticator{enabled: true, tokenToID: map[string]string{"managed-token": "key-123"}},
		AdminEndpointsEnabled: true,
		AdminHandler:          adminHandler,
	})

	adminReq := httptest.NewRequest(http.MethodGet, "/admin/models", nil)
	adminRec := httptest.NewRecorder()
	srv.ServeHTTP(adminRec, adminReq)

	require.Equal(t, http.StatusOK, adminRec.Code, "expected admin API 200 without auth when master key is unset, got %d body=%s", adminRec.Code, adminRec.Body.String())

	modelReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	modelRec := httptest.NewRecorder()
	srv.ServeHTTP(modelRec, modelReq)

	require.Equal(t, http.StatusUnauthorized, modelRec.Code, "expected model API 401 without auth when managed keys are enabled, got %d body=%s", modelRec.Code, modelRec.Body.String())
}

func TestAdminPricingRecalculationSkipsAuthWithoutMasterKey(t *testing.T) {
	tests := []struct {
		name          string
		authenticator BearerTokenAuthenticator
	}{
		{name: "no auth configured"},
		{name: "managed keys enabled", authenticator: mockAuthenticator{enabled: true, tokenToID: map[string]string{"managed-token": "key-123"}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockProvider{}
			recalculator := &pricingRecalculatorStub{}
			adminHandler := admin.NewHandler(nil, providers.NewModelRegistry(), admin.WithUsagePricingRecalculator(recalculator))
			srv := New(mock, &Config{
				Authenticator:         tt.authenticator,
				AdminEndpointsEnabled: true,
				AdminHandler:          adminHandler,
			})

			req := httptest.NewRequest(http.MethodPost, "/admin/usage/recalculate-pricing", strings.NewReader(`{"confirmation":"recalculate"}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, "expected pricing recalculation 200 without auth when master key is unset, got %d body=%s", rec.Code, rec.Body.String())
			require.Equal(t, 1, recalculator.calls)
		})
	}
}

func TestAdminPricingRecalculationRequiresAuthWithMasterKey(t *testing.T) {
	mock := &mockProvider{}
	recalculator := &pricingRecalculatorStub{}
	adminHandler := admin.NewHandler(nil, providers.NewModelRegistry(), admin.WithUsagePricingRecalculator(recalculator))
	srv := New(mock, &Config{
		MasterKey:             "test-secret-key",
		AdminEndpointsEnabled: true,
		AdminHandler:          adminHandler,
	})

	req := httptest.NewRequest(http.MethodPost, "/admin/usage/recalculate-pricing", strings.NewReader(`{"confirmation":"recalculate"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code, "expected pricing recalculation 401 without auth when master key is set, got %d body=%s", rec.Code, rec.Body.String())
	require.Equal(t, 0, recalculator.calls)

	authReq := httptest.NewRequest(http.MethodPost, "/admin/usage/recalculate-pricing", strings.NewReader(`{"confirmation":"recalculate"}`))
	authReq.Header.Set("Content-Type", "application/json")
	authReq.Header.Set("Authorization", "Bearer test-secret-key")
	authRec := httptest.NewRecorder()
	srv.ServeHTTP(authRec, authReq)

	require.Equal(t, http.StatusOK, authRec.Code, "expected authorized pricing recalculation 200, got %d body=%s", authRec.Code, authRec.Body.String())
	require.Equal(t, 1, recalculator.calls)
}

func TestAdminStaticAssets_SkipAuth(t *testing.T) {
	mock := &mockProvider{}
	dashHandler := newDashboardHandler(t)
	adminHandler := admin.NewHandler(nil, nil)
	srv := New(mock, &Config{
		MasterKey:             "test-secret-key",
		AdminEndpointsEnabled: true,
		AdminUIEnabled:        true,
		AdminHandler:          adminHandler,
		DashboardHandler:      dashHandler,
	})

	// Static assets should be accessible without auth
	req := httptest.NewRequest(http.MethodGet, "/admin/static/favicon.svg", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

// The dashboard handler gzips its own assets; no server middleware may
// compress them a second time.
func TestAdminStaticAssets_EncodedOnce(t *testing.T) {
	srv := New(&mockProvider{}, &Config{
		MasterKey:             "test-secret-key",
		AdminEndpointsEnabled: true,
		AdminUIEnabled:        true,
		AdminHandler:          admin.NewHandler(nil, nil),
		DashboardHandler:      newDashboardHandler(t),
	})
	serve := func(acceptEncoding string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/admin/static/favicon.svg", nil)
		req.Header.Set("Accept-Encoding", acceptEncoding)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		return rec
	}

	raw := serve("identity")
	rec := serve("gzip")

	// The favicon shrinks under gzip in both the real and the stub bundle.
	require.Equal(t, []string{"gzip"}, rec.Header().Values("Content-Encoding"))
	zr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	require.NoError(t, err)
	body, err := io.ReadAll(zr)
	require.NoError(t, err)
	assert.Equal(t, raw.Body.Bytes(), body)
	assert.Equal(t, []string{"Accept-Encoding"}, rec.Header().Values("Vary"))
}

// Health checkers, link checkers and CDNs probe with HEAD; the dashboard page
// and its assets answer it with the headers GET sends and no body.
func TestAdminDashboard_AnswersHead(t *testing.T) {
	srv := New(&mockProvider{}, &Config{
		MasterKey:             "test-secret-key",
		AdminEndpointsEnabled: true,
		AdminUIEnabled:        true,
		AdminHandler:          admin.NewHandler(nil, nil),
		DashboardHandler:      newDashboardHandler(t),
	})
	tests := []struct {
		name           string
		target         string
		acceptEncoding string
		wantEncoding   string
	}{
		{name: "page", target: "/admin/dashboard"},
		{name: "nested page", target: "/admin/dashboard/overview"},
		{name: "asset", target: "/admin/static/favicon.svg", acceptEncoding: "identity"},
		// The favicon shrinks under gzip in both the real and the stub bundle.
		{name: "gzipped asset", target: "/admin/static/favicon.svg", acceptEncoding: "gzip", wantEncoding: "gzip"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			serve := func(method string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, tt.target, nil)
				req.Header.Set("Accept-Encoding", tt.acceptEncoding)
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				return rec
			}
			get := serve(http.MethodGet)
			require.Equal(t, http.StatusOK, get.Code)
			require.NotEmpty(t, get.Header().Get("Content-Security-Policy"))
			require.Equal(t, tt.wantEncoding, get.Header().Get("Content-Encoding"))

			head := serve(http.MethodHead)

			require.Equal(t, http.StatusOK, head.Code)
			assert.Empty(t, head.Body.Bytes())
			for _, name := range []string{
				"Content-Type", "Content-Length", "Content-Encoding", "Vary", "Cache-Control",
				"Content-Security-Policy", "X-Frame-Options", "X-Content-Type-Options", "Referrer-Policy",
			} {
				assert.Equal(t, get.Header().Values(name), head.Header().Values(name), name)
			}
		})
	}
}

func TestHealthEndpointAlwaysAvailable(t *testing.T) {
	tests := []struct {
		name   string
		config *Config
	}{
		{
			name:   "nil config",
			config: nil,
		},
		{
			name: "metrics disabled",
			config: &Config{
				MetricsEnabled: false,
			},
		},
		{
			name: "metrics enabled",
			config: &Config{
				MetricsEnabled:  true,
				MetricsEndpoint: "/metrics",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockProvider{}
			srv := New(mock, tt.config)

			req := httptest.NewRequest(http.MethodGet, "/health", nil)
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusOK, rec.Code)
		})
	}
}

func TestSwaggerEndpoint_Disabled(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, &Config{SwaggerEnabled: false})

	req := httptest.NewRequest(http.MethodGet, "/swagger/index.html", nil)
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestSwaggerEndpoint_NilConfig(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, nil)

	req := httptest.NewRequest(http.MethodGet, "/swagger/index.html", nil)
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestPprofEndpoint_Enabled(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, &Config{PprofEnabled: true})

	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	body := rec.Body.String()
	assert.Contains(t, body, "Types of profiles available:")
	assert.Contains(t, body, "goroutine")
}

func TestPprofEndpoint_Disabled(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, &Config{PprofEnabled: false})

	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestPprofEndpoint_NilConfig(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, nil)

	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestServerWithMasterKeyAndPprof(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, &Config{
		MasterKey:    "test-secret-key",
		PprofEnabled: true,
	})

	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestProviderPassthroughRoute_EnabledByDefault(t *testing.T) {
	mock := &mockProvider{
		passthroughResponse: &core.PassthroughResponse{
			StatusCode: http.StatusOK,
			Headers: map[string][]string{
				"Content-Type": {"application/json"},
			},
			Body: io.NopCloser(strings.NewReader(`{"ok":true}`)),
		},
	}
	srv := New(mock, &Config{})

	req := httptest.NewRequest(http.MethodPost, "/p/openai/responses", strings.NewReader(`{"model":"gpt-5-mini","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	got := mock.lastPassthroughProvider
	require.Equal(t, "openai", got)
	require.NotNil(t, mock.lastPassthroughReq)
	require.True(t, mock.lastPassthroughReq.Stream)

	mock.lastPassthroughProvider = ""
	mock.lastPassthroughReq = nil
	mock.passthroughResponse = &core.PassthroughResponse{
		StatusCode: http.StatusOK,
		Headers: map[string][]string{
			"Content-Type": {"application/json"},
		},
		Body: io.NopCloser(strings.NewReader(`{"ok":true}`)),
	}

	reqV1 := httptest.NewRequest(http.MethodPost, "/p/openai/v1/responses", strings.NewReader(`{"model":"gpt-5-mini"}`))
	reqV1.Header.Set("Content-Type", "application/json")
	recV1 := httptest.NewRecorder()

	srv.ServeHTTP(recV1, reqV1)

	require.Equal(t, http.StatusOK, recV1.Code)
	got = mock.lastPassthroughProvider
	require.Equal(t, "openai", got)
}

// An opaque body past the peek limit is read whole, so its model and stream
// intent are known and the bytes reach the provider unchanged.
func TestProviderPassthroughRoute_ReadsOversizedBodyCompletely(t *testing.T) {
	mock := &mockProvider{
		passthroughResponse: &core.PassthroughResponse{
			StatusCode: http.StatusOK,
			Headers:    http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		},
	}
	srv := New(mock, &Config{})
	body := `{"model":"gpt-5-mini","padding":"` + strings.Repeat("x", 65*1024) + `","stream":true}`
	req := httptest.NewRequest(http.MethodPost, "/p/openai/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, mock.lastPassthroughReq)
	require.Equal(t, "gpt-5-mini", mock.lastPassthroughReq.Model)
	require.True(t, mock.lastPassthroughReq.Stream)
	require.False(t, mock.lastPassthroughReq.StreamUncertain)
	require.Equal(t, int64(len(body)), mock.lastPassthroughReq.ContentLength)
	forwarded, err := io.ReadAll(mock.lastPassthroughReq.Body)
	require.NoError(t, err)
	require.Equal(t, body, string(forwarded))
}

// A System One state is routinely longer than the peek limit. The model named
// after it must still be checked against the caller's allowlist, or a key
// restricted to other models could evaluate through /p/jev unchecked.
func TestProviderPassthroughRoute_AuthorizesModelFromOversizedBody(t *testing.T) {
	mock := &mockProvider{}
	authorizer := &recordingModelAuthorizer{err: core.NewInvalidRequestError("requested model is not available for this API key", nil)}
	srv := New(mock, &Config{ModelAuthorizer: authorizer})
	body := `{"state":"` + strings.Repeat("x", 65*1024) + `","model":"jev-latest","questions":{"q":{"type":"noul","instructions":"?"}}}`
	req := httptest.NewRequest(http.MethodPost, "/p/jev/v1/systemone", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Contains(t, rec.Body.String(), "not available for this API key")
	require.Equal(t, "jev-latest", authorizer.lastSelector.Model)
	require.Nil(t, mock.lastPassthroughReq, "a denied request must not reach the provider")
}

// The body is forwarded as written, so a repeated top-level model would let
// the upstream's parser pick a value the gateway never checked. Such a body
// is rejected whether or not an allowlist is configured.
func TestProviderPassthroughRoute_RejectsRepeatedModelField(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		knownLength bool
	}{
		{name: "small body captured inline", body: `{"model":"jev-latest","state":"x","questions":{},"model":"jev-preview"}`, knownLength: true},
		{name: "small body with unknown length", body: `{"model":"jev-latest","state":"x","questions":{},"model":"jev-preview"}`},
		{name: "repeat past the peek limit", body: `{"model":"jev-latest","state":"` + strings.Repeat("x", 65*1024) + `","model":"jev-preview"}`, knownLength: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mock := &mockProvider{}
			srv := New(mock, &Config{})
			req := httptest.NewRequest(http.MethodPost, "/p/jev/systemone", strings.NewReader(test.body))
			if !test.knownLength {
				req.ContentLength = -1
			}
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			require.Equal(t, http.StatusBadRequest, rec.Code)
			require.Contains(t, rec.Body.String(), "model field is repeated")
			require.Nil(t, mock.lastPassthroughReq)
		})
	}
}

// Reading an oversized body in full stays bounded by the body limit: a body
// past it is refused with the limit's own 413 instead of being forwarded
// with its model unchecked.
func TestProviderPassthroughRoute_OversizedBodyHonorsBodyLimit(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, &Config{BodySizeLimit: "100K"})
	body := `{"state":"` + strings.Repeat("x", 120*1024) + `","model":"jev-latest"}`
	req := httptest.NewRequest(http.MethodPost, "/p/jev/systemone", strings.NewReader(body))
	req.ContentLength = -1 // a chunked upload, so the limit is hit while reading rather than declared up front
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	require.Nil(t, mock.lastPassthroughReq)
}

func TestProviderPassthroughRoute_DisabledRequiresAuthBefore404(t *testing.T) {
	mock := &mockProvider{}
	srv := New(mock, &Config{
		MasterKey:                "test-secret-key",
		DisablePassthroughRoutes: true,
	})

	req := httptest.NewRequest(http.MethodPost, "/p/openai/responses", strings.NewReader(`{"model":"gpt-5-mini"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)

	authReq := httptest.NewRequest(http.MethodPost, "/p/openai/responses", strings.NewReader(`{"model":"gpt-5-mini"}`))
	authReq.Header.Set("Content-Type", "application/json")
	authReq.Header.Set("Authorization", "Bearer test-secret-key")
	authRec := httptest.NewRecorder()

	srv.ServeHTTP(authRec, authReq)

	require.Equal(t, http.StatusNotFound, authRec.Code)
	require.Empty(t, mock.lastPassthroughProvider)
	require.Nil(t, mock.lastPassthroughReq)
}

// A deployment with a custom user-path header must scope GET /v1/models by
// that header through the full middleware chain, not only by the default one.
func TestServerListModelsScopesByConfiguredUserPathHeader(t *testing.T) {
	mock := &mockProvider{
		modelsResponse: &core.ModelsResponse{
			Object: "list",
			Data: []core.Model{
				{ID: "openai/gpt-4o", Object: "model", OwnedBy: "openai"},
				{ID: "anthropic/claude-sonnet-4-6", Object: "model", OwnedBy: "anthropic"},
			},
		},
	}
	authorizer := &userPathModelAuthorizer{allowedUnder: map[string]string{"/acme/eng": "anthropic"}}
	srv := New(mock, &Config{
		UserPathHeader:  "X-Tenant-Path",
		ModelAuthorizer: authorizer,
	})

	list := func(header, value string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		if header != "" {
			req.Header.Set(header, value)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	code, body := list("X-Tenant-Path", "/acme/eng/alice")
	require.Equal(t, http.StatusOK, code)
	require.NotContains(t, body, `"id":"openai/gpt-4o"`)
	require.Contains(t, body, `"id":"anthropic/claude-sonnet-4-6"`)
	require.Equal(t, "/acme/eng/alice", authorizer.lastUserPath)

	// The default header is not the configured one, so it carries no identity.
	code, body = list(core.UserPathHeader, "/acme/eng/alice")
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, body, `"id":"openai/gpt-4o"`)
	require.Empty(t, authorizer.lastUserPath)

	code, body = list("X-Tenant-Path", "/acme/../eng")
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "invalid X-Tenant-Path header")
}

func TestAccessLogMiddleware(t *testing.T) {
	t.Run("disabled by default emits no REQUEST log but still logs panics", func(t *testing.T) {
		var logs bytes.Buffer
		original := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(original) })

		srv := New(&mockProvider{}, &Config{})
		srv.echo.GET("/test/panic", func(*echo.Context) error {
			panic("boom")
		})

		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.NotContains(t, logs.String(), `"msg":"REQUEST"`)

		panicReq := httptest.NewRequest(http.MethodGet, "/test/panic", nil)
		panicRec := httptest.NewRecorder()
		srv.ServeHTTP(panicRec, panicReq)
		require.Equal(t, http.StatusInternalServerError, panicRec.Code)
		assert.NotContains(t, logs.String(), `"msg":"REQUEST"`)
		assert.Contains(t, logs.String(), `"msg":"request failed"`)
	})

	t.Run("enabled logs all requests when LogOnlyModelInteractions is false", func(t *testing.T) {
		var logs bytes.Buffer
		original := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(original) })

		srv := New(&mockProvider{}, &Config{AccessLogEnabled: true})

		req := httptest.NewRequest(http.MethodGet, "/health", nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		assert.Contains(t, logs.String(), `"msg":"REQUEST"`)
		assert.Contains(t, logs.String(), `"/health"`)
	})

	t.Run("enabled respects LogOnlyModelInteractions", func(t *testing.T) {
		var logs bytes.Buffer
		original := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(original) })

		srv := New(&mockProvider{
			supportedModels: []string{"gpt-4o"},
			response: &core.ChatResponse{
				ID:      "chatcmpl-1",
				Object:  "chat.completion",
				Model:   "gpt-4o",
				Choices: []core.Choice{{Index: 0, Message: core.ResponseMessage{Role: "assistant", Content: "hi"}}},
			},
		}, &Config{
			AccessLogEnabled:         true,
			LogOnlyModelInteractions: true,
		})

		healthReq := httptest.NewRequest(http.MethodGet, "/health", nil)
		healthRec := httptest.NewRecorder()
		srv.ServeHTTP(healthRec, healthReq)
		require.Equal(t, http.StatusOK, healthRec.Code)
		assert.NotContains(t, logs.String(), `"msg":"REQUEST"`)

		chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
		chatReq.Header.Set("Content-Type", "application/json")
		chatRec := httptest.NewRecorder()
		srv.ServeHTTP(chatRec, chatReq)
		require.Equal(t, http.StatusOK, chatRec.Code)
		assert.Contains(t, logs.String(), `"msg":"REQUEST"`)
		assert.Contains(t, logs.String(), `"/v1/chat/completions"`)
	})
}
