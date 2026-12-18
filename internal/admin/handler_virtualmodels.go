package admin

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/plugins"
	"github.com/enterpilot/gomodel/internal/requestparams"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
	"github.com/enterpilot/gomodel/pluginapi"
)

// upsertVirtualModelRequest is the unified admin upsert contract. Presence of
// target_model (or its alias target) or targets makes the row a redirect; absence makes it an access
// policy. A single target_model is a plain alias; multiple targets are load
// balanced across by strategy ("round_robin", "cost", "failover", a registered
// extension routing strategy, or "plugin" with strategy_plugin naming the
// routing-strategy plugin).
type upsertVirtualModelRequest struct {
	Source      string `json:"source"`
	OldSource   string `json:"old_source,omitempty"`
	TargetModel string `json:"target_model,omitempty"`
	// Target is the config file's name for target_model, accepted so a body
	// written after the YAML does not silently become an access policy.
	Target   string                      `json:"target,omitempty"`
	Targets  []virtualModelTargetRequest `json:"targets,omitempty"`
	Strategy string                      `json:"strategy,omitempty"`
	// StrategyPlugin names the routing-strategy plugin for strategy "plugin";
	// StrategyConfig holds that plugin's route-scoped settings, validated
	// against its schema (see GET /admin/plugins, route_fields).
	StrategyPlugin string         `json:"strategy_plugin,omitempty"`
	StrategyConfig map[string]any `json:"strategy_config,omitempty"`
	// SessionAffinity keeps a detected session on the target that served it
	// before. Omitted means enabled; false restores stateless balancing.
	SessionAffinity *bool `json:"session_affinity,omitempty"`
	// Failover retries a failed request on the remaining targets. Omitted
	// means enabled; false serves the chosen target only.
	Failover    *bool    `json:"failover,omitempty"`
	UserPaths   []string `json:"user_paths,omitempty"`
	Description string   `json:"description,omitempty"`
	// Slowdown is an extra-time factor from 0.1 to 10; zero disables it.
	Slowdown *float64 `json:"slowdown,omitempty"`
	// ContextWindow and MaxOutputTokens set the token limits /v1/models lists
	// for a redirect. Omitted means the smallest value any target reports.
	ContextWindow   *int `json:"context_window,omitempty" minimum:"1"`
	MaxOutputTokens *int `json:"max_output_tokens,omitempty" minimum:"1"`
	// Timeout overrides HTTP_TIMEOUT, in seconds (1 to 86400), for every
	// upstream attempt of a request through this row. Omitted inherits.
	Timeout *int `json:"timeout,omitempty"`
	// ResponseHeaderTimeout overrides HTTP_RESPONSE_HEADER_TIMEOUT, in
	// seconds (1 to 86400), for every upstream attempt. Omitted inherits.
	ResponseHeaderTimeout *int `json:"response_header_timeout,omitempty"`
	// ReasoningEffort forces the reasoning effort sent upstream ("none",
	// "minimal", "low", "medium", "high", "xhigh", or "max"); empty keeps the
	// client's value.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// Params are forced on every request through this row (null strips a
	// key); DefaultParams fill in keys the client omitted. Keys use Chat
	// Completions spelling.
	Params        requestparams.Set `json:"params,omitempty" swaggertype:"object"`
	DefaultParams requestparams.Set `json:"default_params,omitempty" swaggertype:"object"`
	Enabled       *bool             `json:"enabled,omitempty"`
}

// virtualModelTargetRequest is one load-balancing destination. Model may be a
// bare id (with provider set) or a "provider/model" selector. Weight biases the
// round_robin strategy and defaults to 1. ReasoningEffort forces the reasoning
// effort of requests sent to this target, beating the virtual model's own
// reasoning_effort.
type virtualModelTargetRequest struct {
	Provider        string         `json:"provider,omitempty"`
	Model           string         `json:"model"`
	Weight          float64        `json:"weight,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
	Meta            map[string]any `json:"meta,omitempty"`
}

type deleteVirtualModelRequest struct {
	Source string `json:"source"`
}

// ListVirtualModels handles GET /admin/virtual-models.
//
// @Summary      List virtual models (redirects and access policies)
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Success      200  {array}   virtualmodels.View
// @Failure      401  {object}  core.GatewayError
// @Failure      503  {object}  core.GatewayError
// @Router       /admin/virtual-models [get]
func (h *Handler) ListVirtualModels(c *echo.Context) error {
	if h.virtualModels == nil {
		return handleError(c, featureUnavailableError("virtual models feature is unavailable"))
	}
	views := h.virtualModels.ListViews()
	if views == nil {
		views = []virtualmodels.View{}
	}
	return c.JSON(http.StatusOK, views)
}

// UpsertVirtualModel handles PUT /admin/virtual-models. When old_source is set
// and differs from source, the row is renamed: stored under the new source and
// removed from the old one in a single validated operation.
//
// @Summary      Create, update, or rename one virtual model
// @Tags         admin
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        virtual_model  body      upsertVirtualModelRequest  true  "Virtual model definition"
// @Success      200            {object}  virtualmodels.View
// @Success      204            "No-op access policy removed"
// @Failure      400            {object}  core.GatewayError
// @Failure      401            {object}  core.GatewayError
// @Failure      502            {object}  core.GatewayError
// @Failure      503            {object}  core.GatewayError
// @Router       /admin/virtual-models [put]
func (h *Handler) UpsertVirtualModel(c *echo.Context) error {
	if h.virtualModels == nil {
		return handleError(c, featureUnavailableError("virtual models feature is unavailable"))
	}

	var req upsertVirtualModelRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		return handleError(c, core.NewInvalidRequestError("source is required", nil))
	}

	vm, err := h.buildVirtualModelUpsert(source, req)
	if err != nil {
		return handleError(c, err)
	}
	oldSource := strings.TrimSpace(req.OldSource)
	if oldSource != "" && oldSource != source {
		err = h.virtualModels.Rename(c.Request().Context(), oldSource, vm)
	} else {
		err = h.virtualModels.Upsert(c.Request().Context(), vm)
	}
	if err != nil {
		return handleError(c, virtualModelWriteError(err))
	}

	if view, ok := h.findVirtualModelView(vm.Source); ok {
		return c.JSON(http.StatusOK, view)
	}
	return c.NoContent(http.StatusNoContent)
}

// DeleteVirtualModel handles DELETE /admin/virtual-models.
//
// @Summary      Delete one virtual model
// @Tags         admin
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        request  body  deleteVirtualModelRequest  true  "Virtual model source to remove"
// @Success      204       "No Content"
// @Failure      400       {object}  core.GatewayError
// @Failure      401       {object}  core.GatewayError
// @Failure      404       {object}  core.GatewayError
// @Failure      502       {object}  core.GatewayError
// @Failure      503       {object}  core.GatewayError
// @Router       /admin/virtual-models [delete]
func (h *Handler) DeleteVirtualModel(c *echo.Context) error {
	if h.virtualModels == nil {
		return handleError(c, featureUnavailableError("virtual models feature is unavailable"))
	}

	var req deleteVirtualModelRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		return handleError(c, core.NewInvalidRequestError("source is required", nil))
	}

	if err := h.virtualModels.Delete(c.Request().Context(), source); err != nil {
		if errors.Is(err, virtualmodels.ErrNotFound) {
			return handleError(c, core.NewNotFoundError("virtual model not found: "+source))
		}
		return handleError(c, virtualModelWriteError(err))
	}
	return c.NoContent(http.StatusNoContent)
}

// buildVirtualModelUpsert maps the request into a VirtualModel. Presence of
// target_model makes a redirect; otherwise it is an access policy. Enabled
// defaults to true, preserving the existing value when omitted.
func (h *Handler) buildVirtualModelUpsert(source string, req upsertVirtualModelRequest) (virtualmodels.VirtualModel, error) {
	vm := virtualmodels.VirtualModel{
		Source:                source,
		Strategy:              strings.TrimSpace(req.Strategy),
		StrategyPlugin:        strings.TrimSpace(req.StrategyPlugin),
		StrategyConfig:        req.StrategyConfig,
		SessionAffinity:       req.SessionAffinity,
		Failover:              req.Failover,
		UserPaths:             req.UserPaths,
		Description:           strings.TrimSpace(req.Description),
		Slowdown:              req.Slowdown,
		ContextWindow:         req.ContextWindow,
		MaxOutputTokens:       req.MaxOutputTokens,
		Timeout:               req.Timeout,
		ResponseHeaderTimeout: req.ResponseHeaderTimeout,
		ReasoningEffort:       req.ReasoningEffort,
		Params:                req.Params,
		DefaultParams:         req.DefaultParams,
		Enabled:               h.virtualModels.ResolveUpsertEnabled(source, req.OldSource, req.Enabled),
	}

	targets, err := buildVirtualModelTargets(req)
	if err != nil {
		return virtualmodels.VirtualModel{}, err
	}
	vm.Targets = targets
	if err := h.validateStrategyPlugin(vm); err != nil {
		return virtualmodels.VirtualModel{}, err
	}
	return vm, nil
}

// validateStrategyPlugin rejects a plugin-strategy redirect whose plugin is
// not a loaded routing strategy, naming the loaded ones. The service then
// validates strategy_config against the plugin's route-scoped fields.
func (h *Handler) validateStrategyPlugin(vm virtualmodels.VirtualModel) error {
	if !vm.IsRedirect() || strings.ToLower(vm.Strategy) != virtualmodels.StrategyPlugin {
		return nil
	}
	if vm.StrategyPlugin == "" {
		return core.NewInvalidRequestError("strategy_plugin is required with strategy \"plugin\"", nil)
	}
	if h.pluginCatalog == nil {
		return nil
	}
	if entry, ok := h.pluginCatalog.Lookup(vm.StrategyPlugin); !ok || !entry.HasKind(pluginapi.KindRoute) {
		names := plugins.RoutePluginNames(h.pluginCatalog)
		known := "none"
		if len(names) > 0 {
			known = strings.Join(names, ", ")
		}
		return core.NewInvalidRequestError(fmt.Sprintf("unknown routing-strategy plugin %q (loaded: %s)", vm.StrategyPlugin, known), nil)
	}
	return nil
}

// buildVirtualModelTargets resolves the redirect targets from the request. The
// multi-target `targets` form takes precedence; a single `target_model` (or
// `target`, the config file's key) is the backward-compatible shorthand. An empty result makes the row an access policy.
//
// A target given as one name ("openai/gpt-4o", "team/cheap") is stored as
// written, like a config declaration: the name may belong to a virtual model,
// which makes the target a chain leg. Only an explicit `provider` pins the
// target to a concrete model.
func buildVirtualModelTargets(req upsertVirtualModelRequest) ([]virtualmodels.Target, error) {
	if len(req.Targets) > 0 {
		targets := make([]virtualmodels.Target, 0, len(req.Targets))
		for _, t := range req.Targets {
			model := strings.TrimSpace(t.Model)
			if model == "" {
				continue
			}
			target, err := virtualModelTarget(model, strings.TrimSpace(t.Provider))
			if err != nil {
				return nil, core.NewInvalidRequestError("invalid target model "+model+": "+err.Error(), err)
			}
			target.Weight = t.Weight
			target.ReasoningEffort = t.ReasoningEffort
			target.Meta = t.Meta
			targets = append(targets, target)
		}
		// A targets list with only blank entries is a malformed redirect, not an
		// access policy — fail loudly rather than silently demoting it.
		if len(targets) == 0 {
			return nil, core.NewInvalidRequestError("targets must contain at least one model", nil)
		}
		return targets, nil
	}

	model := strings.TrimSpace(req.TargetModel)
	if alias := strings.TrimSpace(req.Target); alias != "" {
		if model != "" && model != alias {
			return nil, core.NewInvalidRequestError("target and target_model name different models; send one", nil)
		}
		model = alias
	}
	if model != "" {
		target, err := virtualModelTarget(model, "")
		if err != nil {
			return nil, core.NewInvalidRequestError("invalid target_model: "+err.Error(), err)
		}
		return []virtualmodels.Target{target}, nil
	}
	return nil, nil
}

// virtualModelTarget validates one target declaration and keeps it in the
// shape it was given: a bare name stays whole, an explicit provider is split
// off the model.
func virtualModelTarget(model, provider string) (virtualmodels.Target, error) {
	selector, err := core.ParseModelSelector(model, provider)
	if err != nil {
		return virtualmodels.Target{}, err
	}
	if provider == "" {
		return virtualmodels.Target{Model: model}, nil
	}
	return virtualmodels.Target{Provider: selector.Provider, Model: selector.Model}, nil
}

// findVirtualModelView returns the admin view for a source after an upsert by
// matching it in the refreshed listing.
func (h *Handler) findVirtualModelView(source string) (virtualmodels.View, bool) {
	if stored, ok := h.virtualModels.Get(source); ok && stored != nil {
		source = stored.Source
	}
	for _, view := range h.virtualModels.ListViews() {
		if view.Source == source {
			return view, true
		}
	}
	return virtualmodels.View{}, false
}
