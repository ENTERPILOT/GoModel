// Package virtualmodels unifies model aliases (redirects) and model access
// overrides (policies) behind one entity, the virtual model, persisted in a
// single virtual_models table.
//
// A row with Targets is a REDIRECT: Source is a new addressable name that
// rewrites to one or more real models. A redirect with a single target is a
// plain alias; a redirect with several targets is load balanced: Strategy
// picks the target a request is sent to first, and the remaining available
// targets are its failover chain when that attempt fails. A target may name
// another virtual model (a chain) or the redirect's own Source, which stands
// for the concrete model the redirect shadows. A row without Targets is an
// ACCESS POLICY: Source is a scoped selector over existing models, gated by
// UserPaths.
//
// The Service is a single native engine: it operates directly on VirtualModel
// rows behind one in-memory snapshot, serving both redirect resolution and
// policy authorization without composing other engines.
package virtualmodels

import (
	"strings"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestparams"
)

// Target is one concrete (provider, model) destination of a redirect.
//
// Weight biases the round-robin strategy: a target with weight 2 receives twice
// the share of a target with weight 1. A non-positive or unset weight is treated
// as 1, so single-target and unweighted redirects behave identically to before.
// Weight is ignored by the cost strategy, which always picks the cheapest target.
//
// ReasoningEffort, when set, replaces the reasoning effort of the requests the
// redirect sends to this target, as the first attempt or as a failover leg. It
// beats the redirect's own ReasoningEffort; whatever the target names (a
// chained virtual model, a model policy) still beats it.
type Target struct {
	Provider        string         `json:"provider,omitempty" bson:"provider,omitempty"`
	Model           string         `json:"model" bson:"model"`
	Weight          float64        `json:"weight,omitempty" bson:"weight,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty" bson:"reasoning_effort,omitempty"`
	Meta            map[string]any `json:"meta,omitempty" bson:"meta,omitempty"`
}

// selector returns the concrete selector this target points to.
func (t Target) selector() (core.ModelSelector, error) {
	return core.ParseModelSelector(t.Model, t.Provider)
}

// RetryRule overrides retry behavior for one upstream HTTP status. MaxRetries
// zero explicitly disables retries for that status, handing the failure to
// the gateway's failover policy. Delay is a fixed wait before each retry;
// zero waits the configured gateway backoff.
type RetryRule struct {
	Status     int           `json:"status" bson:"status"`
	MaxRetries *int          `json:"max_retries,omitempty" bson:"max_retries,omitempty"`
	Delay      time.Duration `json:"delay,omitempty" bson:"delay,omitempty" swaggertype:"integer"`
}

// VirtualModel is one operator-defined model entry.
type VirtualModel struct {
	Source   string   `json:"source" bson:"_id"`
	Targets  []Target `json:"targets,omitempty" bson:"targets,omitempty"`
	Strategy string   `json:"strategy,omitempty" bson:"strategy,omitempty"`
	// StrategyPlugin names the routing-strategy plugin consulted when Strategy
	// is "plugin"; StrategyConfig is that plugin's per-virtual-model
	// configuration, validated against its route-scoped fields. Both are
	// cleared for every other strategy.
	StrategyPlugin string         `json:"strategy_plugin,omitempty" bson:"strategy_plugin,omitempty"`
	StrategyConfig map[string]any `json:"strategy_config,omitempty" bson:"strategy_config,omitempty"`
	ProviderName   string         `json:"provider_name,omitempty" bson:"provider_name,omitempty"`
	Model          string         `json:"model,omitempty" bson:"model,omitempty"`
	UserPaths      []string       `json:"user_paths,omitempty" bson:"user_paths,omitempty"`
	Description    string         `json:"description,omitempty" bson:"description,omitempty"`
	// Slowdown is an extra-time factor from 0.1 to 10; zero disables it. Nil
	// leaves the setting unspecified so an alias can inherit its target model.
	Slowdown *float64 `json:"slowdown,omitempty" bson:"slowdown,omitempty"`
	// Timeout overrides HTTP_TIMEOUT, in seconds, for every upstream attempt
	// of a request routed through this redirect or to this model. Nil
	// inherits (from the target model's policy, then the gateway default).
	Timeout *int `json:"timeout,omitempty" bson:"timeout,omitempty"`
	// ResponseHeaderTimeout overrides HTTP_RESPONSE_HEADER_TIMEOUT, in
	// seconds, for every upstream attempt. Nil inherits.
	ResponseHeaderTimeout *int `json:"response_header_timeout,omitempty" bson:"response_header_timeout,omitempty"`
	// RetryRules overrides gateway retry behavior per upstream HTTP status.
	// Nil inherits; a rule with MaxRetries zero disables retries for its
	// status. Each retry gets the per-attempt timeout above.
	RetryRules []RetryRule `json:"retry_rules,omitempty" bson:"retry_rules,omitempty"`
	// ReasoningEffort, when set, replaces the reasoning effort of every
	// request sent upstream through this redirect or to this model, whatever
	// the client asked for. Empty leaves the client's value untouched.
	ReasoningEffort string `json:"reasoning_effort,omitempty" bson:"reasoning_effort,omitempty"`
	// Params are request parameters forced on every request sent upstream
	// through this redirect or to this model, replacing the client's values;
	// a null value strips the key. DefaultParams are filled in only when the
	// client omitted the key. Keys use Chat Completions spelling.
	Params        requestparams.Set `json:"params,omitempty" bson:"params,omitempty" swaggertype:"object"`
	DefaultParams requestparams.Set `json:"default_params,omitempty" bson:"default_params,omitempty" swaggertype:"object"`
	Enabled       bool              `json:"enabled" bson:"enabled"`

	// SessionAffinity keeps requests of one detected session on the target that
	// served it before, while that target stays available. Tri-state: nil means
	// enabled (the default); explicit false restores stateless balancing.
	SessionAffinity *bool `json:"session_affinity,omitempty" bson:"session_affinity,omitempty"`

	// Failover retries a failed request against the redirect's remaining
	// targets. Tri-state: nil means enabled (the default); explicit false
	// serves the chosen target only. The failover strategy always fails over.
	Failover *bool `json:"failover,omitempty" bson:"failover,omitempty"`

	CreatedAt time.Time `json:"created_at" bson:"created_at"`
	UpdatedAt time.Time `json:"updated_at" bson:"updated_at"`

	// Managed marks a virtual model supplied declaratively through config.yaml or
	// the VIRTUAL_MODELS env var rather than the admin store. It is an in-memory
	// flag only: stores never read or write it. Managed rows override store rows
	// of the same Source and are read-only to the admin API.
	Managed bool `json:"managed,omitempty" bson:"-"`
}

// Load-balancing strategies for multi-target redirects.
const (
	// StrategyRoundRobin rotates across targets, honoring per-target Weight. It is
	// the default when Strategy is empty.
	StrategyRoundRobin = "round_robin"
	// StrategyCost always routes to the cheapest currently-available target, ranked
	// by the model registry's per-token pricing.
	StrategyCost = "cost"
	// StrategyFailover always routes to the first currently-available target
	// in declared order: the target list is a priority list, and lower legs
	// serve only while every leg above them is unavailable or fails.
	StrategyFailover = "failover"
	// StrategyPlugin delegates target choice to the routing-strategy plugin
	// named by VirtualModel.StrategyPlugin, configured per virtual model
	// through StrategyConfig. Target weights are ignored: the plugin decides.
	// When the plugin is missing, misconfigured, declines, panics, or times
	// out, the redirect falls back to weighted round robin.
	StrategyPlugin = "plugin"
)

// normalizeStrategy lower-cases and defaults a strategy string. An empty value
// defaults to round robin so single-target aliases keep their prior behavior.
func normalizeStrategy(strategy string) string {
	strategy = strings.ToLower(strings.TrimSpace(strategy))
	if strategy == "" {
		return StrategyRoundRobin
	}
	return strategy
}

// isBuiltinStrategy reports whether strategy names a core built-in load-balancing mode.
func isBuiltinStrategy(strategy string) bool {
	switch normalizeStrategy(strategy) {
	case StrategyRoundRobin, StrategyCost, StrategyFailover, StrategyPlugin:
		return true
	default:
		return false
	}
}

// IsRedirect reports whether this row redirects (has at least one target).
func (v VirtualModel) IsRedirect() bool { return len(v.Targets) > 0 }

// Kind returns the derived role: "redirect" or "policy".
func (v VirtualModel) Kind() string {
	if v.IsRedirect() {
		return KindRedirect
	}
	return KindPolicy
}

// clone returns a deep copy of the virtual model so snapshot consumers cannot
// mutate cached slices.
func (v VirtualModel) clone() VirtualModel {
	if v.Slowdown != nil {
		slowdown := *v.Slowdown
		v.Slowdown = &slowdown
	}
	v.Timeout = cloneIntPtr(v.Timeout)
	v.ResponseHeaderTimeout = cloneIntPtr(v.ResponseHeaderTimeout)
	if len(v.RetryRules) > 0 {
		v.RetryRules = append([]RetryRule(nil), v.RetryRules...)
		for i := range v.RetryRules {
			v.RetryRules[i].MaxRetries = cloneIntPtr(v.RetryRules[i].MaxRetries)
		}
	}
	if len(v.Targets) > 0 {
		targets := make([]Target, len(v.Targets))
		for i, target := range v.Targets {
			target.Meta = cloneStrategyConfig(target.Meta)
			targets[i] = target
		}
		v.Targets = targets
	}
	v.StrategyConfig = cloneStrategyConfig(v.StrategyConfig)
	v.Params = requestparams.Clone(v.Params)
	v.DefaultParams = requestparams.Clone(v.DefaultParams)
	if len(v.UserPaths) > 0 {
		v.UserPaths = append([]string(nil), v.UserPaths...)
	}
	if v.SessionAffinity != nil {
		affinity := *v.SessionAffinity
		v.SessionAffinity = &affinity
	}
	if v.Failover != nil {
		failover := *v.Failover
		v.Failover = &failover
	}
	return v
}

func cloneIntPtr(value *int) *int {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// cloneStrategyConfig deep-copies a strategy config so snapshot consumers and
// plugins cannot mutate stored rows through nested maps or slices.
func cloneStrategyConfig(config map[string]any) map[string]any {
	if config == nil {
		return nil
	}
	cloned, _ := core.CloneJSONValue(config).(map[string]any)
	return cloned
}

// Role kinds for the admin view.
const (
	KindRedirect = "redirect"
	KindPolicy   = "policy"
)

// View is the admin-facing representation of one virtual model.
type View struct {
	Source          string         `json:"source"`
	Kind            string         `json:"kind"`
	Targets         []Target       `json:"targets,omitempty"`
	Strategy        string         `json:"strategy,omitempty"`
	StrategyPlugin  string         `json:"strategy_plugin,omitempty"`
	StrategyConfig  map[string]any `json:"strategy_config,omitempty"`
	SessionAffinity *bool          `json:"session_affinity,omitempty"`
	Failover        *bool          `json:"failover,omitempty"`
	ProviderName    string         `json:"provider_name,omitempty"`
	Model           string         `json:"model,omitempty"`
	UserPaths       []string       `json:"user_paths,omitempty"`
	Description     string         `json:"description,omitempty"`
	// Slowdown is an extra-time factor from 0.1 to 10; zero disables it.
	Slowdown *float64 `json:"slowdown,omitempty"`
	// Timeout is the per-attempt upstream timeout in seconds; omitted inherits.
	Timeout *int `json:"timeout,omitempty"`
	// ResponseHeaderTimeout is the per-attempt wait for upstream response
	// headers in seconds; omitted inherits.
	ResponseHeaderTimeout *int              `json:"response_header_timeout,omitempty"`
	RetryRules            []RetryRule       `json:"retry_rules,omitempty"`
	ReasoningEffort       string            `json:"reasoning_effort,omitempty"`
	Params                requestparams.Set `json:"params,omitempty" swaggertype:"object"`
	DefaultParams         requestparams.Set `json:"default_params,omitempty" swaggertype:"object"`
	Enabled               bool              `json:"enabled"`
	Managed               bool              `json:"managed,omitempty"`
	ResolvedModel         string            `json:"resolved_model,omitempty"`
	ProviderType          string            `json:"provider_type,omitempty"`
	Valid                 bool              `json:"valid,omitempty"`
	ScopeKind             string            `json:"scope_kind,omitempty"`
	CreatedAt             time.Time         `json:"created_at"`
	UpdatedAt             time.Time         `json:"updated_at"`
}

// Resolution captures the requested selector and the concrete selector chosen
// after redirect resolution. Source is the redirect name that matched, if any.
type Resolution struct {
	Requested core.ModelSelector
	Resolved  core.ModelSelector
	Source    string
	// Path lists the virtual models routing passed through, outermost first,
	// when a redirect forces a reasoning effort or request parameters.
	Path []string
	// RoutePlan carries the ordered failover chain, baseline, headers, and
	// trace produced by an ext.RouteEngine, when one handled resolution.
	RoutePlan *core.ResolvedRoutePlan
}

// EffectiveState is the compiled access decision for one concrete selector.
type EffectiveState struct {
	Selector       string   `json:"selector"`
	ProviderName   string   `json:"provider_name,omitempty"`
	Model          string   `json:"model,omitempty"`
	DefaultEnabled bool     `json:"default_enabled"`
	Enabled        bool     `json:"enabled"`
	UserPaths      []string `json:"user_paths,omitempty"`
}

// Catalog is the combined catalog surface the native engine needs.
type Catalog interface {
	Supports(model string) bool
	// ModelAvailable is Supports narrowed to providers whose inventory is
	// fresh: target selection uses it so load balancing routes around a
	// provider whose latest model refresh failed.
	ModelAvailable(model string) bool
	GetProviderType(model string) string
	LookupModel(model string) (*core.Model, bool)
	ProviderNames() []string
}

// unlistedModelCatalog is implemented by catalogs whose providers serve
// provider-qualified model IDs they do not list, such as a jev provider's
// pinned versions (jev/jev-1.13.0).
type unlistedModelCatalog interface {
	AcceptsUnlistedModel(model string) bool
}

// modelServable reports whether a concrete target can serve a request now:
// listed and available, or unlisted on a provider that accepts such IDs.
func modelServable(catalog Catalog, model string) bool {
	if catalog.ModelAvailable(model) {
		return true
	}
	unlisted, ok := catalog.(unlistedModelCatalog)
	return ok && unlisted.AcceptsUnlistedModel(model)
}
