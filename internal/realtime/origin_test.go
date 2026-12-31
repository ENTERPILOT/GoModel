package realtime_test

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/realtime"
)

func TestValidateOrigin(t *testing.T) {
	tests := []struct {
		name           string
		host           string
		origins        []string
		allowedOrigins []string
		directTLS      bool
		wantAllowed    bool
	}{
		{
			name:        "no origin header allowed",
			host:        "gomodel.example.com",
			wantAllowed: true,
		},
		{
			name:        "blank origin header allowed",
			host:        "gomodel.example.com",
			origins:     []string{"   "},
			wantAllowed: true,
		},
		{
			name:        "same-origin http without port",
			host:        "example.com",
			origins:     []string{"http://example.com"},
			wantAllowed: true,
		},
		{
			name:        "same-origin http default port canonicalized",
			host:        "EXAMPLE.COM",
			origins:     []string{"http://example.com:80"},
			wantAllowed: true,
		},
		{
			name:        "same-origin https default port on request host canonicalized",
			host:        "gomodel.example.com:443",
			origins:     []string{"https://gomodel.example.com"},
			wantAllowed: true,
		},
		{
			name:        "same-origin non-default port",
			host:        "localhost:8080",
			origins:     []string{"http://localhost:8080"},
			wantAllowed: true,
		},
		{
			name:        "same-origin bracketed ipv6",
			host:        "[::1]:8080",
			origins:     []string{"http://[::1]:8080"},
			wantAllowed: true,
		},
		{
			name:        "different port on same hostname rejected",
			host:        "localhost:8080",
			origins:     []string{"http://localhost:3000"},
			wantAllowed: false,
		},
		{
			name:        "sibling subdomain rejected",
			host:        "gomodel.example.com",
			origins:     []string{"https://other.example.com"},
			wantAllowed: false,
		},
		{
			name:        "external origin against localhost rejected",
			host:        "localhost:8080",
			origins:     []string{"https://evil.example"},
			wantAllowed: false,
		},
		{
			name:        "opaque null origin rejected",
			host:        "localhost:8080",
			origins:     []string{"null"},
			wantAllowed: false,
		},
		{
			name:        "multiple origin headers rejected",
			host:        "example.com",
			origins:     []string{"http://example.com", "https://evil.example"},
			wantAllowed: false,
		},
		{
			name:        "non-http scheme rejected",
			host:        "example.com",
			origins:     []string{"ws://example.com"},
			wantAllowed: false,
		},
		{
			name:        "origin with path rejected",
			host:        "example.com",
			origins:     []string{"http://example.com/path"},
			wantAllowed: false,
		},
		{
			name:        "http origin against direct tls listener rejected",
			host:        "gomodel.example.com",
			origins:     []string{"http://gomodel.example.com"},
			directTLS:   true,
			wantAllowed: false,
		},
		{
			name:        "https origin against direct tls listener allowed",
			host:        "gomodel.example.com",
			origins:     []string{"https://gomodel.example.com"},
			directTLS:   true,
			wantAllowed: true,
		},
		{
			name:           "explicitly allowlisted cross-origin allowed",
			host:           "gomodel.example.com",
			origins:        []string{"https://app.example.com"},
			allowedOrigins: []string{"https://APP.example.com:443"},
			wantAllowed:    true,
		},
		{
			name:           "allowlist enforces scheme",
			host:           "gomodel.example.com",
			origins:        []string{"http://app.example.com"},
			allowedOrigins: []string{"https://app.example.com"},
			wantAllowed:    false,
		},
		{
			name:           "wildcard allowlist never permits cross-origin",
			host:           "gomodel.example.com",
			origins:        []string{"https://app.example.com"},
			allowedOrigins: []string{"*", "https://*.example.com"},
			wantAllowed:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+tt.host+"/v1/realtime?model=gpt-realtime", nil)
			req.Host = tt.host
			for _, origin := range tt.origins {
				req.Header.Add("Origin", origin)
			}
			if tt.directTLS {
				req.TLS = &tls.ConnectionState{}
			}

			err := realtime.ValidateOrigin(req, tt.allowedOrigins)
			if tt.wantAllowed {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, origin := range tt.origins {
				if origin != "" {
					assert.NotContains(t, err.Error(), origin, "error must not echo attacker-controlled Origin")
				}
			}
		})
	}
}

func TestProxyOriginVerificationBeforeUpstreamDial(t *testing.T) {
	tests := []struct {
		name             string
		origin           string
		allowedOrigins   []string
		allowCrossOrigin bool
		wantAllowed      bool
	}{
		{
			name:        "cross-origin rejected before upstream dial by default",
			origin:      "https://evil.example",
			wantAllowed: false,
		},
		{
			name:           "wildcard allowed origins still rejected",
			origin:         "https://evil.example",
			allowedOrigins: []string{"*"},
			wantAllowed:    false,
		},
		{
			name:           "explicit allowed origin succeeds",
			origin:         "https://app.example.com",
			allowedOrigins: []string{"https://app.example.com"},
			wantAllowed:    true,
		},
		{
			name:             "explicit AllowCrossOrigin succeeds",
			origin:           "https://app.example.com",
			allowCrossOrigin: true,
			wantAllowed:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var upstreamDials atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upstreamDials.Add(1)
				c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
				if err != nil {
					return
				}
				_ = c.Close(websocket.StatusNormalClosure, "")
			}))
			defer upstream.Close()

			retc := make(chan error, 1)
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				err := realtime.Proxy(w, r, realtime.Target{
					URL:              wsURL(upstream.URL),
					AllowedOrigins:   tt.allowedOrigins,
					AllowCrossOrigin: tt.allowCrossOrigin,
				}, realtime.Hooks{})
				retc <- err
			}))
			defer proxy.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			headers := http.Header{}
			if tt.origin != "" {
				headers.Set("Origin", tt.origin)
			}
			conn, resp, err := websocket.Dial(ctx, wsURL(proxy.URL), &websocket.DialOptions{HTTPHeader: headers})
			if !tt.wantAllowed {
				require.Error(t, err)
				require.NotNil(t, resp)
				assert.Equal(t, http.StatusForbidden, resp.StatusCode)
				assert.Zero(t, upstreamDials.Load(), "upstream must not be dialed when Origin is rejected")
				require.NoError(t, waitProxy(t, retc))
				return
			}

			require.NoError(t, err)
			_ = conn.Close(websocket.StatusNormalClosure, "")
			require.NoError(t, waitProxy(t, retc))
			assert.EqualValues(t, 1, upstreamDials.Load())
		})
	}
}
