package providers

import (
	"sort"
	"strings"
	"time"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/httpclient"
)

// SanitizedRetryConfig exposes effective retry settings without secrets.
type SanitizedRetryConfig struct {
	RetryOnStatuses []string `json:"retry_on_statuses"`
	MaxRetries      int      `json:"max_retries"`
	InitialBackoff  string   `json:"initial_backoff"`
	MaxBackoff      string   `json:"max_backoff"`
	BackoffFactor   float64  `json:"backoff_factor"`
	JitterFactor    float64  `json:"jitter_factor"`
}

// SanitizedCircuitBreakerConfig exposes effective circuit-breaker settings.
type SanitizedCircuitBreakerConfig struct {
	FailureOnStatuses []string `json:"failure_on_statuses"`
	Scope             string   `json:"scope"`
	Enabled           bool     `json:"enabled"`
	FailureThreshold  int      `json:"failure_threshold"`
	SuccessThreshold  int      `json:"success_threshold"`
	Timeout           string   `json:"timeout"`
	SlowCallThreshold string   `json:"slow_call_threshold"`
}

// SanitizedResilienceConfig exposes effective resilience settings.
type SanitizedResilienceConfig struct {
	Retry          SanitizedRetryConfig          `json:"retry"`
	CircuitBreaker SanitizedCircuitBreakerConfig `json:"circuit_breaker"`
}

// SanitizedProviderConfig is the admin-safe provider configuration view.
type SanitizedProviderConfig struct {
	Name       string   `json:"name"`
	Type       string   `json:"type"`
	BaseURL    string   `json:"base_url,omitempty"`
	APIVersion string   `json:"api_version,omitempty"`
	Models     []string `json:"models,omitempty"`
	ModelFilter config.ModelFilter `json:"model_filter,omitempty"`
	// ModelsMode is the provider's override of the global configured
	// provider models mode; empty when the global mode applies.
	ModelsMode string `json:"models_mode,omitempty"`
	// CircuitBreakerEnabled is nil when the provider inherits the global setting.
	CircuitBreakerEnabled *bool `json:"circuit_breaker_enabled" extensions:"x-nullable"`
	SessionStickyKeys     bool  `json:"session_sticky_keys"`
	// Billable is false for a provider whose cost the caller does not owe the
	// operator; see config.RawProviderConfig.Billable.
	Billable bool `json:"billable"`
	// ProxyURL is the provider's outbound proxy, or an array with the proxy
	// each API key leaves through, entry i for the provider's key i+1.
	// Passwords are masked.
	ProxyURL   config.ProviderProxy      `json:"proxy_url,omitzero" swaggertype:"string"`
	Resilience SanitizedResilienceConfig `json:"resilience"`
}

// ProviderRuntimeSnapshot describes runtime diagnostics for a configured provider.
type ProviderRuntimeSnapshot struct {
	Name                    string     `json:"name"`
	Type                    string     `json:"type"`
	Registered              bool       `json:"registered"`
	RegistryInitialized     bool       `json:"registry_initialized"`
	DiscoveredModelCount    int        `json:"discovered_model_count"`
	UsingCachedModels       bool       `json:"using_cached_models"`
	LastModelFetchAt        *time.Time `json:"last_model_fetch_at,omitempty"`
	LastModelFetchSuccessAt *time.Time `json:"last_model_fetch_success_at,omitempty"`
	LastModelFetchError     string     `json:"last_model_fetch_error,omitempty"`
	LastAvailabilityCheckAt *time.Time `json:"last_availability_check_at,omitempty"`
	LastAvailabilityOKAt    *time.Time `json:"last_availability_ok_at,omitempty"`
	LastAvailabilityError   string     `json:"last_availability_error,omitempty"`
	InventoryStale          bool       `json:"inventory_stale,omitempty"`
	ModelListingUnsupported bool       `json:"model_listing_unsupported,omitempty"`
}

type providerRuntimeState struct {
	registered              bool
	lastModelFetchAt        time.Time
	lastModelFetchSuccessAt time.Time
	lastModelFetchError     string
	lastAvailabilityCheckAt time.Time
	lastAvailabilityOKAt    time.Time
	lastAvailabilityError   string
	// inventoryStale marks a provider whose latest full refresh failed and
	// whose models were carried forward from the previous inventory. Stale
	// models keep resolving for direct requests (which then fail at the
	// provider with an honest 502/503) but are skipped by ModelAvailable,
	// which load balancing uses to route around the provider.
	inventoryStale bool
	// modelListingUnsupported marks a provider without a /models endpoint
	// whose inventory comes from its configured model list.
	modelListingUnsupported bool
	// catalogStandIn marks an inventory taken from the model catalog because
	// the provider's listing failed with nothing else to go on. It was never
	// confirmed by the provider, so it is not cached and is replaced as soon
	// as a listing succeeds.
	catalogStandIn bool
	// inheritedUnlisted marks an inventory a replacement inherited that may
	// hold configured models the upstream never listed (the previous one was
	// not a plain listing). A later replacement must not mistake it for one,
	// so it lasts until a fetch succeeds.
	inheritedUnlisted bool
}

// SanitizeProviderConfigs converts effective provider configs into a stable,
// admin-safe slice keyed by configured provider name.
func SanitizeProviderConfigs(configs map[string]ProviderConfig) []SanitizedProviderConfig {
	if len(configs) == 0 {
		return nil
	}

	names := make([]string, 0, len(configs))
	for name := range configs {
		names = append(names, name)
	}
	sort.Strings(names)

	result := make([]SanitizedProviderConfig, 0, len(names))
	for _, name := range names {
		cfg := configs[name]
		models := make([]string, 0, len(cfg.Models))
		for _, model := range cfg.Models {
			model = strings.TrimSpace(model)
			if model == "" {
				continue
			}
			models = append(models, model)
		}

		result = append(result, SanitizedProviderConfig{
			Name:                  strings.TrimSpace(name),
			Type:                  strings.TrimSpace(cfg.Type),
			BaseURL:               strings.TrimSpace(cfg.BaseURL),
			APIVersion:            strings.TrimSpace(cfg.APIVersion),
			Models:                models,
			ModelsMode:            string(cfg.ModelsMode),
			ModelFilter:           cfg.ModelFilter.Normalize(),
			CircuitBreakerEnabled: cfg.CircuitBreakerEnabled,
			SessionStickyKeys:     cfg.SessionStickyKeys,
			Billable:              cfg.Billable,
			ProxyURL:              sanitizedProxy(cfg),
			Resilience: SanitizedResilienceConfig{
				Retry: SanitizedRetryConfig{
					RetryOnStatuses: cfg.Resilience.Retry.RetryOnStatuses,
					MaxRetries:      cfg.Resilience.Retry.MaxRetries,
					InitialBackoff:  cfg.Resilience.Retry.InitialBackoff.String(),
					MaxBackoff:      cfg.Resilience.Retry.MaxBackoff.String(),
					BackoffFactor:   cfg.Resilience.Retry.BackoffFactor,
					JitterFactor:    cfg.Resilience.Retry.JitterFactor,
				},
				CircuitBreaker: SanitizedCircuitBreakerConfig{
					FailureOnStatuses: cfg.Resilience.CircuitBreaker.FailureOnStatuses,
					Scope:             config.NormalizeBreakerScope(cfg.Resilience.CircuitBreaker.Scope),
					Enabled:           cfg.Resilience.CircuitBreaker.Enabled,
					FailureThreshold:  cfg.Resilience.CircuitBreaker.FailureThreshold,
					SuccessThreshold:  cfg.Resilience.CircuitBreaker.SuccessThreshold,
					Timeout:           cfg.Resilience.CircuitBreaker.Timeout.String(),
					SlowCallThreshold: cfg.Resilience.CircuitBreaker.SlowCallThreshold.String(),
				},
			},
		})
	}

	return result
}

func timePtrUTC(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	value := t.UTC()
	return &value
}

// sanitizedProxy returns the proxies of cfg with passwords masked: the
// provider's, or one per API key when any key has its own.
func sanitizedProxy(cfg ProviderConfig) config.ProviderProxy {
	if len(cfg.APIKeyProxyURLs) == 0 {
		return config.ProviderProxy{URL: httpclient.RedactProxyURL(cfg.ProxyURL)}
	}
	proxies := keyProxyList(cfg.ProxyURL, cfg.APIKeyProxyURLs, len(cfg.APIKeys))
	for i, proxy := range proxies {
		proxies[i] = httpclient.RedactProxyURL(proxy)
	}
	return config.ProviderProxy{KeyURLs: proxies}
}
