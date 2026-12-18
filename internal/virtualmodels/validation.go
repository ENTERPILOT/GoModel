package virtualmodels

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/modelselectors"
	"github.com/enterpilot/gomodel/internal/requestparams"
	"github.com/enterpilot/gomodel/internal/validation"
)

const (
	MinSlowdownFactor = 0.1
	MaxSlowdownFactor = 10.0
	// MaxTimeoutSeconds caps the per-attempt upstream timeouts (one day).
	MaxTimeoutSeconds = 86400
	// MaxRetryRuleRetries caps one status override so a request cannot be held
	// in an effectively unbounded retry loop.
	MaxRetryRuleRetries = 10
	// MaxRetryRuleDelay caps the fixed wait before one retry.
	MaxRetryRuleDelay = time.Hour
)

// IsValidationError reports whether err is a validation error.
func IsValidationError(err error) bool {
	return validation.IsError(err)
}

func newValidationError(message string, err error) error {
	return validation.NewError(message, err)
}

// normalizeRedirect trims and validates a redirect virtual model, returning the
// normalized row and the parsed selector for every target. A redirect may carry
// one target (a plain alias) or several (load balanced by Strategy).
// allowedStrategy reports whether a non-builtin strategy is accepted (for
// example a registered ext.RouteEngine, or lenient loading of persisted rows).
func normalizeRedirect(vm VirtualModel, allowedStrategy func(string) bool) (VirtualModel, []core.ModelSelector, error) {
	vm.Source = strings.TrimSpace(vm.Source)
	vm.Description = strings.TrimSpace(vm.Description)
	vm.Strategy = normalizeStrategy(vm.Strategy)
	vm.StrategyPlugin = strings.TrimSpace(vm.StrategyPlugin)
	if err := validateSlowdown(vm.Slowdown); err != nil {
		return VirtualModel{}, nil, err
	}
	if err := validateTimeouts(vm); err != nil {
		return VirtualModel{}, nil, err
	}
	if err := validateRetryRules(vm); err != nil {
		return VirtualModel{}, nil, err
	}
	if err := normalizeOverrides(&vm); err != nil {
		return VirtualModel{}, nil, err
	}

	if vm.Source == "" {
		return VirtualModel{}, nil, newValidationError("source is required", nil)
	}
	builtin := isBuiltinStrategy(vm.Strategy)
	if !builtin && (allowedStrategy == nil || !allowedStrategy(vm.Strategy)) {
		return VirtualModel{}, nil, newValidationError(
			fmt.Sprintf("unknown load-balancing strategy %q (use %q, %q, %q, or %q)", vm.Strategy, StrategyRoundRobin, StrategyCost, StrategyFailover, StrategyPlugin), nil)
	}
	if vm.Strategy == StrategyPlugin {
		if vm.StrategyPlugin == "" {
			return VirtualModel{}, nil, newValidationError(fmt.Sprintf("strategy_plugin is required with strategy %q", StrategyPlugin), nil)
		}
		if vm.StrategyConfig == nil {
			vm.StrategyConfig = map[string]any{}
		}
	} else if !builtin {
		// Extension route engine strategy: keep StrategyConfig, clear plugin name.
		vm.StrategyPlugin = ""
		if vm.StrategyConfig == nil {
			vm.StrategyConfig = map[string]any{}
		}
	} else {
		// The plugin/engine fields only mean something under plugin or engine strategies;
		// dropping them keeps a row switched back to round robin tidy.
		vm.StrategyPlugin = ""
		vm.StrategyConfig = nil
	}
	if len(vm.Targets) == 0 {
		return VirtualModel{}, nil, newValidationError("at least one target is required", nil)
	}

	targets := make([]Target, 0, len(vm.Targets))
	selectors := make([]core.ModelSelector, 0, len(vm.Targets))
	seen := make(map[string]struct{}, len(vm.Targets))
	for _, target := range vm.Targets {
		target.Provider = strings.TrimSpace(target.Provider)
		target.Model = strings.TrimSpace(target.Model)
		if target.Model == "" {
			return VirtualModel{}, nil, newValidationError("target model is required", nil)
		}
		if target.Weight < 0 {
			return VirtualModel{}, nil, newValidationError("target weight cannot be negative", nil)
		}
		effort, err := normalizeReasoningEffort(target.ReasoningEffort)
		if err != nil {
			return VirtualModel{}, nil, err
		}
		target.ReasoningEffort = effort
		selector, err := target.selector()
		if err != nil {
			return VirtualModel{}, nil, newValidationError("invalid target selector: "+err.Error(), err)
		}
		qualified := selector.QualifiedModel()
		if _, dup := seen[qualified]; dup {
			return VirtualModel{}, nil, newValidationError("duplicate target: "+qualified, nil)
		}
		seen[qualified] = struct{}{}
		targets = append(targets, target)
		selectors = append(selectors, selector)
	}
	vm.Targets = targets

	// Redirects now enforce user_paths (scoped redirects), so an invalid path
	// must fail loudly rather than be silently dropped — dropping it would widen
	// the redirect to every caller.
	paths, err := normalizeUserPaths(vm.UserPaths)
	if err != nil {
		return VirtualModel{}, nil, err
	}
	vm.UserPaths = paths
	return vm, selectors, nil
}

// normalizePolicyInput trims a policy virtual model and normalizes its selector
// and user paths from user-supplied input.
func normalizePolicyInput(catalog Catalog, vm VirtualModel) (VirtualModel, error) {
	if err := validateSlowdown(vm.Slowdown); err != nil {
		return VirtualModel{}, err
	}
	if err := validateTimeouts(vm); err != nil {
		return VirtualModel{}, err
	}
	if err := validateRetryRules(vm); err != nil {
		return VirtualModel{}, err
	}
	if err := normalizeOverrides(&vm); err != nil {
		return VirtualModel{}, err
	}
	parts, err := modelselectors.NormalizeInput(catalog, vm.Source)
	if err != nil {
		return VirtualModel{}, err
	}
	if err := validatePolicyModel(vm.Source, parts.ProviderName, parts.Model); err != nil {
		return VirtualModel{}, err
	}
	vm.Source = parts.Selector
	vm.ProviderName = parts.ProviderName
	vm.Model = parts.Model
	if vm.Slowdown != nil && parts.Model == "" {
		return VirtualModel{}, newValidationError("slowdown can only be configured for a model or redirect", nil)
	}
	if err := validatePolicyOverrideScope(vm, parts.Model); err != nil {
		return VirtualModel{}, err
	}

	paths, err := normalizeUserPaths(vm.UserPaths)
	if err != nil {
		return VirtualModel{}, err
	}
	// Empty user_paths is allowed now: a policy with no paths means "all paths".
	vm.UserPaths = paths
	return vm, nil
}

// validatePolicyModel rejects a policy whose model is a "*" wildcard, with or
// without a provider name the catalog knows ("openai/*", "foo/*", "*"). No
// model is named that way, so the policy would be stored and match nothing;
// users' allowed_models do read "openai/*" as a wildcard, so the message
// names the policy forms instead. Rows already stored are left to load.
func validatePolicyModel(source, providerName, model string) error {
	if model != "*" && !strings.HasSuffix(model, "/*") {
		return nil
	}
	hint := "provider/"
	if providerName != "" {
		hint = providerName + "/"
	} else if prefix, ok := strings.CutSuffix(model, "/*"); ok && !strings.Contains(prefix, "/") {
		hint = prefix + "/"
	}
	return newValidationError(fmt.Sprintf("%q is not a wildcard here: use %q for every model of a provider, or %q for all models", source, hint, "/"), nil)
}

// normalizeStoredPolicy normalizes a policy row loaded from storage.
func normalizeStoredPolicy(vm VirtualModel) (VirtualModel, error) {
	if err := validateSlowdown(vm.Slowdown); err != nil {
		return VirtualModel{}, err
	}
	if err := validateTimeouts(vm); err != nil {
		return VirtualModel{}, err
	}
	if err := validateRetryRules(vm); err != nil {
		return VirtualModel{}, err
	}
	if err := normalizeOverrides(&vm); err != nil {
		return VirtualModel{}, err
	}
	parts, err := modelselectors.NormalizeStored(vm.Source, vm.ProviderName, vm.Model)
	if err != nil {
		return VirtualModel{}, err
	}
	vm.Source = parts.Selector
	vm.ProviderName = parts.ProviderName
	vm.Model = parts.Model
	if vm.Slowdown != nil && parts.Model == "" {
		return VirtualModel{}, newValidationError("slowdown can only be configured for a model or redirect", nil)
	}
	if err := validatePolicyOverrideScope(vm, parts.Model); err != nil {
		return VirtualModel{}, err
	}

	paths, err := normalizeUserPaths(vm.UserPaths)
	if err != nil {
		return VirtualModel{}, err
	}
	vm.UserPaths = paths
	return vm, nil
}

// normalizeOverrides validates the per-request overrides a row may carry:
// the forced reasoning effort and both parameter sets.
func normalizeOverrides(vm *VirtualModel) error {
	effort, err := normalizeReasoningEffort(vm.ReasoningEffort)
	if err != nil {
		return err
	}
	vm.ReasoningEffort = effort
	if vm.Params, err = requestparams.Normalize("params", vm.Params, true); err != nil {
		return err
	}
	if vm.DefaultParams, err = requestparams.Normalize("default_params", vm.DefaultParams, false); err != nil {
		return err
	}
	return requestparams.Disjoint(vm.DefaultParams, vm.Params)
}

// validatePolicyOverrideScope rejects per-request overrides on policies whose
// selector names no model: only a model or redirect can carry them.
func validatePolicyOverrideScope(vm VirtualModel, model string) error {
	if model != "" {
		return nil
	}
	switch {
	case vm.setsTimeouts():
		return newValidationError("timeout and response_header_timeout can only be configured for a model or redirect", nil)
	case len(vm.RetryRules) > 0:
		return newValidationError("retry_rules can only be configured for a model or redirect", nil)
	case vm.ReasoningEffort != "":
		return newValidationError("reasoning_effort can only be configured for a model or redirect", nil)
	case len(vm.Params) > 0:
		return newValidationError("params can only be configured for a model or redirect", nil)
	case len(vm.DefaultParams) > 0:
		return newValidationError("default_params can only be configured for a model or redirect", nil)
	}
	return nil
}

func validateSlowdown(configured *float64) error {
	if configured == nil || *configured == 0 {
		return nil
	}
	factor := *configured
	if math.IsNaN(factor) || math.IsInf(factor, 0) || factor < MinSlowdownFactor || factor > MaxSlowdownFactor {
		return newValidationError(fmt.Sprintf("slowdown must be 0 (disabled) or between %.1f and %.0f", MinSlowdownFactor, MaxSlowdownFactor), nil)
	}
	return nil
}

func validateRetryRules(vm VirtualModel) error {
	seen := make(map[int]struct{}, len(vm.RetryRules))
	for i, rule := range vm.RetryRules {
		prefix := fmt.Sprintf("retry_rules[%d]", i)
		if rule.Status < 400 || rule.Status > 599 {
			return newValidationError(prefix+".status must be an HTTP error status between 400 and 599", nil)
		}
		if rule.MaxRetries == nil {
			return newValidationError(prefix+".max_retries is required", nil)
		}
		if *rule.MaxRetries < 0 {
			return newValidationError(prefix+".max_retries cannot be negative", nil)
		}
		if *rule.MaxRetries > MaxRetryRuleRetries {
			return newValidationError(fmt.Sprintf(prefix+".max_retries cannot exceed %d", MaxRetryRuleRetries), nil)
		}
		if rule.Delay < 0 {
			return newValidationError(prefix+".delay cannot be negative", nil)
		}
		if rule.Delay > MaxRetryRuleDelay {
			return newValidationError(prefix+".delay cannot exceed "+MaxRetryRuleDelay.String(), nil)
		}
		if _, dup := seen[rule.Status]; dup {
			return newValidationError(prefix+".status duplicates an earlier rule", nil)
		}
		seen[rule.Status] = struct{}{}
	}
	return nil
}

func validateTimeouts(vm VirtualModel) error {
	for _, field := range []struct {
		name  string
		value *int
	}{
		{"timeout", vm.Timeout},
		{"response_header_timeout", vm.ResponseHeaderTimeout},
	} {
		if field.value != nil && (*field.value < 1 || *field.value > MaxTimeoutSeconds) {
			return newValidationError(fmt.Sprintf("%s must be between 1 and %d seconds", field.name, MaxTimeoutSeconds), nil)
		}
	}
	return nil
}

// normalizeUserPaths dedupes, normalizes, and sorts user paths. Empty input is
// allowed and yields nil.
func normalizeUserPaths(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(paths))
	normalized := make([]string, 0, len(paths))
	for _, raw := range paths {
		path, err := core.NormalizeUserPath(raw)
		if err != nil {
			return nil, newValidationError("invalid user_paths value", err)
		}
		if path == "" {
			continue
		}
		if _, exists := seen[path]; exists {
			continue
		}
		seen[path] = struct{}{}
		normalized = append(normalized, path)
	}
	sort.Strings(normalized)
	if len(normalized) == 0 {
		return nil, nil
	}
	return normalized, nil
}

// providerNameSet builds a trimmed membership set from provider names.
func providerNameSet(names []string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			set[name] = struct{}{}
		}
	}
	return set
}

// unknownTargetProviderError reports a target provider name that no configured
// provider matches, listing the registered names so a typo is easy to spot.
func unknownTargetProviderError(provider string, registered []string) error {
	names := make([]string, 0, len(registered))
	for _, name := range registered {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	known := "none"
	if len(names) > 0 {
		known = strings.Join(names, ", ")
	}
	return newValidationError(fmt.Sprintf("unknown target provider %q (registered providers: %s)", provider, known), nil)
}

func selectorString(providerName, model string) string {
	return modelselectors.String(providerName, model)
}

func scopeKindFor(selector, providerName, model string) modelselectors.ScopeKind {
	return modelselectors.ScopeKindFor(selector, providerName, model)
}
