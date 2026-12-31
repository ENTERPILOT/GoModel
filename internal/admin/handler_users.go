package admin

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/users"
)

// userNodeResponse is one node of the user-path tree: a stored policy, a
// path some auth key is bound to, or an implied ancestor of either.
type userNodeResponse struct {
	UserPath string `json:"user_path"`
	// AllowedModels is the node's own allowlist; empty means it does not
	// restrict models itself.
	AllowedModels []string `json:"allowed_models"`
	// DefaultModel, MaxReasoningEffort, and MaxOutputTokens are the node's
	// own request policy; empty and zero mean the node sets none.
	DefaultModel              string `json:"default_model,omitempty"`
	MaxReasoningEffort        string `json:"max_reasoning_effort,omitempty"`
	CapDefaultReasoningEffort bool   `json:"cap_default_reasoning_effort,omitempty"`
	MaxOutputTokens           int    `json:"max_output_tokens,omitempty"`
	// RequestPolicy is the request policy in force on this path once its
	// own and every ancestor's are combined, with the path each value comes
	// from. Nil when no path sets any.
	RequestPolicy *users.RequestPolicy `json:"request_policy,omitempty"`
	// APIAccess is the node's own API access list; absent means the node
	// sets no limit on the endpoints requests under it may call.
	APIAccess []string `json:"api_access,omitempty"`
	// APIAccessLimits lists the API access lists in force on this path, root
	// first: its own and every ancestor's. A request must pass each.
	APIAccessLimits []users.APIAccessLimit `json:"api_access_limits,omitempty"`
	Description     string                 `json:"description,omitempty"`
	// Configured reports whether a policy row exists for this exact path.
	Configured bool `json:"configured"`
	// Managed reports whether the policy is declared in config and read-only.
	Managed bool `json:"managed,omitempty"`
	// KeyCount is the number of managed auth keys bound exactly to this path.
	KeyCount int `json:"key_count"`
	// ActiveKeyCount is how many of those keys can still authenticate
	// requests (not deactivated and not expired).
	ActiveKeyCount int `json:"active_key_count"`
	// InheritedFrom lists ancestor paths whose allowlists also apply here,
	// root first.
	InheritedFrom []string `json:"inherited_from"`
	// Restricted reports whether any allowlist (own or inherited) applies.
	Restricted bool `json:"restricted"`
	// EffectiveModels lists the catalog models a request on this path may use,
	// evaluated through the same authorizer inference uses. Nil when no model
	// catalog is available.
	EffectiveModels []string   `json:"effective_models"`
	CreatedAt       *time.Time `json:"created_at,omitempty"`
	UpdatedAt       *time.Time `json:"updated_at,omitempty"`
}

type userListResponse struct {
	Users []userNodeResponse `json:"users"`
}

type upsertUserRequest struct {
	UserPath      string   `json:"user_path"`
	AllowedModels []string `json:"allowed_models"`
	// DefaultModel serves chat, Responses and Messages requests under the
	// path that name neither a model nor a provider.
	DefaultModel *string `json:"default_model,omitempty"`
	// MaxReasoningEffort and MaxOutputTokens cap what requests under the
	// path may send upstream, batches and /p/ passthrough excepted.
	//
	// These three are the node's request policy. A PUT replaces the
	// allowlist and the description, but keeps a request policy field the
	// body leaves out or sets to null: a client that does not know the
	// field, such as a script written before it existed, must not lift a
	// ceiling by saving the node. An empty string or 0 clears the field.
	MaxReasoningEffort        *string `json:"max_reasoning_effort,omitempty"`
	CapDefaultReasoningEffort *bool   `json:"cap_default_reasoning_effort,omitempty"`
	MaxOutputTokens           *int    `json:"max_output_tokens,omitempty"`
	// APIAccess limits the endpoints requests under the path may call. It
	// is kept like a request policy field when the body leaves it out; an
	// empty list clears it.
	APIAccess   *[]string `json:"api_access,omitempty"`
	Description string    `json:"description,omitempty"`
}

// sentOr returns the value a request carries, or kept when it carries none.
func sentOr[T any](sent *T, kept T) T {
	if sent == nil {
		return kept
	}
	return *sent
}

// ListUsers handles GET /admin/users. It returns the user-path tree derived
// from stored policies and managed auth keys, each node with its own
// allowlist and the ancestors that restrict it.
func (h *Handler) ListUsers(c *echo.Context) error {
	if h.users == nil {
		return handleError(c, featureUnavailableError("users feature is unavailable"))
	}
	return c.JSON(http.StatusOK, userListResponse{Users: h.userNodes(requestScope(c))})
}

// UpsertUser handles PUT /admin/users.
func (h *Handler) UpsertUser(c *echo.Context) error {
	if h.users == nil {
		return handleError(c, featureUnavailableError("users feature is unavailable"))
	}
	var req upsertUserRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	if err := requireUserPathInScope(c, req.UserPath); err != nil {
		return handleError(c, err)
	}
	h.mutationMu.Lock()
	defer h.mutationMu.Unlock()
	// Read under the lock, so the request policy kept is the one the write
	// replaces. A path without a row keeps nothing.
	stored, _ := h.users.Get(req.UserPath)
	if _, err := h.users.Upsert(c.Request().Context(), users.User{
		UserPath:                  req.UserPath,
		AllowedModels:             req.AllowedModels,
		DefaultModel:              sentOr(req.DefaultModel, stored.DefaultModel),
		MaxReasoningEffort:        sentOr(req.MaxReasoningEffort, stored.MaxReasoningEffort),
		CapDefaultReasoningEffort: sentOr(req.CapDefaultReasoningEffort, stored.CapDefaultReasoningEffort),
		MaxOutputTokens:           sentOr(req.MaxOutputTokens, stored.MaxOutputTokens),
		APIAccess:                 sentOr(req.APIAccess, stored.APIAccess),
		Description:               req.Description,
	}); err != nil {
		return handleError(c, userWriteError(err))
	}
	return respondAsReader(c, ext.AdminUsersRead, h.ListUsers)
}

// DeleteUser handles DELETE /admin/users?user_path=...
func (h *Handler) DeleteUser(c *echo.Context) error {
	if h.users == nil {
		return handleError(c, featureUnavailableError("users feature is unavailable"))
	}
	userPath := strings.TrimSpace(c.QueryParam("user_path"))
	if userPath == "" {
		return handleError(c, core.NewInvalidRequestError("user_path is required", nil))
	}
	if err := requireUserPathInScope(c, userPath); err != nil {
		return handleError(c, err)
	}
	h.mutationMu.Lock()
	defer h.mutationMu.Unlock()
	if err := h.users.Delete(c.Request().Context(), userPath); err != nil {
		if errors.Is(err, users.ErrNotFound) {
			return handleError(c, core.NewNotFoundError("user not found: "+userPath))
		}
		return handleError(c, userWriteError(err))
	}
	return respondAsReader(c, ext.AdminUsersRead, h.ListUsers)
}

// requireUserPathInScope rejects writes to user nodes outside the caller's
// scope, and to the scope root itself: the policy on the root (its models,
// its default model, its ceilings) is what the tenant was granted, so only a
// global credential changes it. Unparseable paths pass through so the service
// reports the usual validation error.
func requireUserPathInScope(c *echo.Context, raw string) error {
	scope := requestScope(c)
	if scope.Global() {
		return nil
	}
	userPath, err := core.NormalizeUserPath(raw)
	if err != nil {
		return nil
	}
	if !scopeAllowsWrite(scope, userPath) {
		return userPathOutOfScopeError("user_path")
	}
	return nil
}

// userCatalog lists every registered model as a selector, or nil without a registry.
func (h *Handler) userCatalog() []core.ModelSelector {
	if h.registry == nil {
		return nil
	}
	models := h.registry.ListModelsWithProvider()
	catalog := make([]core.ModelSelector, 0, len(models))
	for _, model := range models {
		catalog = append(catalog, core.ModelSelector{
			Provider: strings.TrimSpace(model.ProviderName),
			Model:    strings.TrimSpace(model.Model.ID),
		})
	}
	return catalog
}

// effectiveModels evaluates the catalog for a request carrying ctx (user path
// and, for a key, its allowlist) through the virtual-models authorizer when
// wired (model-side rows plus user policies), falling back to the user
// policies alone. The virtual models an allowlist grants by name follow the
// catalog models. Nil without a catalog or any authorizer.
func (h *Handler) effectiveModels(ctx context.Context, catalog []core.ModelSelector) []string {
	if catalog == nil {
		return nil
	}
	var allows func(core.ModelSelector) bool
	switch {
	case h.virtualModels != nil:
		allows = func(selector core.ModelSelector) bool {
			return h.virtualModels.AllowsModel(ctx, core.RequestedModelSelector{}, selector)
		}
	case h.users != nil:
		allows = func(selector core.ModelSelector) bool { return h.users.AllowsModel(ctx, selector, "") }
	default:
		return nil
	}
	result := make([]string, 0, len(catalog))
	for _, selector := range catalog {
		if allows(selector) {
			result = append(result, selector.QualifiedModel())
		}
	}
	if h.virtualModels != nil {
		// A virtual model named like a catalog model is already listed.
		for _, name := range h.virtualModels.GrantedByName(ctx) {
			if !slices.Contains(result, name) {
				result = append(result, name)
			}
		}
	}
	return result
}

func userWriteError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, users.ErrManaged) {
		return core.NewInvalidRequestErrorWithStatus(http.StatusConflict, err.Error(), err).WithCode("user_managed")
	}
	if users.IsValidationError(err) {
		return core.NewInvalidRequestError(err.Error(), err)
	}
	return core.NewProviderError("users", http.StatusBadGateway, err.Error(), err)
}

// userNodes builds the tree: every stored policy, every auth-key user path,
// and all their ancestors, sorted by path. Only nodes inside scope are
// returned, so a scoped admin sees its subtree without the ancestors above it.
func (h *Handler) userNodes(scope core.AccessScope) []userNodeResponse {
	nodes := make(map[string]*userNodeResponse)
	ensure := func(userPath string) *userNodeResponse {
		for _, ancestor := range core.UserPathAncestors(userPath) {
			if _, ok := nodes[ancestor]; !ok {
				nodes[ancestor] = &userNodeResponse{UserPath: ancestor, AllowedModels: []string{}, InheritedFrom: []string{}}
			}
		}
		return nodes[userPath]
	}

	for _, user := range h.users.List() {
		node := ensure(user.UserPath)
		node.Configured = true
		node.Managed = user.Managed
		node.Description = user.Description
		node.DefaultModel = user.DefaultModel
		node.MaxReasoningEffort = user.MaxReasoningEffort
		node.CapDefaultReasoningEffort = user.CapDefaultReasoningEffort
		node.MaxOutputTokens = user.MaxOutputTokens
		node.APIAccess = user.APIAccess
		if len(user.AllowedModels) > 0 {
			node.AllowedModels = user.AllowedModels
		}
		if !user.CreatedAt.IsZero() {
			createdAt := user.CreatedAt
			node.CreatedAt = &createdAt
		}
		if !user.UpdatedAt.IsZero() {
			updatedAt := user.UpdatedAt
			node.UpdatedAt = &updatedAt
		}
	}
	if h.authKeys != nil {
		for _, key := range h.authKeys.ListViews() {
			userPath, err := core.NormalizeUserPath(key.UserPath)
			if err != nil || userPath == "" {
				continue
			}
			node := ensure(userPath)
			node.KeyCount++
			if key.Active {
				node.ActiveKeyCount++
			}
		}
	}

	catalog := h.userCatalog()
	result := make([]userNodeResponse, 0, len(nodes))
	for userPath, node := range nodes {
		if !scope.Allows(userPath) {
			continue
		}
		constraints := h.users.Constraints(userPath)
		node.Restricted = len(constraints) > 0
		for _, constraint := range constraints {
			if constraint.UserPath != userPath {
				node.InheritedFrom = append(node.InheritedFrom, constraint.UserPath)
			}
		}
		// Ancestors above a scoped caller's root still bound it, so the
		// policy in force is reported whole, like the effective models.
		if policy := h.users.RequestPolicy(userPath); !policy.IsZero() {
			node.RequestPolicy = &policy
		}
		node.APIAccessLimits = h.users.APIAccessLimits(userPath)
		node.EffectiveModels = h.effectiveModels(core.WithEffectiveUserPath(context.Background(), userPath), catalog)
		result = append(result, *node)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].UserPath < result[j].UserPath })
	return result
}
