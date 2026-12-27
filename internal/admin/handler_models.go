package admin

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/users"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

type modelAccessResponse struct {
	Selector         string                      `json:"selector"`
	DefaultEnabled   bool                        `json:"default_enabled"`
	EffectiveEnabled bool                        `json:"effective_enabled"`
	UserPaths        []string                    `json:"user_paths,omitempty"`
	Override         *virtualmodels.VirtualModel `json:"override,omitempty"`
	// ModelPolicy is the model-wide policy row (source "gpt-4o"), if any. Its
	// per-model values (slowdown, upstream timeouts) apply wherever Override
	// leaves them unset.
	ModelPolicy *virtualmodels.VirtualModel `json:"model_policy,omitempty"`
}

type modelInventoryResponse struct {
	providers.ModelWithProvider
	Access modelAccessResponse `json:"access"`
}

// ListModels handles GET /admin/models
// Supports optional ?category= query param for filtering by model category.
//
// @Summary      List all registered models with provider info and access state
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        category    query     string  false  "Filter by model category"
// @Success      200  {array}  modelInventoryResponse
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Router       /admin/models [get]
func (h *Handler) ListModels(c *echo.Context) error {
	if h.registry == nil {
		return c.JSON(http.StatusOK, []modelInventoryResponse{})
	}

	cat := core.ModelCategory(strings.TrimSpace(c.QueryParam("category")))
	if cat != "" && cat != core.CategoryAll {
		if !isValidCategory(cat) {
			return handleError(c, core.NewInvalidRequestError("invalid category: "+string(cat), nil))
		}
	}

	var models []providers.ModelWithProvider
	if cat != "" && cat != core.CategoryAll {
		models = h.registry.ListModelsWithProviderByCategory(cat)
	} else {
		models = h.registry.ListModelsWithProvider()
	}

	if models == nil {
		models = []providers.ModelWithProvider{}
	}
	allows, scoped := h.scopedModelAllows(c)
	access := h.modelAccessResolver()
	response := make([]modelInventoryResponse, 0, len(models))
	for _, model := range models {
		selector := core.ModelSelector{
			Provider: strings.TrimSpace(model.ProviderName),
			Model:    strings.TrimSpace(model.Model.ID),
		}
		if scoped && !allows(selector) {
			continue
		}
		var modelAccess modelAccessResponse
		if scoped {
			modelAccess = modelAccessResponse{
				Selector:         selector.QualifiedModel(),
				DefaultEnabled:   true,
				EffectiveEnabled: true,
			}
		} else {
			modelAccess = access(selector)
		}
		response = append(response, modelInventoryResponse{
			ModelWithProvider: model,
			Access:            modelAccess,
		})
	}

	return c.JSON(http.StatusOK, response)
}

// scopedModelAllows returns a concrete model predicate for subtree-scoped
// callers. Each catalog row is checked against its own concrete approval
// (never bare virtual-model alias names), and credential-level allowed_models
// are enforced even when neither the users nor virtual-model service is wired.
func (h *Handler) scopedModelAllows(c *echo.Context) (func(core.ModelSelector) bool, bool) {
	scope := requestScope(c)
	if scope.Global() {
		return nil, false
	}
	ctx := core.WithEffectiveUserPath(context.Background(), scope.UserPath)
	credModels := core.GetCredentialAllowedModels(c.Request().Context())
	if len(credModels) > 0 {
		ctx = core.WithCredentialAllowedModels(ctx, credModels)
	}
	switch {
	case h.virtualModels != nil:
		return func(selector core.ModelSelector) bool {
			return h.virtualModels.AllowsModel(ctx, core.RequestedModelSelector{}, selector)
		}, true
	case h.users != nil:
		return func(selector core.ModelSelector) bool {
			return h.users.AllowsModel(ctx, selector, "")
		}, true
	case len(credModels) > 0:
		return func(selector core.ModelSelector) bool {
			return users.Matches(credModels, selector)
		}, true
	default:
		return func(core.ModelSelector) bool { return true }, true
	}
}

// modelAccessResolver returns a function that produces the access view for a
// given selector. When model overrides are configured the resolver consults
// the service for effective state; otherwise every model is reported as
// default-on.
func (h *Handler) modelAccessResolver() func(core.ModelSelector) modelAccessResponse {
	if h.virtualModels == nil {
		return func(selector core.ModelSelector) modelAccessResponse {
			return modelAccessResponse{
				Selector:         selector.QualifiedModel(),
				DefaultEnabled:   true,
				EffectiveEnabled: true,
			}
		}
	}
	return func(selector core.ModelSelector) modelAccessResponse {
		effective := h.virtualModels.EffectiveState(selector)
		access := modelAccessResponse{
			Selector:         effective.Selector,
			DefaultEnabled:   effective.DefaultEnabled,
			EffectiveEnabled: effective.Enabled,
			UserPaths:        append([]string(nil), effective.UserPaths...),
		}
		// Surface the matching policy row (if exact) so the dashboard can show
		// which override applied. Redirect rows are not access policies.
		if override, ok := h.virtualModels.Get(selector.QualifiedModel()); ok && override != nil && !override.IsRedirect() {
			overrideCopy := *override
			access.Override = &overrideCopy
		}
		if policy, ok := h.virtualModels.ModelWidePolicy(selector.Model); ok {
			access.ModelPolicy = policy
		}
		return access
	}
}

// ModelMetadataLayers handles GET /admin/models/metadata
//
// @Summary      Show where one model's metadata comes from
// @Description  Returns the merged metadata the gateway serves for a model together with each layer it was merged from: the provider's own listing, the model catalog entry and the config.yaml override. A null layer knows nothing about the model. `sources` names the winning layer per field (config, provider, catalog or inferred).
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        provider  query     string  true  "Provider instance name or provider type"
// @Param        model     query     string  true  "Raw upstream model ID"
// @Success      200  {object}  providers.ModelMetadataLayers
// @Failure      400  {object}  core.GatewayError
// @Failure      401  {object}  core.GatewayError
// @Failure      404  {object}  core.GatewayError
// @Router       /admin/models/metadata [get]
func (h *Handler) ModelMetadataLayers(c *echo.Context) error {
	provider := strings.TrimSpace(c.QueryParam("provider"))
	if provider == "" {
		return handleError(c, core.NewInvalidRequestError("provider is required", nil))
	}
	selector, err := core.ParseModelSelector(c.QueryParam("model"), provider)
	if err != nil {
		return handleError(c, core.NewInvalidRequestError(err.Error(), err))
	}
	if h.registry == nil {
		return handleError(c, core.NewModelNotFoundError(selector.QualifiedModel()))
	}
	resolved, ok := h.registry.ResolveProviderSelector(selector.Provider, selector.Model)
	if !ok {
		return handleError(c, core.NewModelNotFoundError(selector.QualifiedModel()))
	}
	if allows, scoped := h.scopedModelAllows(c); scoped && !allows(resolved) {
		return handleError(c, core.NewModelNotFoundError(selector.QualifiedModel()))
	}
	layers, ok := h.registry.ModelMetadataLayers(resolved.Provider, resolved.Model)
	if !ok || layers.Selector != resolved.QualifiedModel() {
		return handleError(c, core.NewModelNotFoundError(selector.QualifiedModel()))
	}
	return c.JSON(http.StatusOK, layers)
}

// isValidCategory returns true if cat is a recognized model category.
func isValidCategory(cat core.ModelCategory) bool {
	return slices.Contains(core.AllCategories(), cat)
}

// ListCategories handles GET /admin/models/categories
//
// @Summary      List model categories with counts
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Success      200  {array}   providers.CategoryCount
// @Failure      401  {object}  core.GatewayError
// @Router       /admin/models/categories [get]
func (h *Handler) ListCategories(c *echo.Context) error {
	if h.registry == nil {
		return c.JSON(http.StatusOK, []providers.CategoryCount{})
	}

	counts := h.registry.GetCategoryCounts()
	allows, scoped := h.scopedModelAllows(c)
	if !scoped {
		return c.JSON(http.StatusOK, counts)
	}

	byCategory := make(map[core.ModelCategory]int)
	total := 0
	for _, model := range h.registry.ListModelsWithProvider() {
		selector := core.ModelSelector{
			Provider: strings.TrimSpace(model.ProviderName),
			Model:    strings.TrimSpace(model.Model.ID),
		}
		if !allows(selector) {
			continue
		}
		total++
		if model.Model.Metadata != nil {
			for _, cat := range model.Model.Metadata.Categories {
				byCategory[cat]++
			}
		}
	}
	for i := range counts {
		if counts[i].Category == core.CategoryAll {
			counts[i].Count = total
		} else {
			counts[i].Count = byCategory[counts[i].Category]
		}
	}
	return c.JSON(http.StatusOK, counts)
}

// DashboardConfig handles GET /admin/runtime/config
//
// @Summary      Get admin runtime configuration
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Success      200  {object}  DashboardConfigResponse
// @Failure      401  {object}  core.GatewayError
// @Router       /admin/runtime/config [get]
func (h *Handler) DashboardConfig(c *echo.Context) error {
	return c.JSON(http.StatusOK, cloneDashboardRuntimeConfig(h.runtimeConfig))
}
