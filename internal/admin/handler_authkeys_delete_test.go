package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
)

func newAuthKeyDeleteHandler(t *testing.T, policy authkeys.DeletionPolicy, store authkeys.Store) *Handler {
	t.Helper()
	service, err := authkeys.NewService(store, authkeys.WithDeletionPolicy(policy))
	require.NoError(t, err)
	require.NoError(t, service.Refresh(context.Background()))
	return NewHandler(nil, nil, WithAuthKeys(service))
}

func deleteAuthKey(t *testing.T, h *Handler, id, userPath string) *httptest.ResponseRecorder {
	t.Helper()
	c, rec := scopedRequest(t, http.MethodDelete, "/admin/auth-keys/"+id, "", userPath, echotest.WithPathValue("id", id))
	require.NoError(t, h.DeleteAuthKey(c))
	return rec
}

func listAuthKeyIDs(t *testing.T, h *Handler, target string) []string {
	t.Helper()
	c, rec := echotest.Get(t, target)
	require.NoError(t, h.ListAuthKeys(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	ids := []string{}
	for _, row := range echotest.Decode[[]authKeyResponse](t, rec) {
		ids = append(ids, row.ID)
	}
	return ids
}

func deleteTestKeys() []authkeys.AuthKey {
	now := time.Now().UTC()
	past := now.Add(-time.Hour)
	return []authkeys.AuthKey{
		{ID: "active", Name: "active", SecretHash: "hash-active", Enabled: true, CreatedAt: now, UpdatedAt: now},
		{ID: "deactivated", Name: "deactivated", SecretHash: "hash-deactivated", DeactivatedAt: &past, CreatedAt: past, UpdatedAt: past},
		{ID: "expired", Name: "expired", SecretHash: "hash-expired", Enabled: true, ExpiresAt: &past, CreatedAt: past, UpdatedAt: past},
	}
}

func TestDeleteAuthKeyReturns503WhenServiceUnavailable(t *testing.T) {
	h := NewHandler(nil, nil)
	rec := deleteAuthKey(t, h, "test-key", "")
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func TestDeleteAuthKeySoft(t *testing.T) {
	store := newAuthKeyTestStore(deleteTestKeys()...)
	h := newAuthKeyDeleteHandler(t, authkeys.DeletionPolicySoft, store)

	rec := deleteAuthKey(t, h, "active", "")
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.False(t, store.keys["active"].Enabled, "soft deletion deactivates the key")
	assert.Nil(t, store.keys["active"].HiddenAt)
	assert.ElementsMatch(t, []string{"active", "deactivated", "expired"}, listAuthKeyIDs(t, h, "/admin/auth-keys"), "the key stays listed")

	rec = deleteAuthKey(t, h, "missing", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestDeleteAuthKeySoftAndHide(t *testing.T) {
	store := newAuthKeyTestStore(deleteTestKeys()...)
	h := newAuthKeyDeleteHandler(t, authkeys.DeletionPolicySoftAndHide, store)

	for _, id := range []string{"active", "deactivated"} {
		rec := deleteAuthKey(t, h, id, "")
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		assert.False(t, store.keys[id].Enabled)
		assert.NotNil(t, store.keys[id].HiddenAt)
	}
	require.Len(t, store.keys, 3, "hidden keys stay in storage")

	assert.Equal(t, []string{"expired"}, listAuthKeyIDs(t, h, "/admin/auth-keys"))
	assert.Equal(t, []string{"expired"}, listAuthKeyIDs(t, h, "/admin/auth-keys?include_hidden=false"))
	assert.ElementsMatch(t, []string{"active", "deactivated", "expired"}, listAuthKeyIDs(t, h, "/admin/auth-keys?include_hidden=true"))

	c, rec := echotest.Get(t, "/admin/auth-keys?include_hidden=true")
	require.NoError(t, h.ListAuthKeys(c))
	for _, row := range echotest.Decode[[]authKeyResponse](t, rec) {
		assert.Equal(t, row.ID != "expired", row.HiddenAt != nil, "%s: hidden_at = %v", row.ID, row.HiddenAt)
	}

	c, rec = echotest.Get(t, "/admin/auth-keys?include_hidden=maybe")
	require.NoError(t, h.ListAuthKeys(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestDeleteAuthKeyHard(t *testing.T) {
	store := newAuthKeyTestStore(deleteTestKeys()...)
	h := newAuthKeyDeleteHandler(t, authkeys.DeletionPolicyHard, store)

	rec := deleteAuthKey(t, h, "active", "")
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, codeAuthKeyActive, errorCode(t, rec))
	assert.Contains(t, store.keys, "active", "an active key is never removed")

	for _, id := range []string{"deactivated", "expired"} {
		rec = deleteAuthKey(t, h, id, "")
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		assert.NotContains(t, store.keys, id)
	}
	assert.Equal(t, []string{"active"}, listAuthKeyIDs(t, h, "/admin/auth-keys?include_hidden=true"))

	rec = deleteAuthKey(t, h, "deactivated", "")
	assert.Equal(t, http.StatusNotFound, rec.Code, "a deleted key is gone")

	// Deactivate first, then delete: the two-step path the dashboard takes.
	c, rec := echotest.Post(t, "/admin/auth-keys/active/deactivate", nil, echotest.WithPathValue("id", "active"))
	require.NoError(t, h.DeactivateAuthKey(c))
	require.Equal(t, http.StatusNoContent, rec.Code)
	rec = deleteAuthKey(t, h, "active", "")
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Empty(t, store.keys)
}

// A scoped admin deletes keys inside its subtree only; keys elsewhere answer
// 404 exactly as if they did not exist, as for every other key action.
func TestDeleteAuthKeyScoped(t *testing.T) {
	now := time.Now().UTC()
	key := func(id, userPath string) authkeys.AuthKey {
		return authkeys.AuthKey{ID: id, Name: id, UserPath: userPath, SecretHash: "hash-" + id, DeactivatedAt: &now, CreatedAt: now, UpdatedAt: now}
	}
	for _, policy := range []authkeys.DeletionPolicy{authkeys.DeletionPolicySoft, authkeys.DeletionPolicySoftAndHide, authkeys.DeletionPolicyHard} {
		t.Run(string(policy), func(t *testing.T) {
			store := newAuthKeyTestStore(key("alpha-child", "/team/alpha/svc"), key("beta", "/team/beta"), key("unbound", ""))
			h := newAuthKeyDeleteHandler(t, policy, store)

			for _, id := range []string{"beta", "unbound", "missing"} {
				rec := deleteAuthKey(t, h, id, scopeAlpha)
				assert.Equal(t, http.StatusNotFound, rec.Code, id)
			}
			assert.Nil(t, store.keys["beta"].HiddenAt)
			assert.Contains(t, store.keys, "beta")

			rec := deleteAuthKey(t, h, "alpha-child", scopeAlpha)
			assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		})
	}
}

// captureLogs routes the default logger into a buffer for one test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(original) })
	return &buf
}

// deletionLogs returns the "auth key deleted" records in buf.
func deletionLogs(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var records []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record), line)
		if record["msg"] == "auth key deleted" {
			records = append(records, record)
		}
	}
	return records
}

func TestDeleteAuthKeyLogsHideAndHardDeletion(t *testing.T) {
	now := time.Now().UTC()
	key := func(id, userPath string) authkeys.AuthKey {
		return authkeys.AuthKey{
			ID: id, Name: "name-" + id, UserPath: userPath,
			RedactedValue: "sk_gom_...redacted-" + id, SecretHash: "secret-hash-" + id,
			DeactivatedAt: &now, CreatedAt: now, UpdatedAt: now,
		}
	}
	for _, policy := range []authkeys.DeletionPolicy{authkeys.DeletionPolicySoftAndHide, authkeys.DeletionPolicyHard} {
		t.Run(string(policy), func(t *testing.T) {
			h := newAuthKeyDeleteHandler(t, policy, newAuthKeyTestStore(key("root", ""), key("alpha", "/team/alpha/svc")))
			buf := captureLogs(t)

			// A global admin, here the master key, with a request id.
			c, rec := scopedRequest(t, http.MethodDelete, "/admin/auth-keys/root", "", "", echotest.WithPathValue("id", "root"))
			c.SetRequest(c.Request().WithContext(core.WithRequestID(c.Request().Context(), "req-delete-1")))
			require.NoError(t, h.DeleteAuthKey(c))
			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

			// A scoped admin authenticated with a managed key.
			c, rec = scopedRequest(t, http.MethodDelete, "/admin/auth-keys/alpha", "", scopeAlpha, echotest.WithPathValue("id", "alpha"))
			c.SetRequest(c.Request().WithContext(core.WithAuthKeyID(c.Request().Context(), "admin-key-7")))
			require.NoError(t, h.DeleteAuthKey(c))
			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

			records := deletionLogs(t, buf)
			require.Len(t, records, 2)

			global := records[0]
			assert.Equal(t, "INFO", global["level"])
			assert.Equal(t, "root", global["auth_key_id"])
			assert.Equal(t, "name-root", global["auth_key_name"])
			assert.Empty(t, global["user_path"])
			assert.Equal(t, string(policy), global["deletion_policy"])
			assert.Equal(t, "global", global["admin_scope"])
			assert.NotContains(t, global, "admin_user_path")
			assert.NotContains(t, global, "admin_auth_key_id")
			assert.Equal(t, "req-delete-1", global["request_id"])

			scoped := records[1]
			assert.Equal(t, "alpha", scoped["auth_key_id"])
			assert.Equal(t, "name-alpha", scoped["auth_key_name"])
			assert.Equal(t, "/team/alpha/svc", scoped["user_path"])
			assert.Equal(t, string(policy), scoped["deletion_policy"])
			assert.Equal(t, "user_path", scoped["admin_scope"])
			assert.Equal(t, scopeAlpha, scoped["admin_user_path"])
			assert.Equal(t, "admin-key-7", scoped["admin_auth_key_id"])

			output := buf.String()
			assert.NotContains(t, output, "secret-hash-", "the secret hash is never logged")
			assert.NotContains(t, output, "redacted-", "the token is never logged, not even redacted")
		})
	}
}

// Soft deletion only deactivates, and refused or failed deletions change
// nothing: none of them writes the audit line.
func TestDeleteAuthKeyDoesNotLogWithoutAHideOrRemoval(t *testing.T) {
	soft := newAuthKeyDeleteHandler(t, authkeys.DeletionPolicySoft, newAuthKeyTestStore(deleteTestKeys()...))
	hard := newAuthKeyDeleteHandler(t, authkeys.DeletionPolicyHard, newAuthKeyTestStore(deleteTestKeys()...))
	buf := captureLogs(t)

	assert.Equal(t, http.StatusNoContent, deleteAuthKey(t, soft, "deactivated", "").Code)
	assert.Equal(t, http.StatusConflict, deleteAuthKey(t, hard, "active", "").Code)
	assert.Equal(t, http.StatusNotFound, deleteAuthKey(t, hard, "missing", "").Code)
	assert.Equal(t, http.StatusNotFound, deleteAuthKey(t, hard, "deactivated", scopeAlpha).Code)
	assert.Empty(t, deletionLogs(t, buf))
}

func TestListUsersLeavesOutHiddenKeys(t *testing.T) {
	now := time.Now().UTC()
	h := newUsersHandler(t,
		authkeys.AuthKey{ID: "k1", Name: "k1", UserPath: "/team/alpha", Enabled: true, SecretHash: "h1", CreatedAt: now, UpdatedAt: now},
		authkeys.AuthKey{ID: "k2", Name: "k2", UserPath: "/team/alpha", SecretHash: "h2", DeactivatedAt: &now, HiddenAt: &now, CreatedAt: now, UpdatedAt: now},
	)
	c, rec := echotest.Get(t, "/admin/users")
	require.NoError(t, h.ListUsers(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	node := decodeUsers(t, rec)["/team/alpha"]
	assert.Equal(t, 1, node.KeyCount)
	assert.Equal(t, 1, node.ActiveKeyCount)
}
