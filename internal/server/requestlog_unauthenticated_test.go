package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/tagging"
)

func TestRequestLogUserPathNeedsAuthentication(t *testing.T) {
	managedKeys := mockAuthenticator{
		enabled:   true,
		tokenToID: map[string]string{"sk_gom_bound": "key-bound", "sk_gom_free": "key-free"},
		tokenPath: map[string]string{"sk_gom_bound": "/team-a"},
	}
	tests := []struct {
		name         string
		cfg          Config
		path         string
		token        string
		wantStatus   int
		wantUserPath string
	}{
		{
			name:         "no credential",
			cfg:          Config{MasterKey: "secret"},
			path:         "/v1/chat/completions",
			wantStatus:   http.StatusUnauthorized,
			wantUserPath: "/",
		},
		{
			name:         "wrong master key",
			cfg:          Config{MasterKey: "secret"},
			path:         "/v1/chat/completions",
			token:        "wrong",
			wantStatus:   http.StatusUnauthorized,
			wantUserPath: "/",
		},
		{
			name:         "unknown managed key",
			cfg:          Config{Authenticator: managedKeys},
			path:         "/v1/chat/completions",
			token:        "sk_gom_unknown",
			wantStatus:   http.StatusUnauthorized,
			wantUserPath: "/",
		},
		{
			name:         "no credential on an endpoint that owns its transport",
			cfg:          Config{MasterKey: "secret"},
			path:         "/v1/realtime/calls",
			wantStatus:   http.StatusUnauthorized,
			wantUserPath: "/",
		},
		{
			name:         "wrong master key on an endpoint that owns its transport",
			cfg:          Config{MasterKey: "secret"},
			path:         "/v1/realtime/calls",
			token:        "wrong",
			wantStatus:   http.StatusUnauthorized,
			wantUserPath: "/",
		},
		{
			name:         "master key keeps the header path",
			cfg:          Config{MasterKey: "secret"},
			path:         "/v1/chat/completions",
			token:        "secret",
			wantUserPath: "/victim-team",
		},
		{
			name:         "managed key without a bound path keeps the header path",
			cfg:          Config{Authenticator: managedKeys},
			path:         "/v1/chat/completions",
			token:        "sk_gom_free",
			wantUserPath: "/victim-team",
		},
		{
			name:         "managed key keeps its bound path",
			cfg:          Config{Authenticator: managedKeys},
			path:         "/v1/chat/completions",
			token:        "sk_gom_bound",
			wantUserPath: "/team-a",
		},
		{
			name:         "gateway without authentication keeps the header path",
			path:         "/v1/chat/completions",
			wantUserPath: "/victim-team",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := &capturingRequestLogger{config: requestlog.Config{Enabled: true, LogHeaders: true, OnlyModelInteractions: true}}
			cfg := tt.cfg
			cfg.RequestLogger = logger
			srv := New(&mockProvider{}, &cfg)

			req := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-GoModel-User-Path", "/victim-team")
			if tt.token != "" {
				req.Header.Set("Authorization", "Bearer "+tt.token)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if tt.wantStatus != 0 {
				require.Equal(t, tt.wantStatus, rec.Code)
			} else {
				require.NotEqual(t, http.StatusUnauthorized, rec.Code)
			}
			require.Len(t, logger.entries, 1)
			assert.Equal(t, tt.wantUserPath, logger.entries[0].UserPath)
			assert.Equal(t, rec.Code, logger.entries[0].StatusCode)
		})
	}
}

// Labels come from headers the caller chooses, so a request that fails
// authentication stores none of them.
func TestRequestLogLabelsNeedAuthentication(t *testing.T) {
	tests := []struct {
		name       string
		cfg        Config
		token      string
		wantStatus int
		wantLabels []string
	}{
		{name: "no credential", cfg: Config{MasterKey: "secret"}, wantStatus: http.StatusUnauthorized},
		{name: "wrong master key", cfg: Config{MasterKey: "secret"}, token: "wrong", wantStatus: http.StatusUnauthorized},
		{name: "master key keeps the labels", cfg: Config{MasterKey: "secret"}, token: "secret", wantLabels: []string{"victim-team", "prod"}},
		{name: "gateway without authentication keeps the labels", wantLabels: []string{"victim-team", "prod"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := &capturingRequestLogger{config: requestlog.Config{Enabled: true, LogHeaders: true, OnlyModelInteractions: true}}
			cfg := tt.cfg
			cfg.RequestLogger = logger
			cfg.Tagging = tagging.NewService([]tagging.Rule{{Header: "X-Team"}}, nil)
			srv := New(&mockProvider{}, &cfg)

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Team", "victim-team,prod")
			if tt.token != "" {
				req.Header.Set("Authorization", "Bearer "+tt.token)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if tt.wantStatus != 0 {
				require.Equal(t, tt.wantStatus, rec.Code)
			} else {
				require.NotEqual(t, http.StatusUnauthorized, rec.Code)
			}
			require.Len(t, logger.entries, 1)
			assert.Equal(t, tt.wantLabels, logger.entries[0].Data.Labels)
		})
	}
}

// A request that fails authentication is still logged, but what it stores is
// bounded however large its headers are.
func TestRequestLogBoundsUnauthenticatedEntry(t *testing.T) {
	logger := &capturingRequestLogger{config: requestlog.Config{Enabled: true, LogHeaders: true, LogBodies: true, OnlyModelInteractions: true}}
	srv := New(&mockProvider{}, &Config{MasterKey: "secret", RequestLogger: logger})

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	for _, name := range []string{"X-Pad-1", "X-Pad-2", "X-Pad-3", "X-Pad-4"} {
		req.Header.Set(name, strings.Repeat("a", 225000))
	}
	req.Header.Set("User-Agent", "curl/8.7.1")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Len(t, logger.entries, 1)
	entry := logger.entries[0]
	stored, err := json.Marshal(entry)
	require.NoError(t, err)
	assert.Less(t, len(stored), requestlog.MaxHeadersCapture+4096, "stored entry is %d bytes", len(stored))
	assert.Equal(t, "curl/8.7.1", entry.Data.RequestHeaders["User-Agent"])
	assert.Contains(t, entry.Data.RequestHeaders, requestlog.TruncatedHeadersKey)
}
