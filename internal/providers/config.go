package providers

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
)

// ProviderConfig holds the fully resolved provider configuration after merging
// global defaults with per-provider overrides.
type ProviderConfig struct {
	// Name is the configured provider instance name (for example "openai-eu").
	// It is populated by configuration resolution and may be empty in tests or
	// direct constructor calls.
	Name string
	Type string
	// Managed is true for a provider saved through the admin API and false
	// for one declared in config.yaml or the environment. Whoever declares a
	// provider also controls the gateway's host; an identity saving one from
	// the dashboard may not, so an adapter must not send a credential it takes
	// from the host (rather than from this configuration) to an endpoint a
	// managed provider names.
	Managed bool
	// APIKey is the provider's primary credential: the first entry of APIKeys,
	// or "" for keyless providers. Prefer APIKeys for anything that
	// authenticates a request, so rotation is honoured.
	APIKey string
	// APIKeys is the provider's full, ordered, de-duplicated key set. Identified
	// sessions stay on one key when SessionStickyKeys is true; sessionless
	// traffic rotates round robin.
	APIKeys []string
	// APIKeySources[i] lists where APIKeys[i] was configured: config.yaml
	// paths ("providers.openai.api_keys[1]") or environment variable names
	// ("OPENAI_API_KEY_2"); more than one when identical keys were collapsed.
	// Set by configuration resolution; nil elsewhere.
	APIKeySources     [][]string
	SessionStickyKeys bool
	// Billable is false for a provider whose cost the caller does not owe the
	// operator (a customer's own key): its usage is tracked but billed at
	// zero, and user-path and label budgets ignore it.
	Billable                 bool
	BaseURL                  string
	APIVersion               string
	Backend                  string
	AuthType                 string
	APIMode                  string
	VertexProject            string
	VertexLocation           string
	ServiceAccountFile       string
	ServiceAccountJSON       string
	ServiceAccountJSONBase64 string
	GCPScope                 string
	// VertexLabels are Vertex AI request labels the Gemini adapter adds to
	// every generateContent call on the Vertex AI backend; nil sends none.
	VertexLabels map[string]string
	// ProxyURL routes this provider's upstream traffic through one HTTP(S)
	// or SOCKS5 proxy. Empty defers to the extension proxy selector, if any,
	// and then to the process environment.
	ProxyURL string
	// APIKeyProxyURLs[i] is the proxy of APIKeys[i] alone, "" for a key that
	// uses ProxyURL. Nil when no key has its own proxy; otherwise as long as
	// APIKeys.
	APIKeyProxyURLs []string
	// APIKeyProxySources[i] names where APIKeyProxyURLs[i] was configured, as
	// APIKeySources names a key. Set by configuration resolution.
	APIKeyProxySources   []string
	InferenceObjective   string
	FairnessFromUserPath bool
	Models               []string
	// ModelsMode overrides the global configured provider models mode for
	// this provider. Empty uses the global mode.
	ModelsMode config.ConfiguredProviderModelsMode
	// ModelMetadataOverrides holds operator-supplied metadata keyed by raw model
	// ID (as it appears in the provider's /models response). The registry merges
	// these onto remote-registry metadata after enrichment; non-zero fields here
	// win. Empty/nil when no per-model metadata is declared in YAML.
	ModelMetadataOverrides map[string]*core.ModelMetadata
	// ModelFilter narrows the provider's discovered inventory by glob pattern
	// and price cap. Zero value keeps every model.
	ModelFilter config.ModelFilter
	Resilience  config.ResilienceConfig
	// CircuitBreakerEnabled preserves the declared provider override; nil means
	// the provider inherits the global circuit-breaker setting.
	CircuitBreakerEnabled *bool
	// WorkloadIdentity, when configured and no API key is set, authenticates
	// with tokens exchanged for the workload's platform identity.
	WorkloadIdentity config.WorkloadIdentityConfig
}

func declaredCircuitBreakerEnabled(raw config.RawProviderConfig) *bool {
	if raw.Resilience == nil || raw.Resilience.CircuitBreaker == nil {
		return nil
	}
	return raw.Resilience.CircuitBreaker.Enabled
}

// resolveProviders applies env var overrides to the raw YAML provider map,
// resolves secret references, filters out entries with invalid credentials,
// and merges each entry with the global ResilienceConfig. The second return
// value is the credential-filtered raw map (same keys as the first); use it for
// auxiliary clients that need the same API keys and base URLs as the live
// router (e.g. semantic-cache embeddings).
//
// References are resolved only for providers that survive the env overlay and
// the credential filter, so a YAML value an env var replaces, an env var the
// overlay ignores, and a provider dropped for lack of credentials are never
// looked up. Settings that are parsed or steer the overlay or the filter
// (type, backend, env models, model filters, booleans, Vertex auth_type) are
// resolved just before they are read, each once. A used reference that cannot
// be resolved is an error, never a value that is dropped or sent upstream.
// Legacy ${VAR} placeholders are dropped before resolution; resolved values
// are data, so a secret that happens to contain "${" is kept.
//
// API keys keep their source through normalization (see sourcedKey): each key
// is resolved, and reported, under the YAML path or env var the operator
// wrote, and only then are equal values collapsed, so
// ProviderConfig.APIKeySources maps every normalized key back to all of them.
func resolveProviders(ctx context.Context, secrets *config.Secrets, raw map[string]config.RawProviderConfig, global config.ResilienceConfig, discovery map[string]DiscoveryConfig) (map[string]ProviderConfig, map[string]config.RawProviderConfig, error) {
	sources, err := mergeProviderSources(ctx, secrets, raw, discovery)
	if err != nil {
		return nil, nil, err
	}
	providers, filtered := finishProviders(sources, global, discovery)
	return providers, filtered, nil
}

// providerSources is resolution's state before API keys are collapsed: the
// candidate providers with every field but the keys resolved, and each
// provider's keys, one entry per source label, resolved but not yet
// de-duplicated. Key rotation patches the keys by label and runs
// finishProviders again (see keyRotation).
type providerSources struct {
	providers map[string]config.RawProviderConfig
	keys      map[string][]sourcedKey
}

// mergeProviderSources is the first half of resolveProviders: settings that
// steer the overlay, the env overlay, the pre-resolution credential filter,
// and secret resolution.
func mergeProviderSources(ctx context.Context, secrets *config.Secrets, raw map[string]config.RawProviderConfig, discovery map[string]DiscoveryConfig) (providerSources, error) {
	raw, err := resolveProviderSelectors(ctx, secrets, raw)
	if err != nil {
		return providerSources{}, err
	}
	merged, envKeys, err := applyProviderEnvVars(ctx, secrets, raw, discovery, os.Environ())
	if err != nil {
		return providerSources{}, err
	}
	if err := resolveFilterSettings(ctx, secrets, merged); err != nil {
		return providerSources{}, err
	}
	keys := make(map[string][]sourcedKey, len(merged))
	for name, p := range merged {
		declared := raw[name]
		if len(declared.Proxy.KeyURLs) > len(declared.APIKeys) {
			return providerSources{}, fmt.Errorf("providers.%s.proxy_url: %d proxies for %d api_keys; each entry of the list is the proxy of the api_keys entry at the same position", name, len(declared.Proxy.KeyURLs), len(declared.APIKeys))
		}
		sourced, fromEnv := envKeys[name]
		if !fromEnv {
			sourced = usableKeys(yamlAPIKeys(name, p))
		}
		keys[name] = sourced
		p.APIKey, p.APIKeys = keyValues(sourced)
		merged[name] = p
	}

	candidates := filterProviders(merged, discovery, providerValueSet)
	for name, p := range candidates {
		// Keys and their proxies are resolved below, under their own sources.
		p.APIKey, p.APIKeys, p.Proxy.KeyURLs = "", nil, nil
		candidates[name] = p
	}
	if err := secrets.ResolveFields(ctx, "providers", &candidates); err != nil {
		return providerSources{}, err
	}
	resolvedKeys := make(map[string][]sourcedKey, len(candidates))
	for name := range candidates {
		resolved, err := resolveKeySources(ctx, secrets, keys[name])
		if err != nil {
			return providerSources{}, err
		}
		// Environment keys replaced the ones config.yaml lists: the proxies
		// it sets for those follow them by resolved value.
		if _, fromEnv := envKeys[name]; fromEnv {
			if err := adoptDeclaredKeyProxies(ctx, secrets, resolved, declaredProxiedKeys(name, raw[name])); err != nil {
				return providerSources{}, err
			}
		}
		if err := checkKeyProxies(resolved); err != nil {
			return providerSources{}, err
		}
		resolvedKeys[name] = resolved
	}
	return providerSources{providers: candidates, keys: resolvedKeys}, nil
}

// finishProviders is the second half of resolveProviders: key
// de-duplication, credential filtering, and resilience merging over resolved
// values.
func finishProviders(sources providerSources, global config.ResilienceConfig, discovery map[string]DiscoveryConfig) (map[string]ProviderConfig, map[string]config.RawProviderConfig) {
	candidates := make(map[string]config.RawProviderConfig, len(sources.providers))
	keys := make(map[string][]sourcedKey, len(sources.providers))
	for name, p := range sources.providers {
		keys[name] = dedupeKeys(sources.keys[name], resolvedValueSet)
		p.APIKey, p.APIKeys = keyValues(keys[name])
		p.Proxy.KeyURLs = keyProxyURLs(keys[name])
		candidates[name] = p
	}
	filtered := filterProviders(candidates, discovery, resolvedValueSet)
	providers := buildProviderConfigs(filtered, global)
	for name, p := range providers {
		p.APIKeySources = keySources(keys[name])
		p.APIKeyProxySources = keyProxySources(keys[name])
		providers[name] = p
	}
	return providers, filtered
}

// providerOrigins splits the resolved provider names by where they were declared:
// the config file, or environment-variable discovery. A provider named in the
// config file counts as fromFile even when env vars overlay its fields. Operators
// need the split to notice a config file that contributed nothing — a misindented
// providers: section reads as zero fromFile providers.
func providerOrigins(declared map[string]config.RawProviderConfig, resolved map[string]ProviderConfig) (fromFile, fromEnv []string) {
	for name := range resolved {
		if _, ok := declared[name]; ok {
			fromFile = append(fromFile, name)
		} else {
			fromEnv = append(fromEnv, name)
		}
	}
	sort.Strings(fromFile)
	sort.Strings(fromEnv)
	return fromFile, fromEnv
}

// skippedProviderNames lists the YAML-declared providers that did not survive
// credential resolution, so operators can see why a configured provider is
// absent instead of it disappearing silently.
func skippedProviderNames(declared, resolved map[string]config.RawProviderConfig) []string {
	var names []string
	for name := range declared {
		if _, ok := resolved[name]; !ok {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// filterEmptyProviders removes providers without valid credentials.
func filterEmptyProviders(raw map[string]config.RawProviderConfig, discovery map[string]DiscoveryConfig) map[string]config.RawProviderConfig {
	return filterProviders(raw, discovery, HasResolvedProviderValue)
}

// filterProviders is filterEmptyProviders with set deciding whether a
// credential field carries a value.
func filterProviders(raw map[string]config.RawProviderConfig, discovery map[string]DiscoveryConfig, set func(string) bool) map[string]config.RawProviderConfig {
	result := make(map[string]config.RawProviderConfig, len(raw))
	for name, p := range raw {
		providerType := normalizeProviderType(p)
		spec, known := discovery[providerType]
		if known && spec.RequireBaseURL && strings.TrimSpace(p.BaseURL) == "" {
			continue
		}
		if isVertexProviderConfig(p) {
			p.Type = providerType
			if validVertexProviderConfig(p, set) {
				result[name] = p
			}
			continue
		}
		if known && spec.AllowAPIKeyless {
			result[name] = p
			continue
		}
		if set(p.APIKey) || workloadIdentitySet(p.WorkloadIdentity, set) {
			result[name] = p
		}
	}
	return result
}

func isVertexProviderConfig(p config.RawProviderConfig) bool {
	return strings.EqualFold(strings.TrimSpace(p.Type), "vertex") ||
		(strings.EqualFold(strings.TrimSpace(p.Type), "gemini") && strings.EqualFold(strings.TrimSpace(p.Backend), "vertex"))
}

func validVertexProviderConfig(p config.RawProviderConfig, set func(string) bool) bool {
	if !vertexHasEndpoint(p, set) {
		return false
	}
	authType := strings.ToLower(strings.TrimSpace(p.AuthType))
	switch authType {
	case "", "gcp_adc", "adc", "google_adc":
		return true
	case "gcp_service_account", "service_account":
		return set(p.ServiceAccountFile) || set(p.ServiceAccountJSON) || set(p.ServiceAccountJSONBase64)
	default:
		return false
	}
}

// vertexHasEndpoint reports whether a Vertex provider sets a base URL or both
// a project and a location.
func vertexHasEndpoint(p config.RawProviderConfig, set func(string) bool) bool {
	return set(p.BaseURL) || (set(p.VertexProject) && set(p.VertexLocation))
}

// HasResolvedProviderValue reports whether a provider-config field carries a
// usable string value. It returns false for empty/whitespace input and false
// when the value still contains a literal `${` substring — that signals an
// unresolved YAML environment-variable placeholder such as `${OPENAI_API_KEY}`
// which the env-substitution pass failed to fill in. Provider builders use
// this to drop providers whose credentials never resolved.
func HasResolvedProviderValue(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && !strings.Contains(value, "${")
}

// providerValueSet is HasResolvedProviderValue for values that have not been
// resolved yet: a secret reference counts as set, because it is resolved or
// fails later, while a legacy ${VAR} placeholder still does not.
func providerValueSet(value string) bool {
	return strings.TrimSpace(value) != "" && !config.HasUnresolvedPlaceholder(value)
}

// resolvedValueSet reports whether a resolved provider field carries a value.
// Resolved secrets are data, so "${" in one is not a placeholder.
func resolvedValueSet(value string) bool {
	return strings.TrimSpace(value) != ""
}

// buildProviderConfigs merges each raw provider config with the global ResilienceConfig,
// producing fully resolved ProviderConfig values.
func buildProviderConfigs(raw map[string]config.RawProviderConfig, global config.ResilienceConfig) map[string]ProviderConfig {
	result := make(map[string]ProviderConfig, len(raw))
	for name, r := range raw {
		resolved := buildProviderConfig(r, global)
		resolved.Name = name
		result[name] = resolved
	}
	return result
}

// buildProviderConfig merges a single RawProviderConfig with the global ResilienceConfig.
// Non-nil fields in the raw config override the global defaults.
func buildProviderConfig(raw config.RawProviderConfig, global config.ResilienceConfig) ProviderConfig {
	resolved := ProviderConfig{
		Type:                     normalizeProviderType(raw),
		APIKey:                   raw.APIKey,
		APIKeys:                  raw.APIKeys,
		SessionStickyKeys:        sessionStickyKeysEnabled(raw.SessionStickyKeys),
		Billable:                 enabledByDefault(raw.Billable),
		BaseURL:                  raw.BaseURL,
		APIVersion:               raw.APIVersion,
		Backend:                  raw.Backend,
		AuthType:                 raw.AuthType,
		APIMode:                  raw.APIMode,
		VertexProject:            raw.VertexProject,
		VertexLocation:           raw.VertexLocation,
		ServiceAccountFile:       raw.ServiceAccountFile,
		ServiceAccountJSON:       raw.ServiceAccountJSON,
		ServiceAccountJSONBase64: raw.ServiceAccountJSONBase64,
		GCPScope:                 raw.GCPScope,
		VertexLabels:             raw.VertexLabels,
		ProxyURL:                 strings.TrimSpace(raw.Proxy.URL),
		APIKeyProxyURLs:          raw.Proxy.KeyURLs,
		Models:                   config.ProviderModelIDs(raw.Models),
		ModelsMode:               config.NormalizeConfiguredProviderModelsMode(raw.ModelsMode),
		ModelMetadataOverrides:   config.ProviderModelMetadataOverrides(raw.Models),
		ModelFilter:              raw.ModelFilter.Normalize(),
		Resilience:               global,
		CircuitBreakerEnabled:    declaredCircuitBreakerEnabled(raw),
		WorkloadIdentity:         raw.WorkloadIdentity,
	}
	if resolved.Type == "llmd" {
		resolved.InferenceObjective = raw.InferenceObjective
		resolved.FairnessFromUserPath = enabledByDefault(raw.FairnessFromUserPath)
	}

	resolved.Resilience.CircuitBreaker.Scope = config.NormalizeBreakerScope(resolved.Resilience.CircuitBreaker.Scope)
	if raw.Resilience == nil {
		return resolved
	}

	if r := raw.Resilience.Retry; r != nil { //nolint:dupl // Explicit field overrides preserve nil-as-inherit semantics for retry settings.
		if r.RetryOnStatuses != nil {
			resolved.Resilience.Retry.RetryOnStatuses = r.RetryOnStatuses
		}
		if r.MaxRetries != nil {
			resolved.Resilience.Retry.MaxRetries = *r.MaxRetries
		}
		if r.InitialBackoff != nil {
			resolved.Resilience.Retry.InitialBackoff = *r.InitialBackoff
		}
		if r.MaxBackoff != nil {
			resolved.Resilience.Retry.MaxBackoff = *r.MaxBackoff
		}
		if r.BackoffFactor != nil {
			resolved.Resilience.Retry.BackoffFactor = *r.BackoffFactor
		}
		if r.JitterFactor != nil {
			resolved.Resilience.Retry.JitterFactor = *r.JitterFactor
		}
	}

	if cb := raw.Resilience.CircuitBreaker; cb != nil { //nolint:dupl // Breaker settings have independent field overrides with the same inheritance semantics.
		if cb.FailureOnStatuses != nil {
			resolved.Resilience.CircuitBreaker.FailureOnStatuses = cb.FailureOnStatuses
		}
		if cb.Scope != nil {
			resolved.Resilience.CircuitBreaker.Scope = config.NormalizeBreakerScope(*cb.Scope)
		}
		if cb.Enabled != nil {
			resolved.Resilience.CircuitBreaker.Enabled = *cb.Enabled
		}
		if cb.FailureThreshold != nil {
			resolved.Resilience.CircuitBreaker.FailureThreshold = *cb.FailureThreshold
		}
		if cb.SuccessThreshold != nil {
			resolved.Resilience.CircuitBreaker.SuccessThreshold = *cb.SuccessThreshold
		}
		if cb.Timeout != nil {
			resolved.Resilience.CircuitBreaker.Timeout = *cb.Timeout
		}
		if cb.SlowCallThreshold != nil {
			resolved.Resilience.CircuitBreaker.SlowCallThreshold = *cb.SlowCallThreshold
		}
	}

	return resolved
}

func sessionStickyKeysEnabled(value *bool) bool {
	return enabledByDefault(value)
}

func enabledByDefault(value *bool) bool {
	return value == nil || *value
}

func normalizeProviderType(raw config.RawProviderConfig) string {
	providerType := strings.TrimSpace(raw.Type)
	if strings.EqualFold(providerType, "gemini") && strings.EqualFold(strings.TrimSpace(raw.Backend), "vertex") {
		return "vertex"
	}
	return providerType
}

// rawProviderModelsFromIDs wraps a plain string slice into RawProviderModel
// entries. Used for env-var-sourced model lists where metadata is never present.
func rawProviderModelsFromIDs(ids []string) []config.RawProviderModel {
	if len(ids) == 0 {
		return nil
	}
	out := make([]config.RawProviderModel, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		out = append(out, config.RawProviderModel{ID: id})
	}
	return out
}
