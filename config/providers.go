package config

import "strings"

// RawProviderConfig is the YAML-sourced provider configuration before env var
// overrides, credential filtering, or resilience merging. Exported so the
// providers package can resolve it into a fully-configured ProviderConfig.
type RawProviderConfig struct {
	Type   string `yaml:"type"`
	APIKey string `yaml:"api_key" export:"secret"`
	// APIKeys lists additional API keys for this provider. When more than one
	// key is resolved (counting APIKey), identified sessions stay on one key by
	// default while sessionless requests rotate round robin. Set it via
	// `api_keys:` or the `<PROVIDER>_API_KEY_<n>` env vars.
	APIKeys []string `yaml:"api_keys" export:"secret"`
	// SessionStickyKeys defaults to true. Set false to restore round-robin key
	// selection for every request, including requests carrying a session ID.
	SessionStickyKeys *bool `yaml:"session_sticky_keys"`
	// Billable defaults to true. Set false for a provider whose cost the caller
	// does not owe the operator, such as a customer's own API key: its usage is
	// still tracked, but it is billed at zero and user-path and label budgets
	// neither gate it nor count it.
	Billable                 *bool  `yaml:"billable"`
	BaseURL                  string `yaml:"base_url" export:"url"`
	APIVersion               string `yaml:"api_version"`
	Backend                  string `yaml:"backend"`
	AuthType                 string `yaml:"auth_type"`
	APIMode                  string `yaml:"api_mode"`
	VertexProject            string `yaml:"vertex_project"`
	VertexLocation           string `yaml:"vertex_location"`
	ServiceAccountFile       string `yaml:"service_account_file"`
	ServiceAccountJSON       string `yaml:"service_account_json" export:"secret"`
	ServiceAccountJSONBase64 string `yaml:"service_account_json_base64" export:"secret"`
	GCPScope                 string `yaml:"gcp_scope"`
	// VertexLabels are Vertex AI request labels sent with every Gemini
	// generateContent call so Cloud Billing can attribute the spend. Only the
	// Vertex AI backend uses them; nil sends none. VERTEX_LABELS
	// ("key=value,key=value") replaces them.
	VertexLabels map[string]string `yaml:"vertex_labels"`
	// Proxy is `proxy_url`: the outbound proxy of the provider's own
	// connections, or one per API key. Empty keeps the process-wide
	// HTTP_PROXY / HTTPS_PROXY / NO_PROXY behaviour. Semantic-cache embeddings
	// and built-in MCP servers always use the process-wide settings.
	Proxy ProviderProxy `yaml:"proxy_url" export:"url"`
	// Headers are sent on every request to this provider's API, after every
	// other header, so nothing a client or a plugin sends replaces them. Use
	// them for a proxy in front of the provider that wants its own token, or
	// for fixed routing and attribution headers. Values accept secret
	// references; names do not. Set it via `headers:` or `<PROVIDER>_HEADERS`
	// (a JSON object, which replaces the YAML map).
	Headers map[string]string `yaml:"headers,omitempty" export:"secret"`
	// InferenceObjective is the trusted llm-d InferenceObjective name injected
	// into outbound requests. It is ignored by provider types other than llmd.
	InferenceObjective string `yaml:"inference_objective"`
	// FairnessFromUserPath controls whether the llmd provider derives its
	// fairness ID from GoModel's effective (authenticated) user path. It
	// defaults to true; nil preserves that default.
	FairnessFromUserPath *bool              `yaml:"fairness_from_user_path"`
	Models               []RawProviderModel `yaml:"models"`
	// ModelsMode overrides the gateway-wide configured_provider_models_mode
	// for this provider only: "fallback", "allowlist", or "merge". Empty uses
	// the global mode. Set it via `models_mode:` or `<PROVIDER>_MODELS_MODE`.
	ModelsMode ConfiguredProviderModelsMode `yaml:"models_mode"`
	// ModelFilter narrows the provider's model inventory to the models that
	// match its patterns and price cap. It applies to the final inventory, so
	// it also narrows models added by `models` in merge or allowlist mode.
	ModelFilter ModelFilter          `yaml:"model_filter"`
	Resilience  *RawResilienceConfig `yaml:"resilience"`
	// WorkloadIdentity authenticates with a short-lived token exchanged for
	// the workload's platform identity token instead of a static API key.
	// Supported by the openai and anthropic types. An API key, when also set,
	// wins, matching the official SDKs.
	WorkloadIdentity WorkloadIdentityConfig `yaml:"workload_identity"`
}

// HasProxy reports whether the provider sets a proxy, for the provider or for
// any of its API keys. Blank values do not count, as provider resolution
// trims them.
func (p RawProviderConfig) HasProxy() bool {
	if strings.TrimSpace(p.Proxy.URL) != "" {
		return true
	}
	for _, proxy := range p.Proxy.KeyURLs {
		if strings.TrimSpace(proxy) != "" {
			return true
		}
	}
	return false
}

// WorkloadIdentityConfig configures workload identity federation: the gateway
// reads an identity token issued by its platform (Kubernetes, AWS, GCP,
// Azure, GitHub Actions, SPIFFE) and exchanges it for a short-lived provider
// access token. Which fields are required depends on the provider type.
type WorkloadIdentityConfig struct {
	// IdentityTokenFile is re-read on every exchange, so projected tokens
	// that rotate on disk stay current. It wins over IdentityToken.
	IdentityTokenFile string `yaml:"identity_token_file"`
	IdentityToken     string `yaml:"identity_token" export:"secret"`
	// TokenEndpoint overrides the provider's default exchange endpoint.
	TokenEndpoint    string `yaml:"token_endpoint" export:"url"`
	ServiceAccountID string `yaml:"service_account_id"`
	// IdentityProviderID is the OpenAI workload identity provider (openai).
	IdentityProviderID string `yaml:"identity_provider_id"`
	// FederationRuleID, OrganizationID and WorkspaceID select the Anthropic
	// federation rule, organization and workspace (anthropic).
	FederationRuleID string `yaml:"federation_rule_id"`
	OrganizationID   string `yaml:"organization_id"`
	WorkspaceID      string `yaml:"workspace_id"`
}

// Configured reports whether any workload identity field is set.
func (w WorkloadIdentityConfig) Configured() bool {
	return w != WorkloadIdentityConfig{}
}
