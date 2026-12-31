package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/realtime"
)

func TestIsWebSocketUpgrade(t *testing.T) {
	tests := []struct {
		name       string
		connection string
		upgrade    string
		want       bool
	}{
		{name: "standard handshake", connection: "Upgrade", upgrade: "websocket", want: true},
		{name: "case-insensitive", connection: "keep-alive, upgrade", upgrade: "WebSocket", want: true},
		{name: "missing upgrade header", connection: "Upgrade", upgrade: "", want: false},
		{name: "wrong upgrade target", connection: "Upgrade", upgrade: "h2c", want: false},
		{name: "no connection upgrade token", connection: "keep-alive", upgrade: "websocket", want: false},
		{name: "plain request", connection: "", upgrade: "", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := http.NewRequest(http.MethodGet, "/v1/realtime", nil)
			if tt.connection != "" {
				r.Header.Set("Connection", tt.connection)
			}
			if tt.upgrade != "" {
				r.Header.Set("Upgrade", tt.upgrade)
			}
			assert.Equal(t, tt.want, isWebSocketUpgrade(r))
		})
	}
}

func TestRealtimeUpstreamHeaders(t *testing.T) {
	client := http.Header{}
	client.Set("Authorization", "Bearer client-secret") // must never reach upstream
	client.Set("Sec-WebSocket-Key", "abc123")           // handshake header, dialer regenerates
	client.Set("Sec-WebSocket-Version", "13")
	client.Set("OpenAI-Beta", "realtime=v1") // legacy header the GA endpoint rejects
	client.Set("X-Custom", "keep-me")

	target := http.Header{}
	target.Set("Authorization", "Bearer upstream-key")

	got := realtimeUpstreamHeaders(context.Background(), client, target)

	assert.Equal(t, "Bearer upstream-key", got.Get("Authorization"))
	assert.Empty(t, got.Get("OpenAI-Beta"))
	assert.Equal(t, "keep-me", got.Get("X-Custom"))

	for key := range got {
		assert.False(t, strings.HasPrefix(http.CanonicalHeaderKey(key), "Sec-Websocket"), "handshake header leaked upstream: %q", key)
	}
}

func TestRealtimeForwardsTrimmedIntent(t *testing.T) {
	// The handler translates the intent query parameter into the provider
	// request: trimmed, alongside the resolved model. The websocket dial fails
	// (no upstream), but the request is captured before the dial.
	mock := &realtimeWebRTCMock{
		mockProvider: &mockProvider{supportedModels: []string{"gpt-4o-transcribe"}},
	}
	handler := newRealtimeTestHandler(mock, nil)

	c, rec := echotest.Get(t, "/v1/realtime?model=gpt-4o-transcribe&intent=%20transcription%20")

	_ = handler.Realtime(c)

	require.NotNil(t, mock.capturedRealtime, "router received no request (status %d, body %s)", rec.Code, rec.Body.String())
	assert.Equal(t, "transcription", mock.capturedRealtime.Intent)
	assert.Equal(t, "gpt-4o-transcribe", mock.capturedRealtime.Model)
	assert.Empty(t, mock.capturedRealtime.CallID)
}

type cookieSessionAuthenticator struct {
	cookieName  string
	cookieValue string
	principalID string
	userPath    string
}

func (a cookieSessionAuthenticator) Name() string { return "cookie-session-test" }

func (a cookieSessionAuthenticator) AuthenticateRequest(_ context.Context, r *http.Request) (*ext.Authentication, error) {
	cookie, err := r.Cookie(a.cookieName)
	if err != nil || cookie.Value != a.cookieValue {
		return nil, nil
	}
	return &ext.Authentication{
		PrincipalID: a.principalID,
		UserPath:    a.userPath,
		Method:      "sso",
	}, nil
}

func TestRealtimeWebSocketOriginProtection_BeforeRouterTarget(t *testing.T) {
	// Verify Host/Origin combinations (including arbitrary public Host names such
	// as gomodel.example.com vs sibling other.example.com) through the full
	// Server middleware + handler stack before router.RealtimeTarget is reached.
	type authMode string
	const (
		authNone       authMode = "none"
		authCookie     authMode = "cookie"
		authMasterKey  authMode = "master_key"
		authManagedKey authMode = "managed_key"
	)

	tests := []struct {
		name           string
		path           string
		auth           authMode
		allowedOrigins []string
		host           string
		origin         string
		headers        map[string]string
		wantForbidden  bool
	}{
		{
			name: "no origin header allowed in no-auth mode",
			path: "/v1/realtime?model=gpt-realtime",
			auth: authNone,
			host: "gomodel.example.com",
		},
		{
			name:    "no origin header allowed in cookie-auth mode",
			path:    "/v1/realtime?model=gpt-realtime",
			auth:    authCookie,
			host:    "gomodel.example.com",
			headers: map[string]string{"Cookie": "gomodel_session=valid-cookie"},
		},
		{
			name:   "same-origin http allowed in no-auth mode",
			path:   "/v1/realtime?model=gpt-realtime",
			auth:   authNone,
			host:   "example.com",
			origin: "http://example.com",
		},
		{
			name:    "same-origin https allowed in cookie-auth mode",
			path:    "/v1/realtime?model=gpt-realtime",
			auth:    authCookie,
			host:    "gomodel.example.com",
			origin:  "https://gomodel.example.com",
			headers: map[string]string{"Cookie": "gomodel_session=valid-cookie"},
		},
		{
			name:          "cross-origin sibling subdomain rejected in no-auth mode",
			path:          "/v1/realtime?model=gpt-realtime",
			auth:          authNone,
			host:          "gomodel.example.com",
			origin:        "https://other.example.com",
			wantForbidden: true,
		},
		{
			name:          "cross-origin external site against localhost rejected in no-auth mode",
			path:          "/v1/realtime?model=gpt-realtime",
			auth:          authNone,
			host:          "localhost:8080",
			origin:        "https://evil.example",
			wantForbidden: true,
		},
		{
			name:   "dummy subprotocol in no-auth mode does not bypass origin check",
			path:   "/v1/realtime?model=gpt-realtime",
			auth:   authNone,
			host:   "localhost:8080",
			origin: "https://evil.example",
			headers: map[string]string{
				"Connection":             "Upgrade",
				"Upgrade":                "websocket",
				"Sec-WebSocket-Protocol": "realtime, openai-insecure-api-key.attacker-dummy",
			},
			wantForbidden: true,
		},
		{
			name:          "cross-origin sibling subdomain rejected in cookie-auth mode",
			path:          "/v1/realtime?model=gpt-realtime",
			auth:          authCookie,
			host:          "gomodel.example.com",
			origin:        "https://other.example.com",
			headers:       map[string]string{"Cookie": "gomodel_session=valid-cookie"},
			wantForbidden: true,
		},
		{
			name:          "cross-origin translations route rejected in cookie-auth mode",
			path:          "/v1/realtime/translations?model=gpt-realtime",
			auth:          authCookie,
			host:          "gomodel.example.com",
			origin:        "https://other.example.com",
			headers:       map[string]string{"Cookie": "gomodel_session=valid-cookie"},
			wantForbidden: true,
		},
		{
			name:    "cross-origin passthrough upgrade rejected in no-auth mode",
			path:    "/p/openai/v1/realtime?model=gpt-realtime",
			auth:    authNone,
			host:    "gomodel.example.com",
			origin:  "https://other.example.com",
			headers: map[string]string{"Connection": "Upgrade", "Upgrade": "websocket"},

			wantForbidden: true,
		},
		{
			name:           "explicitly allowlisted cross-origin allowed in cookie-auth mode",
			path:           "/v1/realtime?model=gpt-realtime",
			auth:           authCookie,
			allowedOrigins: []string{"https://app.example.com"},
			host:           "gomodel.example.com",
			origin:         "https://app.example.com",
			headers:        map[string]string{"Cookie": "gomodel_session=valid-cookie"},
		},
		{
			name:           "explicitly allowlisted cross-origin allowed in no-auth mode",
			path:           "/v1/realtime?model=gpt-realtime",
			auth:           authNone,
			allowedOrigins: []string{"https://app.example.com"},
			host:           "gomodel.example.com",
			origin:         "https://app.example.com",
		},
		{
			name:           "wildcard allowed origins still rejects cross-origin in cookie-auth mode",
			path:           "/v1/realtime?model=gpt-realtime",
			auth:           authCookie,
			allowedOrigins: []string{"*"},
			host:           "gomodel.example.com",
			origin:         "https://app.example.com",
			headers:        map[string]string{"Cookie": "gomodel_session=valid-cookie"},
			wantForbidden:  true,
		},
		{
			name:           "wildcard allowed origins still rejects cross-origin in no-auth mode",
			path:           "/v1/realtime?model=gpt-realtime",
			auth:           authNone,
			allowedOrigins: []string{"*"},
			host:           "gomodel.example.com",
			origin:         "https://app.example.com",
			wantForbidden:  true,
		},
		{
			name:    "cross-origin allowed with explicit Authorization Bearer master key",
			path:    "/v1/realtime?model=gpt-realtime",
			auth:    authMasterKey,
			host:    "gomodel.example.com",
			origin:  "https://app.example.com",
			headers: map[string]string{"Authorization": "Bearer secret-master-key"},
		},
		{
			name:    "cross-origin allowed with explicit x-api-key managed key",
			path:    "/v1/realtime?model=gpt-realtime",
			auth:    authManagedKey,
			host:    "gomodel.example.com",
			origin:  "https://app.example.com",
			headers: map[string]string{"x-api-key": "sk_gom_managed"},
		},
		{
			name:   "cross-origin allowed with explicit openai-insecure-api-key subprotocol",
			path:   "/v1/realtime?model=gpt-realtime",
			auth:   authManagedKey,
			host:   "gomodel.example.com",
			origin: "https://app.example.com",
			headers: map[string]string{
				"Connection":             "Upgrade",
				"Upgrade":                "websocket",
				"Sec-WebSocket-Protocol": "realtime, openai-insecure-api-key.sk_gom_managed",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &realtimeWebRTCMock{
				mockProvider: &mockProvider{supportedModels: []string{"gpt-realtime"}},
			}
			cfg := &Config{
				RealtimeEnabled:             true,
				RealtimeAllowedOrigins:      tt.allowedOrigins,
				EnabledPassthroughProviders: []string{"openai"},
			}
			switch tt.auth {
			case authCookie:
				cfg.RequestAuthenticators = []ext.RequestAuthenticator{
					cookieSessionAuthenticator{
						cookieName:  "gomodel_session",
						cookieValue: "valid-cookie",
						principalID: "oidc:user-1",
						userPath:    "/users/user-1",
					},
				}
			case authMasterKey:
				cfg.MasterKey = "secret-master-key"
			case authManagedKey:
				cfg.Authenticator = mockAuthenticator{
					enabled:   true,
					tokenToID: map[string]string{"sk_gom_managed": "key-1"},
				}
			}

			srv := New(mock, cfg)
			req := httptest.NewRequest(http.MethodGet, "http://"+tt.host+tt.path, nil)
			req.Host = tt.host
			if tt.origin != "" {
				req.Header.Set("Origin", tt.origin)
			}
			for k, v := range tt.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			if tt.wantForbidden {
				assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
				assert.Nil(t, mock.capturedRealtime, "router.RealtimeTarget must not be called when Origin is rejected")
				var env core.OpenAIErrorEnvelope
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
				assert.Equal(t, core.ErrorTypePermission, env.Error.Type)
				if tt.origin != "" {
					assert.NotContains(t, env.Error.Message, tt.origin)
				}
				return
			}

			// Allowed requests proceed past Origin validation and reach
			// router.RealtimeTarget (which returns an empty target in this
			// non-upgraded recorder harness, producing 502).
			assert.NotEqual(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.NotEqual(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			require.NotNil(t, mock.capturedRealtime, "expected request to reach router.RealtimeTarget")
		})
	}
}

func TestRealtimeWebSocketEndToEndUpgradeAndSubprotocolAuth(t *testing.T) {
	// Exercise real HTTP->WebSocket upgrades over TCP to prove:
	// 1. Disallowed cross-origin requests return 403 and never dial upstream.
	// 2. Allowed upgrades (no Origin, same-origin, allowlisted Origin, Bearer,
	//    and Sec-WebSocket-Protocol: realtime, openai-insecure-api-key.<key>)
	//    complete the handshake, relay frames, negotiate "realtime", and never
	//    forward the client's subprotocol API key to the upstream provider.
	var upstreamDials atomic.Int32
	var upstreamProto atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamDials.Add(1)
		upstreamProto.Store(r.Header.Get("Sec-WebSocket-Protocol"))
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		conn.SetReadLimit(realtime.MaxFrameBytes)
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		for {
			typ, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			if err := conn.Write(r.Context(), typ, data); err != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	tests := []struct {
		name           string
		cfg            *Config
		path           string
		originFn       func(gatewayURL string) string
		headers        http.Header
		subprotocols   []string
		wantAllowed    bool
		wantStatus     int
		wantSubproto   string
	}{
		{
			name:        "sdk client without origin in no-auth mode",
			cfg:         &Config{RealtimeEnabled: true},
			path:        "/v1/realtime?model=gpt-realtime",
			wantAllowed: true,
		},
		{
			name:        "same-origin browser in no-auth mode",
			cfg:         &Config{RealtimeEnabled: true},
			path:        "/v1/realtime?model=gpt-realtime",
			originFn:    func(gatewayURL string) string { return gatewayURL },
			wantAllowed: true,
		},
		{
			name:       "cross-origin browser in no-auth mode rejected without dialing upstream",
			cfg:        &Config{RealtimeEnabled: true},
			path:       "/v1/realtime?model=gpt-realtime",
			originFn:   func(string) string { return "https://evil.example" },
			wantStatus: http.StatusForbidden,
		},
		{
			name: "cross-origin browser with ambient cookie rejected without dialing upstream",
			cfg: &Config{
				RealtimeEnabled: true,
				RequestAuthenticators: []ext.RequestAuthenticator{
					cookieSessionAuthenticator{
						cookieName:  "gomodel_session",
						cookieValue: "cookie-123",
						principalID: "oidc:alice",
						userPath:    "/users/alice",
					},
				},
			},
			path:       "/v1/realtime?model=gpt-realtime",
			originFn:   func(string) string { return "https://other.example.com" },
			headers:    http.Header{"Cookie": {"gomodel_session=cookie-123"}},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "cross-origin browser with ambient cookie and explicit allowlist allowed",
			cfg: &Config{
				RealtimeEnabled:        true,
				RealtimeAllowedOrigins: []string{"https://app.example.com"},
				RequestAuthenticators: []ext.RequestAuthenticator{
					cookieSessionAuthenticator{
						cookieName:  "gomodel_session",
						cookieValue: "cookie-123",
						principalID: "oidc:alice",
						userPath:    "/users/alice",
					},
				},
			},
			path:        "/v1/realtime?model=gpt-realtime",
			originFn:    func(string) string { return "https://app.example.com" },
			headers:     http.Header{"Cookie": {"gomodel_session=cookie-123"}},
			wantAllowed: true,
		},
		{
			name: "cross-origin browser with openai-insecure-api-key subprotocol allowed and secret stripped upstream",
			cfg: &Config{
				RealtimeEnabled: true,
				Authenticator: mockAuthenticator{
					enabled:   true,
					tokenToID: map[string]string{"sk_gom_browser": "key-browser"},
				},
				RequestAuthenticators: []ext.RequestAuthenticator{
					cookieSessionAuthenticator{
						cookieName:  "gomodel_session",
						cookieValue: "cookie-123",
						principalID: "oidc:alice",
						userPath:    "/users/alice",
					},
				},
			},
			path:         "/v1/realtime?model=gpt-realtime",
			originFn:     func(string) string { return "https://app.example.com" },
			subprotocols: []string{"realtime", "openai-insecure-api-key.sk_gom_browser"},
			wantAllowed:  true,
			wantSubproto: "realtime",
		},
		{
			name: "cross-origin passthrough upgrade with openai-insecure-api-key subprotocol allowed",
			cfg: &Config{
				RealtimeEnabled:             true,
				MasterKey:                   "master-secret",
				EnabledPassthroughProviders: []string{"openai"},
			},
			path:         "/p/openai/v1/realtime?model=gpt-realtime",
			originFn:     func(string) string { return "https://app.example.com" },
			subprotocols: []string{"realtime", "openai-insecure-api-key.master-secret"},
			wantAllowed:  true,
			wantSubproto: "realtime",
		},
		{
			name: "wrong openai-insecure-api-key subprotocol rejected with 401 even when cookie is present",
			cfg: &Config{
				RealtimeEnabled: true,
				MasterKey:       "master-secret",
				RequestAuthenticators: []ext.RequestAuthenticator{
					cookieSessionAuthenticator{
						cookieName:  "gomodel_session",
						cookieValue: "cookie-123",
						principalID: "oidc:alice",
						userPath:    "/users/alice",
					},
				},
			},
			path:         "/v1/realtime?model=gpt-realtime",
			originFn:     func(string) string { return "https://app.example.com" },
			headers:      http.Header{"Cookie": {"gomodel_session=cookie-123"}},
			subprotocols: []string{"realtime", "openai-insecure-api-key.wrong-key"},
			wantStatus:   http.StatusUnauthorized,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstreamDials.Store(0)
			upstreamProto.Store("")

			mock := &realtimeWebRTCMock{
				mockProvider: &mockProvider{supportedModels: []string{"gpt-realtime"}},
				realtimeTarget: &core.RealtimeTarget{
					URL: "ws" + strings.TrimPrefix(upstream.URL, "http"),
				},
			}
			gateway := httptest.NewServer(New(mock, tt.cfg))
			defer gateway.Close()

			headers := http.Header{}
			for k, vals := range tt.headers {
				headers[k] = append([]string(nil), vals...)
			}
			if tt.originFn != nil {
				headers.Set("Origin", tt.originFn(gateway.URL))
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			wsTarget := "ws" + strings.TrimPrefix(gateway.URL, "http") + tt.path
			conn, resp, err := websocket.Dial(ctx, wsTarget, &websocket.DialOptions{
				HTTPHeader:   headers,
				Subprotocols: tt.subprotocols,
			})

			if !tt.wantAllowed {
				require.Error(t, err)
				require.NotNil(t, resp)
				assert.Equal(t, tt.wantStatus, resp.StatusCode)
				body, readErr := io.ReadAll(resp.Body)
				require.NoError(t, readErr)
				assert.Contains(t, string(body), `"error"`)
				assert.Zero(t, upstreamDials.Load(), "upstream must not be dialed when upgrade is rejected")
				return
			}

			require.NoError(t, err)
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			assert.Equal(t, tt.wantSubproto, conn.Subprotocol())

			require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`)))
			typ, msg, err := conn.Read(ctx)
			require.NoError(t, err)
			assert.Equal(t, websocket.MessageText, typ)
			assert.Equal(t, `{"type":"ping"}`, string(msg))

			assert.EqualValues(t, 1, upstreamDials.Load())
			gotUpstreamProto, _ := upstreamProto.Load().(string)
			assert.NotContains(t, gotUpstreamProto, "openai-insecure-api-key", "subprotocol credential must never reach upstream")
			assert.NotContains(t, gotUpstreamProto, "sk_gom_browser")
			assert.NotContains(t, gotUpstreamProto, "master-secret")
		})
	}
}
