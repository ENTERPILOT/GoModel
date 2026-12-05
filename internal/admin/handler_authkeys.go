package admin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/users"
	"github.com/enterpilot/gomodel/internal/validation"
)

type createAuthKeyRequest struct {
	Name              string     `json:"name"`
	Description       string     `json:"description,omitempty"`
	UserPath          string     `json:"user_path,omitempty"`
	Labels            []string   `json:"labels,omitempty"`
	AllowedModels     []string   `json:"allowed_models,omitempty"`
	DashboardAccess   bool       `json:"dashboard_access,omitempty"`
	PassthroughAccess bool       `json:"passthrough_access,omitempty"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
}

// authKeyResponse is one API key row plus the model access it resolves to.
type authKeyResponse struct {
	authkeys.View
	// Restricted reports whether the key's own allowlist or a user-path policy
	// narrows the key.
	Restricted bool `json:"restricted"`
	// EffectiveModels lists the catalog models a request with this key may
	// use — its user path, its allowlist, and the model-side policies applied
	// through the same authorizer inference uses. Nil without a catalog.
	EffectiveModels []string `json:"effective_models"`
	// LastUsedAvailable reports whether the last-used lookup ran successfully
	// for this response (even when it found no entries). Without it the
	// dashboard cannot tell "the request log has nothing for this key" from "request log data
	// was unavailable".
	LastUsedAvailable bool `json:"last_used_available,omitempty"`
}

// ListAuthKeys handles GET /admin/auth-keys. Keys hidden by a soft-and-hide
// deletion are left out unless include_hidden=true.
func (h *Handler) ListAuthKeys(c *echo.Context) error {
	if h.authKeys == nil {
		return handleError(c, featureUnavailableError("auth keys feature is unavailable"))
	}
	includeHidden := false
	if raw := strings.TrimSpace(c.QueryParam("include_hidden")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			return handleError(c, core.NewInvalidRequestError("invalid include_hidden value, expected true or false", nil))
		}
		includeHidden = parsed
	}
	views := h.authKeys.ListViews()
	catalog := h.userCatalog()
	scope := requestScope(c)
	response := make([]authKeyResponse, 0, len(views))
	keyIDs := make([]string, 0, len(views))
	byID := make(map[string]*authKeyResponse, len(views))
	for _, view := range views {
		if !scope.Allows(view.UserPath) || (view.Hidden() && !includeHidden) {
			continue
		}
		response = append(response, authKeyResponse{View: view, Restricted: len(view.AllowedModels) > 0})
		row := &response[len(response)-1]
		byID[view.ID] = row
		keyIDs = append(keyIDs, view.ID)
		ctx := core.WithEffectiveUserPath(context.Background(), view.UserPath)
		if len(view.AllowedModels) > 0 {
			ctx = core.WithCredentialAllowedModels(ctx, view.AllowedModels)
		}
		if h.users != nil && len(h.users.Constraints(view.UserPath)) > 0 {
			row.Restricted = true
		}
		row.EffectiveModels = h.effectiveModels(ctx, catalog)
	}
	// Last-used timestamps come from the request log (the only write-time record
	// of key activity). The availability flag distinguishes a successful
	// lookup with no entries from an unavailable request log store: a lookup failure
	// degrades to no last_used_at fields — the dashboard shows its honest
	// fallback states instead.
	lastUsedAvailable := false
	if h.requestLogReader != nil && len(keyIDs) > 0 {
		lastUsed, err := h.requestLogReader.GetLastUsedByAuthKeys(c.Request().Context(), keyIDs)
		if err != nil {
			slog.Warn("failed to load auth key last used", "error", err)
		} else {
			lastUsedAvailable = true
			for id, ts := range lastUsed {
				if row, ok := byID[id]; ok {
					ts := ts.UTC()
					row.LastUsedAt = &ts
				}
			}
		}
	}
	for i := range response {
		response[i].LastUsedAvailable = lastUsedAvailable
	}
	return c.JSON(http.StatusOK, response)
}

// CreateAuthKey handles POST /admin/auth-keys
func (h *Handler) CreateAuthKey(c *echo.Context) error {
	if h.authKeys == nil {
		return handleError(c, featureUnavailableError("auth keys feature is unavailable"))
	}

	var req createAuthKeyRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}

	// A scoped admin issues keys inside its own subtree: an omitted path
	// binds the key to the scope root, an outside path is rejected.
	userPath, err := scopedUserPath(c, "user_path", req.UserPath)
	if err != nil {
		return handleError(c, err)
	}

	allowedModels, err := h.normalizeAllowedModels(req.AllowedModels)
	if err != nil {
		return handleError(c, err)
	}
	if err := h.requireAllowedModelsWithinCaller(c, allowedModels); err != nil {
		return handleError(c, err)
	}
	if err := requirePassthroughGrantScope(c, req.PassthroughAccess); err != nil {
		return handleError(c, err)
	}

	issued, err := h.authKeys.Create(c.Request().Context(), authkeys.CreateInput{
		Name:              req.Name,
		Description:       req.Description,
		UserPath:          userPath,
		Labels:            req.Labels,
		AllowedModels:     allowedModels,
		DashboardAccess:   req.DashboardAccess,
		PassthroughAccess: req.PassthroughAccess,
		ExpiresAt:         req.ExpiresAt,
	})
	if err != nil {
		return handleError(c, authKeyWriteError(err))
	}
	if issued == nil {
		requestID := strings.TrimSpace(core.GetRequestID(c.Request().Context()))
		slog.Error("auth key service returned nil issued key", "request_id", requestID, "path", c.Request().URL.Path)
		return c.JSON(http.StatusInternalServerError, (&core.GatewayError{
			Type:       core.ErrorType("internal_error"),
			Message:    "auth key creation failed unexpectedly",
			StatusCode: http.StatusInternalServerError,
		}).WithCode("auth_key_issue_failed").ToJSON())
	}
	return c.JSON(http.StatusCreated, issued)
}

type importAuthKeyRequest struct {
	createAuthKeyRequest
	ImportedFrom  string `json:"imported_from"`
	SecretHash    string `json:"secret_hash"`
	RedactedValue string `json:"redacted_value,omitempty"`
	// Enabled false marks a key the source blocked or expired. Omitted means
	// true.
	Enabled *bool `json:"enabled,omitempty"`
}

// ImportAuthKey handles POST /admin/auth-keys/import. It stores a key another
// gateway issued by the hash of its token, so clients keep that token, and
// answers 201. Importing the same token again updates that key and answers
// 200; a disabled key that was never imported answers 204.
func (h *Handler) ImportAuthKey(c *echo.Context) error {
	if h.authKeys == nil {
		return handleError(c, featureUnavailableError("auth keys feature is unavailable"))
	}

	var req importAuthKeyRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}

	imported, err := h.importAllowedModels(req.AllowedModels)
	if err != nil {
		return handleError(c, err)
	}
	allowedModels, err := h.normalizeAllowedModels(imported)
	if err != nil {
		return handleError(c, err)
	}
	// A disabled import only deactivates an existing key, which any key may
	// do, itself included. Any other import creates or rewrites a key: it
	// must stay within the caller's models, and since importing a token again
	// updates the key stored under its hash, that key must not be the caller.
	if req.Enabled == nil || *req.Enabled {
		if err := h.requireAllowedModelsWithinCaller(c, allowedModels); err != nil {
			return handleError(c, err)
		}
		if id, ok := h.authKeys.IDBySecretHash(req.SecretHash); ok {
			if err := requireNotOwnAuthKey(c, id); err != nil {
				return handleError(c, err)
			}
		}
	}

	view, outcome, err := h.authKeys.Import(c.Request().Context(), authkeys.ImportInput{
		Name:              req.Name,
		Description:       req.Description,
		UserPath:          req.UserPath,
		Labels:            req.Labels,
		AllowedModels:     allowedModels,
		DashboardAccess:   req.DashboardAccess,
		PassthroughAccess: req.PassthroughAccess,
		ExpiresAt:         req.ExpiresAt,
		ImportedFrom:      req.ImportedFrom,
		SecretHash:        req.SecretHash,
		RedactedValue:     req.RedactedValue,
		Disabled:          req.Enabled != nil && !*req.Enabled,
	})
	if errors.Is(err, authkeys.ErrSecretHashExists) {
		return handleError(c, core.NewInvalidRequestErrorWithStatus(http.StatusConflict, err.Error(), err).WithCode("auth_key_exists"))
	}
	if err != nil {
		return handleError(c, authKeyWriteError(err))
	}
	switch outcome {
	case authkeys.ImportSkipped:
		return c.NoContent(http.StatusNoContent)
	case authkeys.ImportUpdated:
		return c.JSON(http.StatusOK, view)
	}
	return c.JSON(http.StatusCreated, view)
}

// importAllowedModels prepares an imported key's model list. A LiteLLM key
// names model groups, which the config converter turned into virtual models.
// Such a name stays as it is, so the key may call the virtual model but not
// the models behind it, as in LiteLLM. A name that also matches a routable
// model, such as a group called gpt-4o, would grant that model and any other
// provider's model of that name, so it is replaced with the models the
// virtual model routes to instead. With no target to put in its place, the
// import is refused rather than granting the colliding model.
func (h *Handler) importAllowedModels(selectors []string) ([]string, error) {
	if h.virtualModels == nil {
		return selectors, nil
	}
	var routable []core.ModelSelector
	if h.registry != nil {
		// Every routable model, so a provider that is briefly down still
		// counts: its models stay reachable by a direct request.
		routable = h.registry.RoutableModelSelectors()
	}
	out := make([]string, 0, len(selectors))
	for _, selector := range selectors {
		targets, ok := h.virtualModels.TargetModels(selector)
		if !ok || !matchesAny(selector, routable) {
			// A virtual model with no target keeps its name, which matches
			// nothing, so the key never ends up with an empty, unrestricted
			// list.
			out = append(out, selector)
			continue
		}
		if len(targets) == 0 {
			return nil, core.NewInvalidRequestError(fmt.Sprintf(
				"allowed model %q names a virtual model with no target and also matches a provider model", selector), nil)
		}
		out = append(out, targets...)
	}
	return out, nil
}

// matchesAny reports whether the allowlist entry matches a catalog model.
func matchesAny(entry string, catalog []core.ModelSelector) bool {
	return slices.ContainsFunc(catalog, func(selector core.ModelSelector) bool {
		return users.Matches([]string{entry}, selector)
	})
}

type updateAuthKeyNameRequest struct {
	Name string `json:"name"`
}

// UpdateAuthKeyName handles PUT /admin/auth-keys/:id/name. The name is
// trimmed, must not be empty, and need not be unique.
func (h *Handler) UpdateAuthKeyName(c *echo.Context) error {
	var req updateAuthKeyNameRequest
	return h.updateAuthKey(c, &req, func(ctx context.Context, id string) (*authkeys.View, error) {
		return h.authKeys.UpdateName(ctx, id, req.Name)
	})
}

type updateAuthKeyLabelsRequest struct {
	Labels []string `json:"labels"`
}

// UpdateAuthKeyLabels handles PUT /admin/auth-keys/:id/labels. The request
// labels replace the key's labels; an empty list clears them.
func (h *Handler) UpdateAuthKeyLabels(c *echo.Context) error {
	var req updateAuthKeyLabelsRequest
	return h.updateAuthKey(c, &req, func(ctx context.Context, id string) (*authkeys.View, error) {
		return h.authKeys.UpdateLabels(ctx, id, req.Labels)
	})
}

type updateAuthKeyAllowedModelsRequest struct {
	// Pointer so an omitted or null value is rejected instead of being
	// treated as an implicit clear of a restricted key.
	AllowedModels *[]string `json:"allowed_models"`
}

// UpdateAuthKeyAllowedModels handles PUT /admin/auth-keys/:id/allowed-models.
// The request selectors replace the key's model allowlist; an explicit empty
// list lifts the key-level restriction (user-path policies still apply).
func (h *Handler) UpdateAuthKeyAllowedModels(c *echo.Context) error {
	var req updateAuthKeyAllowedModelsRequest
	return h.updateAuthKey(c, &req, func(ctx context.Context, id string) (*authkeys.View, error) {
		if req.AllowedModels == nil {
			return nil, validation.NewError("allowed_models is required", nil)
		}
		allowedModels, err := h.normalizeAllowedModels(*req.AllowedModels)
		if err != nil {
			return nil, err
		}
		if err := h.requireAllowedModelsWithinCaller(c, allowedModels); err != nil {
			return nil, err
		}
		return h.authKeys.UpdateAllowedModels(ctx, id, allowedModels)
	})
}

// normalizeAllowedModels canonicalizes model selectors against the provider
// catalog when the users service is available, and syntactically otherwise.
func (h *Handler) normalizeAllowedModels(raw []string) ([]string, error) {
	if h.users == nil {
		return authkeys.NormalizeAllowedModels(raw), nil
	}
	allowed, err := h.users.NormalizeAllowedModels(raw)
	if err != nil {
		return nil, core.NewInvalidRequestError(err.Error(), err)
	}
	return allowed, nil
}

type updateAuthKeyDashboardAccessRequest struct {
	// Pointer so an omitted or null value is rejected instead of being
	// treated as an implicit revoke.
	DashboardAccess *bool `json:"dashboard_access"`
}

// UpdateAuthKeyDashboardAccess handles PUT /admin/auth-keys/:id/dashboard-access.
// It grants or revokes the key's access to the admin API and dashboard.
func (h *Handler) UpdateAuthKeyDashboardAccess(c *echo.Context) error {
	var req updateAuthKeyDashboardAccessRequest
	return h.updateAuthKey(c, &req, func(ctx context.Context, id string) (*authkeys.View, error) {
		if req.DashboardAccess == nil {
			return nil, validation.NewError("dashboard_access is required", nil)
		}
		return h.authKeys.UpdateDashboardAccess(ctx, id, *req.DashboardAccess)
	})
}

type updateAuthKeyPassthroughAccessRequest struct {
	// Pointer so an omitted or null value is rejected instead of being
	// treated as an implicit revoke.
	PassthroughAccess *bool `json:"passthrough_access"`
}

// UpdateAuthKeyPassthroughAccess handles PUT
// /admin/auth-keys/:id/passthrough-access. It grants or revokes the key's
// access to the provider passthrough routes.
func (h *Handler) UpdateAuthKeyPassthroughAccess(c *echo.Context) error {
	var req updateAuthKeyPassthroughAccessRequest
	return h.updateAuthKey(c, &req, func(ctx context.Context, id string) (*authkeys.View, error) {
		if req.PassthroughAccess == nil {
			return nil, validation.NewError("passthrough_access is required", nil)
		}
		if err := requirePassthroughGrantScope(c, *req.PassthroughAccess); err != nil {
			return nil, err
		}
		return h.authKeys.UpdatePassthroughAccess(ctx, id, *req.PassthroughAccess)
	})
}

// requirePassthroughGrantScope lets only global credentials grant passthrough
// access: a passthrough key reaches the whole shared provider account, past
// any user-path scope. Scoped credentials may still revoke it.
func requirePassthroughGrantScope(c *echo.Context, grant bool) error {
	if grant && !requestScope(c).Global() {
		return scopeDeniedError()
	}
	return nil
}

// requireAllowedModelsWithinCaller keeps a credential that is itself limited
// to a model allowlist from issuing broader keys: every selector in the
// target allowlist must permit only models the caller's own allowlist
// permits, and an empty target allowlist counts as every model. A virtual
// model may route anywhere, now or after an edit, so only a caller whose own
// list names it, or allows every model, may grant it.
func (h *Handler) requireAllowedModelsWithinCaller(c *echo.Context, allowedModels []string) error {
	callerModels := core.GetCredentialAllowedModels(c.Request().Context())
	if len(callerModels) == 0 {
		return nil
	}
	if len(allowedModels) == 0 {
		// An empty allowlist is unrestricted: only a caller allowed every
		// model may grant it.
		allowedModels = []string{"/"}
	}
	for _, model := range allowedModels {
		covered := users.Covers(callerModels, model)
		if h.virtualModels != nil && h.virtualModels.IsVirtualModel(model) {
			covered = users.Covers(callerModels, "/") || users.Names(callerModels, model)
		}
		if !covered {
			return allowedModelsOutOfScopeError()
		}
	}
	return nil
}

func allowedModelsOutOfScopeError() error {
	return core.NewPermissionError("allowed_models must not permit models outside the credential's own allowed models").
		WithCode(codeAllowedModelsOutOfScope)
}

// requireNotOwnAuthKey stops a managed key from changing its own name,
// labels, model allowlist, or access flags, so it cannot lift restrictions placed on
// it. Deactivating itself stays allowed.
func requireNotOwnAuthKey(c *echo.Context, id string) error {
	if own := core.GetAuthKeyID(c.Request().Context()); own != "" && own == id {
		return core.NewPermissionError("an API key cannot change its own settings").WithCode(codeAuthKeySelfUpdate)
	}
	return nil
}

// updateAuthKey handles the shared shape of the PUT /admin/auth-keys/:id/*
// endpoints: bind the request into req, run the update, and render the
// updated view.
func (h *Handler) updateAuthKey(c *echo.Context, req any, update func(ctx context.Context, id string) (*authkeys.View, error)) error {
	if h.authKeys == nil {
		return handleError(c, featureUnavailableError("auth keys feature is unavailable"))
	}

	id := strings.TrimSpace(c.Param("id"))
	if id == "" {
		return handleError(c, core.NewInvalidRequestError("auth key id is required", nil))
	}

	if err := c.Bind(req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	if err := h.requireAuthKeyInScope(c, id); err != nil {
		return handleError(c, err)
	}
	if err := requireNotOwnAuthKey(c, id); err != nil {
		return handleError(c, err)
	}

	view, err := update(c.Request().Context(), id)
	if err != nil {
		if errors.Is(err, authkeys.ErrNotFound) {
			return handleError(c, core.NewNotFoundError("auth key not found: "+id))
		}
		return handleError(c, authKeyWriteError(err))
	}
	return c.JSON(http.StatusOK, view)
}

// DeactivateAuthKey handles POST /admin/auth-keys/:id/deactivate
func (h *Handler) DeactivateAuthKey(c *echo.Context) error {
	return h.authKeyStateChange(c, func(ctx context.Context, id string) error {
		return h.authKeys.Deactivate(ctx, id)
	}, authKeyWriteError)
}

// DeleteAuthKey handles DELETE /admin/auth-keys/:id and answers 204. What it
// does follows API_KEY_DELETION_POLICY: soft deactivates the key, soft-and-hide
// also hides it from listings, and hard removes it once it is inactive (409
// auth_key_active otherwise). Request logs and usage are never touched.
func (h *Handler) DeleteAuthKey(c *echo.Context) error {
	return h.authKeyStateChange(c, func(ctx context.Context, id string) error {
		key, err := h.authKeys.Delete(ctx, id)
		if err != nil {
			return err
		}
		logAuthKeyDeletion(c, key, h.authKeys.DeletionPolicy())
		return nil
	}, authKeyDeleteError)
}

// logAuthKeyDeletion records who hid or removed which key, since the dashboard
// no longer shows it afterwards. A soft deletion only deactivates, so it is not
// logged here. Only identifying fields are named: never the secret hash or the
// redacted token.
func logAuthKeyDeletion(c *echo.Context, key authkeys.AuthKey, policy authkeys.DeletionPolicy) {
	if policy != authkeys.DeletionPolicySoftAndHide && policy != authkeys.DeletionPolicyHard {
		return
	}
	ctx := c.Request().Context()
	attrs := []any{
		"auth_key_id", key.ID,
		"auth_key_name", key.Name,
		"user_path", key.UserPath,
		"deletion_policy", string(policy),
	}
	if scope := requestScope(c); scope.Global() {
		attrs = append(attrs, "admin_scope", "global")
	} else {
		attrs = append(attrs, "admin_scope", "user_path", "admin_user_path", scope.UserPath)
	}
	if callerKeyID := core.GetAuthKeyID(ctx); callerKeyID != "" {
		attrs = append(attrs, "admin_auth_key_id", callerKeyID)
	}
	if requestID := strings.TrimSpace(core.GetRequestID(ctx)); requestID != "" {
		attrs = append(attrs, "request_id", requestID)
	}
	slog.Info("auth key deleted", attrs...)
}

// authKeyStateChange runs change on the key the :id path parameter names,
// once the key is in the caller's scope, and answers 204.
func (h *Handler) authKeyStateChange(c *echo.Context, change func(context.Context, string) error, writeError func(error) error) error {
	var unavailableErr error
	var run func(context.Context, string) error
	if h.authKeys == nil {
		unavailableErr = featureUnavailableError("auth keys feature is unavailable")
	} else {
		run = func(ctx context.Context, id string) error {
			if err := h.requireAuthKeyInScope(c, id); err != nil {
				return err
			}
			return change(ctx, id)
		}
	}
	return deactivateByID(c, unavailableErr, "auth key", authkeys.ErrNotFound, "auth key not found: ", run, writeError)
}

func authKeyDeleteError(err error) error {
	if errors.Is(err, authkeys.ErrActive) {
		return core.NewInvalidRequestErrorWithStatus(http.StatusConflict, err.Error(), err).WithCode(codeAuthKeyActive)
	}
	return authKeyWriteError(err)
}

// requireAuthKeyInScope hides keys bound outside the caller's scope behind
// the same not-found error an unknown id produces. Global scopes skip the
// lookup so a missing key still surfaces from the update itself.
func (h *Handler) requireAuthKeyInScope(c *echo.Context, id string) error {
	scope := requestScope(c)
	if scope.Global() {
		return nil
	}
	view, err := h.authKeys.View(id)
	if err != nil || !scope.Allows(view.UserPath) {
		return core.NewNotFoundError("auth key not found: " + id)
	}
	return nil
}
