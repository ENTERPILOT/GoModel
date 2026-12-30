package run

import (
	"slices"
	"testing"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDefaultProviderFactoryCredentialForms pins the credential form the
// shipped provider registrations produce — the contract the admin API serves
// and the dashboard renders. A registration that stops declaring a field its
// adapter reads would otherwise fail silently: the field disappears from the
// form, and a stored value for it is no longer offered for editing.
func TestDefaultProviderFactoryCredentialForms(t *testing.T) {
	schemas := map[string]providers.CredentialSchema{}
	for _, schema := range defaultProviderFactory(&config.Config{}).CredentialSchemas() {
		schemas[schema.Type] = schema
	}

	tests := []struct {
		providerType string
		defaultURL   string
		fields       []string // exact, in display order
		required     []string
		absent       []string
		options      map[string][]string
	}{
		{
			// The plain shape every API-key provider derives.
			providerType: "openai",
			defaultURL:   "https://api.openai.com/v1",
			fields:       []string{"api_keys", "base_url", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     []string{"api_keys"},
			absent:       []string{"api_version", "vertex_project"},
		},
		{
			// Newly registered API-key providers use the same schema feed as
			// every other type, so the dashboard can offer them immediately.
			providerType: "chutes",
			defaultURL:   "https://llm.chutes.ai/v1",
			fields:       []string{"api_keys", "base_url", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     []string{"api_keys"},
		},
		{
			providerType: "aimlapi",
			defaultURL:   "https://api.aimlapi.com/v1",
			fields:       []string{"api_keys", "base_url", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     []string{"api_keys"},
		},
		{
			providerType: "kunavo",
			defaultURL:   "https://api.kunavo.com/v1",
			fields:       []string{"api_keys", "base_url", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     []string{"api_keys"},
		},
		{
			providerType: "sidehop",
			defaultURL:   "https://api.sidehop.com/v1",
			fields:       []string{"api_keys", "base_url", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     []string{"api_keys"},
		},
		{
			providerType: "trustedrouter",
			defaultURL:   "https://api.trustedrouter.com/v1",
			fields:       []string{"api_keys", "base_url", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     []string{"api_keys"},
		},
		{
			// Voice-only provider (no chat); same plain API-key shape.
			providerType: "elevenlabs",
			defaultURL:   "https://api.elevenlabs.io",
			fields:       []string{"api_keys", "base_url", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     []string{"api_keys"},
		},
		{
			// Image-only provider (no chat); same plain API-key shape.
			providerType: "imagineart",
			defaultURL:   "https://api.imagine.art/v1",
			fields:       []string{"api_keys", "base_url", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     []string{"api_keys"},
		},
		{
			// A deployment URL is the provider, so it is required, and Azure
			// is the one type that takes an API version.
			providerType: "azure",
			fields:       []string{"api_keys", "base_url", "api_version", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     []string{"api_keys", "base_url"},
		},
		{
			// Keyless: the endpoint is the whole configuration.
			providerType: "ollama",
			fields:       []string{"api_keys", "base_url", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     nil,
		},
		{
			// llm-d can be keyless, but it has no meaningful universal endpoint.
			providerType: "llmd",
			fields:       []string{"api_keys", "base_url", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     []string{"base_url"},
		},
		{
			// SGLang supports both unauthenticated and --api-key deployments,
			// and api_mode picks how Responses requests reach it.
			providerType: "sglang",
			fields:       []string{"api_keys", "base_url", "api_mode", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     nil,
			options:      map[string][]string{"api_mode": {"auto", "native", "chat_compatible"}},
		},
		{
			// An optional Bedrock API key, else the AWS SDK credential chain.
			providerType: "bedrock",
			fields:       []string{"api_keys", "base_url", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     nil,
		},
		{
			// Bearer token or AWS_BEARER_TOKEN_BEDROCK, plus a request shape.
			providerType: "bedrock-mantle",
			fields:       []string{"api_keys", "base_url", "api_mode", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable"},
			required:     nil,
			options:      map[string][]string{"api_mode": {"auto", "openai", "standard"}},
		},
		{
			// One adapter, two backends: an AI Studio key, or Google
			// credentials once it points at Vertex.
			providerType: "gemini",
			fields: []string{
				"api_keys", "backend", "base_url", "api_mode", "auth_type",
				"vertex_project", "vertex_location", "service_account_json",
				"service_account_file", "service_account_json_base64", "gcp_scope", "session_sticky_keys", "proxy_url", "models", "models_mode", "billable",
			},
			required: nil,
			options: map[string][]string{
				"backend":   {"aistudio", "vertex"},
				"api_mode":  {"native", "openai_compatible"},
				"auth_type": {"api_key", "gcp_adc", "gcp_service_account"},
			},
		},
		{
			// No API key at all; api_mode reaches the Gemini adapter Vertex
			// delegates translation to (VERTEX_API_MODE), except anthropic.
			providerType: "vertex",
			fields: []string{
				"auth_type", "vertex_project", "vertex_location", "service_account_json",
				"service_account_file", "service_account_json_base64", "base_url",
				"api_mode", "gcp_scope", "proxy_url", "models", "models_mode", "billable",
			},
			absent:  []string{"api_keys"},
			options: map[string][]string{"api_mode": {"native", "openai_compatible", "anthropic"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.providerType, func(t *testing.T) {
			schema, ok := schemas[tt.providerType]
			require.True(t, ok, "no credential schema for provider type %q", tt.providerType)

			if tt.defaultURL != "" {
				assert.Equal(t, tt.defaultURL, schema.DefaultBaseURL, "DefaultBaseURL")
			}

			var names []string
			for _, field := range schema.Fields {
				names = append(names, field.Name)
			}
			assert.True(t, slices.Equal(names, tt.fields), "fields = %v, want %v", names, tt.fields)

			var requiredNames []string
			for _, field := range schema.Fields {
				if field.Required {
					requiredNames = append(requiredNames, field.Name)
				}
			}
			assert.True(t, slices.Equal(requiredNames, tt.required), "required = %v, want %v", requiredNames, tt.required)

			for _, name := range tt.absent {
				assert.False(t, schema.Accepts(name), "Accepts(%s) = true, want false for provider type %q", name, tt.providerType)
			}
			for name, want := range tt.options {
				field, _ := schema.Field(name)
				assert.True(t, slices.Equal(field.Options, want), "%s.Options = %v, want %v", name, field.Options, want)
			}
			// Every field a form renders must be one the API accepts, or the
			// value would be dropped on save.
			for _, name := range names {
				assert.True(t, slices.Contains(credentialPayloadFields, name), "field %q is not part of the upsert payload", name)
			}
		})
	}
}

// credentialPayloadFields mirrors the upsert request's credential keys.
var credentialPayloadFields = []string{
	"api_keys", "session_sticky_keys", "base_url", "api_version", "backend", "auth_type", "api_mode",
	"vertex_project", "vertex_location", "service_account_file", "service_account_json",
	"service_account_json_base64", "gcp_scope", "proxy_url", "models", "models_mode", "billable",
}

func TestDefaultProviderFactoryRegistersAllProviderTypes(t *testing.T) {
	expected := []string{
		"aimlapi", "anthropic", "assetfeed", "atlara", "audiocpp", "azure", "bailian", "bedrock", "bedrock-mantle", "chatgpt", "chutes", "cohere", "commandcode", "coreweave", "cortecs", "deepinfra", "deepseek", "edenai", "elevenlabs", "entrim",
		"fireworks", "fluence", "gemini", "github-copilot", "groq", "hetzner", "imagineart", "jev", "kilo", "kimicode", "kunavo", "llamacpp", "llmd", "meta", "minimax", "mistral", "nvidia-nim", "ollama", "openai", "opencode_go",
		"openrouter", "oracle", "sglang", "sidehop", "together", "trustedrouter", "vertex", "vllm", "xai", "xiaomi", "zai",
	}

	for _, metricsEnabled := range []bool{false, true} {
		cfg := &config.Config{}
		cfg.Metrics.Enabled = metricsEnabled

		factory := defaultProviderFactory(cfg)
		got := factory.RegisteredTypes()
		slices.Sort(got)

		assert.True(t, slices.Equal(got, expected), "metrics=%v: registered types = %v, want %v", metricsEnabled, got, expected)

		// CredentialSchemas is the source for
		// GET /admin/provider-credentials/types, which drives the dashboard's
		// Add Provider selector. Keep it in exact lockstep with construction.
		dashboardTypes := make([]string, 0, len(expected))
		for _, schema := range factory.CredentialSchemas() {
			dashboardTypes = append(dashboardTypes, schema.Type)
		}
		assert.True(t, slices.Equal(dashboardTypes, expected), "metrics=%v: dashboard provider types = %v, want %v", metricsEnabled, dashboardTypes, expected)
	}
}
