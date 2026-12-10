package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/users"
)

const leafAlice = "/users/alice"

// routePermission is what one admin route needs.
type routePermission struct {
	permission ext.AdminPermission
	gateway    bool // the permission must be held over "/"
	// also is a second permission the route needs besides permission.
	also ext.AdminPermission
}

// openAdminRoutes describe the caller or the dashboard and need no permission.
var openAdminRoutes = []string{
	"GET /admin/access",
	"GET /admin/runtime/config",
}

// adminRoutePermissions is the permission every other admin route must
// declare. A route added without an entry here fails
// TestEveryAdminRouteDeclaresItsPermission.
var adminRoutePermissions = map[string]routePermission{
	"GET /admin/runtime/settings":      {ext.AdminSettingsRead, true, ""},
	"PUT /admin/runtime/settings/:key": {ext.AdminSettingsWrite, true, ""},
	"GET /admin/cache/overview":        {ext.AdminUsageRead, true, ""},
	"GET /admin/live/logs":             {ext.AdminRequestBodiesRead, true, ""},

	"GET /admin/usage/summary":              {ext.AdminUsageRead, false, ""},
	"GET /admin/usage/daily":                {ext.AdminUsageRead, false, ""},
	"GET /admin/usage/models":               {ext.AdminUsageRead, false, ""},
	"GET /admin/usage/user-paths":           {ext.AdminUsageRead, false, ""},
	"GET /admin/usage/labels":               {ext.AdminUsageRead, false, ""},
	"GET /admin/usage/endpoints":            {ext.AdminUsageRead, false, ""},
	"GET /admin/usage/breakdown":            {ext.AdminUsageRead, false, ""},
	"GET /admin/usage/invoice":              {ext.AdminUsageRead, false, ""},
	"GET /admin/usage/benchmark":            {ext.AdminUsageRead, false, ""},
	"GET /admin/usage/sessions":             {ext.AdminUsageRead, false, ""},
	"GET /admin/usage/log":                  {ext.AdminUsageRead, false, ""},
	"GET /admin/usage/throughput":           {ext.AdminUsageRead, true, ""},
	"POST /admin/usage/recalculate-pricing": {ext.AdminUsageWrite, true, ""},

	"GET /admin/request-logs":              {ext.AdminRequestLogsRead, false, ""},
	"GET /admin/request-logs/sessions":     {ext.AdminRequestLogsRead, false, ""},
	"GET /admin/request-logs/stats":        {ext.AdminRequestLogsRead, false, ""},
	"GET /admin/request-logs/detail":       {ext.AdminRequestBodiesRead, false, ""},
	"GET /admin/request-logs/conversation": {ext.AdminRequestBodiesRead, false, ""},
	"GET /admin/audit/log":                 {ext.AdminRequestLogsRead, false, ""},
	"GET /admin/audit/sessions":            {ext.AdminRequestLogsRead, false, ""},
	"GET /admin/audit/stats":               {ext.AdminRequestLogsRead, false, ""},
	"GET /admin/audit/detail":              {ext.AdminRequestBodiesRead, false, ""},
	"GET /admin/audit/conversation":        {ext.AdminRequestBodiesRead, false, ""},
	"GET /admin/media/:id":                 {ext.AdminRequestBodiesRead, false, ""},

	"GET /admin/providers/status":              {ext.AdminProvidersRead, true, ""},
	"POST /admin/runtime/refresh":              {ext.AdminProvidersWrite, true, ""},
	"GET /admin/provider-credentials":          {ext.AdminProvidersRead, true, ""},
	"GET /admin/provider-credentials/types":    {ext.AdminProvidersRead, true, ""},
	"PUT /admin/provider-credentials":          {ext.AdminProvidersWrite, true, ""},
	"DELETE /admin/provider-credentials/:name": {ext.AdminProvidersWrite, true, ""},

	"GET /admin/budgets":            {ext.AdminBudgetsRead, false, ""},
	"PUT /admin/budgets":            {ext.AdminBudgetsWrite, false, ""},
	"DELETE /admin/budgets":         {ext.AdminBudgetsWrite, false, ""},
	"GET /admin/budgets/settings":   {ext.AdminBudgetsRead, false, ""},
	"PUT /admin/budgets/settings":   {ext.AdminBudgetsWrite, true, ""},
	"POST /admin/budgets/reset-one": {ext.AdminBudgetsWrite, false, ""},
	"POST /admin/budgets/reset":     {ext.AdminBudgetsWrite, true, ""},

	"GET /admin/rate-limits":            {ext.AdminRateLimitsRead, false, ""},
	"PUT /admin/rate-limits":            {ext.AdminRateLimitsWrite, false, ""},
	"DELETE /admin/rate-limits":         {ext.AdminRateLimitsWrite, false, ""},
	"POST /admin/rate-limits/reset-one": {ext.AdminRateLimitsWrite, false, ""},
	"POST /admin/rate-limits/reset":     {ext.AdminRateLimitsWrite, true, ""},

	"GET /admin/tagging/settings": {ext.AdminSettingsRead, true, ""},
	"PUT /admin/tagging/settings": {ext.AdminSettingsWrite, true, ""},

	"GET /admin/models":                     {ext.AdminModelsRead, false, ""},
	"GET /admin/models/categories":          {ext.AdminModelsRead, false, ""},
	"GET /admin/models/metadata":            {ext.AdminModelsRead, false, ""},
	"GET /admin/virtual-models":             {ext.AdminModelsRead, true, ""},
	"PUT /admin/virtual-models":             {ext.AdminModelsWrite, true, ""},
	"DELETE /admin/virtual-models":          {ext.AdminModelsWrite, true, ""},
	"GET /admin/model-pricing-overrides":    {ext.AdminModelsRead, true, ""},
	"PUT /admin/model-pricing-overrides":    {ext.AdminModelsWrite, true, ""},
	"DELETE /admin/model-pricing-overrides": {ext.AdminModelsWrite, true, ""},

	"GET /admin/model-metadata-overrides":    {ext.AdminModelsRead, true, ""},
	"PUT /admin/model-metadata-overrides":    {ext.AdminModelsWrite, true, ""},
	"DELETE /admin/model-metadata-overrides": {ext.AdminModelsWrite, true, ""},

	"GET /admin/mcp-servers":                    {ext.AdminMCPRead, true, ""},
	"GET /admin/mcp-servers/catalog":            {ext.AdminMCPRead, true, ""},
	"PUT /admin/mcp-servers":                    {ext.AdminMCPWrite, true, ""},
	"DELETE /admin/mcp-servers/:name":           {ext.AdminMCPWrite, true, ""},
	"POST /admin/mcp-servers/:name/reconnect":   {ext.AdminMCPWrite, true, ""},
	"GET /admin/mcp-servers/:name/catalog":      {ext.AdminMCPRead, true, ""},
	"POST /admin/mcp-servers/:name/oauth/start": {ext.AdminMCPWrite, true, ""},
	"DELETE /admin/mcp-servers/:name/oauth":     {ext.AdminMCPWrite, true, ""},
	"GET /admin/mcp-virtual-servers":            {ext.AdminMCPRead, true, ""},
	"PUT /admin/mcp-virtual-servers":            {ext.AdminMCPWrite, true, ""},
	"DELETE /admin/mcp-virtual-servers/:name":   {ext.AdminMCPWrite, true, ""},

	"GET /admin/auth-keys":                        {ext.AdminKeysRead, false, ""},
	"POST /admin/auth-keys":                       {ext.AdminKeysWrite, false, ""},
	"POST /admin/auth-keys/import":                {ext.AdminKeysWrite, true, ""},
	"PUT /admin/auth-keys/:id/name":               {ext.AdminKeysWrite, false, ""},
	"PUT /admin/auth-keys/:id/labels":             {ext.AdminKeysWrite, false, ""},
	"PUT /admin/auth-keys/:id/allowed-models":     {ext.AdminKeysWrite, false, ""},
	"PUT /admin/auth-keys/:id/api-access":         {ext.AdminKeysWrite, false, ""},
	"PUT /admin/auth-keys/:id/dashboard-access":   {ext.AdminKeysGrantAccess, false, ext.AdminKeysWrite},
	"PUT /admin/auth-keys/:id/passthrough-access": {ext.AdminKeysGrantAccess, false, ext.AdminKeysWrite},
	"POST /admin/auth-keys/:id/deactivate":        {ext.AdminKeysWrite, false, ""},

	"GET /admin/users":    {ext.AdminUsersRead, false, ""},
	"PUT /admin/users":    {ext.AdminUsersWrite, false, ""},
	"DELETE /admin/users": {ext.AdminUsersWrite, false, ""},

	"GET /admin/plugins":          {ext.AdminGuardrailsRead, true, ""},
	"GET /admin/guardrails/types": {ext.AdminGuardrailsRead, true, ""},
	"GET /admin/guardrails":       {ext.AdminGuardrailsRead, true, ""},
	"PUT /admin/guardrails":       {ext.AdminGuardrailsWrite, true, ""},
	"DELETE /admin/guardrails":    {ext.AdminGuardrailsWrite, true, ""},

	"GET /admin/workflows":                 {ext.AdminWorkflowsRead, true, ""},
	"GET /admin/workflows/guardrails":      {ext.AdminWorkflowsRead, true, ""},
	"GET /admin/workflows/:id":             {ext.AdminWorkflowsRead, true, ""},
	"POST /admin/workflows":                {ext.AdminWorkflowsWrite, true, ""},
	"POST /admin/workflows/:id/deactivate": {ext.AdminWorkflowsWrite, true, ""},
}

// restrictedContext returns r as sent by an extension identity limited to grants.
func restrictedContext(r *http.Request, grants map[ext.AdminPermission]string) *http.Request {
	ctx := ext.WithAuthentication(r.Context(), ext.Authentication{
		PrincipalID:     "oidc:alice",
		UserPath:        leafAlice,
		DashboardAccess: true,
		AdminAccess:     &ext.AdminAccess{Role: "test", Grants: grants},
	})
	// Core scopes an extension identity to its own user path before the
	// admin routes run.
	return r.WithContext(core.WithAccessScope(ctx, core.AccessScope{UserPath: leafAlice}))
}

// allGrantsExcept grants every permission but one over the whole gateway.
func allGrantsExcept(excluded ext.AdminPermission) map[ext.AdminPermission]string {
	grants := map[ext.AdminPermission]string{}
	for _, permission := range ext.AdminPermissions() {
		if permission != excluded {
			grants[permission] = "/"
		}
	}
	return grants
}

func serveRestricted(e *echo.Echo, route string, grants map[ext.AdminPermission]string) *httptest.ResponseRecorder {
	method, path, _ := strings.Cut(route, " ")
	path = strings.NewReplacer(":id", "x", ":key", "x", ":name", "x").Replace(path)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, restrictedContext(httptest.NewRequest(method, path, nil), grants))
	return rec
}

// deniedCode returns the code the permission or scope gate refused the
// request with, or "" when the request got past both. Handlers answer 403
// for reasons of their own (a missing license entitlement), which is past
// the gate.
func deniedCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	if rec.Code != http.StatusForbidden {
		return ""
	}
	switch code := errorCode(t, rec); code {
	case codeAdminPermissionDenied, codeAdminScopeDenied, codeUserPathOutOfScope:
		return code
	}
	return ""
}

func TestEveryAdminRouteDeclaresItsPermission(t *testing.T) {
	e := echo.New()
	(&Handler{}).RegisterRoutes(e.Group("/admin"))

	seen := map[string]bool{}
	for _, info := range e.Router().Routes() {
		route := info.Method + " " + info.Path
		seen[route] = true
		t.Run(route, func(t *testing.T) {
			if rec := serveRestricted(e, route, nil); slices.Contains(openAdminRoutes, route) {
				assert.Empty(t, deniedCode(t, rec), "an open route needs no permission")
				return
			}
			want, ok := adminRoutePermissions[route]
			require.True(t, ok, "declare the route's permission in routes.go and in adminRoutePermissions")

			rec := serveRestricted(e, route, nil)
			assert.Equal(t, codeAdminPermissionDenied, deniedCode(t, rec), "no grants")

			rec = serveRestricted(e, route, allGrantsExcept(want.permission))
			assert.Equal(t, codeAdminPermissionDenied, deniedCode(t, rec), "every permission but %s", want.permission)

			// held grants exactly what the route needs, over path.
			held := func(path string) map[ext.AdminPermission]string {
				grants := map[ext.AdminPermission]string{want.permission: path}
				if want.also != "" {
					grants[want.also] = path
				}
				return grants
			}
			if want.also != "" {
				rec = serveRestricted(e, route, allGrantsExcept(want.also))
				assert.Equal(t, codeAdminPermissionDenied, deniedCode(t, rec), "every permission but %s", want.also)
			}

			// A zero-value handler answers something other than 403 past the gate.
			rec = serveRestricted(e, route, held("/"))
			assert.Empty(t, deniedCode(t, rec), "%s over the gateway: %s", want.permission, rec.Body.String())

			rec = serveRestricted(e, route, held(scopeAlpha))
			if want.gateway {
				assert.Equal(t, codeAdminScopeDenied, deniedCode(t, rec), "%s over a subtree", want.permission)
			} else {
				assert.Empty(t, deniedCode(t, rec), "%s over a subtree", want.permission)
			}
		})
	}
	for route := range adminRoutePermissions {
		assert.True(t, seen[route], "adminRoutePermissions names %s, which is not registered", route)
	}
}

func TestUnrestrictedCredentialsHoldEveryPermission(t *testing.T) {
	e := echo.New()
	(&Handler{}).RegisterRoutes(e.Group("/admin"))

	tests := []struct {
		name string
		ctx  func(*http.Request) *http.Request
	}{
		{name: "master key", ctx: func(r *http.Request) *http.Request { return r }},
		{name: "extension identity without admin access", ctx: func(r *http.Request) *http.Request {
			return r.WithContext(ext.WithAuthentication(r.Context(), ext.Authentication{PrincipalID: "oidc:alice", DashboardAccess: true}))
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for route := range adminRoutePermissions {
				method, path, _ := strings.Cut(route, " ")
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, tt.ctx(httptest.NewRequest(method, strings.NewReplacer(":id", "x", ":key", "x", ":name", "x").Replace(path), nil)))
				assert.Empty(t, deniedCode(t, rec), route)
			}
		})
	}
}

func TestPermissionScopesTheRequest(t *testing.T) {
	// One identity, two reaches: usage over the gateway, keys on its own leaf.
	grants := map[ext.AdminPermission]string{
		ext.AdminUsageRead: "/",
		ext.AdminKeysRead:  leafAlice + "/",
	}
	var got core.AccessScope
	handler := func(c *echo.Context) error {
		got = requestScope(c)
		return c.NoContent(http.StatusNoContent)
	}
	e := echo.New()
	e.GET("/usage", handler, RequirePermission(ext.AdminUsageRead))
	e.GET("/keys", handler, RequirePermission(ext.AdminKeysRead))

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, restrictedContext(httptest.NewRequest(http.MethodGet, "/usage", nil), grants))
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.True(t, got.Global(), "a grant over / widens the request beyond the identity's own path")

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, restrictedContext(httptest.NewRequest(http.MethodGet, "/keys", nil), grants))
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, core.AccessScope{UserPath: leafAlice}, got)
}

func TestGrantOnUnusablePathIsNoGrant(t *testing.T) {
	// An empty path would read as the global scope if it were accepted.
	for _, path := range []string{"", "  ", "/a/../b", "/a:b"} {
		access := &ext.AdminAccess{Grants: map[ext.AdminPermission]string{ext.AdminUsageRead: path}}
		_, ok := grantedScope(access, ext.AdminUsageRead)
		assert.False(t, ok, "path %q", path)
	}
}

func TestAccessEndpointReportsRoleAndPermissions(t *testing.T) {
	h := NewHandler(nil, nil)
	c, rec := scopedRequest(t, http.MethodGet, "/admin/access", "", "")
	c.SetRequest(restrictedContext(c.Request(), map[ext.AdminPermission]string{
		ext.AdminUsageRead:           "/",
		ext.AdminKeysWrite:           "users/alice/",
		ext.AdminBudgetsRead:         "",  // unusable: not reported
		ext.AdminPermission("x:new"): "/", // unknown to this build: not reported
	}))
	require.NoError(t, h.Access(c))
	assert.JSONEq(t, `{
		"scope": "user_path", "user_path": "/users/alice", "role": "test",
		"permissions": {"usage:read": "/", "keys:write": "/users/alice"}
	}`, rec.Body.String())
}

func TestExtensionRoutePermission(t *testing.T) {
	e := echo.New()
	g := e.Group("/admin", RequireExtensionRoutePermission())
	ok := func(c *echo.Context) error { return c.NoContent(http.StatusNoContent) }
	g.GET("/vaults/status", ok)
	g.POST("/vaults/refresh", ok)

	tests := []struct {
		name     string
		method   string
		path     string
		grants   map[ext.AdminPermission]string
		wantCode string
	}{
		{name: "read without settings:read", method: http.MethodGet, path: "/admin/vaults/status", grants: allGrantsExcept(ext.AdminSettingsRead), wantCode: codeAdminPermissionDenied},
		{name: "read with settings:read over a subtree", method: http.MethodGet, path: "/admin/vaults/status", grants: map[ext.AdminPermission]string{ext.AdminSettingsRead: scopeAlpha}, wantCode: codeAdminScopeDenied},
		{name: "read with settings:read", method: http.MethodGet, path: "/admin/vaults/status", grants: map[ext.AdminPermission]string{ext.AdminSettingsRead: "/"}},
		{name: "write with settings:read only", method: http.MethodPost, path: "/admin/vaults/refresh", grants: map[ext.AdminPermission]string{ext.AdminSettingsRead: "/"}, wantCode: codeAdminPermissionDenied},
		{name: "write with settings:write", method: http.MethodPost, path: "/admin/vaults/refresh", grants: map[ext.AdminPermission]string{ext.AdminSettingsWrite: "/"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, restrictedContext(httptest.NewRequest(tt.method, tt.path, nil), tt.grants))
			assert.Equal(t, tt.wantCode, deniedCode(t, rec))
			if tt.wantCode == "" {
				assert.Equal(t, http.StatusNoContent, rec.Code)
			}
		})
	}

	// A credential that is not limited to named permissions is unaffected.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/vaults/refresh", nil)
	e.ServeHTTP(rec, req.WithContext(core.WithAccessScope(req.Context(), core.AccessScope{UserPath: scopeAlpha})))
	assert.Equal(t, http.StatusNoContent, rec.Code)
}

func TestCreateAuthKeyAccessFlagsNeedGrantAccess(t *testing.T) {
	keysOnLeaf := map[ext.AdminPermission]string{ext.AdminKeysRead: leafAlice, ext.AdminKeysWrite: leafAlice}
	withGrant := map[ext.AdminPermission]string{ext.AdminKeysWrite: "/", ext.AdminKeysGrantAccess: "/"}
	grantElsewhere := map[ext.AdminPermission]string{ext.AdminKeysWrite: "/", ext.AdminKeysGrantAccess: scopeAlpha}

	tests := []struct {
		name       string
		grants     map[ext.AdminPermission]string
		body       string
		wantStatus int
		wantCode   string
	}{
		{name: "member creates a plain key on its leaf", grants: keysOnLeaf, body: `{"name":"k"}`, wantStatus: http.StatusCreated},
		{name: "member asks for dashboard access", grants: keysOnLeaf, body: `{"name":"k","dashboard_access":true}`, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "member asks for passthrough access", grants: keysOnLeaf, body: `{"name":"k","passthrough_access":true}`, wantStatus: http.StatusForbidden, wantCode: codeAdminScopeDenied},
		{name: "member creates a key outside its leaf", grants: keysOnLeaf, body: `{"name":"k","user_path":"/team/alpha"}`, wantStatus: http.StatusForbidden, wantCode: codeUserPathOutOfScope},
		{name: "admin grants dashboard access", grants: withGrant, body: `{"name":"k","dashboard_access":true,"passthrough_access":true}`, wantStatus: http.StatusCreated},
		{name: "grant held over another subtree", grants: grantElsewhere, body: `{"name":"k","user_path":"/team/beta","dashboard_access":true}`, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "grant held over the key's subtree", grants: grantElsewhere, body: `{"name":"k","user_path":"/team/alpha/svc","dashboard_access":true}`, wantStatus: http.StatusCreated},
		{name: "passthrough needs the grant over the gateway", grants: grantElsewhere, body: `{"name":"k","user_path":"/team/alpha/svc","passthrough_access":true}`, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "grant over a subtree does not reach a key without a path", grants: grantElsewhere, body: `{"name":"k","dashboard_access":true}`, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newAuthKeyTestStore()
			e := echo.New()
			newAuthKeyHandler(t, store).RegisterRoutes(e.Group("/admin"))

			req := httptest.NewRequest(http.MethodPost, "/admin/auth-keys", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, restrictedContext(req, tt.grants))

			require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			if tt.wantCode != "" {
				assert.Equal(t, tt.wantCode, errorCode(t, rec))
				return
			}
			var issued authkeys.IssuedKey
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &issued))
			if tt.grants[ext.AdminKeysWrite] == leafAlice {
				assert.Equal(t, leafAlice, issued.UserPath, "a key without a path lands on the leaf the permission is held over")
			}
		})
	}
}

func TestRequirePermissionsScopesToTheNarrowestGrant(t *testing.T) {
	var got core.AccessScope
	e := echo.New()
	e.GET("/x", func(c *echo.Context) error {
		got = requestScope(c)
		return c.NoContent(http.StatusNoContent)
	}, RequirePermissions(ext.AdminKeysWrite, ext.AdminKeysGrantAccess))

	tests := []struct {
		name      string
		write     string
		grant     string
		wantScope string // "" means refused
	}{
		{name: "same path", write: scopeAlpha, grant: scopeAlpha, wantScope: scopeAlpha},
		{name: "grant inside write", write: "/", grant: scopeAlpha, wantScope: scopeAlpha},
		{name: "write inside grant", write: scopeAlpha + "/svc", grant: scopeAlpha, wantScope: scopeAlpha + "/svc"},
		{name: "both over the gateway", write: "/", grant: "/", wantScope: "/"},
		{name: "disjoint subtrees", write: scopeAlpha, grant: "/team/beta"},
		{name: "sibling with a shared prefix", write: scopeAlpha, grant: scopeAlpha + "-2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, restrictedContext(httptest.NewRequest(http.MethodGet, "/x", nil), map[ext.AdminPermission]string{
				ext.AdminKeysWrite: tt.write, ext.AdminKeysGrantAccess: tt.grant,
			}))
			if tt.wantScope == "" {
				assert.Equal(t, codeAdminPermissionDenied, deniedCode(t, rec))
				return
			}
			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
			assert.Equal(t, core.AccessScope{UserPath: tt.wantScope}, got)
		})
	}

	for _, missing := range []ext.AdminPermission{ext.AdminKeysWrite, ext.AdminKeysGrantAccess} {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, restrictedContext(httptest.NewRequest(http.MethodGet, "/x", nil), allGrantsExcept(missing)))
		assert.Equal(t, codeAdminPermissionDenied, deniedCode(t, rec), "without %s", missing)
	}
}

func TestImportCannotMoveAKeyThatKeepsAccessFlags(t *testing.T) {
	hash := hexOf("sk-imported")
	body := func(userPath string) string {
		return `{"name":"k","imported_from":"litellm","user_path":"` + userPath + `","secret_hash":"` + hash + `"}`
	}
	writeOnly := map[ext.AdminPermission]string{ext.AdminKeysWrite: "/"}
	writeAndGrant := map[ext.AdminPermission]string{ext.AdminKeysWrite: "/", ext.AdminKeysGrantAccess: "/"}

	tests := []struct {
		name       string
		existing   authkeys.AuthKey
		grants     map[ext.AdminPermission]string
		wantStatus int
	}{
		{name: "plain key moves with keys:write", existing: authkeys.AuthKey{}, grants: writeOnly, wantStatus: http.StatusOK},
		{name: "dashboard key does not move without the grant", existing: authkeys.AuthKey{DashboardAccess: true}, grants: writeOnly, wantStatus: http.StatusForbidden},
		{name: "passthrough key does not move without the grant", existing: authkeys.AuthKey{PassthroughAccess: true}, grants: writeOnly, wantStatus: http.StatusForbidden},
		{name: "dashboard key moves with the grant", existing: authkeys.AuthKey{DashboardAccess: true}, grants: writeAndGrant, wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := tt.existing
			key.ID, key.Name, key.UserPath = "key-1", "k", scopeAlpha
			key.SecretHash, key.ImportedFrom, key.Enabled = hash, authkeys.ImportedFromLiteLLM, true
			store := newAuthKeyTestStore(key)
			e := echo.New()
			newAuthKeyHandler(t, store).RegisterRoutes(e.Group("/admin"))

			req := httptest.NewRequest(http.MethodPost, "/admin/auth-keys/import", strings.NewReader(body("/")))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, restrictedContext(req, tt.grants))

			require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			if tt.wantStatus == http.StatusForbidden {
				assert.Equal(t, codeAdminPermissionDenied, errorCode(t, rec))
				assert.Equal(t, scopeAlpha, store.keys[key.ID].UserPath, "the key stays where it was")
			}
		})
	}
}

func TestImportChecksTheCanonicalUserPath(t *testing.T) {
	hash := hexOf("sk-imported")
	store := newAuthKeyTestStore()
	e := echo.New()
	newAuthKeyHandler(t, store).RegisterRoutes(e.Group("/admin"))

	body := `{"name":"k","imported_from":"litellm","user_path":"team/alpha/","dashboard_access":true,"secret_hash":"` + hash + `"}`
	req := httptest.NewRequest(http.MethodPost, "/admin/auth-keys/import", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, restrictedContext(req, map[ext.AdminPermission]string{
		ext.AdminKeysWrite:       "/",
		ext.AdminKeysGrantAccess: scopeAlpha,
	}))

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
}

// A write answers with the list its GET returns, so that list follows the
// read grant, not the write one.
func TestWriteResponseListsOnlyWhatTheReadGrantCovers(t *testing.T) {
	const red, blue = "/team/red", "/team/blue"
	put := func(t *testing.T, grants map[ext.AdminPermission]string) *httptest.ResponseRecorder {
		t.Helper()
		h := newUsersHandler(t)
		for _, userPath := range []string{red + "/a", blue + "/b"} {
			_, err := h.users.Upsert(context.Background(), users.User{UserPath: userPath, AllowedModels: []string{"openai/"}})
			require.NoError(t, err)
		}
		e := echo.New()
		h.RegisterRoutes(e.Group("/admin"))
		req := httptest.NewRequest(http.MethodPut, "/admin/users", strings.NewReader(`{"user_path":"/team/red/a","allowed_models":["anthropic/"]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, restrictedContext(req, grants))
		return rec
	}

	t.Run("narrower read grant", func(t *testing.T) {
		rec := put(t, map[ext.AdminPermission]string{ext.AdminUsersWrite: "/team", ext.AdminUsersRead: red})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		nodes := decodeUsers(t, rec)
		assert.Contains(t, nodes, red+"/a")
		assert.NotContains(t, nodes, blue+"/b")
		assert.NotContains(t, nodes, blue)
	})
	t.Run("no read grant", func(t *testing.T) {
		rec := put(t, map[ext.AdminPermission]string{ext.AdminUsersWrite: "/team"})
		assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		assert.Empty(t, rec.Body.String())
	})
}
