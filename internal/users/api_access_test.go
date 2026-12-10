package users

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/apiaccess"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
)

const seatChat = "/p/openrouter/v1/chat/completions"

func TestService_NoAPIAccessLimitsRefuseNothing(t *testing.T) {
	t.Parallel()
	svc := newTestService(t)
	_, err := svc.Upsert(context.Background(), User{UserPath: "/acme", AllowedModels: []string{"openai/*"}})
	require.NoError(t, err)

	assert.Empty(t, svc.DeniedAPIAccess("/acme/eng", apiaccess.Passthrough, http.MethodPost, seatChat))
	assert.Empty(t, svc.DeniedAPIAccess("", apiaccess.OpenAI, http.MethodPost, "/v1/chat/completions"))
	assert.Empty(t, svc.APIAccessLimits("/acme/eng"))
}

func TestService_APIAccessLimitsNarrowDownTheTree(t *testing.T) {
	t.Parallel()
	svc := newTestService(t)
	ctx := context.Background()
	for _, user := range []User{
		{UserPath: "acme", APIAccess: []string{"standard", "POST " + seatChat}},
		{UserPath: "/acme/eng", APIAccess: []string{"openai", "/p/openrouter/*"}},
		// A child that tries to widen its group's limit still answers to it.
		{UserPath: "/acme/eng/bob", APIAccess: []string{"standard", "passthrough"}},
	} {
		_, err := svc.Upsert(ctx, user)
		require.NoError(t, err)
	}

	tests := []struct {
		name     string
		userPath string
		group    apiaccess.Group
		method   string
		path     string
		want     string
	}{
		{"the group root allows a model route", "/acme/sales", apiaccess.Gemini, http.MethodGet, "/v1beta/models", ""},
		{"the group root allows its one passthrough endpoint", "/acme/sales", apiaccess.Passthrough, http.MethodPost, seatChat, ""},
		{"the group root refuses the rest of passthrough", "/acme/sales", apiaccess.Passthrough, http.MethodGet, "/p/openrouter/v1/models", "/acme"},
		{"eng narrows to the OpenAI routes", "/acme/eng", apiaccess.Gemini, http.MethodGet, "/v1beta/models", "/acme/eng"},
		{"eng keeps the OpenAI routes", "/acme/eng/alice", apiaccess.OpenAI, http.MethodPost, "/v1/chat/completions", ""},
		{"eng keeps the info routes its group opens", "/acme/eng/alice", apiaccess.Info, http.MethodGet, "/v1/models", ""},
		{"eng cannot widen passthrough past the root", "/acme/eng", apiaccess.Passthrough, http.MethodGet, "/p/openrouter/v1/models", "/acme"},
		{"what both lists allow passes", "/acme/eng/alice", apiaccess.Passthrough, http.MethodPost, seatChat, ""},
		{"bob cannot widen past eng", "/acme/eng/bob", apiaccess.Gemini, http.MethodGet, "/v1beta/models", "/acme/eng"},
		{"bob keeps what every list allows", "/acme/eng/bob", apiaccess.OpenAI, http.MethodPost, "/v1/embeddings", ""},
		{"the admin API is never limited", "/acme/eng", apiaccess.Admin, http.MethodGet, "/admin/users", ""},
		{"an unrelated path is not limited", "/other", apiaccess.Passthrough, http.MethodGet, "/p/openai/v1/models", ""},
		{"a request without a path is not limited by a group", "", apiaccess.Passthrough, http.MethodGet, "/p/openai/v1/models", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, svc.DeniedAPIAccess(tt.userPath, tt.group, tt.method, tt.path))
		})
	}

	assert.Equal(t, []APIAccessLimit{
		{UserPath: "/acme", APIAccess: []string{"standard", "POST " + seatChat}},
		{UserPath: "/acme/eng", APIAccess: []string{"openai", "/p/openrouter/*"}},
		{UserPath: "/acme/eng/bob", APIAccess: []string{"standard", "passthrough"}},
	}, svc.APIAccessLimits("/acme/eng/bob"), "the lists in force, root first")
	assert.Len(t, svc.APIAccessLimits("/acme/sales/carol"), 1)
}

// A key bound to no path that sends none would otherwise step around every
// limit, so the root row binds every request.
func TestService_RootAPIAccessLimitBindsRequestsWithoutAPath(t *testing.T) {
	t.Parallel()
	svc := newTestService(t)
	_, err := svc.Upsert(context.Background(), User{UserPath: "/", APIAccess: []string{"openai"}})
	require.NoError(t, err)

	for _, userPath := range []string{"", "/", "/chosen/by/header", "not a path"} {
		assert.Equal(t, "/", svc.DeniedAPIAccess(userPath, apiaccess.Gemini, http.MethodGet, "/v1beta/models"), "path %q", userPath)
		assert.Empty(t, svc.DeniedAPIAccess(userPath, apiaccess.OpenAI, http.MethodPost, "/v1/chat/completions"), "path %q", userPath)
		assert.Empty(t, svc.DeniedAPIAccess(userPath, apiaccess.Admin, http.MethodGet, "/admin/users"), "path %q", userPath)
	}
}

func TestService_UpsertNormalizesAndValidatesAPIAccess(t *testing.T) {
	t.Parallel()
	svc := newTestService(t)
	ctx := context.Background()

	stored, err := svc.Upsert(ctx, User{UserPath: "/acme", APIAccess: []string{" Gemini ", "post /v1/embeddings", "openai"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"openai", "gemini", "POST /v1/embeddings"}, stored.APIAccess)

	for name, entries := range map[string][]string{
		"the admin group":  {"standard", "admin"},
		"an admin route":   {"/admin/users"},
		"an unknown group": {"embeddings"},
		"a broken pattern": {"GET v1/models"},
	} {
		_, err := svc.Upsert(ctx, User{UserPath: "/acme", APIAccess: entries})
		require.ErrorContains(t, err, "invalid api_access", name)
		assert.True(t, IsValidationError(err), name)
	}
	kept, _ := svc.Get("/acme")
	assert.Equal(t, stored.APIAccess, kept.APIAccess, "a rejected write changes nothing")

	// A write without a list clears the limit, like the other fields of the row.
	cleared, err := svc.Upsert(ctx, User{UserPath: "/acme", APIAccess: []string{" "}})
	require.NoError(t, err)
	assert.Empty(t, cleared.APIAccess)
	assert.Empty(t, svc.DeniedAPIAccess("/acme", apiaccess.Passthrough, http.MethodPost, seatChat))
}

func TestService_ConfigUsersCarryAPIAccess(t *testing.T) {
	t.Parallel()
	svc := newTestService(t)
	ctx := context.Background()
	_, err := svc.Upsert(ctx, User{UserPath: "/acme", APIAccess: []string{"standard", "passthrough"}})
	require.NoError(t, err)

	svc.SetConfigUsers([]User{{UserPath: "acme", APIAccess: []string{"Gemini"}}})
	require.NoError(t, svc.ValidateManagedConfig([]string{"openai"}))
	require.NoError(t, svc.Refresh(ctx))
	assert.Equal(t, "/acme", svc.DeniedAPIAccess("/acme/eng", apiaccess.OpenAI, http.MethodPost, "/v1/chat/completions"),
		"the declared row shadows the stored one")
	assert.Empty(t, svc.DeniedAPIAccess("/acme/eng", apiaccess.Gemini, http.MethodGet, "/v1beta/models"))

	svc.SetConfigUsers([]User{{UserPath: "/acme", APIAccess: []string{"admin"}}})
	require.ErrorContains(t, svc.ValidateManagedConfig([]string{"openai"}), "invalid api_access")
}

// A row written to the store directly, past validation, may carry an entry
// that is neither a group nor a pattern. No route matches it, so the limit
// only gets stricter.
func TestService_StoredUnreadableAPIAccessFailsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, err := NewSQLStore(ctx, sqlxtest.NewSQLite(t))
	require.NoError(t, err)
	require.NoError(t, store.Upsert(ctx, User{UserPath: "/typo", APIAccess: []string{"opnai"}}))
	svc, err := NewService(store, testCatalog{"openai"})
	require.NoError(t, err)
	require.NoError(t, svc.Refresh(ctx))

	assert.Equal(t, "/typo", svc.DeniedAPIAccess("/typo/alice", apiaccess.OpenAI, http.MethodPost, "/v1/chat/completions"))
	assert.Empty(t, svc.DeniedAPIAccess("/typo/alice", apiaccess.Admin, http.MethodGet, "/admin/users"))
}
