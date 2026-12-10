package admin

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/users"
)

func TestUsersTreeReportsAPIAccessLimits(t *testing.T) {
	h := newUsersHandler(t)
	for _, body := range []string{
		`{"user_path":"/team","api_access":["Standard"]}`,
		`{"user_path":"/team/alice","api_access":["post /v1/embeddings"]}`,
	} {
		c, rec := echotest.Request(t, http.MethodPut, "/admin/users", body)
		require.NoError(t, h.UpsertUser(c))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	c, rec := echotest.Get(t, "/admin/users")
	require.NoError(t, h.ListUsers(c))
	nodes := decodeUsers(t, rec)

	team := users.APIAccessLimit{UserPath: "/team", APIAccess: []string{"standard"}}
	alice := users.APIAccessLimit{UserPath: "/team/alice", APIAccess: []string{"POST /v1/embeddings"}}
	assert.Equal(t, []string{"standard"}, nodes["/team"].APIAccess)
	assert.Equal(t, []users.APIAccessLimit{team}, nodes["/team"].APIAccessLimits)
	assert.Equal(t, []string{"POST /v1/embeddings"}, nodes["/team/alice"].APIAccess)
	assert.Equal(t, []users.APIAccessLimit{team, alice}, nodes["/team/alice"].APIAccessLimits, "root first")
	assert.Empty(t, nodes["/"].APIAccess)
	assert.Empty(t, nodes["/"].APIAccessLimits, "a path above every list answers to none")
}

// A client that does not know the field, such as a script written before it
// existed, must not lift the limit by saving the node.
func TestUpsertUserKeepsTheAPIAccessItLeavesOut(t *testing.T) {
	h := newUsersHandler(t)
	put := func(body string) userNodeResponse {
		t.Helper()
		c, rec := echotest.Request(t, http.MethodPut, "/admin/users", body)
		require.NoError(t, h.UpsertUser(c))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		return decodeUsers(t, rec)["/team"]
	}
	put(`{"user_path":"/team","allowed_models":["openai/*"],"api_access":["openai"]}`)

	node := put(`{"user_path":"/team","allowed_models":["anthropic/*"]}`)
	assert.Equal(t, []string{"anthropic/"}, node.AllowedModels, "the allowlist is replaced")
	assert.Equal(t, []string{"openai"}, node.APIAccess, "and the API access list is kept")

	node = put(`{"user_path":"/team","api_access":null}`)
	assert.Equal(t, []string{"openai"}, node.APIAccess, "null is a field left out")

	node = put(`{"user_path":"/team","api_access":["gemini"]}`)
	assert.Equal(t, []string{"gemini"}, node.APIAccess, "a list that is sent replaces it")

	node = put(`{"user_path":"/team","api_access":[]}`)
	assert.Empty(t, node.APIAccess, "an empty list clears it")
	assert.Empty(t, node.APIAccessLimits)
}

func TestUpsertUserValidatesAPIAccess(t *testing.T) {
	h := newUsersHandler(t)
	for name, body := range map[string]string{
		"the admin group":  `{"user_path":"/acme","api_access":["standard","admin"]}`,
		"an admin route":   `{"user_path":"/acme","api_access":["/admin/users"]}`,
		"an unknown group": `{"user_path":"/acme","api_access":["embeddings"]}`,
		"not a list":       `{"user_path":"/acme","api_access":"openai"}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, rec := echotest.Request(t, http.MethodPut, "/admin/users", body)
			require.NoError(t, h.UpsertUser(c))
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		})
	}
	c, rec := echotest.Get(t, "/admin/users")
	require.NoError(t, h.ListUsers(c))
	assert.Empty(t, decodeUsers(t, rec), "a rejected write stores nothing")
}

// The key list names the paths that limit each key, so a key whose own list
// says "standard" does not look like it can reach what its path rules out.
func TestListAuthKeysReportsAPIAccessLimits(t *testing.T) {
	now := time.Now().UTC()
	h := newUsersHandler(t,
		authkeys.AuthKey{ID: "alice", Name: "alice", UserPath: "/team/alice", SecretHash: "h1", Enabled: true, CreatedAt: now, UpdatedAt: now},
		authkeys.AuthKey{ID: "other", Name: "other", UserPath: "/other", SecretHash: "h2", Enabled: true, CreatedAt: now, UpdatedAt: now},
		authkeys.AuthKey{ID: "unbound", Name: "unbound", SecretHash: "h3", Enabled: true, CreatedAt: now, UpdatedAt: now},
	)
	list := func() map[string]authKeyResponse {
		t.Helper()
		c, rec := echotest.Get(t, "/admin/auth-keys")
		require.NoError(t, h.ListAuthKeys(c))
		byID := map[string]authKeyResponse{}
		for _, row := range echotest.Decode[[]authKeyResponse](t, rec) {
			byID[row.ID] = row
		}
		return byID
	}
	put := func(body string) {
		t.Helper()
		c, rec := echotest.Request(t, http.MethodPut, "/admin/users", body)
		require.NoError(t, h.UpsertUser(c))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	put(`{"user_path":"/team","api_access":["openai"]}`)
	team := users.APIAccessLimit{UserPath: "/team", APIAccess: []string{"openai"}}
	keys := list()
	assert.Equal(t, []users.APIAccessLimit{team}, keys["alice"].APIAccessLimits)
	assert.Empty(t, keys["other"].APIAccessLimits)
	assert.Empty(t, keys["unbound"].APIAccessLimits)

	// The root binds every key, the one bound to no path included.
	put(`{"user_path":"/","api_access":["standard"]}`)
	root := users.APIAccessLimit{UserPath: "/", APIAccess: []string{"standard"}}
	keys = list()
	assert.Equal(t, []users.APIAccessLimit{root, team}, keys["alice"].APIAccessLimits)
	assert.Equal(t, []users.APIAccessLimit{root}, keys["other"].APIAccessLimits)
	assert.Equal(t, []users.APIAccessLimit{root}, keys["unbound"].APIAccessLimits)
}
