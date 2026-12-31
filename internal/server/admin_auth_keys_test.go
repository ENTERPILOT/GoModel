package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/admin"
	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
)

// A managed key with dashboard access, authenticated with its own token, must
// not lift its own restrictions or issue keys broader than itself. The admin
// handlers enforce this from the credential the auth middleware records, so
// this runs the whole server rather than a handler with a prepared context.
func TestManagedDashboardKeyCannotWidenItsOwnAccess(t *testing.T) {
	store, err := authkeys.NewSQLStore(t.Context(), sqlxtest.NewSQLite(t))
	require.NoError(t, err)
	service, err := authkeys.NewService(store)
	require.NoError(t, err)
	lead, err := service.Create(t.Context(), authkeys.CreateInput{
		Name:            "lead",
		UserPath:        "/team/a",
		Labels:          []string{"team-a"},
		AllowedModels:   []string{"openai/gpt-4o-mini"},
		DashboardAccess: true,
	})
	require.NoError(t, err)

	srv := New(&mockProvider{}, &Config{
		MasterKey:             "master",
		AdminEndpointsEnabled: true,
		AdminHandler:          admin.NewHandler(nil, nil, admin.WithAuthKeys(service)),
		Authenticator:         service,
	})
	send := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+lead.Value)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	tests := []struct {
		name   string
		method string
		path   string
		body   string
		want   int
		code   string
	}{
		{name: "clear its own allowlist", method: http.MethodPut, path: "/admin/auth-keys/" + lead.ID + "/allowed-models", body: `{"allowed_models":[]}`, want: http.StatusForbidden, code: "auth_key_self_update"},
		{name: "drop its own labels", method: http.MethodPut, path: "/admin/auth-keys/" + lead.ID + "/labels", body: `{"labels":[]}`, want: http.StatusForbidden, code: "auth_key_self_update"},
		{name: "rename itself", method: http.MethodPut, path: "/admin/auth-keys/" + lead.ID + "/name", body: `{"name":"renamed"}`, want: http.StatusForbidden, code: "auth_key_self_update"},
		{name: "issue an unrestricted key", method: http.MethodPost, path: "/admin/auth-keys", body: `{"name":"child","user_path":"/team/a/svc"}`, want: http.StatusForbidden, code: "allowed_models_out_of_scope"},
		{name: "issue a key for another model", method: http.MethodPost, path: "/admin/auth-keys", body: `{"name":"child","user_path":"/team/a/svc","allowed_models":["openai/gpt-4o"]}`, want: http.StatusForbidden, code: "allowed_models_out_of_scope"},
		{name: "issue a key within its own models", method: http.MethodPost, path: "/admin/auth-keys", body: `{"name":"child","user_path":"/team/a/svc","allowed_models":["openai/gpt-4o-mini"]}`, want: http.StatusCreated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := send(tt.method, tt.path, tt.body)
			assert.Equal(t, tt.want, rec.Code, rec.Body.String())
			if tt.code != "" {
				assert.Contains(t, rec.Body.String(), tt.code)
			}
		})
	}

	view, err := service.View(lead.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"openai/gpt-4o-mini"}, view.AllowedModels)
	assert.Equal(t, []string{"team-a"}, view.Labels)
}

func TestManagedDashboardKeyCannotEscalateExpiryOrAPIAccess(t *testing.T) {
	store, err := authkeys.NewSQLStore(t.Context(), sqlxtest.NewSQLite(t))
	require.NoError(t, err)
	service, err := authkeys.NewService(store)
	require.NoError(t, err)

	callerExpiry := time.Now().UTC().Truncate(time.Second).Add(24 * time.Hour)
	expiringAdmin, err := service.Create(t.Context(), authkeys.CreateInput{
		Name:      "temp-admin",
		UserPath:  "/team/a",
		APIAccess: []string{"admin"},
		ExpiresAt: &callerExpiry,
	})
	require.NoError(t, err)

	globalStandardAdmin, err := service.Create(t.Context(), authkeys.CreateInput{
		Name:      "global-standard-admin",
		APIAccess: []string{"standard", "admin"},
	})
	require.NoError(t, err)

	targetKey, err := service.Create(t.Context(), authkeys.CreateInput{
		Name:     "target",
		UserPath: "/team/a/svc",
	})
	require.NoError(t, err)

	srv := New(&mockProvider{}, &Config{
		MasterKey:             "master",
		AdminEndpointsEnabled: true,
		AdminHandler:          admin.NewHandler(nil, nil, admin.WithAuthKeys(service)),
		Authenticator:         service,
	})
	sendAs := func(bearer, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	later := callerExpiry.Add(time.Hour).Format(time.RFC3339)
	within := callerExpiry.Format(time.RFC3339)

	tests := []struct {
		name   string
		bearer string
		method string
		path   string
		body   string
		want   int
		code   string
	}{
		{
			name:   "expiring admin cannot create non-expiring key",
			bearer: expiringAdmin.Value,
			method: http.MethodPost,
			path:   "/admin/auth-keys",
			body:   `{"name":"child","api_access":["admin"]}`,
			want:   http.StatusForbidden,
			code:   "auth_key_expiration_out_of_scope",
		},
		{
			name:   "expiring admin cannot create key expiring after itself",
			bearer: expiringAdmin.Value,
			method: http.MethodPost,
			path:   "/admin/auth-keys",
			body:   `{"name":"child","api_access":["admin"],"expires_at":"` + later + `"}`,
			want:   http.StatusForbidden,
			code:   "auth_key_expiration_out_of_scope",
		},
		{
			name:   "admin-only key cannot create standard inference key",
			bearer: expiringAdmin.Value,
			method: http.MethodPost,
			path:   "/admin/auth-keys",
			body:   `{"name":"child","expires_at":"` + within + `"}`,
			want:   http.StatusForbidden,
			code:   "api_access_out_of_scope",
		},
		{
			name:   "expiring admin-only key can create bounded admin-only key",
			bearer: expiringAdmin.Value,
			method: http.MethodPost,
			path:   "/admin/auth-keys",
			body:   `{"name":"child","api_access":["admin"],"expires_at":"` + within + `"}`,
			want:   http.StatusCreated,
		},
		{
			name:   "global standard+admin key cannot grant passthrough flag",
			bearer: globalStandardAdmin.Value,
			method: http.MethodPut,
			path:   "/admin/auth-keys/" + targetKey.ID + "/passthrough-access",
			body:   `{"passthrough_access":true}`,
			want:   http.StatusForbidden,
			code:   "api_access_out_of_scope",
		},
		{
			name:   "master key can grant passthrough flag",
			bearer: "master",
			method: http.MethodPut,
			path:   "/admin/auth-keys/" + targetKey.ID + "/passthrough-access",
			body:   `{"passthrough_access":true}`,
			want:   http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := sendAs(tt.bearer, tt.method, tt.path, tt.body)
			assert.Equal(t, tt.want, rec.Code, rec.Body.String())
			if tt.code != "" {
				assert.Contains(t, rec.Body.String(), tt.code)
			}
		})
	}
}
