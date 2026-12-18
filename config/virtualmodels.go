package config

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// RetryRuleConfig overrides retry behavior for one upstream HTTP status.
// A rule with MaxRetries zero explicitly disables retries for its status.
type RetryRuleConfig struct {
	Status     int           `yaml:"status" json:"status"`
	MaxRetries *int          `yaml:"max_retries" json:"max_retries"`
	Delay      time.Duration `yaml:"delay" json:"delay"`
}

// VirtualModelConfig declares one virtual model in config.yaml or the
// VIRTUAL_MODELS env var, so operators can manage redirects, load balancers, and
// access policies as infrastructure-as-code. Declarative virtual models override
// admin-store rows of the same source and are read-only in the dashboard.
type VirtualModelConfig struct {
	// Source is the addressable virtual model name (for a redirect/load balancer)
	// or the access selector (for an access policy).
	Source string `yaml:"source" json:"source"`

	// Strategy selects load balancing across multiple targets: "round_robin"
	// (default), "cost", "failover", a strategy registered by an extension
	// routing engine (falls back to round_robin without one), or "plugin"
	// (delegates to the routing-strategy plugin named by StrategyPlugin).
	// Ignored for single-target aliases and access policies.
	Strategy string `yaml:"strategy,omitempty" json:"strategy,omitempty"`

	// StrategyPlugin names the routing-strategy plugin used when Strategy is
	// "plugin"; required then, ignored otherwise. Target weights have no
	// effect under a plugin strategy: the plugin picks the target.
	StrategyPlugin string `yaml:"strategy_plugin,omitempty" json:"strategy_plugin,omitempty"`

	// StrategyConfig is the plugin's per-virtual-model configuration. Its keys
	// are the plugin's route-scoped fields (see GET /admin/plugins,
	// route_fields) and are validated against them at startup.
	StrategyConfig map[string]any `yaml:"strategy_config,omitempty" json:"strategy_config,omitempty"`

	// SessionAffinity keeps requests of one detected client session on the
	// target that served it before, while that target stays available. Defaults
	// to true when omitted; set false to restore stateless balancing.
	SessionAffinity *bool `yaml:"session_affinity,omitempty" json:"session_affinity,omitempty"`

	// Failover retries a request that failed on the chosen target against the
	// remaining targets, in declared order. Defaults to true when omitted; set
	// false to serve the chosen target only. The failover strategy always
	// fails over.
	Failover *bool `yaml:"failover,omitempty" json:"failover,omitempty"`

	// Target is shorthand for a single-target alias, e.g. "openai/gpt-4o". Use
	// Targets instead to load balance across several models.
	Target string `yaml:"target,omitempty" json:"target,omitempty"`

	// Targets are the redirect destinations. One target is a plain alias; several
	// are load balanced across by Strategy.
	Targets []VirtualModelTargetConfig `yaml:"targets,omitempty" json:"targets,omitempty"`

	// UserPaths scopes the entry to specific request user paths. Empty means all.
	UserPaths []string `yaml:"user_paths,omitempty" json:"user_paths,omitempty"`

	// Description is an optional human-readable note.
	Description string `yaml:"description,omitempty" json:"description,omitempty"`

	// Slowdown is an optional extra-time factor. For example, 0.5 adds 50% of
	// measured inference time. Zero explicitly disables inherited slowdown;
	// nil leaves the setting unspecified.
	Slowdown *float64 `yaml:"slowdown,omitempty" json:"slowdown,omitempty"`

	// Timeout overrides HTTP_TIMEOUT, in seconds, for each upstream attempt
	// of a request through this redirect or to this model. Retries and
	// failovers each get a fresh budget. Omitted inherits.
	Timeout *int `yaml:"timeout,omitempty" json:"timeout,omitempty"`

	// ResponseHeaderTimeout overrides HTTP_RESPONSE_HEADER_TIMEOUT, in
	// seconds, for each upstream attempt. Omitted inherits.
	ResponseHeaderTimeout *int `yaml:"response_header_timeout,omitempty" json:"response_header_timeout,omitempty"`

	// RetryRules overrides gateway retry behavior per upstream HTTP status.
	// Empty inherits the gateway policy; a rule with max_retries 0 disables
	// retries for its status. Each retry gets the per-attempt timeout above.
	RetryRules []RetryRuleConfig `yaml:"retry_rules,omitempty" json:"retry_rules,omitempty"`

	// ReasoningEffort forces the reasoning effort sent upstream for requests
	// through this redirect or to this model ("none", "minimal", "low",
	// "medium", "high", "xhigh", or "max"), replacing the client's value.
	// Empty leaves the client's value untouched.
	ReasoningEffort string `yaml:"reasoning_effort,omitempty" json:"reasoning_effort,omitempty"`

	// Params are request parameters forced on every request sent upstream
	// through this redirect or to this model, replacing the client's values
	// (for example chat_template_kwargs for a vLLM thinking alias). A null
	// value strips the key from the request. Keys use Chat Completions
	// spelling and may be provider-specific; objects merge one level deep.
	Params map[string]any `yaml:"params,omitempty" json:"params,omitempty"`

	// DefaultParams are request parameters filled in only when the client
	// omitted them (for example temperature or top_k), so callers can still
	// tune them per request. A key cannot be in both maps.
	DefaultParams map[string]any `yaml:"default_params,omitempty" json:"default_params,omitempty"`

	// Enabled toggles the entry. It defaults to true when omitted.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

// VirtualModelTargetConfig is one load-balancing destination. Model may be a bare
// id (with Provider set) or a "provider/model" selector. Weight biases the
// round_robin strategy and defaults to 1. ReasoningEffort forces the reasoning
// effort of requests sent to this target, beating the entry's own
// ReasoningEffort; empty keeps that one, or the client's value.
type VirtualModelTargetConfig struct {
	Provider        string         `yaml:"provider,omitempty" json:"provider,omitempty"`
	Model           string         `yaml:"model" json:"model"`
	Weight          float64        `yaml:"weight,omitempty" json:"weight,omitempty"`
	ReasoningEffort string         `yaml:"reasoning_effort,omitempty" json:"reasoning_effort,omitempty"`
	Meta            map[string]any `yaml:"meta,omitempty" json:"meta,omitempty"`
}

const envVirtualModels = "VIRTUAL_MODELS"

// applyVirtualModelsEnv parses the VIRTUAL_MODELS env var — a JSON array of
// virtual model definitions — and merges it over the YAML-declared list. Env
// entries override YAML entries with the same source, consistent with the rest of
// the config pipeline where env always wins.
func applyVirtualModelsEnv(cfg *Config, strict bool) error {
	raw := strings.TrimSpace(os.Getenv(envVirtualModels))
	if raw == "" {
		return nil
	}
	var fromEnv []VirtualModelConfig
	if err := decodeIaCJSON(envVirtualModels, raw, &fromEnv, strict); err != nil {
		return fmt.Errorf("invalid %s: %w", envVirtualModels, err)
	}
	cfg.VirtualModels = mergeByKey(cfg.VirtualModels, fromEnv, func(model VirtualModelConfig) string {
		return canonicalTextKey(model.Source)
	})
	return nil
}
