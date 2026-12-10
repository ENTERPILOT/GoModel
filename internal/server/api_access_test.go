package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/admin"
	"github.com/enterpilot/gomodel/internal/apiaccess"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/dashboardlogin"
)

const (
	seatChat    = "/p/openrouter/v1/chat/completions"
	seatPattern = "POST " + seatChat
)

// apiAccessDenials maps the codes the guard refuses a request with to their
// messages. The Anthropic and Gemini error envelopes carry only the message.
var apiAccessDenials = map[string]string{
	"api_access_denied":         "does not have access to this endpoint",
	"passthrough_access_denied": "does not have passthrough access",
	"dashboard_access_denied":   "does not have dashboard access",
	// A user path's list refused, not the credential's own.
	"user_path_api_access_denied": "does not allow this endpoint",
}

// denialOf returns the code of the guard's refusal in rec, or "" when the
// guard let the request through.
func denialOf(rec *httptest.ResponseRecorder) string {
	if rec.Code != http.StatusForbidden {
		return ""
	}
	for code, message := range apiAccessDenials {
		if strings.Contains(rec.Body.String(), message) {
			return code
		}
	}
	return ""
}

// accessKeys returns an authenticator with one managed key per list: the key
// named name holds access[name].
func accessKeys(access map[string][]string) mockAuthenticator {
	ids := make(map[string]string, len(access))
	for token := range access {
		ids[token] = "key-" + token
	}
	return mockAuthenticator{enabled: true, tokenToID: ids, tokenAccess: access}
}

func extensionPing(e *echo.Echo) {
	e.GET("/ext/ping", func(c *echo.Context) error { return c.String(http.StatusOK, "pong") })
}

// newEveryRouteServer mounts every route core can register, and one
// extension route of each kind.
func newEveryRouteServer(t *testing.T, authenticator BearerTokenAuthenticator) *Server {
	t.Helper()
	login, err := dashboardlogin.New(dashboardTestUsername, dashboardTestPassword)
	require.NoError(t, err)
	return New(&mockProvider{passthroughResponse: okPassthroughResponse()}, &Config{
		MasterKey:             "master-key",
		Authenticator:         authenticator,
		MetricsEnabled:        true,
		PprofEnabled:          true,
		SwaggerEnabled:        true,
		RealtimeEnabled:       true,
		AuthVerifyEnabled:     true,
		MCPEnabled:            true,
		MCPGateway:            newEmptyMCPGateway(t),
		AdminEndpointsEnabled: true,
		AdminUIEnabled:        true,
		AdminHandler:          admin.NewHandler(nil, nil),
		DashboardHandler:      newDashboardHandler(t),
		DashboardLogin:        dashboardlogin.NewHandler(login, "/"),
		ExtraRoutes:           []func(*echo.Echo){extensionPing},
		ExtraAdminRoutes:      []func(*echo.Group){vaultsStatusRoute},
	})
}

// specGroup is the group the API access design gives a path, written down
// apart from where routes are registered.
func specGroup(route echo.RouteInfo) apiaccess.Group {
	path := route.Path
	under := func(prefix string) bool { return path == prefix || strings.HasPrefix(path, prefix+"/") }
	switch {
	case route.Method == echo.RouteNotFound:
		// The admin API's catch-all, for paths below /admin no route serves.
		return apiaccess.Admin
	case under("/admin/dashboard"), under("/admin/static"), path == admin.MCPOAuthCallbackPath, path == dashboardlogin.SessionPath, path == "/admin/":
		return publicRoutes
	case path == "/", path == "/admin", under("/health"), under("/version"), under("/metrics"), under("/debug"), under("/swagger"):
		return publicRoutes
	case under("/admin"):
		return apiaccess.Admin
	case under("/p"):
		return apiaccess.Passthrough
	case under("/mcp"):
		return apiaccess.MCP
	case under("/v1beta"):
		return apiaccess.Gemini
	case under("/v1/messages"):
		return apiaccess.Anthropic
	case under("/v1/models"), path == "/v1/usage", path == "/v1/auth/verify":
		return apiaccess.Info
	case under("/v1"):
		return apiaccess.OpenAI
	case under("/ext"):
		return apiaccess.Extension
	}
	return ""
}

// routeRequest returns a request that matches route, already canceled so
// that a handler it reaches returns at once instead of streaming, profiling
// or calling a provider. Authentication and the guard do not look at that.
func routeRequest(route echo.RouteInfo, bearer string) *http.Request {
	path := strings.NewReplacer("*", "x").Replace(route.Path)
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		if strings.HasPrefix(segment, ":") {
			segments[i] = "x"
		}
	}
	method := route.Method
	if method == echo.RouteNotFound {
		// A group's catch-all answers the methods no route at the path serves.
		method = http.MethodPost
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, method, strings.Join(segments, "/"), nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return req
}

func deniedCodeOf(rec *httptest.ResponseRecorder) string {
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return body.Error.Code
}

// Every route is either public or part of an API access group. A route added
// with e.GET instead of through a group registrar fails here: declare its
// group where it is registered in New.
func TestEveryRouteDeclaresItsAPIAccessGroup(t *testing.T) {
	access := map[string][]string{"nothing": {}, "standard": {"standard"}}
	for _, group := range apiaccess.Groups() {
		access[string(group)] = []string{string(group)}
	}
	srv := newEveryRouteServer(t, accessKeys(access))

	serve := func(route echo.RouteInfo, bearer string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, routeRequest(route, bearer))
		return rec
	}

	seen := map[apiaccess.Group]int{}
	for _, route := range srv.echo.Router().Routes() {
		t.Run(route.Method+" "+route.Path, func(t *testing.T) {
			group, declared := srv.routes.declared(route.Method, route.Path)
			require.True(t, declared, "register the route through routes.in(group) so it declares its API access group")
			require.Equal(t, specGroup(route), group)
			seen[group]++

			if group == publicRoutes {
				for _, bearer := range []string{"", "nothing"} {
					rec := serve(route, bearer)
					assert.NotEqual(t, http.StatusUnauthorized, rec.Code, "a public route takes no credential (bearer %q)", bearer)
					assert.Empty(t, denialOf(rec), "bearer %q", bearer)
				}
				return
			}

			assert.Equal(t, http.StatusUnauthorized, serve(route, "").Code, "a route in a group takes a credential")

			wantCode := "api_access_denied"
			holder := string(group)
			switch group {
			case apiaccess.Admin:
				wantCode = "dashboard_access_denied"
			case apiaccess.Passthrough:
				wantCode = "passthrough_access_denied"
			case apiaccess.Extension:
				holder = "standard"
			}
			rec := serve(route, "nothing")
			assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Equal(t, wantCode, denialOf(rec), rec.Body.String())

			for _, bearer := range []string{holder, "master-key"} {
				rec = serve(route, bearer)
				assert.NotEqual(t, http.StatusUnauthorized, rec.Code, "bearer %q", bearer)
				assert.Empty(t, denialOf(rec), "bearer %q: %s", bearer, rec.Body.String())
			}

			standard := serve(route, "standard")
			if group == apiaccess.Admin || group == apiaccess.Passthrough {
				assert.Equal(t, wantCode, denialOf(standard), "standard leaves out the privileged groups")
			} else {
				assert.Empty(t, denialOf(standard), "standard covers %s", group)
			}
		})
	}
	for _, group := range append(apiaccess.Groups(), apiaccess.Extension, publicRoutes) {
		assert.NotZero(t, seen[group], "no route of group %s was mounted", group)
	}
}

// One allowed and one denied request per group, end to end.
func TestAPIAccessGroupsOpenTheirRoutesOnly(t *testing.T) {
	const chatBody = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`
	routes := []struct {
		group  apiaccess.Group
		method string
		path   string
		body   string
		// wantStatus is what the route answers once the guard lets it through.
		wantStatus int
	}{
		{group: apiaccess.OpenAI, method: http.MethodPost, path: "/v1/chat/completions", body: chatBody, wantStatus: http.StatusOK},
		{group: apiaccess.OpenAI, method: http.MethodPost, path: "/v1/embeddings", body: `{"model":"text-embedding-3-small","input":"hi"}`, wantStatus: http.StatusOK},
		{group: apiaccess.Anthropic, method: http.MethodPost, path: "/v1/messages", body: `{"model":"gpt-4o-mini","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, wantStatus: http.StatusOK},
		{group: apiaccess.Gemini, method: http.MethodGet, path: "/v1beta/models", wantStatus: http.StatusOK},
		{group: apiaccess.MCP, method: http.MethodPost, path: "/mcp", body: mcpInitializeBody, wantStatus: http.StatusOK},
		{group: apiaccess.Info, method: http.MethodGet, path: "/v1/models", wantStatus: http.StatusOK},
		{group: apiaccess.Info, method: http.MethodGet, path: "/v1/auth/verify", wantStatus: http.StatusOK},
		{group: apiaccess.Passthrough, method: http.MethodGet, path: "/p/openai/models", wantStatus: http.StatusOK},
		// The auth key service is not wired, so the admin API answers 503
		// once the guard lets the request through.
		{group: apiaccess.Admin, method: http.MethodGet, path: "/admin/auth-keys", wantStatus: http.StatusServiceUnavailable},
		{group: apiaccess.Admin, method: http.MethodGet, path: "/admin/api/v1/auth-keys", wantStatus: http.StatusServiceUnavailable},
		{group: apiaccess.Admin, method: http.MethodGet, path: "/admin/vaults/status", wantStatus: http.StatusOK},
		{group: apiaccess.Extension, method: http.MethodGet, path: "/ext/ping", wantStatus: http.StatusOK},
	}

	access := map[string][]string{"standard": {"standard"}}
	for _, group := range apiaccess.Groups() {
		var others []string
		for _, other := range apiaccess.Groups() {
			if other != group {
				others = append(others, string(other))
			}
		}
		access["only-"+string(group)] = []string{string(group)}
		access["all-but-"+string(group)] = others
	}
	denialCode := func(group apiaccess.Group) string {
		switch group {
		case apiaccess.Admin:
			return "dashboard_access_denied"
		case apiaccess.Passthrough:
			return "passthrough_access_denied"
		}
		return "api_access_denied"
	}

	for _, route := range routes {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			mock := &mockProvider{
				response: &core.ChatResponse{
					ID: "chat-1", Object: "chat.completion", Model: "gpt-4o-mini",
					Choices: []core.Choice{{Message: core.ResponseMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"}},
				},
				embeddingResponse:   &core.EmbeddingResponse{Object: "list", Model: "text-embedding-3-small"},
				modelsResponse:      &core.ModelsResponse{Object: "list"},
				passthroughResponse: okPassthroughResponse(),
				supportedModels:     []string{"gpt-4o-mini", "text-embedding-3-small"},
			}
			srv := New(mock, &Config{
				MasterKey:             "master-key",
				Authenticator:         accessKeys(access),
				AuthVerifyEnabled:     true,
				MCPEnabled:            true,
				MCPGateway:            newEmptyMCPGateway(t),
				AdminEndpointsEnabled: true,
				AdminHandler:          admin.NewHandler(nil, nil),
				ExtraRoutes:           []func(*echo.Echo){extensionPing},
				ExtraAdminRoutes:      []func(*echo.Group){vaultsStatusRoute},
			})
			call := func(bearer string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(route.method, route.path, strings.NewReader(route.body))
				req.Header.Set("Authorization", "Bearer "+bearer)
				if route.body != "" {
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Accept", "application/json, text/event-stream")
				}
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				return rec
			}

			allowed := []string{"master-key"}
			var denied []string
			switch route.group {
			case apiaccess.Extension:
				// No entry names the extension group; standard covers it.
				allowed = append(allowed, "standard")
				denied = append(denied, "only-openai", "only-admin", "all-but-admin")
			case apiaccess.Admin, apiaccess.Passthrough:
				allowed = append(allowed, "only-"+string(route.group))
				denied = append(denied, "all-but-"+string(route.group), "standard")
			case apiaccess.Info:
				// Every model API group opens the info routes too.
				allowed = append(allowed, "only-info", "only-openai", "all-but-info", "standard")
				denied = append(denied, "only-admin", "only-passthrough")
			default:
				allowed = append(allowed, "only-"+string(route.group), "standard")
				denied = append(denied, "all-but-"+string(route.group))
			}
			for _, bearer := range allowed {
				rec := call(bearer)
				assert.Equal(t, route.wantStatus, rec.Code, "%s is allowed: %s", bearer, rec.Body.String())
			}
			for _, bearer := range denied {
				rec := call(bearer)
				require.Equal(t, http.StatusForbidden, rec.Code, "%s is denied: %s", bearer, rec.Body.String())
				assert.Equal(t, denialCode(route.group), denialOf(rec), "%s: %s", bearer, rec.Body.String())
			}
		})
	}
}

// readTracker reports whether anything read the request body.
type readTracker struct {
	io.Reader
	read bool
}

func (r *readTracker) Read(p []byte) (int, error) {
	r.read = true
	return r.Reader.Read(p)
}

// A seat key confined to one model and one endpoint.
func TestAPIAccessPatternConfinesAKeyToOneEndpoint(t *testing.T) {
	const body = `{"model":"openai/gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	tests := []struct {
		name       string
		method     string
		target     string
		wantStatus int
		wantCode   string
	}{
		{name: "the endpoint", method: http.MethodPost, target: seatChat, wantStatus: http.StatusOK},
		{name: "the endpoint with a query", method: http.MethodPost, target: seatChat + "?trace=1", wantStatus: http.StatusOK},
		{name: "another method", method: http.MethodGet, target: seatChat, wantStatus: http.StatusForbidden, wantCode: "passthrough_access_denied"},
		{name: "another passthrough path", method: http.MethodPost, target: "/p/openrouter/v1/embeddings", wantStatus: http.StatusForbidden, wantCode: "passthrough_access_denied"},
		{name: "the same path without the v1 alias", method: http.MethodPost, target: "/p/openrouter/chat/completions", wantStatus: http.StatusForbidden, wantCode: "passthrough_access_denied"},
		{name: "another provider", method: http.MethodPost, target: "/p/openai/v1/chat/completions", wantStatus: http.StatusForbidden, wantCode: "passthrough_access_denied"},
		{name: "the translated route", method: http.MethodPost, target: "/v1/chat/completions", wantStatus: http.StatusForbidden, wantCode: "api_access_denied"},
		{name: "the models list", method: http.MethodGet, target: "/v1/models", wantStatus: http.StatusForbidden, wantCode: "api_access_denied"},
		{name: "the admin API", method: http.MethodGet, target: "/admin/auth-keys", wantStatus: http.StatusForbidden, wantCode: "dashboard_access_denied"},
		{name: "an escaped spelling of the endpoint", method: http.MethodPost, target: "/p/openrouter/v1/chat/completion%73", wantStatus: http.StatusForbidden, wantCode: "passthrough_access_denied"},
		{name: "a dot-dot detour to the endpoint", method: http.MethodPost, target: "/p/openrouter/v1/models/.." + "/chat/completions", wantStatus: http.StatusForbidden, wantCode: "passthrough_access_denied"},
		{name: "an encoded dot-dot detour", method: http.MethodPost, target: "/p/openrouter/v1/models/%2e%2e/chat/completions", wantStatus: http.StatusForbidden, wantCode: "passthrough_access_denied"},
		{name: "an empty segment", method: http.MethodPost, target: "/p/openrouter//v1/chat/completions", wantStatus: http.StatusForbidden, wantCode: "passthrough_access_denied"},
		{name: "a trailing slash", method: http.MethodPost, target: seatChat + "/", wantStatus: http.StatusForbidden, wantCode: "passthrough_access_denied"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockProvider{passthroughResponse: okPassthroughResponse()}
			authenticator := accessKeys(map[string][]string{"seat": {seatPattern}})
			authenticator.tokenAllowed = map[string][]string{"seat": {"openrouter/openai/gpt-4o"}}
			srv := New(mock, &Config{
				MasterKey:             "master-key",
				Authenticator:         authenticator,
				AdminEndpointsEnabled: true,
				AdminHandler:          admin.NewHandler(nil, nil),
			})
			tracked := &readTracker{Reader: strings.NewReader(body)}
			req := httptest.NewRequest(tt.method, tt.target, tracked)
			req.Header.Set("Authorization", "Bearer seat")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			if tt.wantStatus == http.StatusForbidden {
				assert.Equal(t, tt.wantCode, deniedCodeOf(rec))
				assert.Nil(t, mock.lastPassthroughReq, "a denied request must not reach the provider")
				assert.False(t, tracked.read, "a denied request's body is not read")
				return
			}
			require.NotNil(t, mock.lastPassthroughReq)
			assert.Equal(t, "openrouter", mock.lastPassthroughProvider)
		})
	}
}

// A double slash at the start of the request target never reaches the route
// a pattern names, however the server parses it.
func TestAPIAccessPatternIgnoresALeadingDoubleSlash(t *testing.T) {
	mock := &mockProvider{passthroughResponse: okPassthroughResponse()}
	srv := New(mock, &Config{MasterKey: "master-key", Authenticator: accessKeys(map[string][]string{"seat": {seatPattern}})})
	req := httptest.NewRequest(http.MethodPost, "http://gateway.test/"+seatChat, strings.NewReader(`{}`))
	require.Equal(t, "/"+seatChat, req.URL.Path)
	req.Header.Set("Authorization", "Bearer seat")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	assert.NotEqual(t, http.StatusOK, rec.Code)
	assert.Nil(t, mock.lastPassthroughReq)
}

// The allowed_models checks still apply to a request the guard lets through.
func TestAPIAccessLeavesModelChecksInPlace(t *testing.T) {
	denied := core.NewInvalidRequestError("model not allowed", nil).WithCode("model_access_denied")
	mock := &mockProvider{passthroughResponse: okPassthroughResponse()}
	srv := New(mock, &Config{
		MasterKey:       "master-key",
		Authenticator:   accessKeys(map[string][]string{"seat": {seatPattern}}),
		ModelAuthorizer: &recordingModelAuthorizer{err: denied},
	})
	req := httptest.NewRequest(http.MethodPost, seatChat, strings.NewReader(`{"model":"anthropic/claude-sonnet-4-6","messages":[]}`))
	req.Header.Set("Authorization", "Bearer seat")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "model_access_denied")
	assert.Nil(t, mock.lastPassthroughReq)
}

func TestAPIAccessPatternsUnderABasePath(t *testing.T) {
	mock := &mockProvider{passthroughResponse: okPassthroughResponse()}
	srv := New(mock, &Config{
		BasePath:      "/gateway",
		MasterKey:     "master-key",
		Authenticator: accessKeys(map[string][]string{"seat": {seatPattern}}),
	})
	call := func(target string) int {
		req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer seat")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}
	assert.Equal(t, http.StatusOK, call("/gateway"+seatChat), "a pattern is written without the base path")
	assert.Equal(t, http.StatusForbidden, call("/gateway/p/openrouter/v1/embeddings"))
}

// Patterns reach any route but the admin API, whatever group it is in.
func TestAPIAccessPatternsAcrossGroups(t *testing.T) {
	access := map[string][]string{
		"embeddings": {"POST /v1/embeddings"},
		"files":      {"/v1/files/*"},
		"ext":        {"GET /ext/ping"},
	}
	mock := &mockProvider{
		embeddingResponse: &core.EmbeddingResponse{Object: "list", Model: "text-embedding-3-small"},
		supportedModels:   []string{"text-embedding-3-small"},
	}
	srv := New(mock, &Config{
		MasterKey:     "master-key",
		Authenticator: accessKeys(access),
		ExtraRoutes:   []func(*echo.Echo){extensionPing},
	})
	tests := []struct {
		bearer     string
		method     string
		path       string
		body       string
		wantDenied bool
	}{
		{bearer: "embeddings", method: http.MethodPost, path: "/v1/embeddings", body: `{"model":"text-embedding-3-small","input":"hi"}`},
		{bearer: "embeddings", method: http.MethodPost, path: "/v1/chat/completions", body: `{}`, wantDenied: true},
		{bearer: "files", method: http.MethodGet, path: "/v1/files/file-1"},
		{bearer: "files", method: http.MethodGet, path: "/v1/files/file-1/content"},
		{bearer: "files", method: http.MethodGet, path: "/v1/files", wantDenied: true},
		{bearer: "ext", method: http.MethodGet, path: "/ext/ping"},
		{bearer: "ext", method: http.MethodGet, path: "/v1/models", wantDenied: true},
	}
	for _, tt := range tests {
		req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
		req.Header.Set("Authorization", "Bearer "+tt.bearer)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if tt.wantDenied {
			assert.Equal(t, "api_access_denied", deniedCodeOf(rec), "%s %s %s", tt.bearer, tt.method, tt.path)
			continue
		}
		assert.NotEqual(t, http.StatusForbidden, rec.Code, "%s %s %s: %s", tt.bearer, tt.method, tt.path, rec.Body.String())
	}
}

// A key whose stored list holds nothing this version knows may call nothing.
func TestAPIAccessUnknownEntriesDeny(t *testing.T) {
	srv := New(&mockProvider{modelsResponse: &core.ModelsResponse{Object: "list"}}, &Config{
		MasterKey:     "master-key",
		Authenticator: accessKeys(map[string][]string{"future": {"video", "/*"}, "none": nil}),
	})
	for _, bearer := range []string{"future", "none"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code, bearer)
		assert.Equal(t, "api_access_denied", deniedCodeOf(rec), bearer)
	}
}

// A path no route serves keeps its 404, and a public route stays open, for a
// key that may call nothing else.
func TestAPIAccessLeavesUnroutedAndPublicRequestsAlone(t *testing.T) {
	srv := New(&mockProvider{}, &Config{
		MasterKey:     "master-key",
		Authenticator: accessKeys(map[string][]string{"seat": {seatPattern}}),
	})
	tests := []struct {
		method     string
		path       string
		wantStatus int
	}{
		{method: http.MethodGet, path: "/v1/nope", wantStatus: http.StatusNotFound},
		{method: http.MethodDelete, path: "/v1/chat/completions", wantStatus: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/health", wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		req := httptest.NewRequest(tt.method, tt.path, nil)
		req.Header.Set("Authorization", "Bearer seat")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assert.Equal(t, tt.wantStatus, rec.Code, "%s %s: %s", tt.method, tt.path, rec.Body.String())
	}
}

// A route that declared no group is closed to every group entry: only a
// pattern, or a credential that is not a managed key, reaches it.
func TestAPIAccessDeniesARouteWithoutAGroup(t *testing.T) {
	srv := New(&mockProvider{}, &Config{
		MasterKey: "master-key",
		Authenticator: accessKeys(map[string][]string{
			"everything": {"standard", "passthrough", "admin"},
			"pattern":    {"GET /late"},
		}),
	})
	srv.echo.GET("/late", func(c *echo.Context) error { return c.String(http.StatusOK, "late") })

	wantStatus := map[string]int{"everything": http.StatusForbidden, "pattern": http.StatusOK, "master-key": http.StatusOK}
	for bearer, want := range wantStatus {
		req := httptest.NewRequest(http.MethodGet, "/late", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assert.Equal(t, want, rec.Code, bearer)
	}
}

// An extension may serve a page where core would redirect to the dashboard.
// That page takes a credential, so it is not public like the redirect.
func TestAPIAccessTreatsAnExtensionRouteOverARedirectAsExtension(t *testing.T) {
	home := func(e *echo.Echo) {
		e.GET("/", func(c *echo.Context) error { return c.String(http.StatusOK, "home") })
	}
	srv := New(&mockProvider{}, &Config{
		MasterKey:             "master-key",
		Authenticator:         accessKeys(map[string][]string{"standard": {"standard"}, "openai": {"openai"}}),
		AdminEndpointsEnabled: true,
		AdminUIEnabled:        true,
		AdminHandler:          admin.NewHandler(nil, nil),
		DashboardHandler:      newDashboardHandler(t),
		ExtraRoutes:           []func(*echo.Echo){home},
	})
	group, declared := srv.routes.declared(http.MethodGet, "/")
	require.True(t, declared)
	assert.Equal(t, apiaccess.Extension, group)

	wantStatus := map[string]int{"standard": http.StatusOK, "openai": http.StatusForbidden}
	for bearer, want := range wantStatus {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assert.Equal(t, want, rec.Code, bearer)
	}
}

// Metrics take a credential only when asked to; then the info group opens them.
func TestAPIAccessMetricsFollowTheirAuthSetting(t *testing.T) {
	keys := accessKeys(map[string][]string{"info": {"info"}, "openai": {"openai"}, "seat": {"POST /v1/embeddings"}})
	call := func(srv *Server, bearer string) int {
		req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec.Code
	}

	open := New(&mockProvider{}, &Config{MasterKey: "master-key", Authenticator: keys, MetricsEnabled: true})
	assert.Equal(t, http.StatusOK, call(open, ""))
	assert.Equal(t, http.StatusOK, call(open, "openai"))

	protected := New(&mockProvider{}, &Config{MasterKey: "master-key", Authenticator: keys, MetricsEnabled: true, MetricsRequireAuth: true})
	assert.Equal(t, http.StatusUnauthorized, call(protected, ""))
	assert.Equal(t, http.StatusOK, call(protected, "info"))
	assert.Equal(t, http.StatusOK, call(protected, "openai"))
	assert.Equal(t, http.StatusForbidden, call(protected, "seat"))
	assert.Equal(t, http.StatusOK, call(protected, "master-key"))
}

// API access lists are a managed key's. An extension identity keeps what it
// could call before: everything, and the admin API with dashboard access.
func TestAPIAccessLeavesExtensionIdentitiesAlone(t *testing.T) {
	tests := []struct {
		name          string
		dashboard     bool
		wantAdminCode int
	}{
		{name: "without dashboard access", wantAdminCode: http.StatusForbidden},
		{name: "with dashboard access", dashboard: true, wantAdminCode: http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			identity := &ext.Authentication{PrincipalID: "principal-1", UserPath: "/users/one", Method: "oidc", DashboardAccess: tt.dashboard}
			srv := New(&mockProvider{passthroughResponse: okPassthroughResponse(), modelsResponse: &core.ModelsResponse{Object: "list"}}, &Config{
				AdminEndpointsEnabled: true,
				AdminHandler:          admin.NewHandler(nil, nil),
				RequestAuthenticators: []ext.RequestAuthenticator{&mockRequestAuthenticator{result: identity}},
				ExtraRoutes:           []func(*echo.Echo){extensionPing},
			})
			wantStatus := map[string]int{
				"/v1/models":       http.StatusOK,
				"/p/openai/models": http.StatusOK,
				"/ext/ping":        http.StatusOK,
				"/admin/auth-keys": tt.wantAdminCode,
			}
			for path, want := range wantStatus {
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				assert.Equal(t, want, rec.Code, "%s: %s", path, rec.Body.String())
			}
		})
	}
}

// pathLimits is the API access list each user path sets.
type pathLimits map[string][]string

func (p pathLimits) DeniedAPIAccess(userPath string, group apiaccess.Group, method, escapedPath string) string {
	ancestors := core.UserPathAncestors(userPath)
	if len(ancestors) == 0 {
		ancestors = []string{"/"}
	}
	for _, ancestor := range ancestors {
		if !apiaccess.WithinLimit(p[ancestor], group, method, escapedPath) {
			return ancestor
		}
	}
	return ""
}

// A request must pass the list of every user path it is under as well as its
// key's: a key bound below a limited path cannot reach more than the path
// allows, whatever its own list says. A request without a path answers to the
// root, and so does one sent to a gateway that asks for no credential.
func TestUserPathAPIAccessLimitsWhatACredentialMayCall(t *testing.T) {
	const chat = `{"model":"openai/gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	team := pathLimits{"/team": {"openai"}}
	root := pathLimits{"/": {"openai"}}
	tests := []struct {
		name   string
		limits pathLimits
		// open serves the request from a gateway without authentication.
		open     bool
		bearer   string
		header   string
		method   string
		target   string
		wantCode string
		wantBy   string
	}{
		{name: "what the key and the path both allow", limits: team, bearer: "alice", method: http.MethodPost, target: "/v1/chat/completions"},
		{name: "a group the path leaves out", limits: team, bearer: "alice", method: http.MethodGet, target: "/v1beta/models", wantCode: "user_path_api_access_denied", wantBy: "/team"},
		{name: "passthrough the key holds and the path leaves out", limits: team, bearer: "alice", method: http.MethodPost, target: seatChat, wantCode: "user_path_api_access_denied", wantBy: "/team"},
		{name: "the key's own list is checked first", limits: team, bearer: "narrow", method: http.MethodPost, target: "/v1/chat/completions", wantCode: "api_access_denied"},
		{name: "a key bound to another path", limits: team, bearer: "other", method: http.MethodPost, target: seatChat},
		{name: "an unbound key that names the path", limits: team, bearer: "unbound", header: "/team/bob", method: http.MethodPost, target: seatChat, wantCode: "user_path_api_access_denied", wantBy: "/team"},
		{name: "an unbound key that names the path on a route without a snapshot", limits: pathLimits{"/team": {seatPattern}}, bearer: "unbound", header: "/team/bob", method: http.MethodGet, target: "/v1/models", wantCode: "user_path_api_access_denied", wantBy: "/team"},
		{name: "an unbound key that names no path", limits: team, bearer: "unbound", method: http.MethodPost, target: seatChat},
		{name: "a bound key cannot leave its path by header", limits: team, bearer: "alice", header: "/other", method: http.MethodPost, target: seatChat, wantCode: "user_path_api_access_denied", wantBy: "/team"},
		{name: "the master key is never limited", limits: team, bearer: "master-key", header: "/team/bob", method: http.MethodPost, target: seatChat},
		{name: "the root limits a key without a path", limits: root, bearer: "unbound", method: http.MethodPost, target: seatChat, wantCode: "user_path_api_access_denied", wantBy: "/"},
		{name: "the root does not limit the master key", limits: root, bearer: "master-key", method: http.MethodPost, target: seatChat},
		{name: "the root does not limit a public route", limits: root, method: http.MethodGet, target: "/health"},
		{name: "the root limits a gateway without authentication", limits: root, open: true, method: http.MethodGet, target: "/v1beta/models", wantCode: "user_path_api_access_denied", wantBy: "/"},
		{name: "a path named to a gateway without authentication", limits: team, open: true, header: "/team/bob", method: http.MethodGet, target: "/v1beta/models", wantCode: "user_path_api_access_denied", wantBy: "/team"},
		{name: "what the root allows on a gateway without authentication", limits: root, open: true, method: http.MethodPost, target: "/v1/chat/completions"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockProvider{passthroughResponse: okPassthroughResponse()}
			cfg := &Config{UserPathAPIAccess: tt.limits}
			if !tt.open {
				everything := []string{apiaccess.Standard, string(apiaccess.Passthrough)}
				authenticator := accessKeys(map[string][]string{
					"alice": everything, "other": everything, "unbound": everything, "narrow": {"gemini"},
				})
				authenticator.tokenPath = map[string]string{"alice": "/team/alice", "narrow": "/team/alice", "other": "/other"}
				cfg.MasterKey = "master-key"
				cfg.Authenticator = authenticator
			}
			srv := New(mock, cfg)
			tracked := &readTracker{Reader: strings.NewReader(chat)}
			req := httptest.NewRequest(tt.method, tt.target, tracked)
			if tt.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tt.bearer)
			}
			req.Header.Set("Content-Type", "application/json")
			if tt.header != "" {
				req.Header.Set(core.UserPathHeader, tt.header)
			}
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			if tt.wantCode == "" {
				assert.NotEqual(t, http.StatusForbidden, rec.Code, rec.Body.String())
				return
			}
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			// The Gemini error envelope carries no code; its message names
			// the denial instead.
			code := deniedCodeOf(rec)
			if code == "" {
				code = denialOf(rec)
			}
			assert.Equal(t, tt.wantCode, code)
			assert.Nil(t, mock.lastPassthroughReq, "a denied request must not reach the provider")
			assert.False(t, tracked.read, "a denied request's body is not read")
			if tt.wantBy != "" {
				assert.Contains(t, rec.Body.String(), "user path "+tt.wantBy+" does not allow this endpoint")
			}
		})
	}
}
