package admin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

type authKeyTestStore struct {
	keys map[string]authkeys.AuthKey
}

func newAuthKeyTestStore(keys ...authkeys.AuthKey) *authKeyTestStore {
	store := &authKeyTestStore{keys: make(map[string]authkeys.AuthKey, len(keys))}
	for _, key := range keys {
		store.keys[key.ID] = key
	}
	return store
}

func (s *authKeyTestStore) List(_ context.Context) ([]authkeys.AuthKey, error) {
	result := make([]authkeys.AuthKey, 0, len(s.keys))
	for _, key := range s.keys {
		result = append(result, key)
	}
	return result, nil
}

func (s *authKeyTestStore) Create(_ context.Context, key authkeys.AuthKey) error {
	s.keys[key.ID] = key
	return nil
}

func (s *authKeyTestStore) UpdateImported(_ context.Context, key authkeys.AuthKey) error {
	if _, ok := s.keys[key.ID]; !ok {
		return authkeys.ErrNotFound
	}
	s.keys[key.ID] = key
	return nil
}

func (s *authKeyTestStore) UpdateName(_ context.Context, id, name string, now time.Time) error {
	key, ok := s.keys[id]
	if !ok {
		return authkeys.ErrNotFound
	}
	key.Name = name
	key.UpdatedAt = now.UTC()
	s.keys[id] = key
	return nil
}

func (s *authKeyTestStore) UpdateLabels(_ context.Context, id string, labels []string, now time.Time) error {
	key, ok := s.keys[id]
	if !ok {
		return authkeys.ErrNotFound
	}
	key.Labels = labels
	key.UpdatedAt = now.UTC()
	s.keys[id] = key
	return nil
}

func (s *authKeyTestStore) UpdateAllowedModels(_ context.Context, id string, allowedModels []string, now time.Time) error {
	key, ok := s.keys[id]
	if !ok {
		return authkeys.ErrNotFound
	}
	key.AllowedModels = allowedModels
	key.UpdatedAt = now.UTC()
	s.keys[id] = key
	return nil
}

func (s *authKeyTestStore) UpdateAllowedEndpoints(_ context.Context, id string, allowedEndpoints []string, now time.Time) error {
	key, ok := s.keys[id]
	if !ok {
		return authkeys.ErrNotFound
	}
	key.AllowedEndpoints = allowedEndpoints
	key.UpdatedAt = now.UTC()
	s.keys[id] = key
	return nil
}

func (s *authKeyTestStore) UpdateDashboardAccess(_ context.Context, id string, allowed bool, now time.Time) error {
	key, ok := s.keys[id]
	if !ok {
		return authkeys.ErrNotFound
	}
	key.DashboardAccess = allowed
	key.UpdatedAt = now.UTC()
	s.keys[id] = key
	return nil
}

func (s *authKeyTestStore) UpdatePassthroughAccess(_ context.Context, id string, allowed bool, now time.Time) error {
	key, ok := s.keys[id]
	if !ok {
		return authkeys.ErrNotFound
	}
	key.PassthroughAccess = allowed
	key.UpdatedAt = now.UTC()
	s.keys[id] = key
	return nil
}

func (s *authKeyTestStore) Deactivate(_ context.Context, id string, now time.Time) error {
	key, ok := s.keys[id]
	if !ok {
		return authkeys.ErrNotFound
	}
	key.Enabled = false
	key.UpdatedAt = now.UTC()
	if key.DeactivatedAt == nil {
		deactivatedAt := now.UTC()
		key.DeactivatedAt = &deactivatedAt
	}
	s.keys[id] = key
	return nil
}

func (s *authKeyTestStore) Close() error { return nil }

func newAuthKeyHandler(t *testing.T, store authkeys.Store) *Handler {
	t.Helper()
	service, err := authkeys.NewService(store)
	require.NoError(t, err)
	err = service.Refresh(context.Background())
	require.NoError(t, err)

	return NewHandler(nil, nil, WithAuthKeys(service))
}

// newAuthKeyHandlerWithReader adds a request log reader, as initAdmin wires it.
func newAuthKeyHandlerWithReader(t *testing.T, store authkeys.Store, reader requestlog.Reader) *Handler {
	t.Helper()
	service, err := authkeys.NewService(store)
	require.NoError(t, err)
	err = service.Refresh(context.Background())
	require.NoError(t, err)

	return NewHandler(nil, nil,
		WithAuthKeys(service),
		WithRequestLogReader(reader),
	)
}

func TestAuthKeyEndpointsReturn503WhenServiceUnavailable(t *testing.T) {
	h := NewHandler(nil, nil)

	c, rec := echotest.Get(t, "/admin/auth-keys")
	require.NoError(t, h.ListAuthKeys(c))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	c, rec = echotest.Post(t, "/admin/auth-keys", `{"name":"primary"}`)
	require.NoError(t, h.CreateAuthKey(c))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	c, rec = echotest.Post(t, "/admin/auth-keys/test-key/deactivate", nil, echotest.WithPathValue("id", "test-key"))
	require.NoError(t, h.DeactivateAuthKey(c))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	c, rec = echotest.Request(t, http.MethodPut, "/admin/auth-keys/test-key/labels", `{"labels":["a"]}`, echotest.WithPathValue("id", "test-key"))
	require.NoError(t, h.UpdateAuthKeyLabels(c))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	c, rec = echotest.Request(t, http.MethodPut, "/admin/auth-keys/test-key/name", `{"name":"a"}`, echotest.WithPathValue("id", "test-key"))
	require.NoError(t, h.UpdateAuthKeyName(c))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func createAuthKey(t *testing.T, h *Handler, body string) authkeys.IssuedKey {
	t.Helper()
	c, rec := echotest.Post(t, "/admin/auth-keys", body)
	require.NoError(t, h.CreateAuthKey(c))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	return echotest.Decode[authkeys.IssuedKey](t, rec)
}

func TestCreateListAndDeactivateAuthKey(t *testing.T) {
	h := newAuthKeyHandler(t, newAuthKeyTestStore())

	issued := createAuthKey(t, h, `{"name":"primary","description":"prod key","user_path":" team//alpha/service/ ","labels":[" team-a ","batch","team-a"]}`)
	require.NotEmpty(t, issued.Value)
	require.NotEmpty(t, issued.ID)
	assert.Equal(t, "/team/alpha/service", issued.UserPath)
	assert.Equal(t, []string{"team-a", "batch"}, issued.Labels)

	c, rec := echotest.Get(t, "/admin/auth-keys")
	require.NoError(t, h.ListAuthKeys(c))
	require.Equal(t, http.StatusOK, rec.Code)
	views := echotest.Decode[[]authkeys.View](t, rec)
	require.Len(t, views, 1)
	assert.True(t, views[0].Active)
	assert.Equal(t, "/team/alpha/service", views[0].UserPath)
	assert.Equal(t, []string{"team-a", "batch"}, views[0].Labels)

	c, rec = echotest.Post(t, "/admin/auth-keys/"+issued.ID+"/deactivate", nil, echotest.WithPathValue("id", issued.ID))
	require.NoError(t, h.DeactivateAuthKey(c))
	require.Equal(t, http.StatusNoContent, rec.Code)

	c, rec = echotest.Get(t, "/admin/auth-keys")
	require.NoError(t, h.ListAuthKeys(c))
	views = echotest.Decode[[]authkeys.View](t, rec)
	require.Len(t, views, 1)
	assert.False(t, views[0].Active)
}

func TestUpdateAuthKeyDashboardAccess(t *testing.T) {
	h := newAuthKeyHandler(t, newAuthKeyTestStore())
	issued := createAuthKey(t, h, `{"name":"ops","dashboard_access":true}`)
	require.True(t, issued.DashboardAccess)

	updateAccess := func(id, body string) *httptest.ResponseRecorder {
		c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+id+"/dashboard-access", body, echotest.WithPathValue("id", id))
		require.NoError(t, h.UpdateAuthKeyDashboardAccess(c))
		return rec
	}

	rec := updateAccess(issued.ID, `{"dashboard_access":false}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.False(t, echotest.Decode[authkeys.View](t, rec).DashboardAccess)

	rec = updateAccess("missing", `{"dashboard_access":true}`)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Omitted or null values must be rejected, not treated as a revoke.
	for _, body := range []string{`{}`, `{"dashboard_access":null}`} {
		rec = updateAccess(issued.ID, body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, body)
	}
}

func TestUpdateAuthKeyPassthroughAccess(t *testing.T) {
	h := newAuthKeyHandler(t, newAuthKeyTestStore())
	assert.False(t, createAuthKey(t, h, `{"name":"plain"}`).PassthroughAccess, "new keys start without passthrough")
	issued := createAuthKey(t, h, `{"name":"proxy","passthrough_access":true}`)
	require.True(t, issued.PassthroughAccess)

	updateAccess := func(id, body string) *httptest.ResponseRecorder {
		c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+id+"/passthrough-access", body, echotest.WithPathValue("id", id))
		require.NoError(t, h.UpdateAuthKeyPassthroughAccess(c))
		return rec
	}

	rec := updateAccess(issued.ID, `{"passthrough_access":false}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.False(t, echotest.Decode[authkeys.View](t, rec).PassthroughAccess)

	rec = updateAccess("missing", `{"passthrough_access":true}`)
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Omitted or null values must be rejected, not treated as a revoke.
	for _, body := range []string{`{}`, `{"passthrough_access":null}`} {
		rec = updateAccess(issued.ID, body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, body)
	}
}

func TestUpdateAuthKeyLabels(t *testing.T) {
	h := newAuthKeyHandler(t, newAuthKeyTestStore())
	issued := createAuthKey(t, h, `{"name":"primary","labels":["old"]}`)

	updateLabels := func(id, body string) *httptest.ResponseRecorder {
		c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+id+"/labels", body, echotest.WithPathValue("id", id))
		require.NoError(t, h.UpdateAuthKeyLabels(c))
		return rec
	}

	rec := updateLabels(issued.ID, `{"labels":[" prod ","batch","prod"]}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, []string{"prod", "batch"}, echotest.Decode[authkeys.View](t, rec).Labels)

	rec = updateLabels(issued.ID, `{"labels":[]}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Nil(t, echotest.Decode[authkeys.View](t, rec).Labels)

	rec = updateLabels("missing-id", `{"labels":["x"]}`)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestUpdateAuthKeyName(t *testing.T) {
	h := newAuthKeyHandler(t, newAuthKeyTestStore())
	issued := createAuthKey(t, h, `{"name":"ci-deploy"}`)
	other := createAuthKey(t, h, `{"name":"other"}`)

	tests := []struct {
		name       string
		id         string
		body       string
		wantStatus int
		wantName   string
	}{
		{name: "renames and trims", id: issued.ID, body: `{"name":"  ci-deploy-old  "}`, wantStatus: http.StatusOK, wantName: "ci-deploy-old"},
		{name: "duplicate name is allowed", id: issued.ID, body: `{"name":"other"}`, wantStatus: http.StatusOK, wantName: "other"},
		{name: "empty name", id: issued.ID, body: `{"name":"   "}`, wantStatus: http.StatusBadRequest},
		{name: "missing name", id: issued.ID, body: `{}`, wantStatus: http.StatusBadRequest},
		{name: "unknown id", id: "missing-id", body: `{"name":"x"}`, wantStatus: http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+tt.id+"/name", tt.body, echotest.WithPathValue("id", tt.id))
			require.NoError(t, h.UpdateAuthKeyName(c))
			require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			if tt.wantName != "" {
				assert.Equal(t, tt.wantName, echotest.Decode[authkeys.View](t, rec).Name)
			}
		})
	}

	view, err := h.authKeys.View(other.ID)
	require.NoError(t, err)
	assert.Equal(t, "other", view.Name, "renaming one key leaves the other untouched")
}

func TestCreateAuthKeyRejectsInvalidUserPath(t *testing.T) {
	h := newAuthKeyHandler(t, newAuthKeyTestStore())
	c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"primary","user_path":"/team/../alpha"}`)
	require.NoError(t, h.CreateAuthKey(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestListAuthKeysIncludesLastUsed(t *testing.T) {
	usedAt := time.Date(2026, 1, 16, 12, 30, 0, 0, time.UTC)
	reader := &mockRequestLogReader{}
	h := newAuthKeyHandlerWithReader(t, newAuthKeyTestStore(), reader)
	usedKey := createAuthKey(t, h, `{"name":"used"}`)
	unusedKey := createAuthKey(t, h, `{"name":"unused"}`)
	reader.lastUsed = map[string]time.Time{usedKey.ID: usedAt}

	c, rec := echotest.Get(t, "/admin/auth-keys")
	require.NoError(t, h.ListAuthKeys(c))
	require.Equal(t, http.StatusOK, rec.Code)
	body := echotest.Decode[[]map[string]any](t, rec)

	rowsByID := make(map[string]map[string]any, len(body))
	for _, row := range body {
		rowsByID[row["id"].(string)] = row
	}
	assert.Equal(t, usedAt.Format(time.RFC3339), rowsByID[usedKey.ID]["last_used_at"])
	_, ok := rowsByID[unusedKey.ID]["last_used_at"]
	assert.False(t, ok)
	// A successful lookup (even without entries) reports availability.
	assert.Equal(t, true, rowsByID[usedKey.ID]["last_used_available"])
	assert.Equal(t, true, rowsByID[unusedKey.ID]["last_used_available"])

	// Every listed key id reached the reader in one call.
	assert.ElementsMatch(t, []string{usedKey.ID, unusedKey.ID}, reader.lastUsedKeyIDs)
}

func TestListAuthKeysWorksWithoutLastUsedData(t *testing.T) {
	// Without a request log reader the list still answers, with no last-used data.
	h := newAuthKeyHandler(t, newAuthKeyTestStore())
	createAuthKey(t, h, `{"name":"any"}`)
	c, rec := echotest.Get(t, "/admin/auth-keys")
	require.NoError(t, h.ListAuthKeys(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	body := echotest.Decode[[]map[string]any](t, rec)
	require.Len(t, body, 1)
	_, ok := body[0]["last_used_at"]
	assert.False(t, ok)
	_, ok = body[0]["last_used_available"]
	assert.False(t, ok)

	// A failing reader degrades the same way.
	reader := &mockRequestLogReader{lastUsedErr: errors.New("request log reader down")}
	h = newAuthKeyHandlerWithReader(t, newAuthKeyTestStore(), reader)
	createAuthKey(t, h, `{"name":"any"}`)
	c, rec = echotest.Get(t, "/admin/auth-keys")
	require.NoError(t, h.ListAuthKeys(c))
	assert.Equal(t, http.StatusOK, rec.Code)
	body = echotest.Decode[[]map[string]any](t, rec)
	require.Len(t, body, 1)
	_, ok = body[0]["last_used_at"]
	assert.False(t, ok)
	_, ok = body[0]["last_used_available"]
	assert.False(t, ok)
}

// asManagedKey makes c look like a request authenticated with the managed key
// id, bound to userPath and limited to allowedModels.
func asManagedKey(c *echo.Context, id, userPath string, allowedModels ...string) {
	ctx := core.WithAuthKeyID(c.Request().Context(), id)
	ctx = core.WithAccessScope(ctx, core.AccessScope{UserPath: userPath})
	ctx = core.WithCredentialAllowedModels(ctx, allowedModels)
	c.SetRequest(c.Request().WithContext(ctx))
}

// A key must not lift restrictions placed on it by editing itself.
func TestAuthKeyCannotUpdateItself(t *testing.T) {
	h := newAuthKeyHandler(t, newAuthKeyTestStore())
	lead := createAuthKey(t, h, `{"name":"lead","user_path":"/team/a","dashboard_access":true,"allowed_models":["openai/gpt-4o-mini"],"labels":["team-a"]}`)
	member := createAuthKey(t, h, `{"name":"member","user_path":"/team/a/svc","allowed_models":["openai/gpt-4o-mini"]}`)

	tests := []struct {
		name    string
		path    string
		body    string
		handler func(*echo.Context) error
	}{
		{name: "name", path: "name", body: `{"name":"renamed"}`, handler: h.UpdateAuthKeyName},
		{name: "labels", path: "labels", body: `{"labels":[]}`, handler: h.UpdateAuthKeyLabels},
		{name: "allowed models", path: "allowed-models", body: `{"allowed_models":["openai/gpt-4o-mini"]}`, handler: h.UpdateAuthKeyAllowedModels},
		{name: "dashboard access", path: "dashboard-access", body: `{"dashboard_access":true}`, handler: h.UpdateAuthKeyDashboardAccess},
		{name: "passthrough access", path: "passthrough-access", body: `{"passthrough_access":false}`, handler: h.UpdateAuthKeyPassthroughAccess},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			update := func(id string) *httptest.ResponseRecorder {
				c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+id+"/"+tt.path, tt.body, echotest.WithPathValue("id", id))
				asManagedKey(c, lead.ID, "/team/a", "openai/gpt-4o-mini")
				require.NoError(t, tt.handler(c))
				return rec
			}

			rec := update(lead.ID)
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), codeAuthKeySelfUpdate)

			rec = update(member.ID)
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		})
	}

	view, err := h.authKeys.View(lead.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"openai/gpt-4o-mini"}, view.AllowedModels)
	assert.Equal(t, []string{"team-a"}, view.Labels)

	// Deactivating itself stays allowed.
	c, rec := echotest.Post(t, "/admin/auth-keys/"+lead.ID+"/deactivate", nil, echotest.WithPathValue("id", lead.ID))
	asManagedKey(c, lead.ID, "/team/a", "openai/gpt-4o-mini")
	require.NoError(t, h.DeactivateAuthKey(c))
	assert.Equal(t, http.StatusNoContent, rec.Code)
}

// A key limited to a model allowlist must not issue keys broader than itself.
func TestAuthKeyAllowedModelsMustStayWithinCaller(t *testing.T) {
	tests := []struct {
		name         string
		callerModels []string
		body         string
		wantStatus   int
	}{
		{name: "subset", callerModels: []string{"openai/gpt-4o-mini", "openai/gpt-4o"}, body: `["openai/gpt-4o-mini"]`, wantStatus: http.StatusOK},
		{name: "same list", callerModels: []string{"openai/gpt-4o-mini"}, body: `["openai/gpt-4o-mini"]`, wantStatus: http.StatusOK},
		{name: "empty list is unrestricted", callerModels: []string{"openai/gpt-4o-mini"}, body: `[]`, wantStatus: http.StatusForbidden},
		{name: "model outside the caller's list", callerModels: []string{"openai/gpt-4o-mini"}, body: `["openai/gpt-4o"]`, wantStatus: http.StatusForbidden},
		{name: "unrestricted caller", body: `[]`, wantStatus: http.StatusOK},
		{name: "provider-wide caller grants one model", callerModels: []string{"openai/"}, body: `["openai/gpt-4o-mini"]`, wantStatus: http.StatusOK},
		{name: "provider-wide caller grants another provider", callerModels: []string{"openai/"}, body: `["anthropic/claude-sonnet-4-6"]`, wantStatus: http.StatusForbidden},
		{name: "global selector caller grants unrestricted", callerModels: []string{"/"}, body: `[]`, wantStatus: http.StatusOK},
		{name: "bare name caller grants that model on one provider", callerModels: []string{"gpt-4o-mini"}, body: `["openai/gpt-4o-mini"]`, wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name+"/create", func(t *testing.T) {
			h := newAuthKeyHandler(t, newAuthKeyTestStore())
			c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"child","allowed_models":`+tt.body+`}`)
			asManagedKey(c, "caller", "/team/a", tt.callerModels...)
			require.NoError(t, h.CreateAuthKey(c))
			wantStatus := tt.wantStatus
			if wantStatus == http.StatusOK {
				wantStatus = http.StatusCreated
			}
			assert.Equal(t, wantStatus, rec.Code, rec.Body.String())
		})
		t.Run(tt.name+"/update", func(t *testing.T) {
			h := newAuthKeyHandler(t, newAuthKeyTestStore())
			child := createAuthKey(t, h, `{"name":"child","user_path":"/team/a/svc","allowed_models":["openai/gpt-4o-mini"]}`)
			c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+child.ID+"/allowed-models", `{"allowed_models":`+tt.body+`}`, echotest.WithPathValue("id", child.ID))
			asManagedKey(c, "caller", "/team/a", tt.callerModels...)
			require.NoError(t, h.UpdateAuthKeyAllowedModels(c))
			assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
		})
	}
}

// A virtual model may be retargeted to any model, so a limited key grants one
// only when its own list names that virtual model or allows every model.
func TestAuthKeyVirtualModelGrantMustStayWithinCaller(t *testing.T) {
	tests := []struct {
		name         string
		callerModels []string
		grant        string
		wantStatus   int
	}{
		{name: "caller names it", callerModels: []string{"smart"}, grant: "smart", wantStatus: http.StatusCreated},
		{name: "caller names the slash-named one", callerModels: []string{"team/cheap"}, grant: "team/cheap", wantStatus: http.StatusCreated},
		{name: "caller allows every model", callerModels: []string{"/"}, grant: "team/cheap", wantStatus: http.StatusCreated},
		{name: "caller allows only its target", callerModels: []string{"openai/gpt-4o"}, grant: "smart", wantStatus: http.StatusForbidden},
		{name: "caller allows the target's provider", callerModels: []string{"openai/"}, grant: "smart", wantStatus: http.StatusForbidden},
		{name: "a bare model name is not the slash-named virtual model", callerModels: []string{"cheap"}, grant: "team/cheap", wantStatus: http.StatusForbidden},
	}
	newHandler := func(t *testing.T) *Handler {
		t.Helper()
		keyService, err := authkeys.NewService(newAuthKeyTestStore())
		require.NoError(t, err)
		require.NoError(t, keyService.Refresh(context.Background()))
		target := []virtualmodels.Target{{Provider: "openai", Model: "gpt-4o"}}
		vmService := newVMServiceForRegistry(t, newVMModelRegistry(t), true,
			virtualmodels.VirtualModel{Source: "smart", Targets: target, Enabled: true},
			virtualmodels.VirtualModel{Source: "team/cheap", Targets: target, Enabled: true},
		)
		return NewHandler(nil, nil, WithAuthKeys(keyService), WithVirtualModels(vmService))
	}
	for _, tt := range tests {
		t.Run(tt.name+"/create", func(t *testing.T) {
			h := newHandler(t)
			c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"child","allowed_models":["`+tt.grant+`"]}`)
			asManagedKey(c, "caller", "/team/a", tt.callerModels...)
			require.NoError(t, h.CreateAuthKey(c))
			assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
		})
		t.Run(tt.name+"/update", func(t *testing.T) {
			h := newHandler(t)
			child := createAuthKey(t, h, `{"name":"child","user_path":"/team/a/svc","allowed_models":["openai/gpt-4o"]}`)
			c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+child.ID+"/allowed-models", `{"allowed_models":["`+tt.grant+`"]}`, echotest.WithPathValue("id", child.ID))
			asManagedKey(c, "caller", "/team/a", tt.callerModels...)
			require.NoError(t, h.UpdateAuthKeyAllowedModels(c))
			wantStatus := tt.wantStatus
			if wantStatus == http.StatusCreated {
				wantStatus = http.StatusOK
			}
			assert.Equal(t, wantStatus, rec.Code, rec.Body.String())
		})
	}
}

func TestAuthKeyAllowedEndpointsCreateAndUpdate(t *testing.T) {
	h := newAuthKeyHandler(t, newAuthKeyTestStore())

	c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"seat","allowed_endpoints":["post /p/openrouter/v1/chat/completions","/v1/models","/v1/models"]}`)
	require.NoError(t, h.CreateAuthKey(c))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	issued := echotest.Decode[authkeys.IssuedKey](t, rec)
	require.Equal(t, []string{"POST /p/openrouter/v1/chat/completions", "/v1/models"}, issued.AllowedEndpoints)

	c, rec = echotest.Post(t, "/admin/auth-keys", `{"name":"bad","allowed_endpoints":["v1/models"]}`)
	require.NoError(t, h.CreateAuthKey(c))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "invalid allowed_endpoints entry")

	update := func(id, body string) *httptest.ResponseRecorder {
		t.Helper()
		c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+id+"/allowed-endpoints", body, echotest.WithPathValue("id", id))
		require.NoError(t, h.UpdateAuthKeyAllowedEndpoints(c))
		return rec
	}

	rec = update(issued.ID, `{"allowed_endpoints":["/v1/responses/*"]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []string{"/v1/responses/*"}, echotest.Decode[authkeys.View](t, rec).AllowedEndpoints)

	rec = update(issued.ID, `{"allowed_endpoints":[]}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Empty(t, echotest.Decode[authkeys.View](t, rec).AllowedEndpoints)

	for _, body := range []string{`{}`, `{"allowed_endpoints":null}`, `{"allowed_endpoints":["/p/*/chat"]}`} {
		require.Equal(t, http.StatusBadRequest, update(issued.ID, body).Code, body)
	}
	require.Equal(t, http.StatusNotFound, update("missing", `{"allowed_endpoints":["/v1/models"]}`).Code)
}

// A key limited to some endpoints cannot issue or edit a key that reaches
// further than it does.
func TestAuthKeyAllowedEndpointsMustStayWithinCaller(t *testing.T) {
	tests := []struct {
		name            string
		callerEndpoints []string
		body            string
		wantStatus      int
	}{
		{name: "unrestricted caller", body: `[]`, wantStatus: http.StatusOK},
		{name: "same entry", callerEndpoints: []string{"/admin/*", "POST /v1/responses"}, body: `["POST /v1/responses"]`, wantStatus: http.StatusOK},
		{name: "path under the caller's prefix", callerEndpoints: []string{"/admin/*", "/p/openrouter/*"}, body: `["POST /p/openrouter/v1/chat/completions"]`, wantStatus: http.StatusOK},
		{name: "empty list is unrestricted", callerEndpoints: []string{"/admin/*"}, body: `[]`, wantStatus: http.StatusForbidden},
		{name: "endpoint outside the caller's list", callerEndpoints: []string{"/admin/*", "POST /v1/responses"}, body: `["POST /v1/chat/completions"]`, wantStatus: http.StatusForbidden},
		{name: "prefix where the caller has the exact path", callerEndpoints: []string{"/admin/*", "POST /v1/responses/"}, body: `["POST /v1/responses/*"]`, wantStatus: http.StatusForbidden},
		{name: "any method where the caller has one", callerEndpoints: []string{"/admin/*", "POST /v1/responses"}, body: `["/v1/responses"]`, wantStatus: http.StatusForbidden},
	}
	asCaller := func(c *echo.Context, endpoints []string) {
		asManagedKey(c, "caller", "/team/a")
		c.SetRequest(c.Request().WithContext(core.WithCredentialAllowedEndpoints(c.Request().Context(), endpoints)))
	}
	for _, tt := range tests {
		t.Run(tt.name+"/create", func(t *testing.T) {
			h := newAuthKeyHandler(t, newAuthKeyTestStore())
			c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"child","allowed_endpoints":`+tt.body+`}`)
			asCaller(c, tt.callerEndpoints)
			require.NoError(t, h.CreateAuthKey(c))
			wantStatus := tt.wantStatus
			if wantStatus == http.StatusOK {
				wantStatus = http.StatusCreated
			}
			assert.Equal(t, wantStatus, rec.Code, rec.Body.String())
			if tt.wantStatus == http.StatusForbidden {
				assert.Contains(t, rec.Body.String(), "allowed_endpoints_out_of_scope")
			}
		})
		t.Run(tt.name+"/update", func(t *testing.T) {
			h := newAuthKeyHandler(t, newAuthKeyTestStore())
			child := createAuthKey(t, h, `{"name":"child","user_path":"/team/a/svc","allowed_endpoints":["POST /v1/responses"]}`)
			c, rec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+child.ID+"/allowed-endpoints", `{"allowed_endpoints":`+tt.body+`}`, echotest.WithPathValue("id", child.ID))
			asCaller(c, tt.callerEndpoints)
			require.NoError(t, h.UpdateAuthKeyAllowedEndpoints(c))
			assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
		})
	}
}
