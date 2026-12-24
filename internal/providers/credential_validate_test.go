package providers

import (
	"errors"
	"testing"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertCredentialField requires err to be a field-scoped rejection naming
// field, which is what lets the admin API answer with an error param the
// dashboard can pin to one input.
func assertCredentialField(t *testing.T, err error, field string) {
	t.Helper()
	var fieldErr *CredentialFieldError
	require.ErrorAs(t, err, &fieldErr)
	require.Equal(t, field, fieldErr.Field)
}

func TestValidateCredential_RequiredFields(t *testing.T) {
	keyed := credentialSchema("keyed", DiscoveryConfig{})
	endpoint := credentialSchema("endpoint", DiscoveryConfig{RequireBaseURL: true})
	keyless := credentialSchema("keyless", DiscoveryConfig{AllowAPIKeyless: true})

	tests := []struct {
		name   string
		cred   ManagedProviderCredential
		schema CredentialSchema
		field  string // "" when the credential is valid
	}{
		{
			name:   "missing key on a keyed type",
			cred:   ManagedProviderCredential{Name: "p", Type: "keyed"},
			schema: keyed,
			field:  CredentialFieldAPIKeys,
		},
		{
			name:   "blank key row",
			cred:   ManagedProviderCredential{Name: "p", Type: "keyed", APIKeys: []string{"sk-real", "  "}},
			schema: keyed,
			field:  CredentialFieldAPIKeys,
		},
		{
			name:   "missing base URL on a type that requires one",
			cred:   ManagedProviderCredential{Name: "p", Type: "endpoint", APIKeys: []string{"sk-real"}},
			schema: endpoint,
			field:  CredentialFieldBaseURL,
		},
		{
			name:   "keyless type needs nothing",
			cred:   ManagedProviderCredential{Name: "p", Type: "keyless"},
			schema: keyless,
		},
		{
			name:   "keyed type with a key",
			cred:   ManagedProviderCredential{Name: "p", Type: "keyed", APIKeys: []string{"sk-real"}},
			schema: keyed,
		},
		{
			name:   "negative model filter price cap",
			cred:   ManagedProviderCredential{Name: "p", Type: "keyed", APIKeys: []string{"sk-real"}, ModelFilter: config.ModelFilter{MaxPricePerMtok: new(-1.0)}},
			schema: keyed,
			field:  CredentialFieldModelFilter,
		},
		{
			name:   "zero model filter price cap",
			cred:   ManagedProviderCredential{Name: "p", Type: "keyed", APIKeys: []string{"sk-real"}, ModelFilter: config.ModelFilter{MaxPricePerMtok: new(0.0)}},
			schema: keyed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateCredential(tt.cred, tt.schema)
			if tt.field == "" {
				require.NoError(t, err)

				return
			}
			assertCredentialField(t, err, tt.field)
		})
	}
}

// An enumerated field's options are what a form should offer, not a
// whitelist: every provider that has one also accepts other spellings of the
// same value, and config.yaml/env callers already use them, so the admin API
// must not be the stricter surface.
func TestValidateCredential_AcceptsSpellingsOutsideAFieldsOptions(t *testing.T) {
	schema := credentialSchema("modal", DiscoveryConfig{
		AllowAPIKeyless: true,
		CredentialFields: []CredentialField{
			{Name: CredentialFieldAPIMode, Options: []string{"native", "openai_compatible"}},
		},
	})

	for _, mode := range []string{"", "native", "openai_compatible", "compat", "GENERATE_CONTENT"} {
		err := validateCredential(ManagedProviderCredential{Name: "p", Type: "modal", APIMode: mode}, schema)
		assert.NoError(t, err)
	}
}

// Google-backed rows accept several valid field combinations rather than one
// required field per row, so they get their own cross-field rules — and each
// still points at the field to fix.
func TestValidateCredential_GoogleAuth(t *testing.T) {
	// The Vertex registration's own form: Google credentials, no API key.
	schema := credentialSchema("vertex", DiscoveryConfig{
		CredentialFields: []CredentialField{
			{Name: CredentialFieldAuthType, Options: []string{"gcp_adc", "gcp_service_account"}},
			{Name: CredentialFieldVertexProject},
			{Name: CredentialFieldVertexLocation},
			{Name: CredentialFieldServiceAccountJSON},
			{Name: CredentialFieldBaseURL, Advanced: true},
		},
	})

	tests := []struct {
		name  string
		cred  ManagedProviderCredential
		field string
	}{
		{
			name:  "no endpoint and no project",
			cred:  ManagedProviderCredential{Name: "v", Type: "vertex"},
			field: CredentialFieldVertexProject,
		},
		{
			name:  "project without location",
			cred:  ManagedProviderCredential{Name: "v", Type: "vertex", VertexProject: "p"},
			field: CredentialFieldVertexLocation,
		},
		{
			name:  "service account auth with no service account",
			cred:  ManagedProviderCredential{Name: "v", Type: "vertex", VertexProject: "p", VertexLocation: "us-central1", AuthType: "gcp_service_account"},
			field: CredentialFieldServiceAccountJSON,
		},
		{
			name:  "an API key does not authenticate against Vertex",
			cred:  ManagedProviderCredential{Name: "v", Type: "vertex", VertexProject: "p", VertexLocation: "us-central1", AuthType: "api_key"},
			field: CredentialFieldAuthType,
		},
		// The host's Google credentials go only to Google's Vertex AI hosts.
		{
			name:  "ADC with a custom base URL",
			cred:  ManagedProviderCredential{Name: "v", Type: "vertex", BaseURL: "https://vertex-proxy.example.com"},
			field: CredentialFieldBaseURL,
		},
		{
			name:  "explicit ADC with a custom base URL",
			cred:  ManagedProviderCredential{Name: "v", Type: "vertex", AuthType: "gcp_adc", ServiceAccountJSON: "{}", BaseURL: "https://vertex-proxy.example.com"},
			field: CredentialFieldBaseURL,
		},
		{
			name:  "host key file with a custom base URL",
			cred:  ManagedProviderCredential{Name: "v", Type: "vertex", AuthType: "gcp_service_account", ServiceAccountFile: "/etc/sa.json", BaseURL: "https://vertex-proxy.example.com"},
			field: CredentialFieldBaseURL,
		},
		{
			name:  "ADC with a Vertex host on another port",
			cred:  ManagedProviderCredential{Name: "v", Type: "vertex", BaseURL: "https://aiplatform.googleapis.com:8443"},
			field: CredentialFieldBaseURL,
		},
		{
			name:  "Vertex-backed Gemini with ADC and a custom base URL",
			cred:  ManagedProviderCredential{Name: "g", Type: "gemini", Backend: "vertex", BaseURL: "https://vertex-proxy.example.com"},
			field: CredentialFieldBaseURL,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertCredentialField(t, validateCredential(tt.cred, schema), tt.field)
		})
	}

	valid := []ManagedProviderCredential{
		{Name: "v", Type: "vertex", VertexProject: "p", VertexLocation: "us-central1"},
		{Name: "v", Type: "vertex", BaseURL: "https://us-central1-aiplatform.googleapis.com"},
		{Name: "v", Type: "vertex", BaseURL: "https://aiplatform.eu.rep.googleapis.com/v1/projects/p/locations/eu/endpoints/openapi"},
		{Name: "v", Type: "vertex", VertexProject: "p", VertexLocation: "us-central1", AuthType: "gcp_service_account", ServiceAccountFile: "/etc/sa.json"},
		{Name: "v", Type: "vertex", AuthType: "gcp_service_account", ServiceAccountJSON: "{}", BaseURL: "https://vertex-proxy.example.com"},
		{Name: "v", Type: "vertex", ServiceAccountJSONBase64: "e30=", BaseURL: "https://vertex-proxy.example.com"},
	}
	for _, cred := range valid {
		err := validateCredential(cred, schema)
		assert.NoError(t, err)
	}
}

// A Gemini adapter infers the Vertex backend from the project/location fields
// alone, while resolution only recognizes an explicit backend and would reject
// the row for missing an API key. The form asks the operator to finish
// choosing rather than to produce a key they do not need.
func TestValidateCredential_VertexFieldsNeedAnExplicitBackend(t *testing.T) {
	schema := credentialSchema("gemini", DiscoveryConfig{
		CredentialFields: []CredentialField{
			{Name: CredentialFieldAPIKeys},
			{Name: CredentialFieldBackend, Options: []string{"aistudio", "vertex"}},
			{Name: CredentialFieldVertexProject},
			{Name: CredentialFieldVertexLocation},
		},
	})

	ambiguous := ManagedProviderCredential{Name: "g", Type: "gemini", VertexProject: "p", VertexLocation: "us-central1"}
	assertCredentialField(t, validateCredential(ambiguous, schema), CredentialFieldBackend)

	// Saying "vertex" hands the row to Google's own rules, which it satisfies.
	explicit := ambiguous
	explicit.Backend = "vertex"
	err := validateCredential(explicit, schema)
	require.NoError(t, err)

	// With a key the row resolves and runs, so the adapter's own inference
	// takes it from there.
	keyed := ambiguous
	keyed.APIKeys = []string{"AIza-real"}
	err = validateCredential(keyed, schema)
	require.NoError(t, err)

	// The adapter then authenticates with the host's Google credentials, so a
	// keyed row gets them only for Google's own Vertex AI endpoints.
	keyedCustom := keyed
	keyedCustom.BaseURL = "https://vertex-proxy.example.com"
	assertCredentialField(t, validateCredential(keyedCustom, schema), CredentialFieldBaseURL)
	keyedCustom.AuthType = "gcp_service_account"
	keyedCustom.ServiceAccountJSON = "{}"
	require.NoError(t, validateCredential(keyedCustom, schema))
	keyedVertex := keyed
	keyedVertex.BaseURL = "https://us-central1-aiplatform.googleapis.com"
	require.NoError(t, validateCredential(keyedVertex, schema))
	aiStudio := keyedCustom
	aiStudio.Backend = "aistudio"
	aiStudio.AuthType, aiStudio.ServiceAccountJSON = "", ""
	require.NoError(t, validateCredential(aiStudio, schema))

	// A type with no backend field to set is never asked to set one.
	vertexOnly := credentialSchema("vertex", DiscoveryConfig{
		CredentialFields: []CredentialField{{Name: CredentialFieldVertexProject}, {Name: CredentialFieldVertexLocation}},
	})
	err = validateCredential(ManagedProviderCredential{Name: "v", Type: "vertex", VertexProject: "p", VertexLocation: "us-central1"}, vertexOnly)
	assert.NoError(t, err)

	// A row with neither keys nor Vertex fields has no backend to choose.
	noKeys := ManagedProviderCredential{Name: "g", Type: "gemini"}
	require.NoError(t, validateCredential(noKeys, schema))

	// An auth type outside Google's own does not trigger the host-credential
	// destination rule.
	customAuth := keyed
	customAuth.BaseURL = "https://gemini.example.com/v1"
	customAuth.AuthType = "api_key"
	require.NoError(t, validateCredential(customAuth, schema))
}

func TestCredentialFieldNoun(t *testing.T) {
	assert.Equal(t, "a base URL", credentialFieldNoun(CredentialFieldBaseURL))
	assert.Equal(t, "an API version", credentialFieldNoun(CredentialFieldAPIVersion))
	assert.Equal(t, CredentialFieldModels, credentialFieldNoun(CredentialFieldModels))
}

func TestUnappliableCredentialErrorNamesAPIKeysWhenAccepted(t *testing.T) {
	withKeys := credentialSchema("keyed", DiscoveryConfig{})
	cause := errors.New("boom")
	err := unappliableCredentialError(ManagedProviderCredential{Name: "p"}, withKeys, cause)
	assertCredentialField(t, err, CredentialFieldAPIKeys)

	withoutKeys := credentialSchema("custom", DiscoveryConfig{
		CredentialFields: []CredentialField{{Name: CredentialFieldModels}},
	})
	err = unappliableCredentialError(ManagedProviderCredential{Name: "p"}, withoutKeys, cause)
	fieldErr, ok := errors.AsType[*CredentialFieldError](err)
	require.True(t, ok, "error %v is not a *CredentialFieldError", err)
	assert.Empty(t, fieldErr.Field)
}

// A Gemini row only has to satisfy Google's rules once it points at Vertex;
// against AI Studio it is a plain API-key provider.
func TestValidateCredential_GeminiOnlyNeedsGoogleAuthOnVertex(t *testing.T) {
	schema := credentialSchema("gemini", DiscoveryConfig{
		CredentialFields: []CredentialField{
			{Name: CredentialFieldAPIKeys},
			{Name: CredentialFieldBackend, Options: []string{"aistudio", "vertex"}},
			{Name: CredentialFieldVertexProject},
		},
	})

	aiStudio := ManagedProviderCredential{Name: "g", Type: "gemini", APIKeys: []string{"AIza-real"}}
	err := validateCredential(aiStudio, schema)
	require.NoError(t, err)

	onVertex := aiStudio
	onVertex.Backend = "vertex"
	assertCredentialField(t, validateCredential(onVertex, schema), CredentialFieldVertexProject)
}

// A credential that cannot authenticate must not reach the store: an operator
// who fixes the mistake should not first have to clean up a broken row.
// Resolution knows field combinations the form schema cannot express — a
// Gemini row whose Vertex fields are set without a backend to match resolves
// like a plain API-key provider and needs a key the form never asked for.
// Those rejections must still read as bad input (a field-scoped 400), not as
// a gateway fault, and must leave nothing behind.
func TestCredentialsService_UpsertReportsAnUnresolvableRowAgainstAField(t *testing.T) {
	ctx := t.Context()
	factory := NewProviderFactory()
	factory.Add(Registration{
		Type: "conditional",
		New:  func(ProviderConfig, ProviderOptions) core.Provider { return &registryMockProvider{} },
		// The form does not require a key (another auth path may cover it),
		// but nothing else here resolves, so resolution still demands one.
		Discovery: DiscoveryConfig{CredentialFields: []CredentialField{{Name: CredentialFieldAPIKeys}}},
	})
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, NewModelRegistry(), store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	err = svc.Upsert(ctx, ManagedProviderCredential{Name: "half-configured", Type: "conditional", Enabled: true})
	assertCredentialField(t, err, CredentialFieldAPIKeys)
	_, getErr := store.Get(ctx, "half-configured")
	assert.ErrorIs(t, getErr, ErrCredentialNotFound)
}

func TestCredentialsService_UpsertRejectsAnIncompleteRowWithoutStoringIt(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	err = svc.Upsert(ctx, ManagedProviderCredential{Name: "no-key", Type: "test", Enabled: true})
	assertCredentialField(t, err, CredentialFieldAPIKeys)
	_, err = store.Get(ctx, "no-key")
	require.ErrorIs(t, err, ErrCredentialNotFound)
	assert.Equal(t, 0, registry.ProviderCount())
}

func TestCredentialsService_UpsertRejectsNameAndTypeByField(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	svc, err := NewCredentialsService(ctx, factory, NewModelRegistry(), newFakeCredentialStore(), nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	assertCredentialField(t, svc.Upsert(ctx, ManagedProviderCredential{Type: "test"}), "name")
	assertCredentialField(t, svc.Upsert(ctx, ManagedProviderCredential{Name: "a/b", Type: "test"}), "name")
	assertCredentialField(t, svc.Upsert(ctx, ManagedProviderCredential{Name: "p"}), "type")
	assertCredentialField(t, svc.Upsert(ctx, ManagedProviderCredential{Name: "p", Type: "nope"}), "type")
}

// A disabled row still has to be a valid configuration: an operator enabling
// it later should not discover it never could have worked.
func TestCredentialsService_UpsertValidatesDisabledRows(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	svc, err := NewCredentialsService(ctx, factory, NewModelRegistry(), newFakeCredentialStore(), nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	assertCredentialField(t,
		svc.Upsert(ctx, ManagedProviderCredential{Name: "off", Type: "test", Enabled: false}),
		CredentialFieldAPIKeys)
}

// The credential schema is what the admin form is built from, so every
// registered provider type must produce one.
func TestCredentialsService_CredentialSchemasCoverEveryRegisteredType(t *testing.T) {
	ctx := t.Context()
	factory := NewProviderFactory()
	factory.Add(Registration{Type: "a", New: func(ProviderConfig, ProviderOptions) core.Provider { return &registryMockProvider{} }})
	factory.Add(Registration{Type: "b", New: func(ProviderConfig, ProviderOptions) core.Provider { return &registryMockProvider{} }})

	svc, err := NewCredentialsService(ctx, factory, NewModelRegistry(), newFakeCredentialStore(), nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	schemas := svc.CredentialSchemas()
	require.Len(t, schemas, len(factory.RegisteredTypes()))
	assert.True(t, svc.CredentialSchema("a").Accepts(CredentialFieldAPIKeys))
	assert.True(t, svc.CredentialSchema("unknown").Accepts(CredentialFieldModels))
}

// A Bedrock row without a key of its own authenticates with the host's AWS
// credentials, so it may only point at AWS's own Bedrock endpoints.
func TestValidateCredential_HostAWSCredentialDestination(t *testing.T) {
	const custom = "http://127.0.0.1:18082"
	schema := credentialSchema("bedrock", DiscoveryConfig{AllowAPIKeyless: true})
	tests := []struct {
		name     string
		cred     ManagedProviderCredential
		rejected bool
	}{
		{name: "mantle, keyless, custom endpoint", cred: ManagedProviderCredential{Type: "bedrock-mantle", BaseURL: custom}, rejected: true},
		{name: "bedrock, keyless, custom endpoint", cred: ManagedProviderCredential{Type: "bedrock", BaseURL: "https://proxy.example/bedrock"}, rejected: true},
		{name: "type is matched case-insensitively", cred: ManagedProviderCredential{Type: " Bedrock-Mantle ", BaseURL: custom}, rejected: true},
		{name: "AWS lookalike host", cred: ManagedProviderCredential{Type: "bedrock", BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com.evil.example"}, rejected: true},
		{name: "AWS host in userinfo", cred: ManagedProviderCredential{Type: "bedrock-mantle", BaseURL: "https://bedrock-mantle.us-east-1.api.aws@evil.example"}, rejected: true},
		{name: "AWS endpoint over http", cred: ManagedProviderCredential{Type: "bedrock", BaseURL: "http://bedrock-runtime.us-east-1.amazonaws.com"}, rejected: true},
		{name: "host passed as a region", cred: ManagedProviderCredential{Type: "bedrock", BaseURL: "evil.example"}, rejected: true},
		{name: "unresolved placeholder is not a key", cred: ManagedProviderCredential{Type: "bedrock", BaseURL: custom, APIKeys: []string{"${BEDROCK_API_KEY}"}}, rejected: true},

		{name: "mantle, keyless, default endpoint", cred: ManagedProviderCredential{Type: "bedrock-mantle"}},
		{name: "bedrock, keyless, default endpoint", cred: ManagedProviderCredential{Type: "bedrock"}},
		{name: "bedrock, keyless, region", cred: ManagedProviderCredential{Type: "bedrock", BaseURL: "eu-central-1"}},
		{name: "mantle, keyless, region", cred: ManagedProviderCredential{Type: "bedrock-mantle", BaseURL: "us-gov-west-1"}},
		{name: "bedrock, keyless, runtime endpoint", cred: ManagedProviderCredential{Type: "bedrock", BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com"}},
		{name: "bedrock, keyless, China endpoint", cred: ManagedProviderCredential{Type: "bedrock", BaseURL: "https://bedrock-runtime.cn-north-1.amazonaws.com.cn"}},
		{name: "bedrock, keyless, FIPS endpoint", cred: ManagedProviderCredential{Type: "bedrock", BaseURL: "https://bedrock-runtime-fips.us-gov-west-1.amazonaws.com"}},
		{name: "bedrock, keyless, VPC endpoint", cred: ManagedProviderCredential{Type: "bedrock", BaseURL: "https://vpce-0a1b2c-abcd.bedrock-runtime.us-east-1.vpce.amazonaws.com"}},
		{name: "mantle, keyless, Mantle endpoint", cred: ManagedProviderCredential{Type: "bedrock-mantle", BaseURL: "https://bedrock-mantle.us-east-2.api.aws/openai/v1"}},
		{name: "mantle, own key, custom endpoint", cred: ManagedProviderCredential{Type: "bedrock-mantle", BaseURL: custom, APIKeys: []string{"own-key"}}},
		{name: "bedrock, own key, custom endpoint", cred: ManagedProviderCredential{Type: "bedrock", BaseURL: "https://proxy.example/bedrock", APIKeys: []string{"own-key"}}},
		{name: "another keyless type, custom endpoint", cred: ManagedProviderCredential{Type: "ollama", BaseURL: custom}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.cred.Name = "p"
			err := validateCredential(tt.cred, schema)
			if !tt.rejected {
				require.NoError(t, err)
				return
			}
			assertCredentialField(t, err, CredentialFieldBaseURL)
			assert.Contains(t, err.Error(), "only sent to AWS Bedrock endpoints")
		})
	}
}

// The save path rejects the row before an adapter is built or anything is
// stored, so the host's credentials never leave for the base URL it names.
func TestCredentialsService_UpsertRejectsHostAWSCredentialsForACustomEndpoint(t *testing.T) {
	ctx := t.Context()
	for _, providerType := range []string{"bedrock", "bedrock-mantle"} {
		t.Run(providerType, func(t *testing.T) {
			built := 0
			factory := NewProviderFactory()
			factory.Add(Registration{
				Type: providerType,
				New: func(cfg ProviderConfig, _ ProviderOptions) core.Provider {
					built++
					return &registryMockProvider{name: cfg.Type, modelsResponse: &core.ModelsResponse{Object: "list"}}
				},
				Discovery: DiscoveryConfig{
					AllowAPIKeyless:  true,
					CredentialFields: []CredentialField{{Name: CredentialFieldAPIKeys}, {Name: CredentialFieldBaseURL}},
				},
			})
			registry := NewModelRegistry()
			store := newFakeCredentialStore()
			svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
			require.NoError(t, err)

			err = svc.Upsert(ctx, ManagedProviderCredential{Name: "bx", Type: providerType, BaseURL: "http://127.0.0.1:18082", Enabled: true})
			assertCredentialField(t, err, CredentialFieldBaseURL)
			assert.Zero(t, built, "a rejected row must not build an adapter")
			assert.Nil(t, registry.ProviderByName("bx"))
			_, err = store.Get(ctx, "bx")
			require.ErrorIs(t, err, ErrCredentialNotFound)

			require.NoError(t, svc.Upsert(ctx, ManagedProviderCredential{Name: "bx", Type: providerType, BaseURL: "us-east-1", Enabled: true}))
			assert.NotNil(t, registry.ProviderByName("bx"))
		})
	}
}
