package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/echotest"
)

const seatEndpoint = "POST /p/openrouter/v1/chat/completions"

func TestCreateAuthKeyAPIAccess(t *testing.T) {
	tests := []struct {
		name            string
		body            string
		want            []string
		wantDashboard   bool
		wantPassthrough bool
		wantStatus      int
	}{
		{name: "no list is standard", body: `{"name":"k"}`, want: []string{"standard"}},
		{name: "empty list is standard", body: `{"name":"k","api_access":[]}`, want: []string{"standard"}},
		{name: "seat key", body: `{"name":"k","allowed_models":["openrouter/openai/gpt-4o"],"api_access":["post /p/openrouter/v1/chat/completions"]}`, want: []string{seatEndpoint}},
		{name: "gemini only", body: `{"name":"k","api_access":["Gemini"]}`, want: []string{"gemini"}},
		{name: "whole groups set the flags", body: `{"name":"k","api_access":["admin","passthrough","openai"]}`, want: []string{"openai", "passthrough", "admin"}, wantDashboard: true, wantPassthrough: true},
		{name: "the flags add their groups", body: `{"name":"k","api_access":["openai"],"dashboard_access":true,"passthrough_access":true}`, want: []string{"openai", "passthrough", "admin"}, wantDashboard: true, wantPassthrough: true},
		{name: "a flag alone", body: `{"name":"k","dashboard_access":true}`, want: []string{"standard", "admin"}, wantDashboard: true},
		{name: "unknown group", body: `{"name":"k","api_access":["embeddings"]}`, wantStatus: http.StatusBadRequest},
		{name: "malformed pattern", body: `{"name":"k","api_access":["/v1/files/file-*"]}`, wantStatus: http.StatusBadRequest},
		{name: "admin pattern", body: `{"name":"k","api_access":["GET /admin/auth-keys"]}`, wantStatus: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newAuthKeyTestStore()
			h := newAuthKeyHandler(t, store)
			c, rec := echotest.Post(t, "/admin/auth-keys", tt.body)
			require.NoError(t, h.CreateAuthKey(c))
			if tt.wantStatus != 0 {
				require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Body.String(), "api_access")
				assert.Empty(t, store.keys)
				return
			}
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			issued := echotest.Decode[authkeys.IssuedKey](t, rec)
			assert.Equal(t, tt.want, issued.APIAccess)
			assert.Equal(t, tt.wantDashboard, issued.DashboardAccess)
			assert.Equal(t, tt.wantPassthrough, issued.PassthroughAccess)

			c, rec = echotest.Get(t, "/admin/auth-keys")
			require.NoError(t, h.ListAuthKeys(c))
			rows := echotest.Decode[[]authkeys.View](t, rec)
			require.Len(t, rows, 1)
			assert.Equal(t, tt.want, rows[0].APIAccess)
			assert.Equal(t, tt.wantDashboard, rows[0].DashboardAccess, "the derived flag stays in the response")
			assert.Equal(t, tt.wantPassthrough, rows[0].PassthroughAccess)
		})
	}
}

// A record stored before the list existed answers with the list its flags
// stand for.
func TestListAuthKeysDerivesAPIAccessFromStoredFlags(t *testing.T) {
	now := time.Now().UTC()
	store := newAuthKeyTestStore(
		authkeys.AuthKey{ID: "old-admin", Name: "old-admin", SecretHash: "h1", DashboardAccess: true, PassthroughAccess: true, Enabled: true, CreatedAt: now, UpdatedAt: now},
		authkeys.AuthKey{ID: "old-plain", Name: "old-plain", SecretHash: "h2", Enabled: true, CreatedAt: now, UpdatedAt: now},
	)
	h := newAuthKeyHandler(t, store)

	c, rec := echotest.Get(t, "/admin/auth-keys")
	require.NoError(t, h.ListAuthKeys(c))
	byID := map[string]authkeys.View{}
	for _, view := range echotest.Decode[[]authkeys.View](t, rec) {
		byID[view.ID] = view
	}
	assert.Equal(t, []string{"standard", "passthrough", "admin"}, byID["old-admin"].APIAccess)
	assert.True(t, byID["old-admin"].DashboardAccess)
	assert.True(t, byID["old-admin"].PassthroughAccess)
	assert.Equal(t, []string{"standard"}, byID["old-plain"].APIAccess)
	assert.False(t, byID["old-plain"].DashboardAccess)
	assert.False(t, byID["old-plain"].PassthroughAccess)
}

func putAuthKey(t *testing.T, handler echo.HandlerFunc, id, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+id+"/"+path, body, echotest.WithPathValue("id", id))
	require.NoError(t, handler(c))
	return rec
}

func TestUpdateAuthKeyAPIAccess(t *testing.T) {
	store := newAuthKeyTestStore()
	h := newAuthKeyHandler(t, store)
	issued := createAuthKey(t, h, `{"name":"seat","dashboard_access":true}`)

	rec := putAuthKey(t, h.UpdateAuthKeyAPIAccess, issued.ID, "api-access", `{"api_access":["info","post /p/openrouter/v1/chat/completions"]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	view := echotest.Decode[authkeys.View](t, rec)
	assert.Equal(t, []string{"info", seatEndpoint}, view.APIAccess)
	assert.False(t, view.DashboardAccess)
	assert.False(t, view.PassthroughAccess, "part of the passthrough routes is not the passthrough flag")
	assert.False(t, store.keys[issued.ID].PassthroughAccess, "an older version keeps the key off every passthrough route")

	rec = putAuthKey(t, h.UpdateAuthKeyAPIAccess, issued.ID, "api-access", `{"api_access":[]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"standard"}, echotest.Decode[authkeys.View](t, rec).APIAccess, "an empty list resets the key")

	// Omitted or null lists must be rejected, not treated as a reset.
	for _, body := range []string{`{}`, `{"api_access":null}`} {
		rec = putAuthKey(t, h.UpdateAuthKeyAPIAccess, issued.ID, "api-access", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, body)
	}
	for _, body := range []string{`{"api_access":["embeddings"]}`, `{"api_access":["/admin/users"]}`, `{"api_access":["/*"]}`, `{"api_access":["//v1/models"]}`} {
		rec = putAuthKey(t, h.UpdateAuthKeyAPIAccess, issued.ID, "api-access", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, body)
	}
	assert.Equal(t, []string{"standard"}, store.keys[issued.ID].APIAccess)

	rec = putAuthKey(t, h.UpdateAuthKeyAPIAccess, "missing", "api-access", `{"api_access":["openai"]}`)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// An editor sends the list it opened with: a save over a list someone else
// changed in between is refused, so it cannot bring back what they removed.
func TestUpdateAuthKeyAPIAccessRefusesAStaleEdit(t *testing.T) {
	store := newAuthKeyTestStore()
	h := newAuthKeyHandler(t, store)
	issued := createAuthKey(t, h, `{"name":"ops","dashboard_access":true}`)
	opened := `"expected_api_access":["standard","admin"]`

	// Someone else revokes the admin group while the editor is open.
	rec := putAuthKey(t, h.UpdateAuthKeyDashboardAccess, issued.ID, "dashboard-access", `{"dashboard_access":false}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = putAuthKey(t, h.UpdateAuthKeyAPIAccess, issued.ID, "api-access", `{"api_access":["openai","admin"],`+opened+`}`)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "api_access_changed")
	assert.Equal(t, []string{"standard"}, store.keys[issued.ID].APIAccess, "the revocation stands")

	rec = putAuthKey(t, h.UpdateAuthKeyAPIAccess, issued.ID, "api-access", `{"api_access":["openai"],"expected_api_access":["standard"]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"openai"}, echotest.Decode[authkeys.View](t, rec).APIAccess)
}

// The two flag endpoints add or remove one group of the list.
func TestFlagEndpointsChangeAPIAccess(t *testing.T) {
	store := newAuthKeyTestStore()
	h := newAuthKeyHandler(t, store)
	issued := createAuthKey(t, h, `{"name":"k","api_access":["openai","POST /p/openrouter/v1/chat/completions","/v1/files/*"]}`)

	rec := putAuthKey(t, h.UpdateAuthKeyDashboardAccess, issued.ID, "dashboard-access", `{"dashboard_access":true}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	view := echotest.Decode[authkeys.View](t, rec)
	assert.Equal(t, []string{"openai", "admin", seatEndpoint, "/v1/files/*"}, view.APIAccess)
	assert.True(t, view.DashboardAccess)

	rec = putAuthKey(t, h.UpdateAuthKeyPassthroughAccess, issued.ID, "passthrough-access", `{"passthrough_access":true}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	view = echotest.Decode[authkeys.View](t, rec)
	assert.Equal(t, []string{"openai", "passthrough", "admin", seatEndpoint, "/v1/files/*"}, view.APIAccess)
	assert.True(t, view.PassthroughAccess)

	rec = putAuthKey(t, h.UpdateAuthKeyPassthroughAccess, issued.ID, "passthrough-access", `{"passthrough_access":false}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	view = echotest.Decode[authkeys.View](t, rec)
	assert.Equal(t, []string{"openai", "admin", "/v1/files/*"}, view.APIAccess, "revoking passthrough takes the patterns under /p too")
	assert.False(t, view.PassthroughAccess)

	rec = putAuthKey(t, h.UpdateAuthKeyDashboardAccess, issued.ID, "dashboard-access", `{"dashboard_access":false}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"openai", "/v1/files/*"}, echotest.Decode[authkeys.View](t, rec).APIAccess)

	// A revoke never widens: with nothing else in its list the key would
	// read as the standard access.
	seat := createAuthKey(t, h, `{"name":"seat","api_access":["POST /p/openrouter/v1/chat/completions"]}`)
	rec = putAuthKey(t, h.UpdateAuthKeyPassthroughAccess, seat.ID, "passthrough-access", `{"passthrough_access":false}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Equal(t, []string{seatEndpoint}, store.keys[seat.ID].APIAccess)
}

// keys:write gives and takes the entries that reach only model endpoints. A
// write that adds or removes a privileged entry also needs keys:grant_access.
func TestAPIAccessWritesNeedGrantAccessForPrivilegedEntries(t *testing.T) {
	writeOnly := map[ext.AdminPermission]string{ext.AdminKeysWrite: "/"}
	writeAndGrant := map[ext.AdminPermission]string{ext.AdminKeysWrite: "/", ext.AdminKeysGrantAccess: "/"}
	grantOnAlpha := map[ext.AdminPermission]string{ext.AdminKeysWrite: "/", ext.AdminKeysGrantAccess: scopeAlpha}
	allOnAlpha := map[ext.AdminPermission]string{ext.AdminKeysWrite: scopeAlpha, ext.AdminKeysGrantAccess: scopeAlpha}

	tests := []struct {
		name       string
		before     []string
		userPath   string // of the key; scopeAlpha when empty
		after      string // JSON list
		grants     map[ext.AdminPermission]string
		wantStatus int
		wantCode   string
	}{
		{name: "plain entries with keys:write", before: []string{"standard"}, after: `["gemini","POST /v1/embeddings"]`, grants: writeOnly, wantStatus: http.StatusOK},
		{name: "widening plain entries with keys:write", before: []string{"gemini"}, after: `["standard"]`, grants: writeOnly, wantStatus: http.StatusOK},
		{name: "plain entries beside privileged ones that stay", before: []string{"standard", "admin", seatEndpoint}, after: `["openai","admin","` + seatEndpoint + `"]`, grants: writeOnly, wantStatus: http.StatusOK},
		{name: "adding admin without the grant", before: []string{"standard"}, after: `["standard","admin"]`, grants: writeOnly, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "removing admin without the grant", before: []string{"standard", "admin"}, after: `["standard"]`, grants: writeOnly, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "resetting a privileged key without the grant", before: []string{"passthrough"}, after: `[]`, grants: writeOnly, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "adding a /p pattern without the grant", before: []string{"standard"}, after: `["` + seatEndpoint + `"]`, grants: writeOnly, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "removing a /p pattern without the grant", before: []string{"info", seatEndpoint}, after: `["info"]`, grants: writeOnly, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "adding admin with the grant", before: []string{"standard"}, after: `["standard","admin"]`, grants: writeAndGrant, wantStatus: http.StatusOK},
		{name: "adding passthrough with the grant", before: []string{"standard"}, after: `["passthrough"]`, grants: writeAndGrant, wantStatus: http.StatusOK},
		{name: "adding a /p pattern with the grant", before: []string{"standard"}, after: `["` + seatEndpoint + `"]`, grants: writeAndGrant, wantStatus: http.StatusOK},
		{name: "admin with the grant over the key's path", before: []string{"standard"}, after: `["standard","admin"]`, grants: grantOnAlpha, wantStatus: http.StatusOK},
		{name: "removing passthrough with the grant over the key's path", before: []string{"standard", "passthrough"}, after: `["standard"]`, grants: grantOnAlpha, wantStatus: http.StatusOK},
		{name: "admin with the grant over another path", before: []string{"standard"}, userPath: "/team/beta", after: `["standard","admin"]`, grants: grantOnAlpha, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "passthrough needs the grant over the gateway", before: []string{"standard"}, after: `["standard","passthrough"]`, grants: grantOnAlpha, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "a /p pattern needs the grant over the gateway", before: []string{"standard"}, after: `["` + seatEndpoint + `"]`, grants: grantOnAlpha, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "a /p pattern from a credential scoped to a path", before: []string{"standard"}, after: `["` + seatEndpoint + `"]`, grants: allOnAlpha, wantStatus: http.StatusForbidden, wantCode: codeAdminScopeDenied},
		{name: "narrowing passthrough to a path adds an entry", before: []string{"passthrough"}, after: `["` + seatEndpoint + `"]`, grants: allOnAlpha, wantStatus: http.StatusForbidden, wantCode: codeAdminScopeDenied},
		{name: "a key outside the write scope", before: []string{"standard"}, userPath: "/team/beta", after: `["gemini"]`, grants: allOnAlpha, wantStatus: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			userPath := tt.userPath
			if userPath == "" {
				userPath = scopeAlpha
			}
			now := time.Now().UTC()
			key := authkeys.AuthKey{ID: "key-1", Name: "k", UserPath: userPath, SecretHash: "hash", APIAccess: tt.before, Enabled: true, CreatedAt: now, UpdatedAt: now}
			key.DashboardAccess = strings.Contains(strings.Join(tt.before, " "), "admin")
			key.PassthroughAccess = strings.Contains(strings.Join(tt.before, " "), "passthrough")
			store := newAuthKeyTestStore(key)
			e := echo.New()
			newAuthKeyHandler(t, store).RegisterRoutes(e.Group("/admin"))

			req := httptest.NewRequest(http.MethodPut, "/admin/auth-keys/key-1/api-access", strings.NewReader(`{"api_access":`+tt.after+`}`))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, restrictedContext(req, tt.grants))

			require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			if tt.wantStatus != http.StatusOK {
				if tt.wantCode != "" {
					assert.Equal(t, tt.wantCode, errorCode(t, rec))
				}
				assert.Equal(t, tt.before, store.keys["key-1"].APIAccess, "the key keeps its access")
			}
		})
	}
}

func TestCreateAuthKeyAPIAccessNeedsGrantAccess(t *testing.T) {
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
		{name: "member narrows a key to one protocol", grants: keysOnLeaf, body: `{"name":"k","api_access":["gemini"]}`, wantStatus: http.StatusCreated},
		{name: "member asks for the admin group", grants: keysOnLeaf, body: `{"name":"k","api_access":["standard","admin"]}`, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "member asks for the passthrough group", grants: keysOnLeaf, body: `{"name":"k","api_access":["passthrough"]}`, wantStatus: http.StatusForbidden, wantCode: codeAdminScopeDenied},
		{name: "member asks for one passthrough endpoint", grants: keysOnLeaf, body: `{"name":"k","api_access":["` + seatEndpoint + `"]}`, wantStatus: http.StatusForbidden, wantCode: codeAdminScopeDenied},
		{name: "admin creates a seat key", grants: withGrant, body: `{"name":"k","user_path":"/seats/1","allowed_models":["openrouter/openai/gpt-4o"],"api_access":["` + seatEndpoint + `"]}`, wantStatus: http.StatusCreated},
		{name: "admin group with the grant over the key's subtree", grants: grantElsewhere, body: `{"name":"k","user_path":"/team/alpha/svc","api_access":["admin"]}`, wantStatus: http.StatusCreated},
		{name: "admin group with the grant over another subtree", grants: grantElsewhere, body: `{"name":"k","user_path":"/team/beta","api_access":["admin"]}`, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
		{name: "one passthrough endpoint needs the grant over the gateway", grants: grantElsewhere, body: `{"name":"k","user_path":"/team/alpha/svc","api_access":["` + seatEndpoint + `"]}`, wantStatus: http.StatusForbidden, wantCode: codeAdminPermissionDenied},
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
				assert.Empty(t, store.keys)
			}
		})
	}
}

// A credential that administers a subtree hands out the admin group inside it,
// and entries within its own access that do not reach the provider account.
func TestScopedCredentialSetsAPIAccessInItsSubtree(t *testing.T) {
	now := time.Now().UTC()
	store := newAuthKeyTestStore(authkeys.AuthKey{ID: "alpha-child", Name: "k", UserPath: scopeAlpha + "/svc", SecretHash: "hash", Enabled: true, CreatedAt: now, UpdatedAt: now})
	h := newAuthKeyHandler(t, store)
	put := func(body string) *httptest.ResponseRecorder {
		c, rec := scopedRequest(t, http.MethodPut, "/admin/auth-keys/alpha-child/api-access", body, scopeAlpha, echotest.WithPathValue("id", "alpha-child"))
		require.NoError(t, h.UpdateAuthKeyAPIAccess(c))
		return rec
	}

	rec := put(`{"api_access":["anthropic","mcp","admin"]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"anthropic", "mcp", "admin"}, echotest.Decode[authkeys.View](t, rec).APIAccess)

	for _, body := range []string{`{"api_access":["passthrough"]}`, `{"api_access":["anthropic","/p/anthropic/*"]}`} {
		rec = put(body)
		require.Equal(t, http.StatusForbidden, rec.Code, body)
		assert.Equal(t, codeAdminScopeDenied, errorCode(t, rec), "passthrough reaches the shared provider account")
	}
	assert.Equal(t, []string{"anthropic", "mcp", "admin"}, store.keys["alpha-child"].APIAccess)
}

func TestImportAuthKeyAPIAccess(t *testing.T) {
	hash := hexOf("sk-imported-seat")
	body := func(extra string) string {
		return `{"name":"k","imported_from":"litellm","secret_hash":"` + hash + `"` + extra + `}`
	}
	store := newAuthKeyTestStore()
	h := newAuthKeyHandler(t, store)

	c, rec := echotest.Post(t, "/admin/auth-keys/import", body(`,"api_access":["bogus"]`))
	require.NoError(t, h.ImportAuthKey(c))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	c, rec = echotest.Post(t, "/admin/auth-keys/import", body(`,"api_access":["info","`+seatEndpoint+`"]`))
	require.NoError(t, h.ImportAuthKey(c))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	view := echotest.Decode[authkeys.View](t, rec)
	assert.Equal(t, []string{"info", seatEndpoint}, view.APIAccess)
	assert.False(t, view.PassthroughAccess)

	// Importing the token again keeps the access the key has.
	c, rec = echotest.Post(t, "/admin/auth-keys/import", body(`,"api_access":["standard"],"dashboard_access":true`))
	require.NoError(t, h.ImportAuthKey(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	view = echotest.Decode[authkeys.View](t, rec)
	assert.Equal(t, []string{"info", seatEndpoint}, view.APIAccess)
	assert.False(t, view.DashboardAccess)
}

// Moving a key by re-import keeps its list, so a key that holds a privileged
// entry moves only with keys:grant_access.
func TestImportCannotMoveAKeyThatKeepsPrivilegedAPIAccess(t *testing.T) {
	hash := hexOf("sk-imported")
	body := `{"name":"k","imported_from":"litellm","user_path":"/","secret_hash":"` + hash + `"}`
	writeOnly := map[ext.AdminPermission]string{ext.AdminKeysWrite: "/"}
	writeAndGrant := map[ext.AdminPermission]string{ext.AdminKeysWrite: "/", ext.AdminKeysGrantAccess: "/"}

	tests := []struct {
		name       string
		access     []string
		grants     map[ext.AdminPermission]string
		wantStatus int
	}{
		{name: "narrowed key moves with keys:write", access: []string{"gemini", "POST /v1/embeddings"}, grants: writeOnly, wantStatus: http.StatusOK},
		{name: "seat key does not move without the grant", access: []string{seatEndpoint}, grants: writeOnly, wantStatus: http.StatusForbidden},
		{name: "admin key does not move without the grant", access: []string{"admin"}, grants: writeOnly, wantStatus: http.StatusForbidden},
		{name: "seat key moves with the grant", access: []string{seatEndpoint}, grants: writeAndGrant, wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now().UTC()
			key := authkeys.AuthKey{ID: "key-1", Name: "k", UserPath: scopeAlpha, SecretHash: hash, ImportedFrom: authkeys.ImportedFromLiteLLM, APIAccess: tt.access, Enabled: true, CreatedAt: now, UpdatedAt: now}
			key.DashboardAccess = tt.access[0] == "admin"
			store := newAuthKeyTestStore(key)
			e := echo.New()
			newAuthKeyHandler(t, store).RegisterRoutes(e.Group("/admin"))

			req := httptest.NewRequest(http.MethodPost, "/admin/auth-keys/import", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, restrictedContext(req, tt.grants))

			require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			if tt.wantStatus == http.StatusForbidden {
				assert.Equal(t, codeAdminPermissionDenied, errorCode(t, rec))
				assert.Equal(t, scopeAlpha, store.keys[key.ID].UserPath, "the key stays where it was")
			}
			assert.Equal(t, tt.access, store.keys[key.ID].APIAccess)
		})
	}
}

func TestAuthKeyAPIAccessMustStayWithinCaller(t *testing.T) {
	t.Run("create and import stay within caller api_access", func(t *testing.T) {
		tests := []struct {
			name       string
			callerBody string
			userPath   string
			childExtra string
			wantStatus int
			wantCode   string
		}{
			{
				name:       "admin-only key rejected for default standard",
				callerBody: `{"name":"caller","api_access":["admin"]}`,
				wantStatus: http.StatusForbidden,
				wantCode:   codeAPIAccessOutOfScope,
			},
			{
				name:       "admin-only key rejected for openai",
				callerBody: `{"name":"caller","api_access":["admin"]}`,
				childExtra: `,"api_access":["openai"]`,
				wantStatus: http.StatusForbidden,
				wantCode:   codeAPIAccessOutOfScope,
			},
			{
				name:       "admin-only key rejected for mcp",
				callerBody: `{"name":"caller","api_access":["admin"]}`,
				childExtra: `,"api_access":["mcp"]`,
				wantStatus: http.StatusForbidden,
				wantCode:   codeAPIAccessOutOfScope,
			},
			{
				name:       "admin-only key rejected for passthrough",
				callerBody: `{"name":"caller","api_access":["admin"]}`,
				childExtra: `,"api_access":["passthrough"]`,
				wantStatus: http.StatusForbidden,
				wantCode:   codeAPIAccessOutOfScope,
			},
			{
				name:       "admin-only key creates admin-only key",
				callerBody: `{"name":"caller","api_access":["admin"]}`,
				childExtra: `,"api_access":["admin"]`,
				wantStatus: http.StatusCreated,
			},
			{
				name:       "openai+admin key creates openai key",
				callerBody: `{"name":"caller","api_access":["openai","admin"]}`,
				childExtra: `,"api_access":["openai"]`,
				wantStatus: http.StatusCreated,
			},
			{
				name:       "openai+admin key creates info key",
				callerBody: `{"name":"caller","api_access":["openai","admin"]}`,
				childExtra: `,"api_access":["info"]`,
				wantStatus: http.StatusCreated,
			},
			{
				name:       "openai+admin key creates openai endpoint pattern key",
				callerBody: `{"name":"caller","api_access":["openai","admin"]}`,
				childExtra: `,"api_access":["POST /v1/chat/completions"]`,
				wantStatus: http.StatusCreated,
			},
			{
				name:       "openai+admin key rejected for standard",
				callerBody: `{"name":"caller","api_access":["openai","admin"]}`,
				childExtra: `,"api_access":["standard"]`,
				wantStatus: http.StatusForbidden,
				wantCode:   codeAPIAccessOutOfScope,
			},
			{
				name:       "openai+admin key rejected for anthropic",
				callerBody: `{"name":"caller","api_access":["openai","admin"]}`,
				childExtra: `,"api_access":["anthropic"]`,
				wantStatus: http.StatusForbidden,
				wantCode:   codeAPIAccessOutOfScope,
			},
			{
				name:       "openai+admin key rejected for anthropic pattern",
				callerBody: `{"name":"caller","api_access":["openai","admin"]}`,
				childExtra: `,"api_access":["POST /v1/messages"]`,
				wantStatus: http.StatusForbidden,
				wantCode:   codeAPIAccessOutOfScope,
			},
			{
				name:       "openai+admin key rejected for mcp",
				callerBody: `{"name":"caller","api_access":["openai","admin"]}`,
				childExtra: `,"api_access":["mcp"]`,
				wantStatus: http.StatusForbidden,
				wantCode:   codeAPIAccessOutOfScope,
			},
			{
				name:       "global standard+admin key rejected for passthrough flag",
				callerBody: `{"name":"caller","api_access":["standard","admin"]}`,
				childExtra: `,"passthrough_access":true`,
				wantStatus: http.StatusForbidden,
				wantCode:   codeAPIAccessOutOfScope,
			},
			{
				name:       "global standard+admin key rejected for passthrough pattern",
				callerBody: `{"name":"caller","api_access":["standard","admin"]}`,
				childExtra: `,"api_access":["` + seatEndpoint + `"]`,
				wantStatus: http.StatusForbidden,
				wantCode:   codeAPIAccessOutOfScope,
			},
			{
				name:       "global standard+passthrough+admin key creates passthrough key",
				callerBody: `{"name":"caller","api_access":["standard","passthrough","admin"]}`,
				childExtra: `,"passthrough_access":true`,
				wantStatus: http.StatusCreated,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name+"/create", func(t *testing.T) {
				h := newAuthKeyHandler(t, newAuthKeyTestStore())
				caller := createAuthKey(t, h, tt.callerBody)

				c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"child"`+tt.childExtra+`}`)
				asManagedKey(c, caller.ID, tt.userPath)
				require.NoError(t, h.CreateAuthKey(c))
				require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
				if tt.wantCode != "" {
					assert.Equal(t, tt.wantCode, errorCode(t, rec))
				}
			})

			t.Run(tt.name+"/import", func(t *testing.T) {
				h := newAuthKeyHandler(t, newAuthKeyTestStore())
				caller := createAuthKey(t, h, tt.callerBody)

				importBody := `{"name":"child","imported_from":"litellm","secret_hash":"` + hexOf("sk-acc-"+tt.name) + `"` + tt.childExtra + `}`
				c, rec := echotest.Post(t, "/admin/auth-keys/import", importBody)
				asManagedKey(c, caller.ID, tt.userPath)
				require.NoError(t, h.ImportAuthKey(c))
				require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
				if tt.wantCode != "" {
					assert.Equal(t, tt.wantCode, errorCode(t, rec))
				}
			})
		}
	})

	t.Run("restricted caller can revoke broader entries on child key but cannot re-grant them", func(t *testing.T) {
		h := newAuthKeyHandler(t, newAuthKeyTestStore())
		caller := createAuthKey(t, h, `{"name":"caller","user_path":"/team/a","api_access":["openai","admin"]}`)
		child := createAuthKey(t, h, `{"name":"child","user_path":"/team/a/svc","api_access":["openai","mcp"]}`)

		updateAsCaller := func(body string) *httptest.ResponseRecorder {
			c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+child.ID+"/api-access", body, echotest.WithPathValue("id", child.ID))
			asManagedKey(c, caller.ID, "/team/a")
			require.NoError(t, h.UpdateAuthKeyAPIAccess(c))
			return rec
		}

		// Keeping existing mcp while adding admin (which caller holds) is allowed.
		rec := updateAsCaller(`{"api_access":["openai","mcp","admin"]}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, []string{"openai", "mcp", "admin"}, echotest.Decode[authkeys.View](t, rec).APIAccess)

		// Revoking mcp and admin down to openai is allowed.
		rec = updateAsCaller(`{"api_access":["openai"]}`)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, []string{"openai"}, echotest.Decode[authkeys.View](t, rec).APIAccess)

		// Adding mcp back now fails because neither caller nor before holds mcp.
		rec = updateAsCaller(`{"api_access":["openai","mcp"]}`)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Equal(t, codeAPIAccessOutOfScope, errorCode(t, rec))

		// Resetting to standard fails because caller only holds openai+admin.
		rec = updateAsCaller(`{"api_access":[]}`)
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Equal(t, codeAPIAccessOutOfScope, errorCode(t, rec))
	})

	t.Run("global standard+admin key cannot grant passthrough via update or flag endpoint", func(t *testing.T) {
		h := newAuthKeyHandler(t, newAuthKeyTestStore())
		noPassthroughAdmin := createAuthKey(t, h, `{"name":"admin-no-pt","api_access":["standard","admin"]}`)
		fullAdmin := createAuthKey(t, h, `{"name":"admin-full","api_access":["standard","passthrough","admin"]}`)
		target := createAuthKey(t, h, `{"name":"target","api_access":["standard"]}`)

		c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+target.ID+"/api-access", `{"api_access":["standard","passthrough"]}`, echotest.WithPathValue("id", target.ID))
		asManagedKey(c, noPassthroughAdmin.ID, "")
		require.NoError(t, h.UpdateAuthKeyAPIAccess(c))
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Equal(t, codeAPIAccessOutOfScope, errorCode(t, rec))

		c, rec = echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+target.ID+"/passthrough-access", `{"passthrough_access":true}`, echotest.WithPathValue("id", target.ID))
		asManagedKey(c, noPassthroughAdmin.ID, "")
		require.NoError(t, h.UpdateAuthKeyPassthroughAccess(c))
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Equal(t, codeAPIAccessOutOfScope, errorCode(t, rec))

		// Full admin key with passthrough can grant passthrough.
		c, rec = echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+target.ID+"/passthrough-access", `{"passthrough_access":true}`, echotest.WithPathValue("id", target.ID))
		asManagedKey(c, fullAdmin.ID, "")
		require.NoError(t, h.UpdateAuthKeyPassthroughAccess(c))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.True(t, echotest.Decode[authkeys.View](t, rec).PassthroughAccess)

		// Admin without passthrough can still revoke passthrough.
		c, rec = echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+target.ID+"/passthrough-access", `{"passthrough_access":false}`, echotest.WithPathValue("id", target.ID))
		asManagedKey(c, noPassthroughAdmin.ID, "")
		require.NoError(t, h.UpdateAuthKeyPassthroughAccess(c))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.False(t, echotest.Decode[authkeys.View](t, rec).PassthroughAccess)
	})

	t.Run("admin-only key cannot re-import an existing standard key to move its user_path", func(t *testing.T) {
		store := newAuthKeyTestStore()
		h := newAuthKeyHandler(t, store)
		adminOnly := createAuthKey(t, h, `{"name":"admin-only","api_access":["admin"]}`)
		hash := hexOf("sk-existing-standard")

		c, rec := echotest.Post(t, "/admin/auth-keys/import", `{"name":"k","user_path":"/team/alpha","imported_from":"litellm","secret_hash":"`+hash+`","api_access":["standard"]}`)
		require.NoError(t, h.ImportAuthKey(c))
		require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
		existing := echotest.Decode[authkeys.View](t, rec)

		c, rec = echotest.Post(t, "/admin/auth-keys/import", `{"name":"k","user_path":"/","imported_from":"litellm","secret_hash":"`+hash+`","api_access":["admin"]}`)
		asManagedKey(c, adminOnly.ID, "")
		require.NoError(t, h.ImportAuthKey(c))
		require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Equal(t, codeAPIAccessOutOfScope, errorCode(t, rec))
		assert.Equal(t, "/team/alpha", store.keys[existing.ID].UserPath)
	})
}
