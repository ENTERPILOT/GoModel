package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/users"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

func TestImportAuthKey(t *testing.T) {
	const token = "sk-Zx9v2Qm7Lp4Tn8Wb1Kc6Hd"
	sum := sha256.Sum256([]byte(token))
	body := `{"name":"search-team","user_path":"/acme/search","labels":["team-search"],` +
		`"imported_from":"litellm","secret_hash":"` + hex.EncodeToString(sum[:]) + `","redacted_value":"sk-...k6Hd"}`

	service, err := authkeys.NewService(newAuthKeyTestStore())
	require.NoError(t, err)
	h := NewHandler(nil, nil, WithAuthKeys(service))

	c, rec := echotest.Post(t, "/admin/auth-keys/import", body)
	require.NoError(t, h.ImportAuthKey(c))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	view := echotest.Decode[map[string]any](t, rec)
	assert.Equal(t, "litellm", view["imported_from"])
	assert.Equal(t, "sk-...k6Hd", view["redacted_value"])
	assert.Equal(t, "/acme/search", view["user_path"])
	assert.NotContains(t, view, "value", "an import never returns a token")
	assert.NotContains(t, view, "secret_hash")

	got, err := service.Authenticate(context.Background(), token)
	require.NoError(t, err)
	assert.Equal(t, view["id"], got.ID)

	c, rec = echotest.Post(t, "/admin/auth-keys/import", body)
	require.NoError(t, h.ImportAuthKey(c))
	assert.Equal(t, http.StatusOK, rec.Code, "importing the same token again updates it: %s", rec.Body.String())
	assert.Equal(t, view["id"], echotest.Decode[map[string]any](t, rec)["id"])

	disabled := `{"name":"gone","imported_from":"litellm","enabled":false,"secret_hash":"` + hexOf("never imported") + `"}`
	c, rec = echotest.Post(t, "/admin/auth-keys/import", disabled)
	require.NoError(t, h.ImportAuthKey(c))
	assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Equal(t, 1, service.Total())
}

// A LiteLLM key names model groups, which became virtual models. The import
// keeps such a name, so the key may call the virtual model but not the model
// behind it, unless the name is also a concrete model's.
func TestImportAuthKeyKeepsVirtualModelNames(t *testing.T) {
	registry := newVMModelRegistry(t) // openai/gpt-4o only
	vms := newVMServiceForRegistry(t, registry, true,
		redirectVM("smart", "openai/gpt-4o", true),
		redirectVM("gpt-4o", "openai/gpt-4o", true),
	)
	vms.SetAccessPolicy(keyAllowlist{})
	authKeys, err := authkeys.NewService(newAuthKeyTestStore())
	require.NoError(t, err)
	h := NewHandler(nil, registry, WithAuthKeys(authKeys), WithVirtualModels(vms))
	target := core.ModelSelector{Provider: "openai", Model: "gpt-4o"}

	tests := []struct {
		name   string
		model  string
		want   []string
		direct bool
	}{
		{name: "group name", model: "smart", want: []string{"smart"}},
		// Kept, gpt-4o would also match any provider's gpt-4o directly.
		{name: "group named like a model", model: "gpt-4o", want: []string{"openai/gpt-4o"}, direct: true},
		{name: "concrete model", model: "openai/gpt-4o", want: []string{"openai/gpt-4o"}, direct: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"name":"k","imported_from":"litellm","secret_hash":"` + hexOf(tt.model) + `","allowed_models":["` + tt.model + `"]}`
			c, rec := echotest.Post(t, "/admin/auth-keys/import", body)
			require.NoError(t, h.ImportAuthKey(c))
			require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
			allowed := echotest.Decode[authkeys.View](t, rec).AllowedModels
			assert.Equal(t, tt.want, allowed)

			ctx := core.WithCredentialAllowedModels(context.Background(), allowed)
			require.NoError(t, vms.ValidateModelAccess(ctx, core.NewRequestedModelSelector(tt.model, ""), target),
				"a call by the name the key was imported with")
			direct := vms.ValidateModelAccess(ctx, core.NewRequestedModelSelector("openai/gpt-4o", ""), target)
			assert.Equal(t, tt.direct, direct == nil, "a direct call to the target: %v", direct)
		})
	}

	// A virtual model may be retargeted, so a limited caller may grant the
	// name only when its own list names it.
	for _, caller := range []struct {
		models []string
		status int
	}{
		{[]string{"openai/gpt-4o"}, http.StatusForbidden},
		{[]string{"smart"}, http.StatusCreated},
	} {
		body := `{"name":"k","imported_from":"litellm","secret_hash":"` + hexOf(caller.models[0]+"-grant") + `","allowed_models":["smart"]}`
		c, rec := echotest.Post(t, "/admin/auth-keys/import", body)
		asManagedKey(c, "caller", "", caller.models...)
		require.NoError(t, h.ImportAuthKey(c))
		assert.Equal(t, caller.status, rec.Code, "caller %v: %s", caller.models, rec.Body.String())
	}
}

// A virtual model whose only target is gone keeps its name, which matches
// nothing, instead of leaving the key unrestricted.
func TestImportAuthKeyKeepsVirtualModelWithoutTargets(t *testing.T) {
	vms := newVMService(t, newVMTestCatalog(), newVMTestStore(
		virtualmodels.VirtualModel{Source: "dead-end", Targets: []virtualmodels.Target{{Model: "off"}}, Enabled: true},
	), true)
	authKeys, err := authkeys.NewService(newAuthKeyTestStore())
	require.NoError(t, err)
	h := NewHandler(nil, nil, WithAuthKeys(authKeys), WithVirtualModels(vms))

	body := `{"name":"k","imported_from":"litellm","secret_hash":"` + hexOf("dead-end") + `","allowed_models":["dead-end"]}`
	c, rec := echotest.Post(t, "/admin/auth-keys/import", body)
	require.NoError(t, h.ImportAuthKey(c))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"dead-end"}, echotest.Decode[authkeys.View](t, rec).AllowedModels)
}

// A virtual model with no target whose name is also a provider model has
// nothing to expand to, and keeping the name would grant that model, so the
// import is refused.
func TestImportAuthKeyRefusesCollidingVirtualModelWithoutTargets(t *testing.T) {
	registry := newVMModelRegistry(t) // openai/gpt-4o only
	vms := newVMServiceForRegistry(t, registry, true,
		// Its only target chains to a disabled virtual model.
		virtualmodels.VirtualModel{Source: "gpt-4o", Targets: []virtualmodels.Target{{Model: "inner"}}, Enabled: true},
		redirectVM("inner", "openai/gpt-4o", false),
	)
	targets, ok := vms.TargetModels("gpt-4o")
	require.True(t, ok)
	require.Empty(t, targets)
	authKeys, err := authkeys.NewService(newAuthKeyTestStore())
	require.NoError(t, err)
	h := NewHandler(nil, registry, WithAuthKeys(authKeys), WithVirtualModels(vms))

	body := `{"name":"k","imported_from":"litellm","secret_hash":"` + hexOf("gpt-4o") + `","allowed_models":["gpt-4o"]}`
	c, rec := echotest.Post(t, "/admin/auth-keys/import", body)
	require.NoError(t, h.ImportAuthKey(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Zero(t, authKeys.Total())
}

// keyAllowlist is the key side of the access policy: a request passes the
// key's allowlist by the model it resolves to or the virtual model it names.
type keyAllowlist struct{}

func (keyAllowlist) AllowsModel(ctx context.Context, selector core.ModelSelector, virtualModel string) bool {
	return users.Allows(core.GetCredentialAllowedModels(ctx), selector, virtualModel)
}

func TestImportAuthKeyRejectsInvalidInput(t *testing.T) {
	h := newAuthKeyHandler(t, newAuthKeyTestStore())
	for _, body := range []string{
		`{"name":"k","imported_from":"litellm","secret_hash":"sk-Zx9v2Qm7Lp4Tn8Wb1Kc6Hd"}`,
		`{"name":"k","secret_hash":"` + hexOf("x") + `"}`,
		`{"name":"k","imported_from":"litellm","secret_hash":"` + hexOf("x") + `","redacted_value":"sk-Zx9v2Qm7Lp4Tn8Wb1Kc6Hd"}`,
		`not json`,
	} {
		c, rec := echotest.Post(t, "/admin/auth-keys/import", body)
		require.NoError(t, h.ImportAuthKey(c))
		assert.Equal(t, http.StatusBadRequest, rec.Code, body)
	}
}

func TestImportAuthKeyReturns503WhenServiceUnavailable(t *testing.T) {
	h := NewHandler(nil, nil)
	c, rec := echotest.Post(t, "/admin/auth-keys/import", `{"name":"k"}`)
	require.NoError(t, h.ImportAuthKey(c))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}

func hexOf(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// Import must not let a key widen its own access, or issue a token broader
// than its own allowlist.
func TestImportAuthKeyHonorsCallerRestrictions(t *testing.T) {
	service, err := authkeys.NewService(newAuthKeyTestStore())
	require.NoError(t, err)
	h := NewHandler(nil, nil, WithAuthKeys(service))

	importAs := func(callerID string, callerModels []string, body string) *httptest.ResponseRecorder {
		c, rec := echotest.Post(t, "/admin/auth-keys/import", body)
		if callerID != "" {
			asManagedKey(c, callerID, "", callerModels...)
		}
		require.NoError(t, h.ImportAuthKey(c))
		return rec
	}
	body := func(token, models string) string {
		return `{"name":"imported","imported_from":"litellm","secret_hash":"` + hexOf(token) + `","redacted_value":"sk-...` + token[len(token)-4:] + `","allowed_models":` + models + `}`
	}

	rec := importAs("", nil, body("sk-own-token-abcd", `["openai/gpt-4o-mini"]`))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	own := echotest.Decode[authkeys.View](t, rec)

	t.Run("broader allowlist", func(t *testing.T) {
		rec := importAs("caller", []string{"openai/gpt-4o-mini"}, body("sk-other-token-wxyz", `[]`))
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), codeAllowedModelsOutOfScope)
	})
	t.Run("re-importing its own token", func(t *testing.T) {
		rec := importAs(own.ID, []string{"openai/gpt-4o-mini"}, body("sk-own-token-abcd", `["openai/gpt-4o-mini"]`))
		assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), codeAuthKeySelfUpdate)
	})
	t.Run("disabled import only deactivates", func(t *testing.T) {
		disable := `{"name":"imported","imported_from":"litellm","enabled":false,"secret_hash":"` + hexOf("sk-own-token-abcd") + `","allowed_models":[]}`
		rec := importAs(own.ID, []string{"openai/gpt-4o-mini"}, disable)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		view, err := service.View(own.ID)
		require.NoError(t, err)
		assert.False(t, view.Active)
		assert.Equal(t, []string{"openai/gpt-4o-mini"}, view.AllowedModels)
	})
	t.Run("narrower allowlist", func(t *testing.T) {
		rec := importAs("caller", []string{"openai/"}, body("sk-third-token-qrst", `["openai/gpt-4o-mini"]`))
		assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	})
}

func TestImportAuthKeyHonorsCallerEndpoints(t *testing.T) {
	service, err := authkeys.NewService(newAuthKeyTestStore())
	require.NoError(t, err)
	h := NewHandler(nil, nil, WithAuthKeys(service))

	importAsAdminOnly := func(body string) *httptest.ResponseRecorder {
		c, rec := echotest.Post(t, "/admin/auth-keys/import", body)
		asManagedKey(c, "caller", "")
		c.SetRequest(c.Request().WithContext(core.WithCredentialAllowedEndpoints(c.Request().Context(), []string{"/admin/*"})))
		require.NoError(t, h.ImportAuthKey(c))
		return rec
	}
	body := func(extra string) string {
		return `{"name":"imported","imported_from":"litellm","secret_hash":"` + hexOf("sk-endpoint-token-abcd") + `"` + extra + `}`
	}

	rec := importAsAdminOnly(body(``))
	assert.Equal(t, http.StatusForbidden, rec.Code, "an unrestricted key is broader than the caller: %s", rec.Body.String())
	assert.Contains(t, rec.Body.String(), codeAllowedEndpointsOutOfScope)

	rec = importAsAdminOnly(body(`,"allowed_endpoints":["GET /admin/usage"]`))
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	imported := echotest.Decode[authkeys.View](t, rec)

	// A re-import keeps the stored list, so that list is what must stay
	// within the caller: here it does, whatever the request names.
	rec = importAsAdminOnly(body(``))
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	c, unrestricted := echotest.Post(t, "/admin/auth-keys/import", `{"name":"open","imported_from":"litellm","secret_hash":"`+hexOf("sk-open-token-abcd")+`"}`)
	require.NoError(t, h.ImportAuthKey(c))
	require.Equal(t, http.StatusCreated, unrestricted.Code, unrestricted.Body.String())
	rec = importAsAdminOnly(`{"name":"open","imported_from":"litellm","secret_hash":"` + hexOf("sk-open-token-abcd") + `","allowed_endpoints":["GET /admin/usage"]}`)
	assert.Equal(t, http.StatusForbidden, rec.Code, "renewing an unrestricted key is broader than the caller: %s", rec.Body.String())

	rec = importAsAdminOnly(body(`,"enabled":false`))
	require.Equal(t, http.StatusOK, rec.Code, "a disabled import only deactivates: %s", rec.Body.String())
	view, err := service.View(imported.ID)
	require.NoError(t, err)
	assert.False(t, view.Active)
	assert.Equal(t, []string{"GET /admin/usage"}, view.AllowedEndpoints)
}
