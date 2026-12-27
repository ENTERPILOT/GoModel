package config

import (
	"path"
	"strings"
)

// MetricsConfig holds observability configuration for Prometheus metrics
type MetricsConfig struct {
	// Enabled controls whether Prometheus metrics are collected and exposed
	// Default: false
	Enabled bool `yaml:"enabled" env:"METRICS_ENABLED"`

	// Endpoint is the HTTP path where metrics are exposed
	// Default: "/metrics"
	Endpoint string `yaml:"endpoint" env:"METRICS_ENDPOINT"`

	// RequireAuth keeps the metrics endpoint behind the gateway's normal
	// bearer authentication instead of serving it without a credential. It
	// does not turn authentication on: a gateway that accepts requests
	// without a credential serves the endpoint openly too.
	// Default: false
	RequireAuth bool `yaml:"require_auth" env:"METRICS_REQUIRE_AUTH"`

	// CallerDimensions adds who made the request to the token and cost
	// metrics of whichever pipeline is enabled, Prometheus or OpenTelemetry,
	// and to the Prometheus per-caller request counter.
	CallerDimensions MetricsCallerDimensionsConfig `yaml:"caller_dimensions"`
}

// Defaults for MetricsCallerDimensionsConfig, also applied to values below 1.
const (
	DefaultMetricsUserPathDepth   = 2
	DefaultMetricsCallerMaxValues = 100
)

// MetricsCallerDimensionsConfig selects the caller dimensions on metrics.
// Every dimension is off by default: each one multiplies the number of
// exported series by its number of distinct values.
type MetricsCallerDimensionsConfig struct {
	// UserPath adds the request's user path, cut to UserPathDepth segments.
	// Default: false
	UserPath bool `yaml:"user_path" env:"METRICS_CALLER_USER_PATH"`

	// UserPathDepth is how many leading user path segments are kept:
	// with 2, "/team/alice/laptop" is reported as "/team/alice".
	// Default: 2
	UserPathDepth int `yaml:"user_path_depth" env:"METRICS_CALLER_USER_PATH_DEPTH"`

	// AuthKey adds the name of the managed API key that authenticated the
	// request. The key's secret and ID are never exported.
	// Default: false
	AuthKey bool `yaml:"auth_key" env:"METRICS_CALLER_AUTH_KEY"`

	// RequestLabels adds the request's labels (API key labels and tagging
	// headers) as one sorted, comma-separated value. A comma inside a label
	// is written "%2C" and a percent sign "%25".
	// Default: false
	RequestLabels bool `yaml:"request_labels" env:"METRICS_CALLER_REQUEST_LABELS"`

	// MaxValues caps the distinct values of each dimension. Values seen after
	// the cap is reached, values longer than 256 bytes or not valid UTF-8,
	// and values spelled like a reserved name ("{other}", "{unknown}") are
	// reported as "{other}" ("/{other}" for user paths).
	// Default: 100
	MaxValues int `yaml:"max_values" env:"METRICS_CALLER_MAX_VALUES"`
}

// reservedMetricsPrefixes are the authenticated route trees the metrics
// endpoint must never overlap: the metrics path skips authentication, so a
// metrics path inside one of them would expose that route without a credential.
var reservedMetricsPrefixes = []string{"/v1", "/v1beta", "/p", "/admin", "/mcp"}

// ResolveMetricsEndpoint returns the normalized, safe endpoint used by the
// HTTP server. Extensions should use the same value when excluding Prometheus
// scrapes from request instrumentation.
func ResolveMetricsEndpoint(endpoint string) string {
	metricsPath := "/metrics"
	if endpoint != "" {
		metricsPath = path.Clean("/" + endpoint)
	}
	// A router pattern would serve metrics on every path it matches, and its
	// authentication rule, exempt or required, is compared as a literal path.
	if strings.ContainsAny(metricsPath, "*:") {
		return "/metrics"
	}
	for _, prefix := range reservedMetricsPrefixes {
		if metricsPath == prefix || strings.HasPrefix(metricsPath, prefix+"/") {
			return "/metrics"
		}
	}
	return metricsPath
}

// ResolveMetricsEndpointWithPprof also prevents the metrics route from
// shadowing an enabled pprof route.
func ResolveMetricsEndpointWithPprof(endpoint string, pprofEnabled bool) string {
	metricsPath := ResolveMetricsEndpoint(endpoint)
	if pprofEnabled && (metricsPath == "/debug/pprof" || strings.HasPrefix(metricsPath, "/debug/pprof/")) {
		return "/metrics"
	}
	return metricsPath
}
