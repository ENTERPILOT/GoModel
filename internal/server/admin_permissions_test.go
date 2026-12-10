package server

import (
	"net/http"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/admin"
)

func restrictedIdentity(grants map[ext.AdminPermission]string) *ext.Authentication {
	return &ext.Authentication{
		PrincipalID:     "oidc:alice",
		UserPath:        "/users/alice",
		DashboardAccess: true,
		Method:          "oidc",
		AdminAccess:     &ext.AdminAccess{Role: "auditor", Grants: grants},
	}
}

func newRestrictedServer(identity *ext.Authentication) *Server {
	return New(&mockProvider{}, &Config{
		AdminEndpointsEnabled: true,
		AdminHandler:          admin.NewHandler(nil, nil),
		RequestAuthenticators: []ext.RequestAuthenticator{&mockRequestAuthenticator{result: identity}},
		ExtraAdminRoutes:      []func(*echo.Group){vaultsStatusRoute},
	})
}

func errorCodeOf(body map[string]any) string {
	errObj, _ := body["error"].(map[string]any)
	code, _ := errObj["code"].(string)
	return code
}

func TestAdminPermissionsOfAnExtensionIdentity(t *testing.T) {
	// Reads over the whole gateway, keys on the identity's own path only.
	srv := newRestrictedServer(restrictedIdentity(map[ext.AdminPermission]string{
		ext.AdminRequestLogsRead: "/",
		ext.AdminGuardrailsRead:  "/",
		ext.AdminSettingsRead:    "/",
		ext.AdminKeysRead:        "/users/alice",
		ext.AdminWorkflowsRead:   "/users/alice",
	}))

	tests := []struct {
		name       string
		path       string
		wantStatus int
		wantCode   string
	}{
		// A handler without its feature answers 503 past the gate.
		{name: "granted gateway-wide read", wantCode: "feature_unavailable", path: "/admin/guardrails", wantStatus: http.StatusServiceUnavailable},
		{name: "granted on the legacy alias", wantCode: "feature_unavailable", path: "/admin/api/v1/guardrails", wantStatus: http.StatusServiceUnavailable},
		{name: "granted read on its own path", wantCode: "feature_unavailable", path: "/admin/auth-keys", wantStatus: http.StatusServiceUnavailable},
		{name: "bodies are a separate permission", path: "/admin/request-logs/detail?log_id=x", wantStatus: http.StatusForbidden, wantCode: "admin_permission_denied"},
		{name: "permission not granted", path: "/admin/users", wantStatus: http.StatusForbidden, wantCode: "admin_permission_denied"},
		{name: "not granted on the legacy alias", path: "/admin/api/v1/users", wantStatus: http.StatusForbidden, wantCode: "admin_permission_denied"},
		{name: "gateway-wide endpoint with a grant on a subtree", path: "/admin/workflows", wantStatus: http.StatusForbidden, wantCode: "admin_scope_denied"},
		{name: "extension route with settings:read", path: "/admin/vaults/status", wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, body := adminGateStatus(t, srv, tt.path, "")
			assert.Equal(t, tt.wantStatus, status, "%v", body)
			assert.Equal(t, tt.wantCode, errorCodeOf(body))
		})
	}

	status, body := adminGateStatus(t, srv, "/admin/access", "")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "user_path", body["scope"])
	assert.Equal(t, "/users/alice", body["user_path"])
	assert.Equal(t, "auditor", body["role"])
	assert.Equal(t, map[string]any{
		"request_logs:read": "/",
		"guardrails:read":   "/",
		"settings:read":     "/",
		"keys:read":         "/users/alice",
		"workflows:read":    "/users/alice",
	}, body["permissions"])
}

func TestExtensionRouteNeedsSettingsPermission(t *testing.T) {
	srv := newRestrictedServer(restrictedIdentity(map[ext.AdminPermission]string{ext.AdminUsageRead: "/"}))
	status, body := adminGateStatus(t, srv, "/admin/vaults/status", "")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "admin_permission_denied", errorCodeOf(body))
}

func TestAdminAccessWithoutGrantsReachesOnlyTheOpenRoutes(t *testing.T) {
	srv := newRestrictedServer(restrictedIdentity(nil))

	status, body := adminGateStatus(t, srv, "/admin/access", "")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, map[string]any{}, body["permissions"], "an empty set is reported, not left out: left out means every permission")

	status, body = adminGateStatus(t, srv, "/admin/usage/summary", "")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "admin_permission_denied", errorCodeOf(body))
}

func TestAdminAccessDoesNotReplaceDashboardAccess(t *testing.T) {
	identity := restrictedIdentity(map[ext.AdminPermission]string{ext.AdminUsageRead: "/"})
	identity.DashboardAccess = false
	status, body := adminGateStatus(t, newRestrictedServer(identity), "/admin/usage/summary", "")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "dashboard_access_denied", errorCodeOf(body))
}

func TestNormalizeAdminAccess(t *testing.T) {
	normalized, err := normalizeAdminAccess(nil)
	require.NoError(t, err)
	assert.Nil(t, normalized)

	normalized, err = normalizeAdminAccess(&ext.AdminAccess{
		Role: " auditor ",
		Grants: map[ext.AdminPermission]string{
			ext.AdminUsageRead:           "/",
			ext.AdminKeysWrite:           "users/alice/",
			ext.AdminPermission("x:new"): "", // unknown to this build: dropped before its path is read
		},
	})
	require.NoError(t, err)
	assert.Equal(t, &ext.AdminAccess{Role: "auditor", Grants: map[ext.AdminPermission]string{
		ext.AdminUsageRead: "/",
		ext.AdminKeysWrite: "/users/alice",
	}}, normalized)

	// A known permission on an unusable path fails the authentication: an
	// empty path must never be read as the global scope.
	for _, path := range []string{"", "  ", "/a/../b", "/a:b"} {
		_, err := normalizeAdminAccess(&ext.AdminAccess{Grants: map[ext.AdminPermission]string{ext.AdminUsageRead: path}})
		assert.Error(t, err, "path %q", path)
	}
}

func TestExtensionIdentityWithAnUnusableGrantIsRejected(t *testing.T) {
	srv := newRestrictedServer(restrictedIdentity(map[ext.AdminPermission]string{ext.AdminUsageRead: ""}))
	for _, path := range []string{"/admin/access", "/admin/usage/summary"} {
		status, _ := adminGateStatus(t, srv, path, "")
		assert.Equal(t, http.StatusUnauthorized, status, path)
	}
}
