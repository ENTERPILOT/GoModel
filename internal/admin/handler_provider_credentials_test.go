package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/providers"
)

// providerCredentialsAdminFake is an in-memory ProviderCredentialsAdmin for
// handler tests: it stands in for *providers.CredentialsService without
// touching a real registry/factory.
type providerCredentialsAdminFake struct {
	rows       map[string]providers.ManagedProviderCredential
	managed    map[string]struct{}
	types      []string
	configured []providers.SanitizedProviderConfig
	listErr    error
	getErr     error
	getErrAt   int
	getCalls   int
	upsertErr  error
	deleteErr  error
	// upsertCtx is the context of the last Upsert, which carries the secrets
	// the handler kept from the stored row.
	upsertCtx context.Context
}

func (f *providerCredentialsAdminFake) ConfiguredProviders() []providers.SanitizedProviderConfig {
	return f.configured
}

func newProviderCredentialsAdminFake() *providerCredentialsAdminFake {
	return &providerCredentialsAdminFake{
		rows:    map[string]providers.ManagedProviderCredential{},
		managed: map[string]struct{}{},
		types:   []string{"openai", "anthropic", "ollama"},
	}
}

func (f *providerCredentialsAdminFake) addManaged(name string) {
	f.managed[name] = struct{}{}
}

func (f *providerCredentialsAdminFake) List(context.Context) ([]providers.ManagedProviderCredential, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	names := make([]string, 0, len(f.rows))
	for name := range f.rows {
		names = append(names, name)
	}
	sort.Strings(names)
	rows := make([]providers.ManagedProviderCredential, 0, len(names))
	for _, name := range names {
		rows = append(rows, f.rows[name])
	}
	return rows, nil
}

func (f *providerCredentialsAdminFake) Get(_ context.Context, name string) (*providers.ManagedProviderCredential, error) {
	f.getCalls++
	if f.getErrAt > 0 && f.getCalls == f.getErrAt {
		return nil, f.getErr
	}
	row, ok := f.rows[name]
	if !ok {
		return nil, providers.ErrCredentialNotFound
	}
	clone := row
	return &clone, nil
}

func (f *providerCredentialsAdminFake) Upsert(ctx context.Context, cred providers.ManagedProviderCredential) error {
	f.upsertCtx = ctx
	if f.upsertErr != nil {
		return f.upsertErr
	}
	f.rows[cred.Name] = cred
	return nil
}

func (f *providerCredentialsAdminFake) Delete(_ context.Context, name string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if _, ok := f.rows[name]; !ok {
		return providers.ErrCredentialNotFound
	}
	delete(f.rows, name)
	return nil
}

func (f *providerCredentialsAdminFake) IsManaged(name string) bool {
	_, ok := f.managed[name]
	return ok
}

func (f *providerCredentialsAdminFake) RegisteredTypes() []string {
	return f.types
}

// CredentialSchemas returns a plain API-key form per known type; the
// per-provider shapes themselves are covered in the providers package.
func (f *providerCredentialsAdminFake) CredentialSchemas() []providers.CredentialSchema {
	schemas := make([]providers.CredentialSchema, 0, len(f.types))
	for _, providerType := range f.types {
		schemas = append(schemas, providers.CredentialSchema{
			Type: providerType,
			Fields: []providers.CredentialField{
				{Name: providers.CredentialFieldAPIKeys, Required: true},
				{Name: providers.CredentialFieldBaseURL, Advanced: true},
				{Name: providers.CredentialFieldModels, Advanced: true},
			},
		})
	}
	return schemas
}

func newProviderCredentialsHandler(fake *providerCredentialsAdminFake) *Handler {
	return NewHandler(nil, nil, WithProviderCredentials(fake))
}

func newProviderCredentialsHandlerWithConfigured(fake *providerCredentialsAdminFake, configured []providers.SanitizedProviderConfig) *Handler {
	return NewHandler(nil, nil, WithProviderCredentials(fake), WithConfiguredProviders(configured))
}

func TestListProviderCredentials_RedactsSecretsAndFlagsManaged(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.rows["multi-key"] = providers.ManagedProviderCredential{
		Name:    "multi-key",
		Type:    "openai",
		APIKeys: []string{"sk-top-secret"},
		Enabled: true,
	}
	fake.rows["local-vertex"] = providers.ManagedProviderCredential{
		Name:               "local-vertex",
		Type:               "vertex",
		ServiceAccountJSON: `{"private_key":"hidden"}`,
		Enabled:            true,
	}
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Get(t, "/admin/provider-credentials")
	err := h.ListProviderCredentials(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	for _, secret := range []string{"sk-top-secret", "hidden"} {
		assert.NotContains(t, rec.Body.String(), secret)
	}

	body := echotest.Decode[[]providerCredentialViewResponse](t, rec)

	byName := map[string]providerCredentialViewResponse{}
	for _, v := range body {
		byName[v.Name] = v
	}

	multiKey := byName["multi-key"]
	assert.False(t, multiKey.Managed)
	assert.Equal(t, []string{"***********#1"}, multiKey.APIKeys)

	vertex := byName["local-vertex"]
	assert.False(t, vertex.Managed)
	assert.Equal(t, "***********", vertex.ServiceAccountJSON)
}

func TestListProviderCredentials_IncludesDeclaredProvidersReadOnly(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.addManaged("openai")
	fake.rows["my-vllm"] = providers.ManagedProviderCredential{
		Name:    "my-vllm",
		Type:    "vllm",
		Enabled: true,
	}
	h := newProviderCredentialsHandlerWithConfigured(fake, []providers.SanitizedProviderConfig{
		{Name: "openai", Type: "openai", BaseURL: "https://api.openai.com/v1"},
	})

	c, rec := echotest.Get(t, "/admin/provider-credentials")
	err := h.ListProviderCredentials(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	body := echotest.Decode[[]providerCredentialViewResponse](t, rec)
	require.Len(t, body, 2)

	byName := map[string]providerCredentialViewResponse{}
	for _, v := range body {
		byName[v.Name] = v
	}

	declared, ok := byName["openai"]
	require.True(t, ok)
	assert.True(t, declared.Managed)
	assert.Equal(t, "https://api.openai.com/v1", declared.BaseURL)
	assert.Nil(t, declared.CreatedAt)
	assert.Nil(t, declared.UpdatedAt)

	stored, ok := byName["my-vllm"]
	require.True(t, ok)
	assert.False(t, stored.Managed)
}

func TestListProviderCredentials_ShadowedStoreRowIsHiddenNotDuplicated(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.addManaged("openai")
	// A stale store row for a name that config/env has since claimed: the
	// service already treats this as inactive (CredentialsService.Reload
	// skips it), so the list must show only the declared row, not both.
	fake.rows["openai"] = providers.ManagedProviderCredential{Name: "openai", Type: "openai", APIKeys: []string{"sk-stale"}, Enabled: true}
	h := newProviderCredentialsHandlerWithConfigured(fake, []providers.SanitizedProviderConfig{
		{Name: "openai", Type: "openai"},
	})

	c, rec := echotest.Get(t, "/admin/provider-credentials")
	err := h.ListProviderCredentials(c)
	require.NoError(t, err)

	body := echotest.Decode[[]providerCredentialViewResponse](t, rec)
	require.Len(t, body, 1)
	assert.True(t, body[0].Managed)
	assert.NotContains(t, rec.Body.String(), "sk-stale")
}

func TestListProviderCredentials_StoreErrorIs502(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.listErr = errors.New("store unavailable")
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Get(t, "/admin/provider-credentials")
	require.NoError(t, h.ListProviderCredentials(c))
	assert.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
}

func TestUpsertProviderCredential_CreatesAndRegistersImmediately(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"my-openai","type":"openai","api_keys":["sk-real"]}`)
	err := h.UpsertProviderCredential(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	stored, ok := fake.rows["my-openai"]
	require.True(t, ok)
	assert.Equal(t, []string{"sk-real"}, stored.APIKeys)
	assert.True(t, stored.Enabled)
	assert.NotContains(t, rec.Body.String(), "sk-real")
}

func TestUpsertProviderCredential_CanDisableSessionStickyKeys(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"my-openai","type":"openai","api_keys":["sk-real"],"session_sticky_keys":false}`)
	err := h.UpsertProviderCredential(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	stored := fake.rows["my-openai"]
	require.NotNil(t, stored.SessionStickyKeys)
	assert.False(t, *stored.SessionStickyKeys)
	response := echotest.Decode[providerCredentialViewResponse](t, rec)
	assert.False(t, response.SessionStickyKeys)
}

func TestUpsertProviderCredential_GetErrorDuringBuildIs502(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.getErr = errors.New("store unavailable")
	fake.getErrAt = 1
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"my-openai","type":"openai","api_keys":["sk-real"]}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	assert.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	assert.NotContains(t, fake.rows, "my-openai")
}

func TestUpsertProviderCredential_GetErrorAfterSaveReturns204(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.getErr = errors.New("store unavailable")
	fake.getErrAt = 2
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"my-openai","type":"openai","api_keys":["sk-real"]}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	assert.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	assert.Contains(t, fake.rows, "my-openai")
}

func TestUpsertProviderCredential_ExplicitEnabled(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"off","type":"openai","api_keys":["sk-real"],"enabled":false}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.False(t, fake.rows["off"].Enabled)
	assert.False(t, echotest.Decode[providerCredentialViewResponse](t, rec).Enabled)
}

func TestUpsertProviderCredential_RedactedServiceAccountFields(t *testing.T) {
	tests := []struct {
		name      string
		field     string
		store     string
		wantCode  int
		wantError bool
	}{
		{name: "service account JSON without stored value", field: "service_account_json", wantCode: http.StatusBadRequest, wantError: true},
		{name: "service account JSON preserves stored value", field: "service_account_json", store: `{"type":"service_account"}`, wantCode: http.StatusOK},
		{name: "service account JSON base64 without stored value", field: "service_account_json_base64", wantCode: http.StatusBadRequest, wantError: true},
		{name: "service account JSON base64 preserves stored value", field: "service_account_json_base64", store: "e30=", wantCode: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newProviderCredentialsAdminFake()
			if tt.store != "" {
				row := providers.ManagedProviderCredential{Name: "sa", Type: "openai", APIKeys: []string{"sk-secret"}, Enabled: true}
				if tt.field == "service_account_json" {
					row.ServiceAccountJSON = tt.store
				} else {
					row.ServiceAccountJSONBase64 = tt.store
				}
				fake.rows["sa"] = row
			}
			h := newProviderCredentialsHandler(fake)
			body := `{"name":"sa","type":"openai","api_keys":["sk-real"],"` + tt.field + `":"***********"}`
			if tt.store != "" {
				body = `{"name":"sa","type":"openai","api_keys":["***"],"` + tt.field + `":"***********"}`
			}

			c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", body)
			require.NoError(t, h.UpsertProviderCredential(c))
			require.Equal(t, tt.wantCode, rec.Code, rec.Body.String())
			if tt.wantError {
				assert.Equal(t, tt.field, errorParam(t, rec))
				assert.NotContains(t, fake.rows, "sa")
				return
			}
			if tt.field == "service_account_json" {
				assert.Equal(t, tt.store, fake.rows["sa"].ServiceAccountJSON)
			} else {
				assert.Equal(t, tt.store, fake.rows["sa"].ServiceAccountJSONBase64)
			}
		})
	}
}

func TestUpsertProviderCredential_CanMarkNonBillable(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"byok-openai","type":"openai","api_keys":["sk-real"],"billable":false}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	stored := fake.rows["byok-openai"]
	require.NotNil(t, stored.Billable)
	assert.False(t, *stored.Billable)
	assert.False(t, echotest.Decode[providerCredentialViewResponse](t, rec).Billable)

	// An edit that leaves billable out keeps the stored value.
	c, rec = echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"byok-openai","type":"openai","api_keys":["***"]}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored = fake.rows["byok-openai"]
	require.NotNil(t, stored.Billable)
	assert.False(t, *stored.Billable)
	assert.False(t, echotest.Decode[providerCredentialViewResponse](t, rec).Billable)

	// A new provider is billable unless said otherwise.
	c, rec = echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"my-openai","type":"openai","api_keys":["sk-real"]}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, echotest.Decode[providerCredentialViewResponse](t, rec).Billable)
}

func TestUpsertProviderCredential_CircuitBreakerOverride(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"flaky","type":"openai","api_keys":["sk-real"],"circuit_breaker_enabled":false}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored := fake.rows["flaky"]
	require.NotNil(t, stored.CircuitBreakerEnabled)
	assert.False(t, *stored.CircuitBreakerEnabled)
	response := echotest.Decode[providerCredentialViewResponse](t, rec)
	require.NotNil(t, response.CircuitBreakerEnabled)
	assert.False(t, *response.CircuitBreakerEnabled)

	// An edit that leaves the field out keeps the stored override.
	c, rec = echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"flaky","type":"openai","api_keys":["***"]}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	stored = fake.rows["flaky"]
	require.NotNil(t, stored.CircuitBreakerEnabled)
	assert.False(t, *stored.CircuitBreakerEnabled)
	response = echotest.Decode[providerCredentialViewResponse](t, rec)
	require.NotNil(t, response.CircuitBreakerEnabled)
	assert.False(t, *response.CircuitBreakerEnabled)

	// An explicit null clears the override so the global setting applies.
	c, rec = echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"flaky","type":"openai","api_keys":["***"],"circuit_breaker_enabled":null}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Nil(t, fake.rows["flaky"].CircuitBreakerEnabled)
	assert.Nil(t, echotest.Decode[providerCredentialViewResponse](t, rec).CircuitBreakerEnabled)

	// A new provider inherits the global setting unless it sets an override.
	c, rec = echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"new-openai","type":"openai","api_keys":["sk-real"],"circuit_breaker_enabled":true}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, fake.rows["new-openai"].CircuitBreakerEnabled)
	assert.True(t, *fake.rows["new-openai"].CircuitBreakerEnabled)
	response = echotest.Decode[providerCredentialViewResponse](t, rec)
	require.NotNil(t, response.CircuitBreakerEnabled)
	assert.True(t, *response.CircuitBreakerEnabled)

	c, rec = echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"inherits","type":"openai","api_keys":["sk-real"]}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Nil(t, fake.rows["inherits"].CircuitBreakerEnabled)
	assert.Nil(t, echotest.Decode[providerCredentialViewResponse](t, rec).CircuitBreakerEnabled)

	// Non-boolean values are rejected by request binding.
	c, rec = echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"flaky","type":"openai","api_keys":["***"],"circuit_breaker_enabled":"yes"}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

func TestListProviderCredentials_DeclaredCarriesCircuitBreaker(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.addManaged("openai")
	h := newProviderCredentialsHandlerWithConfigured(fake, []providers.SanitizedProviderConfig{
		{
			Name:                  "openai",
			Type:                  "openai",
			CircuitBreakerEnabled: new(false),
			Resilience: providers.SanitizedResilienceConfig{
				CircuitBreaker: providers.SanitizedCircuitBreakerConfig{Enabled: false},
			},
		},
	})

	c, rec := echotest.Get(t, "/admin/provider-credentials")
	require.NoError(t, h.ListProviderCredentials(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	body := echotest.Decode[[]providerCredentialViewResponse](t, rec)
	require.Len(t, body, 1)
	require.NotNil(t, body[0].CircuitBreakerEnabled)
	assert.False(t, *body[0].CircuitBreakerEnabled)

	configs := providers.SanitizeProviderConfigs(map[string]providers.ProviderConfig{
		"inherited": {Type: "openai"},
	})
	assert.Nil(t, configs[0].CircuitBreakerEnabled)
}

func TestUpsertProviderCredential_ModelsMode(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"router","type":"openai","api_keys":["sk-real"],"models":["qwen/qwen3-vl-8b-instruct"],"models_mode":" Allowlist "}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Equal(t, "allowlist", fake.rows["router"].ModelsMode)
	assert.Equal(t, "allowlist", echotest.Decode[providerCredentialViewResponse](t, rec).ModelsMode)

	// Omitting the mode clears the override, so the global mode applies.
	c, rec = echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"router","type":"openai","api_keys":["***"]}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Empty(t, fake.rows["router"].ModelsMode)
}

func TestUpsertProviderCredential_ModelFilter(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	h := newProviderCredentialsHandler(fake)
	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"router","type":"openai","api_keys":["sk-real"],"model_filter":{"include":["*:free"],"exclude":["*-preview:free"],"max_price_per_mtok":0}}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	stored := fake.rows["router"]
	assert.Equal(t, []string{"*:free"}, stored.ModelFilter.Include)
	assert.Equal(t, []string{"*-preview:free"}, stored.ModelFilter.Exclude)
	require.NotNil(t, stored.ModelFilter.MaxPricePerMtok)
	assert.Zero(t, *stored.ModelFilter.MaxPricePerMtok)
	assert.Equal(t, stored.ModelFilter, echotest.Decode[providerCredentialViewResponse](t, rec).ModelFilter)
}

func TestUpsertProviderCredential_ModelFilterOmittedKeepsStoredFilter(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	savedPrice := 1.5
	fake.rows["router"] = providers.ManagedProviderCredential{
		Name:        "router",
		Type:        "openai",
		APIKeys:     []string{"sk-real"},
		ModelFilter: config.ModelFilter{Include: []string{"*:free"}, Exclude: []string{"*-preview:free"}, MaxPricePerMtok: &savedPrice},
		Enabled:     true,
	}
	h := newProviderCredentialsHandler(fake)

	// An unrelated edit that omits model_filter (the schema-less dashboard
	// fallback does exactly this) must not clear the stored filter.
	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"router","type":"openai","api_keys":["***"]}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	stored := fake.rows["router"]
	assert.Equal(t, []string{"*:free"}, stored.ModelFilter.Include)
	assert.Equal(t, []string{"*-preview:free"}, stored.ModelFilter.Exclude)
	require.NotNil(t, stored.ModelFilter.MaxPricePerMtok)
	assert.Equal(t, 1.5, *stored.ModelFilter.MaxPricePerMtok)

	// An explicit empty filter is a deliberate clear and replaces it.
	c, rec = echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"router","type":"openai","api_keys":["***"],"model_filter":{}}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, fake.rows["router"].ModelFilter.Empty())
}

func TestUpsertProviderCredential_RedactedKeyPreservesStoredValuePositionally(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.rows["multi"] = providers.ManagedProviderCredential{
		Name:    "multi",
		Type:    "openai",
		APIKeys: []string{"sk-one", "sk-two"},
		Enabled: true,
	}
	h := newProviderCredentialsHandler(fake)

	// Position 0 kept via "***", position 1 replaced with a new real value.
	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"multi","type":"openai","api_keys":["***","sk-new"]}`)
	err := h.UpsertProviderCredential(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Equal(t, []string{"sk-one", "sk-new"}, fake.rows["multi"].APIKeys)
}

// The view's masks name their stored key, so removing or reordering masked
// rows keeps exactly the keys the client left in place.
func TestUpsertProviderCredential_HintedMasksRoundTrip(t *testing.T) {
	keys := []string{"sk-proj-aaaaaaaaaaaaaaaaAAA", "sk-proj-bbbbbbbbbbbbbbbba#2", "sk-proj-ccccccccccccccccCCC"}
	fake := newProviderCredentialsAdminFake()
	fake.rows["multi"] = providers.ManagedProviderCredential{Name: "multi", Type: "openai", APIKeys: keys, Enabled: true}
	h := newProviderCredentialsHandler(fake)

	// Drop the first key and swap the rest, echoing the view's masks; the
	// second key's visible "#2" must not be read as its slot.
	masks := redactAPIKeys(keys)
	body, err := json.Marshal(map[string]any{"name": "multi", "type": "openai", "api_keys": []string{masks[2], masks[1]}})
	require.NoError(t, err)
	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", string(body))
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Equal(t, []string{keys[2], keys[1]}, fake.rows["multi"].APIKeys)
}

// A hinted mask whose characters no longer match the key at its slot was read
// before the stored list changed; saving it would keep the wrong key.
func TestUpsertProviderCredential_StaleHintedMaskIsRejected(t *testing.T) {
	keyA := "sk-proj-aaaaaaaaaaaaaaaaAAA"
	keyB := "sk-proj-bbbbbbbbbbbbbbbbBBB"
	fake := newProviderCredentialsAdminFake()
	fake.rows["multi"] = providers.ManagedProviderCredential{
		Name:    "multi",
		Type:    "openai",
		APIKeys: []string{keyB, keyA},
		Enabled: true,
	}
	h := newProviderCredentialsHandler(fake)

	staleMaskForA := redactAPIKeys([]string{keyA})[0]
	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"multi","type":"openai","api_keys":["`+staleMaskForA+`"]}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Equal(t, providers.CredentialFieldAPIKeys, errorParam(t, rec))
	assert.Equal(t, []string{keyB, keyA}, fake.rows["multi"].APIKeys)
}

func TestRedactAPIKeys_ShowsHintOnlyForLongKeys(t *testing.T) {
	got := redactAPIKeys([]string{"sk-proj-abcdefghijklmnop7Qa", "sk-short", "${env:OPENAI_KEY}"})
	assert.Equal(t, []string{"sk-pr***********7Qa#1", "***********#2", "${env:OPENAI_KEY}"}, got)
}

func TestUpsertProviderCredential_SlotMasksPreserveTheNamedStoredKey(t *testing.T) {
	tests := []struct {
		name    string
		apiKeys string
		want    []string
	}{
		{name: "middle key removed", apiKeys: `["***********#1","***********#3"]`, want: []string{"sk-a", "sk-c"}},
		{name: "first key removed", apiKeys: `["***********#2","***********#3"]`, want: []string{"sk-b", "sk-c"}},
		{name: "reordered with a new key", apiKeys: `["sk-new","***********#3","***********#1"]`, want: []string{"sk-new", "sk-c", "sk-a"}},
		{name: "real key containing asterisks", apiKeys: `["sk-***-literal#2"]`, want: []string{"sk-***-literal#2"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newProviderCredentialsAdminFake()
			fake.rows["multi"] = providers.ManagedProviderCredential{
				Name:    "multi",
				Type:    "openai",
				APIKeys: []string{"sk-a", "sk-b", "sk-c"},
				Enabled: true,
			}
			h := newProviderCredentialsHandler(fake)

			c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"multi","type":"openai","api_keys":`+tt.apiKeys+`}`)
			require.NoError(t, h.UpsertProviderCredential(c))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			assert.Equal(t, tt.want, fake.rows["multi"].APIKeys)
		})
	}
}

func TestUpsertProviderCredential_SlotMaskWithoutStoredKeyIsRejected(t *testing.T) {
	for _, mask := range []string{"***********#3", "***********#0", "***********#x", "***********#", "sk-pr***********7Qa", "sk-pr***********7Qa2", "sk-pr***********a#3", "x-***********#2"} {
		t.Run(mask, func(t *testing.T) {
			fake := newProviderCredentialsAdminFake()
			fake.rows["multi"] = providers.ManagedProviderCredential{
				Name:    "multi",
				Type:    "openai",
				APIKeys: []string{"sk-a", "sk-b"},
				Enabled: true,
			}
			h := newProviderCredentialsHandler(fake)

			c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"multi","type":"openai","api_keys":["`+mask+`"]}`)
			require.NoError(t, h.UpsertProviderCredential(c))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, providers.CredentialFieldAPIKeys, errorParam(t, rec))
			assert.Equal(t, []string{"sk-a", "sk-b"}, fake.rows["multi"].APIKeys)
		})
	}
}

func TestUpsertProviderCredential_LongerRedactedKeyPreservesStoredValue(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.rows["single"] = providers.ManagedProviderCredential{
		Name:    "single",
		Type:    "openai",
		APIKeys: []string{"sk-secret"},
		Enabled: true,
	}
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"single","type":"openai","api_keys":["***********"]}`)
	err := h.UpsertProviderCredential(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Equal(t, []string{"sk-secret"}, fake.rows["single"].APIKeys)
}

func TestUpsertProviderCredential_RedactedKeyBeyondStoredLengthIsRejected(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.rows["single"] = providers.ManagedProviderCredential{
		Name:    "single",
		Type:    "openai",
		APIKeys: []string{"sk-one"},
		Enabled: true,
	}
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"single","type":"openai","api_keys":["sk-one","***"]}`)
	err := h.UpsertProviderCredential(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

func TestUpsertProviderCredential_RejectsManagedName(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.addManaged("openai")
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"openai","type":"openai","api_keys":["sk-real"]}`)
	err := h.UpsertProviderCredential(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.NotContains(t, fake.rows, "openai")
}

// errorParam reads the `param` a rejection blames, which is what lets the
// dashboard attach the message to one input instead of the whole form.
func errorParam(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Param   *string `json:"param"`
			Message string  `json:"message"`
		} `json:"error"`
	}
	err := json.Unmarshal(rec.Body.Bytes(), &body)
	require.NoError(t, err)
	require.NotNil(t, body.Error.Param, "error has no param (body=%s)", rec.Body.String())
	return *body.Error.Param
}

func TestUpsertProviderCredential_RejectionsNameTheOffendingField(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		param string
	}{
		{name: "missing name", body: `{"type":"openai","api_keys":["sk-real"]}`, param: "name"},
		{name: "name containing slash", body: `{"name":"my/provider","type":"openai","api_keys":["sk-real"]}`, param: "name"},
		{name: "missing type", body: `{"name":"x","api_keys":["sk-real"]}`, param: "type"},
		{name: "unknown type", body: `{"name":"x","type":"not-a-real-type","api_keys":["sk-real"]}`, param: "type"},
		{name: "redacted key with nothing to preserve", body: `{"name":"x","type":"openai","api_keys":["***********"]}`, param: "api_keys"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newProviderCredentialsAdminFake()
			h := newProviderCredentialsHandler(fake)
			c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", tt.body)
			err := h.UpsertProviderCredential(c)
			require.NoError(t, err)
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, tt.param, errorParam(t, rec))
			assert.Empty(t, fake.rows)
		})
	}
}

// A credential the service rejects as unusable is a 400 the operator can act
// on, not a 502: it names the field to fix.
func TestUpsertProviderCredential_ServiceFieldErrorIsABadRequest(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.upsertErr = &providers.CredentialFieldError{
		Field:   providers.CredentialFieldAPIKeys,
		Message: `at least one API key is required for provider type "openai"`,
	}
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"x","type":"openai"}`)
	err := h.UpsertProviderCredential(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Equal(t, providers.CredentialFieldAPIKeys, errorParam(t, rec))
}

func TestUpsertProviderCredential_FieldErrorWithoutFieldIsBadRequest(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.upsertErr = &providers.CredentialFieldError{Message: "provider could not be applied"}
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"x","type":"openai","api_keys":["sk"]}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var body struct {
		Error struct {
			Param *string `json:"param"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Nil(t, body.Error.Param)
}

func TestUpsertProviderCredential_SecretReferenceRestrictionIs403(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.upsertErr = &config.SecretError{
		Field:  "providers.x.api_key",
		Scheme: "env",
		Err:    config.ErrSecretReferenceRestricted,
	}
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"x","type":"openai","api_keys":["${env:KEY}"]}`)
	require.NoError(t, h.UpsertProviderCredential(c))
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), codeSecretReferenceRequiresMasterKey)
}

func TestStoredAPIKeySlotEdgeCases(t *testing.T) {
	assert.Equal(t, -1, storedAPIKeySlot([]string{"sk-a"}, 1, []string{"sk-a"}))
	assert.Equal(t, -1, storedAPIKeySlot([]string{"***********#5"}, 0, []string{"sk-a"}))
}

func TestNonZeroTime(t *testing.T) {
	ts := time.Date(2026, time.December, 16, 3, 0, 0, 0, time.UTC)
	require.NotNil(t, nonZeroTime(ts))
	assert.Equal(t, ts, *nonZeroTime(ts))
	assert.Nil(t, nonZeroTime(time.Time{}))
}

func TestProviderCredentialWriteErrorNil(t *testing.T) {
	assert.NoError(t, providerCredentialWriteError(nil))
}

func TestProviderCredentialTypes_ServesEachTypesCredentialForm(t *testing.T) {
	h := newProviderCredentialsHandler(newProviderCredentialsAdminFake())

	c, rec := echotest.Get(t, "/admin/provider-credentials/types")
	err := h.ProviderCredentialTypes(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	body := echotest.Decode[[]providerCredentialTypeResponse](t, rec)
	require.Len(t, body, 3)
	assert.Equal(t, "openai", body[0].Type)
	require.NotEmpty(t, body[0].Fields)
	assert.Equal(t, providers.CredentialFieldAPIKeys, body[0].Fields[0].Name)
	assert.True(t, body[0].Fields[0].Required)
}

func TestDeleteProviderCredential(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.rows["gone"] = providers.ManagedProviderCredential{Name: "gone", Type: "openai", APIKeys: []string{"sk"}, Enabled: true}
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodDelete, "/admin/provider-credentials/gone", nil, echotest.WithPathValue("name", "gone"))
	err := h.DeleteProviderCredential(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.NotContains(t, fake.rows, "gone")
}

// The dashboard sends the name through encodeURIComponent, which escapes
// characters Go leaves alone in a path; the router then hands the handler the
// still-escaped parameter.
func TestDeleteProviderCredential_EscapedName(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{name: "open:ai", path: "open%3Aai"},
		{name: "a/b", path: "a%2Fb"},
		{name: "a b", path: "a%20b"},
		{name: "a%20b", path: "a%2520b"},
		{name: "plain", path: "plain"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newProviderCredentialsAdminFake()
			fake.rows[tt.name] = providers.ManagedProviderCredential{Name: tt.name, Type: "openai", APIKeys: []string{"sk"}, Enabled: true}
			e := echo.New()
			e.DELETE("/admin/provider-credentials/:name", newProviderCredentialsHandler(fake).DeleteProviderCredential)

			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/admin/provider-credentials/"+tt.path, nil))

			require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
			assert.NotContains(t, fake.rows, tt.name)
		})
	}
}

func TestDeleteProviderCredential_RejectsManagedName(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.addManaged("openai")
	fake.rows["openai"] = providers.ManagedProviderCredential{Name: "openai", Type: "openai", Enabled: true}
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodDelete, "/admin/provider-credentials/openai", nil, echotest.WithPathValue("name", "openai"))
	err := h.DeleteProviderCredential(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, fake.rows, "openai")
}

func TestDeleteProviderCredential_NotFound(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodDelete, "/admin/provider-credentials/missing", nil, echotest.WithPathValue("name", "missing"))
	err := h.DeleteProviderCredential(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
}

func TestProviderCredentialsEndpointsReturn503WhenUnavailable(t *testing.T) {
	h := NewHandler(nil, nil)

	assertUnavailable := func(name string, err error, rec *httptest.ResponseRecorder) {
		t.Helper()
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, name)
	}

	listCtx, listRec := echotest.Get(t, "/admin/provider-credentials")
	assertUnavailable("ListProviderCredentials", h.ListProviderCredentials(listCtx), listRec)

	typesCtx, typesRec := echotest.Get(t, "/admin/provider-credentials/types")
	assertUnavailable("ProviderCredentialTypes", h.ProviderCredentialTypes(typesCtx), typesRec)

	putCtx, putRec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"x","type":"openai","api_keys":["sk"]}`)
	assertUnavailable("UpsertProviderCredential", h.UpsertProviderCredential(putCtx), putRec)

	deleteCtx, deleteRec := echotest.Request(t, http.MethodDelete, "/admin/provider-credentials/x", nil, echotest.WithPathValue("name", "x"))
	assertUnavailable("DeleteProviderCredential", h.DeleteProviderCredential(deleteCtx), deleteRec)
}

func TestUpsertProviderCredential_BubblesProviderErrorOnStoreFailure(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.upsertErr = errors.New("disk full")
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", `{"name":"x","type":"openai","api_keys":["sk"]}`)
	err := h.UpsertProviderCredential(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
}

// TestProviderStatus_ReportsCredentialServiceConfigForRuntimeProviders covers
// dashboard-registered providers: they are absent from the static configured
// snapshot, so their effective (resilience-merged) config must come from the
// credentials service instead of being reported as all zeros. A declared
// provider present in both sources keeps the declarative config.
func TestProviderStatus_ReportsCredentialServiceConfigForRuntimeProviders(t *testing.T) {
	registry := providers.NewModelRegistry()
	for _, name := range []string{"dash-openai", "openai_declared"} {
		registry.RegisterProviderWithNameAndType(&handlerMockProvider{
			models: &core.ModelsResponse{Object: "list", Data: []core.Model{{ID: "gpt-4o", Object: "model"}}},
		}, name, "openai")
	}
	err := registry.Initialize(context.Background())
	require.NoError(t, err)

	// A dashboard-registered provider installed after startup has no model
	// inventory until its first refresh; it must still report its effective
	// configuration and classify as configured rather than unknown.
	registry.RegisterProviderWithNameAndType(&handlerMockProvider{
		models: &core.ModelsResponse{Object: "list", Data: []core.Model{}},
	}, "dash-empty", "openai")

	resilience := func(maxRetries int) providers.SanitizedResilienceConfig {
		return providers.SanitizedResilienceConfig{
			Retry:          providers.SanitizedRetryConfig{MaxRetries: maxRetries, InitialBackoff: "1s", MaxBackoff: "30s", BackoffFactor: 2, JitterFactor: 0.1},
			CircuitBreaker: providers.SanitizedCircuitBreakerConfig{Enabled: true, FailureThreshold: 5, SuccessThreshold: 2, Timeout: "30s"},
		}
	}
	fake := newProviderCredentialsAdminFake()
	fake.configured = []providers.SanitizedProviderConfig{
		{Name: "dash-openai", Type: "openai", BaseURL: "https://dash.example.com/v1", Resilience: resilience(3)},
		{Name: "openai_declared", Type: "openai", Resilience: resilience(9)},
		{Name: "dash-empty", Type: "openai", BaseURL: "https://empty.example.com/v1", Resilience: resilience(3)},
	}
	declared := providers.SanitizedProviderConfig{Name: "openai_declared", Type: "openai", Resilience: resilience(1)}
	h := NewHandler(nil, registry, WithProviderCredentials(fake), WithConfiguredProviders([]providers.SanitizedProviderConfig{declared}))

	c, rec := echotest.Get(t, "/admin/providers/status")
	err = h.ProviderStatus(c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, rec.Code)

	body := echotest.Decode[providerStatusResponse](t, rec)

	byName := make(map[string]providerStatusItemResponse, len(body.Providers))
	for _, provider := range body.Providers {
		byName[provider.Name] = provider
	}

	tests := []struct {
		name      string
		want      providers.SanitizedProviderConfig
		wantLabel string
	}{
		{name: "dash-openai", want: fake.configured[0], wantLabel: "Healthy"},
		{name: "openai_declared", want: declared, wantLabel: "Healthy"},
		{name: "dash-empty", want: fake.configured[2], wantLabel: "Configured"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item, ok := byName[tt.name]
			require.True(t, ok, "missing %s in %#v", tt.name, body.Providers)
			assert.Equal(t, tt.want.BaseURL, item.Config.BaseURL)
			assert.Equal(t, tt.want.Resilience, item.Config.Resilience)
			assert.Equal(t, tt.wantLabel, item.StatusLabel)
		})
	}
}

func TestListProviderCredentials_MasksProxyPassword(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.rows["proxied"] = providers.ManagedProviderCredential{
		Name:     "proxied",
		Type:     "openai",
		APIKeys:  []string{"sk-one"},
		ProxyURL: "socks5://egress:proxy-s3cret@10.0.0.1:1080",
		Enabled:  true,
	}
	h := newProviderCredentialsHandlerWithConfigured(fake, []providers.SanitizedProviderConfig{
		{Name: "declared", Type: "openai", ProxyURL: config.ProviderProxy{URL: "http://user:xxxxx@proxy:3128"}},
	})

	c, rec := echotest.Get(t, "/admin/provider-credentials")
	require.NoError(t, h.ListProviderCredentials(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "proxy-s3cret")

	byName := map[string]providerCredentialViewResponse{}
	for _, v := range echotest.Decode[[]providerCredentialViewResponse](t, rec) {
		byName[v.Name] = v
	}
	assert.Equal(t, "socks5://egress:xxxxx@10.0.0.1:1080", byName["proxied"].ProxyURL.URL)
	assert.Equal(t, "http://user:xxxxx@proxy:3128", byName["declared"].ProxyURL.URL)
}

func TestUpsertProviderCredential_ProxyURL(t *testing.T) {
	const stored = "socks5://egress:proxy-s3cret@10.0.0.1:1080"
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "masked echo keeps the stored proxy", body: `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"socks5://egress:xxxxx@10.0.0.1:1080"}`, want: stored},
		{name: "new value replaces it", body: `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"http://other:3128"}`, want: "http://other:3128"},
		{name: "empty clears it", body: `{"name":"proxied","type":"openai","api_keys":["***"]}`, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newProviderCredentialsAdminFake()
			fake.rows["proxied"] = providers.ManagedProviderCredential{Name: "proxied", Type: "openai", APIKeys: []string{"sk-one"}, ProxyURL: stored, Enabled: true}
			h := newProviderCredentialsHandler(fake)

			c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", tt.body)
			require.NoError(t, h.UpsertProviderCredential(c))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), "proxy-s3cret")
			assert.Equal(t, tt.want, fake.rows["proxied"].ProxyURL)
		})
	}
}

func TestUpsertProviderCredential_ProxyURLKeepsPasswordAcrossEdits(t *testing.T) {
	const stored = "https://egress:pw-9f3a1c@10.0.0.1:1080"
	tests := []struct {
		name string
		// stored overrides the stored proxy URL of the case.
		stored string
		body   string
		want   string
		// kept reports whether the saved URL holds a password the caller did
		// not supply, which only the master key may send somewhere else.
		kept bool
	}{
		{
			name: "scheme change keeps the stored password",
			body: `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"http://egress:xxxxx@10.0.0.1:1080"}`,
			want: "http://egress:pw-9f3a1c@10.0.0.1:1080",
			kept: true,
		},
		{
			name: "host and port change keep the stored password",
			body: `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"https://egress:xxxxx@10.0.0.2:3128"}`,
			want: "https://egress:pw-9f3a1c@10.0.0.2:3128",
			kept: true,
		},
		{
			name: "username change keeps the stored password",
			body: `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"https://other:xxxxx@10.0.0.1:1080"}`,
			want: "https://other:pw-9f3a1c@10.0.0.1:1080",
			kept: true,
		},
		{
			name: "removed username stays removed",
			body: `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"https://:xxxxx@10.0.0.1:1080"}`,
			want: "https://:pw-9f3a1c@10.0.0.1:1080",
			kept: true,
		},
		{
			name: "legacy asterisk mask keeps the stored password",
			body: `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"http://egress:***@10.0.0.1:1080"}`,
			want: "http://egress:pw-9f3a1c@10.0.0.1:1080",
			kept: true,
		},
		{
			name:   "stored password is escaped again",
			stored: "https://egress:p%40ss%3Aw0rd@10.0.0.1:1080",
			body:   `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"http://egress:xxxxx@10.0.0.1:1080"}`,
			want:   "http://egress:p%40ss%3Aw0rd@10.0.0.1:1080",
			kept:   true,
		},
		{
			name:   "empty stored password stays empty",
			stored: "https://egress:@10.0.0.1:1080",
			body:   `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"http://egress:xxxxx@10.0.0.1:1080"}`,
			want:   "http://egress:@10.0.0.1:1080",
			kept:   true,
		},
		{
			name: "a new password replaces the stored one",
			body: `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"http://egress:new-pw-77aa@10.0.0.1:1080"}`,
			want: "http://egress:new-pw-77aa@10.0.0.1:1080",
		},
		{
			name: "a URL without a password drops the stored one",
			body: `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"http://egress@10.0.0.1:1080"}`,
			want: "http://egress@10.0.0.1:1080",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := stored
			if tt.stored != "" {
				before = tt.stored
			}
			fake := newProviderCredentialsAdminFake()
			fake.rows["proxied"] = providers.ManagedProviderCredential{Name: "proxied", Type: "openai", APIKeys: []string{"sk-one"}, ProxyURL: before, Enabled: true}
			h := newProviderCredentialsHandler(fake)

			c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", tt.body)
			require.NoError(t, h.UpsertProviderCredential(c))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), "pw-9f3a1c")
			saved := fake.rows["proxied"].ProxyURL
			assert.Equal(t, tt.want, saved)

			// The edit repoints the proxy, so a kept password must reach the
			// store marked as kept: that is what refuses the repoint to a
			// credential other than the master key.
			err := config.CheckSecretDestinations(config.RestrictSecretReferences(fake.upsertCtx), providers.CredentialSecretEntity, "proxied",
				[]config.SecretDestination{{Field: providers.CredentialFieldProxyURL, Stored: before, Saved: saved}}, []string{saved})
			if tt.kept {
				assert.ErrorIs(t, err, config.ErrSecretDestinationRestricted)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestUpsertProviderCredential_MaskedProxyPasswordWithoutStoredOneIs400(t *testing.T) {
	tests := []struct {
		name     string
		stored   string
		proxyURL string
	}{
		{name: "no stored proxy", proxyURL: "http://egress:xxxxx@10.0.0.1:1080"},
		{name: "stored proxy without a password", stored: "http://egress@10.0.0.1:3128", proxyURL: "http://egress:xxxxx@10.0.0.1:1080"},
		{name: "stored password is a reference", stored: "http://egress:${env:PROXY_PASS}@10.0.0.1:3128", proxyURL: "http://egress:xxxxx@10.0.0.1:1080"},
		{name: "legacy asterisk mask", proxyURL: "http://egress:***@10.0.0.1:1080"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newProviderCredentialsAdminFake()
			fake.rows["proxied"] = providers.ManagedProviderCredential{Name: "proxied", Type: "openai", APIKeys: []string{"sk-one"}, ProxyURL: tt.stored, Enabled: true}
			h := newProviderCredentialsHandler(fake)

			body := `{"name":"proxied","type":"openai","api_keys":["***"],"proxy_url":"` + tt.proxyURL + `"}`
			c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", body)
			require.NoError(t, h.UpsertProviderCredential(c))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, providers.CredentialFieldProxyURL, errorParam(t, rec))
			assert.Equal(t, tt.stored, fake.rows["proxied"].ProxyURL)
		})
	}
}

func TestListProviderCredentials_MasksAPIKeyProxyPasswords(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.rows["accounts"] = providers.ManagedProviderCredential{
		Name:            "accounts",
		Type:            "openai",
		APIKeys:         []string{"sk-one", "sk-two"},
		APIKeyProxyURLs: []string{"", "socks5://egress:proxy-s3cret@10.0.0.2:1080"},
		Enabled:         true,
	}
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Get(t, "/admin/provider-credentials")
	require.NoError(t, h.ListProviderCredentials(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "proxy-s3cret")

	views := echotest.Decode[[]providerCredentialViewResponse](t, rec)
	require.Len(t, views, 1)
	assert.Equal(t, []string{"", "socks5://egress:xxxxx@10.0.0.2:1080"}, views[0].ProxyURL.KeyURLs)
}

// A key stored twice uses the proxy either entry names, so that is the proxy
// a masked password is restored from when the key is sent in full.
func TestUpsertProviderCredential_APIKeyProxyOfAKeyStoredTwice(t *testing.T) {
	const proxy = "socks5://egress:pw-aaaa1111@10.0.0.1:1080"
	fake := newProviderCredentialsAdminFake()
	fake.rows["accounts"] = providers.ManagedProviderCredential{Name: "accounts", Type: "openai", APIKeys: []string{"sk-one", "sk-one"}, APIKeyProxyURLs: []string{"", proxy}, Enabled: true}
	h := newProviderCredentialsHandler(fake)

	body := `{"name":"accounts","type":"openai","api_keys":["sk-one","sk-one"],"proxy_url":["","socks5://egress:xxxxx@10.0.0.1:1080"]}`
	c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", body)
	require.NoError(t, h.UpsertProviderCredential(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"", proxy}, fake.rows["accounts"].APIKeyProxyURLs)
}

func TestUpsertProviderCredential_APIKeyProxyURLs(t *testing.T) {
	const proxyA, proxyB = "socks5://egress:pw-aaaa1111@10.0.0.1:1080", "socks5://egress:pw-bbbb2222@10.0.0.2:1080"
	const maskedA, maskedB = "socks5://egress:xxxxx@10.0.0.1:1080", "socks5://egress:xxxxx@10.0.0.2:1080"
	tests := []struct {
		name      string
		body      string
		want      []string
		wantParam string
	}{
		{
			name: "masked echoes keep the stored proxies",
			body: `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"proxy_url":["` + maskedA + `","` + maskedB + `"]}`,
			want: []string{proxyA, proxyB},
		},
		{
			name: "a proxy follows its key when an earlier key is removed",
			body: `{"name":"accounts","type":"openai","api_keys":["***********#2"],"proxy_url":["` + maskedB + `"]}`,
			want: []string{proxyB},
		},
		{
			name: "an edited host keeps the password of the same key's proxy",
			body: `{"name":"accounts","type":"openai","api_keys":["***********#2","***********#1"],"proxy_url":["socks5://egress:xxxxx@10.9.9.9:1080",""]}`,
			want: []string{"socks5://egress:pw-bbbb2222@10.9.9.9:1080"},
		},
		{
			name: "a key typed in again keeps the proxy of its row",
			body: `{"name":"accounts","type":"openai","api_keys":["sk-one-rotated","***********#2"],"proxy_url":["` + maskedA + `","` + maskedB + `"]}`,
			want: []string{proxyA, proxyB},
		},
		{
			name: "keys sent in full and reordered keep their own proxy passwords",
			body: `{"name":"accounts","type":"openai","api_keys":["sk-two","sk-one"],"proxy_url":["` + maskedB + `","` + maskedA + `"]}`,
			want: []string{proxyB, proxyA},
		},
		{
			name: "a key sent in full with stray whitespace is still its stored key",
			body: `{"name":"accounts","type":"openai","api_keys":[" sk-two "],"proxy_url":["socks5://egress:xxxxx@10.9.9.9:1080"]}`,
			want: []string{"socks5://egress:pw-bbbb2222@10.9.9.9:1080"},
		},
		{
			name: "a rotated key keeps its proxy after the key before it is removed",
			body: `{"name":"accounts","type":"openai","api_keys":["sk-two-rotated"],"proxy_url":["` + maskedB + `"]}`,
			want: []string{proxyB},
		},
		{
			name:      "a rotated key's edited proxy never takes another key's password",
			body:      `{"name":"accounts","type":"openai","api_keys":["sk-two-rotated"],"proxy_url":["socks5://egress:xxxxx@10.9.9.9:1080"]}`,
			wantParam: providers.CredentialFieldProxyURL,
		},
		{
			name: "new values replace the stored ones",
			body: `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"proxy_url":["","http://other:3128"]}`,
			want: []string{"", "http://other:3128"},
		},
		{
			name: "leaving the field out clears every key proxy",
			body: `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"]}`,
		},
		{
			name:      "a masked password with no stored proxy behind it is rejected",
			body:      `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2","sk-three"],"proxy_url":["","","socks5://egress:xxxxx@10.0.0.3:1080"]}`,
			wantParam: providers.CredentialFieldProxyURL,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newProviderCredentialsAdminFake()
			fake.rows["accounts"] = providers.ManagedProviderCredential{Name: "accounts", Type: "openai", APIKeys: []string{"sk-one", "sk-two"}, APIKeyProxyURLs: []string{proxyA, proxyB}, Enabled: true}
			h := newProviderCredentialsHandler(fake)

			c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", tt.body)
			require.NoError(t, h.UpsertProviderCredential(c))
			for _, secret := range []string{"pw-aaaa1111", "pw-bbbb2222"} {
				assert.NotContains(t, rec.Body.String(), secret)
			}
			if tt.wantParam != "" {
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Equal(t, tt.wantParam, errorParam(t, rec))
				assert.Equal(t, []string{proxyA, proxyB}, fake.rows["accounts"].APIKeyProxyURLs)
				return
			}
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, tt.want, fake.rows["accounts"].APIKeyProxyURLs)
		})
	}
}

// proxy_url is one proxy or a list with one per key, and a provider saved in
// one form can be saved in the other: the proxy stored for a key is its own
// or the provider's, so a masked password is kept either way.
func TestUpsertProviderCredential_ProxyURLChangesForm(t *testing.T) {
	const proxy, masked = "socks5://egress:pw-aaaa1111@10.0.0.1:1080", "socks5://egress:xxxxx@10.0.0.1:1080"
	tests := []struct {
		name          string
		stored        providers.ManagedProviderCredential
		body          string
		wantProxy     string
		wantKeyProxy  []string
		wantErrorCode int
	}{
		{
			name:         "one proxy becomes one per key",
			stored:       providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-two"}, ProxyURL: proxy},
			body:         `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"proxy_url":["` + masked + `","` + masked + `"]}`,
			wantKeyProxy: []string{proxy, proxy},
		},
		{
			name:         "a key added to the list keeps the provider's proxy",
			stored:       providers.ManagedProviderCredential{APIKeys: []string{"sk-one"}, ProxyURL: proxy},
			body:         `{"name":"accounts","type":"openai","api_keys":["***********#1","sk-new"],"proxy_url":["` + masked + `","` + masked + `"]}`,
			wantKeyProxy: []string{proxy, proxy},
		},
		{
			name:      "one per key becomes one proxy",
			stored:    providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-two"}, APIKeyProxyURLs: []string{proxy, proxy}},
			body:      `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"proxy_url":"` + masked + `"}`,
			wantProxy: proxy,
		},
		{
			name:          "one proxy cannot take the password of one of several",
			stored:        providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-two"}, APIKeyProxyURLs: []string{proxy, "socks5://egress:pw-bbbb2222@10.0.0.1:1080"}},
			body:          `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"proxy_url":"` + masked + `"}`,
			wantErrorCode: http.StatusBadRequest,
		},
		{
			// A key stored twice has one proxy, the one it names itself, as
			// when the provider is built, so the view shows it for both
			// entries and an unchanged save keeps it.
			name:         "a key stored twice keeps the proxy it names beside the provider's",
			stored:       providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-one"}, ProxyURL: "socks5://egress:pw-bbbb2222@10.0.0.1:1080", APIKeyProxyURLs: []string{"", proxy}},
			body:         `{"name":"accounts","type":"openai","api_keys":["sk-one","sk-one"],"proxy_url":["` + masked + `","` + masked + `"]}`,
			wantKeyProxy: []string{proxy, proxy},
		},
		{
			name:         "a key stored twice keeps the proxy each entry names",
			stored:       providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-one"}, ProxyURL: "socks5://egress:pw-bbbb2222@10.0.0.2:1080", APIKeyProxyURLs: []string{"", proxy}},
			body:         `{"name":"accounts","type":"openai","api_keys":["sk-one","sk-one"],"proxy_url":["` + masked + `","socks5://egress:xxxxx@10.0.0.2:1080"]}`,
			wantKeyProxy: []string{proxy, "socks5://egress:pw-bbbb2222@10.0.0.2:1080"},
		},
		{
			// The entry naming the key's own proxy is the stored one, not
			// the entry the provider's proxy stands in for.
			name:         "a key stored twice keeps its own password in an edited proxy",
			stored:       providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-one"}, ProxyURL: "socks5://egress:pw-bbbb2222@10.0.0.2:1080", APIKeyProxyURLs: []string{"", proxy}},
			body:         `{"name":"accounts","type":"openai","api_keys":["sk-one","sk-one"],"proxy_url":["","socks5://egress:xxxxx@10.0.0.9:1080"]}`,
			wantKeyProxy: []string{"", "socks5://egress:pw-aaaa1111@10.0.0.9:1080"},
		},
		{
			// A masked proxy copied to another key's row is still the proxy
			// it was stored as, with its own password.
			name:         "a proxy copied to another stored key keeps its own password",
			stored:       providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-two"}, APIKeyProxyURLs: []string{proxy, "socks5://other:pw-bbbb2222@10.0.0.2:1080"}},
			body:         `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"proxy_url":["` + masked + `","` + masked + `"]}`,
			wantKeyProxy: []string{proxy, proxy},
		},
		{
			name:         "two stored keys swap their proxies",
			stored:       providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-two"}, APIKeyProxyURLs: []string{proxy, "socks5://other:pw-bbbb2222@10.0.0.2:1080"}},
			body:         `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"proxy_url":["socks5://other:xxxxx@10.0.0.2:1080","` + masked + `"]}`,
			wantKeyProxy: []string{"socks5://other:pw-bbbb2222@10.0.0.2:1080", proxy},
		},
		{
			name:      "a key's own proxy becomes the one proxy beside the provider's",
			stored:    providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-two"}, ProxyURL: "socks5://egress:pw-bbbb2222@10.0.0.2:1080", APIKeyProxyURLs: []string{"", proxy}},
			body:      `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"proxy_url":"` + masked + `"}`,
			wantProxy: proxy,
		},
		{
			name:      "an edited proxy keeps the provider's password",
			stored:    providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-two"}, ProxyURL: "socks5://egress:pw-bbbb2222@10.0.0.2:1080", APIKeyProxyURLs: []string{"", proxy}},
			body:      `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"proxy_url":"socks5://egress:xxxxx@10.0.0.9:1080"}`,
			wantProxy: "socks5://egress:pw-bbbb2222@10.0.0.9:1080",
		},
		{
			// Two stored proxies share one masked form: each key keeps its
			// own, and a key without one has no password to take.
			name:         "a masked form of several proxies keeps the proxy of the same key",
			stored:       providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-two"}, APIKeyProxyURLs: []string{proxy, "socks5://egress:pw-bbbb2222@10.0.0.1:1080"}},
			body:         `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"proxy_url":["` + masked + `","` + masked + `"]}`,
			wantKeyProxy: []string{proxy, "socks5://egress:pw-bbbb2222@10.0.0.1:1080"},
		},
		{
			name:          "a masked form of several proxies is refused for a new key",
			stored:        providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-two"}, APIKeyProxyURLs: []string{proxy, "socks5://egress:pw-bbbb2222@10.0.0.1:1080"}},
			body:          `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2","sk-new"],"proxy_url":["` + masked + `","` + masked + `","` + masked + `"]}`,
			wantErrorCode: http.StatusBadRequest,
		},
		{
			name:   "a list without a proxy clears them",
			stored: providers.ManagedProviderCredential{APIKeys: []string{"sk-one", "sk-two"}, APIKeyProxyURLs: []string{proxy, proxy}},
			body:   `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"proxy_url":["",""]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newProviderCredentialsAdminFake()
			tt.stored.Name, tt.stored.Type, tt.stored.Enabled = "accounts", "openai", true
			fake.rows["accounts"] = tt.stored
			h := newProviderCredentialsHandler(fake)

			c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", tt.body)
			require.NoError(t, h.UpsertProviderCredential(c))
			for _, secret := range []string{"pw-aaaa1111", "pw-bbbb2222"} {
				assert.NotContains(t, rec.Body.String(), secret)
			}
			if tt.wantErrorCode != 0 {
				require.Equal(t, tt.wantErrorCode, rec.Code, rec.Body.String())
				assert.Equal(t, providers.CredentialFieldProxyURL, errorParam(t, rec))
				return
			}
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, tt.wantProxy, fake.rows["accounts"].ProxyURL)
			assert.Equal(t, tt.wantKeyProxy, fake.rows["accounts"].APIKeyProxyURLs)
		})
	}
}

// A row holding both a provider proxy and key proxies is shown as the list a
// save would send: one entry per key, its own proxy or the provider's.
func TestListProviderCredentials_ListsTheProviderProxyPerKey(t *testing.T) {
	fake := newProviderCredentialsAdminFake()
	fake.rows["accounts"] = providers.ManagedProviderCredential{
		Name:            "accounts",
		Type:            "openai",
		APIKeys:         []string{"sk-one", "sk-two", "sk-three"},
		ProxyURL:        "http://egress:pw-cccc3333@10.0.0.9:3128",
		APIKeyProxyURLs: []string{"", "socks5://egress:pw-aaaa1111@10.0.0.2:1080"},
		Enabled:         true,
	}
	h := newProviderCredentialsHandler(fake)

	c, rec := echotest.Get(t, "/admin/provider-credentials")
	require.NoError(t, h.ListProviderCredentials(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "pw-")
	assert.Contains(t, rec.Body.String(), `"proxy_url":["http://egress:xxxxx@10.0.0.9:3128","socks5://egress:xxxxx@10.0.0.2:1080","http://egress:xxxxx@10.0.0.9:3128"]`)
}

// api_key_proxy_urls was replaced by proxy_url before any release. A request
// still sending proxies there is refused, not saved without them, which would
// send those keys out with no proxy.
func TestUpsertProviderCredential_RefusesTheRemovedKeyProxyField(t *testing.T) {
	stored := providers.ManagedProviderCredential{
		Name:            "accounts",
		Type:            "openai",
		APIKeys:         []string{"sk-one", "sk-two"},
		APIKeyProxyURLs: []string{"http://egress-a:3128", "http://egress-b:3128"},
		Enabled:         true,
	}
	tests := []struct {
		name        string
		body        string
		wantRefused bool
	}{
		{
			name:        "proxies in the removed field",
			body:        `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"api_key_proxy_urls":["http://egress-a:3128","http://egress-b:3128"]}`,
			wantRefused: true,
		},
		{
			name: "the removed field left empty",
			body: `{"name":"accounts","type":"openai","api_keys":["***********#1","***********#2"],"api_key_proxy_urls":[],"proxy_url":["http://egress-a:3128","http://egress-b:3128"]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newProviderCredentialsAdminFake()
			fake.rows["accounts"] = stored
			h := newProviderCredentialsHandler(fake)

			c, rec := echotest.Request(t, http.MethodPut, "/admin/provider-credentials", tt.body)
			require.NoError(t, h.UpsertProviderCredential(c))
			if tt.wantRefused {
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				assert.Equal(t, "api_key_proxy_urls", errorParam(t, rec))
			} else {
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			}
			assert.Equal(t, stored.APIKeyProxyURLs, fake.rows["accounts"].APIKeyProxyURLs)
		})
	}
}
