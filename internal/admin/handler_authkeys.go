package admin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/apiaccess"
	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/users"
	"github.com/enterpilot/gomodel/internal/validation"
)

type createAuthKeyRequest struct {
	Name          string   `json:"name"`
	Description   string   `json:"description,omitempty"`
	UserPath      string   `json:"user_path,omitempty"`
	Labels        []string `json:"labels,omitempty"`
	AllowedModels []string `json:"allowed_models,omitempty"`
	// APIAccess lists the endpoints the key may call: route groups and
	// endpoint patterns. Omitted or empty means "standard".
	APIAccess []string `json:"api_access,omitempty"`
	// DashboardAccess and PassthroughAccess predate APIAccess; true adds the
	// "admin" or "passthrough" group to it.
	DashboardAccess   bool       `json:"dashboard_access,omitempty"`
	PassthroughAccess bool       `json:"passthrough_access,omitempty"`
	ExpiresAt         *time.Time `json:"expires_at,omitempty"`
}

// apiAccess returns the canonical API access the request asks for: its list,
// plus the groups its two flags name.
func (r createAuthKeyRequest) apiAccess() ([]string, error) {
	access, err := authkeys.NormalizeAPIAccess(r.APIAccess)
	if err != nil {
		return nil, authKeyWriteError(err)
	}
	if r.PassthroughAccess {
		access = apiaccess.Grant(access, apiaccess.Passthrough)
	}
	if r.DashboardAccess {
		access = apiaccess.Grant(access, apiaccess.Admin)
	}
	return access, nil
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
	// APIAccessLimits lists the API access lists of the user paths the key
	// is under, root first. A request with the key must pass each of them as
	// well as the key's own list.
	APIAccessLimits []users.APIAccessLimit `json:"api_access_limits,omitempty"`
	// LastUsedAvailable reports whether the last-used lookup ran successfully
	// for this response (even when it found no entries). Without it the
	// dashboard cannot tell "the request log has nothing for this key" from "request log data
	// was unavailable".
	LastUsedAvailable bool `json:"last_used_available,omitempty"`
}

func (h *Handler) ListAuthKeys(c *echo.Context) error {
	if h.authKeys == nil {
		return handleError(c, featureUnavailableError("auth keys feature is unavailable"))
	}
	views := h.authKeys.ListViews()
	catalog := h.userCatalog()
	scope := requestScope(c)
	response := make([]authKeyResponse, 0, len(views))
	keyIDs := make([]string, 0, len(views))
	byID := make(map[string]*authKeyResponse, len(views))
	for _, view := range views {
		if !scope.Allows(view.UserPath) {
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
		if h.users != nil {
			row.Restricted = row.Restricted || len(h.users.Constraints(view.UserPath)) > 0
			row.APIAccessLimits = h.users.APIAccessLimits(view.UserPath)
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
	if err := h.requireExpiresAtWithinCaller(c, req.ExpiresAt); err != nil {
		return handleError(c, err)
	}
	access, err := req.apiAccess()
	if err != nil {
		return handleError(c, err)
	}
	if err := requireAPIAccessGrant(c, userPath, nil, access); err != nil {
		return handleError(c, err)
	}
	if err := h.requireAPIAccessWithinCaller(c, nil, access); err != nil {
		return handleError(c, err)
	}

	keyReq := ext.KeyRequest{
		Name:          req.Name,
		Description:   req.Description,
		UserPath:      userPath,
		Labels:        req.Labels,
		AllowedModels: allowedModels,
		APIAccess:     access,
		ExpiresAt:     req.ExpiresAt,
	}
	if who, ok := ext.AuthenticationFromContext(c.Request().Context()); ok && h.keyPolicy != nil {
		h.keyPolicyMu.Lock()
		defer h.keyPolicyMu.Unlock()

		writeScope := requestScope(c)
		whoPath := strings.TrimSpace(who.UserPath)
		views := h.authKeys.ListViews()
		existing := make([]ext.KeyInfo, 0, len(views))
		for _, v := range views {
			if !writeScope.Allows(v.UserPath) && (whoPath == "" || !core.UserPathContains(whoPath, v.UserPath)) {
				continue
			}
			var expiresAt *time.Time
			if v.ExpiresAt != nil {
				copied := *v.ExpiresAt
				expiresAt = &copied
			}
			existing = append(existing, ext.KeyInfo{
				ID:        v.ID,
				Name:      v.Name,
				UserPath:  v.UserPath,
				Enabled:   v.Enabled && v.DeactivatedAt == nil,
				ExpiresAt: expiresAt,
			})
		}
		approved, authErr := h.keyPolicy.AuthorizeKey(c.Request().Context(), who, keyReq, existing)
		if authErr != nil {
			if _, isGatewayErr := errors.AsType[*core.GatewayError](authErr); isGatewayErr {
				return handleError(c, authErr)
			}
			return handleError(c, core.NewPermissionError(authErr.Error()).WithCode("key_policy_denied"))
		}
		approvedPath, pathErr := scopedUserPath(c, "user_path", approved.UserPath)
		if pathErr != nil {
			return handleError(c, pathErr)
		}
		approvedModels, modelsErr := h.normalizeAllowedModels(approved.AllowedModels)
		if modelsErr != nil {
			return handleError(c, modelsErr)
		}
		if scopeErr := h.requireAllowedModelsWithinCaller(c, approvedModels); scopeErr != nil {
			return handleError(c, scopeErr)
		}
		if expErr := h.requireExpiresAtWithinCaller(c, approved.ExpiresAt); expErr != nil {
			return handleError(c, expErr)
		}
		approvedAccess, accessErr := authkeys.NormalizeAPIAccess(approved.APIAccess)
		if accessErr != nil {
			return handleError(c, authKeyWriteError(accessErr))
		}
		if grantErr := requireAPIAccessGrant(c, approvedPath, nil, approvedAccess); grantErr != nil {
			return handleError(c, grantErr)
		}
		if accessScopeErr := h.requireAPIAccessWithinCaller(c, nil, approvedAccess); accessScopeErr != nil {
			return handleError(c, accessScopeErr)
		}
		keyReq = ext.KeyRequest{
			Name:          approved.Name,
			Description:   approved.Description,
			UserPath:      approvedPath,
			Labels:        approved.Labels,
			AllowedModels: approvedModels,
			APIAccess:     approvedAccess,
			ExpiresAt:     approved.ExpiresAt,
		}
	}

	issued, err := h.authKeys.Create(c.Request().Context(), authkeys.CreateInput{
		Name:          keyReq.Name,
		Description:   keyReq.Description,
		UserPath:      keyReq.UserPath,
		Labels:        keyReq.Labels,
		AllowedModels: keyReq.AllowedModels,
		APIAccess:     keyReq.APIAccess,
		ExpiresAt:     keyReq.ExpiresAt,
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
	access, err := req.apiAccess()
	if err != nil {
		return handleError(c, err)
	}
	// A disabled import only deactivates an existing key, which any key may
	// do, itself included. Any other import creates or rewrites a key: it
	// must stay within the caller's models, expiration, and API access.
	if req.Enabled == nil || *req.Enabled {
		if err := h.requireAllowedModelsWithinCaller(c, allowedModels); err != nil {
			return handleError(c, err)
		}
		if err := h.requireExpiresAtWithinCaller(c, req.ExpiresAt); err != nil {
			return handleError(c, err)
		}
		if err := requireAPIAccessGrant(c, req.UserPath, nil, access); err != nil {
			return handleError(c, err)
		}
		if err := h.requireAPIAccessWithinCaller(c, nil, access); err != nil {
			return handleError(c, err)
		}
	}
	// Importing a token again updates the key stored under its hash, so that
	// key must not be the caller. The update keeps the API access the key
	// has and moves it to the path in the request, so the access it ends up
	// with counts, not only what the request names: otherwise moving a
	// subtree's dashboard key to "/" would make it a gateway admin. The
	// service asks at the write, with the key as stored, because the key may
	// be one another instance imported that this one has not loaded yet.
	var refused error
	authorizeUpdate := func(existing authkeys.AuthKey) error {
		if refused = requireNotOwnAuthKey(c, existing.ID); refused == nil {
			combined := slices.Concat(access, existing.APIAccess)
			if refused = requireAPIAccessGrant(c, req.UserPath, nil, combined); refused == nil {
				refused = h.requireAPIAccessWithinCaller(c, nil, combined)
			}
		}
		return refused
	}

	view, outcome, err := h.authKeys.Import(c.Request().Context(), authkeys.ImportInput{
		Name:            req.Name,
		Description:     req.Description,
		UserPath:        req.UserPath,
		Labels:          req.Labels,
		AllowedModels:   allowedModels,
		APIAccess:       access,
		ExpiresAt:       req.ExpiresAt,
		ImportedFrom:    req.ImportedFrom,
		SecretHash:      req.SecretHash,
		RedactedValue:   req.RedactedValue,
		Disabled:        req.Enabled != nil && !*req.Enabled,
		AuthorizeUpdate: authorizeUpdate,
	})
	if refused != nil {
		return handleError(c, refused)
	}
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

type updateAuthKeyAPIAccessRequest struct {
	// Pointer so an omitted or null value is rejected instead of being
	// treated as a reset to the standard access.
	APIAccess *[]string `json:"api_access"`
	// ExpectedAPIAccess, when sent, is the list the caller is editing, as
	// the key returned it: the write is refused if the key holds another by
	// now.
	ExpectedAPIAccess *[]string `json:"expected_api_access"`
}

// UpdateAuthKeyAPIAccess handles PUT /admin/auth-keys/:id/api-access. The
// request entries replace the key's API access; an explicit empty list resets
// it to "standard". A change to the key's privileged entries needs
// keys:grant_access besides the route's keys:write.
//
// The list is replaced as a whole, so a caller that edits the one it read
// sends that one as expected_api_access and gets 409 api_access_changed
// instead of writing back an entry someone else removed in between.
func (h *Handler) UpdateAuthKeyAPIAccess(c *echo.Context) error {
	var req updateAuthKeyAPIAccessRequest
	return h.updateAuthKey(c, &req, func(ctx context.Context, id string) (*authkeys.View, error) {
		if req.APIAccess == nil {
			return nil, validation.NewError("api_access is required", nil)
		}
		access, err := authkeys.NormalizeAPIAccess(*req.APIAccess)
		if err != nil {
			return nil, err
		}
		inScope := authKeyInScope(c)
		return h.authKeys.UpdateAPIAccess(ctx, id, access, func(key authkeys.AuthKey) error {
			if err := inScope(key); err != nil {
				return err
			}
			if req.ExpectedAPIAccess != nil && !slices.Equal(key.APIAccess, *req.ExpectedAPIAccess) {
				return authkeys.ErrAPIAccessChanged
			}
			if err := requireAPIAccessGrant(c, key.UserPath, key.APIAccess, access); err != nil {
				return err
			}
			return h.requireAPIAccessWithinCaller(c, key.APIAccess, access)
		})
	})
}

type updateAuthKeyDashboardAccessRequest struct {
	// Pointer so an omitted or null value is rejected instead of being
	// treated as an implicit revoke.
	DashboardAccess *bool `json:"dashboard_access"`
}

// UpdateAuthKeyDashboardAccess handles PUT /admin/auth-keys/:id/dashboard-access.
// It grants or revokes the key's access to the admin API and dashboard by
// adding or removing the "admin" group of its API access.
func (h *Handler) UpdateAuthKeyDashboardAccess(c *echo.Context) error {
	var req updateAuthKeyDashboardAccessRequest
	return h.updateAuthKey(c, &req, func(ctx context.Context, id string) (*authkeys.View, error) {
		if req.DashboardAccess == nil {
			return nil, validation.NewError("dashboard_access is required", nil)
		}
		inScope := authKeyInScope(c)
		return h.authKeys.UpdateDashboardAccess(ctx, id, *req.DashboardAccess, func(key authkeys.AuthKey) error {
			if err := inScope(key); err != nil {
				return err
			}
			if *req.DashboardAccess {
				return h.requireAPIAccessWithinCaller(c, nil, []string{string(apiaccess.Admin)})
			}
			return nil
		})
	})
}

type updateAuthKeyPassthroughAccessRequest struct {
	// Pointer so an omitted or null value is rejected instead of being
	// treated as an implicit revoke.
	PassthroughAccess *bool `json:"passthrough_access"`
}

// UpdateAuthKeyPassthroughAccess handles PUT
// /admin/auth-keys/:id/passthrough-access. It grants the key the provider
// passthrough routes by adding the "passthrough" group to its API access, or
// revokes them by removing the group and every pattern under /p.
func (h *Handler) UpdateAuthKeyPassthroughAccess(c *echo.Context) error {
	var req updateAuthKeyPassthroughAccessRequest
	return h.updateAuthKey(c, &req, func(ctx context.Context, id string) (*authkeys.View, error) {
		if req.PassthroughAccess == nil {
			return nil, validation.NewError("passthrough_access is required", nil)
		}
		if err := requirePassthroughGrantScope(c, *req.PassthroughAccess); err != nil {
			return nil, err
		}
		inScope := authKeyInScope(c)
		return h.authKeys.UpdatePassthroughAccess(ctx, id, *req.PassthroughAccess, func(key authkeys.AuthKey) error {
			if err := inScope(key); err != nil {
				return err
			}
			if *req.PassthroughAccess {
				return h.requireAPIAccessWithinCaller(c, nil, []string{string(apiaccess.Passthrough)})
			}
			return nil
		})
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

// requireAPIAccessGrant checks a write that takes a key at userPath from the
// API access before to after; a new key has no before. Entries that reach
// only model endpoints are the route's keys:write to give and take. A write
// that adds or removes a privileged entry, the admin group or anything that
// reaches a passthrough route, also needs keys:grant_access over the key's
// user path: such a key is an admin of that subtree, or reaches the provider
// account. Adding passthrough reach needs it over the whole gateway, from a
// credential that is not scoped to a user path, because the provider account
// is shared past any user path.
func requireAPIAccessGrant(c *echo.Context, userPath string, before, after []string) error {
	added, removed := apiaccess.PrivilegedChange(before, after)
	if slices.ContainsFunc(added, apiaccess.ReachesPassthrough) {
		if err := requirePassthroughGrantScope(c, true); err != nil {
			return err
		}
		return requirePermissionOver(c, ext.AdminKeysGrantAccess, "")
	}
	if len(added) > 0 || removed {
		return requirePermissionOver(c, ext.AdminKeysGrantAccess, userPath)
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

// requireExpiresAtWithinCaller keeps a managed key with an expiration deadline
// from minting or importing keys that never expire or outlive its own deadline.
func (h *Handler) requireExpiresAtWithinCaller(c *echo.Context, expiresAt *time.Time) error {
	ctx := c.Request().Context()
	callerID := core.GetAuthKeyID(ctx)
	if callerID == "" {
		return nil
	}
	limit := core.GetAuthKeyExpiresAt(ctx)
	if h.authKeys != nil {
		if caller, err := h.authKeys.View(callerID); err == nil && caller.ExpiresAt != nil {
			if limit == nil || caller.ExpiresAt.Before(*limit) {
				limit = caller.ExpiresAt
			}
		}
	}
	if limit == nil {
		return nil
	}
	maxExpiresAt := limit.UTC().Truncate(time.Second)
	if expiresAt == nil || expiresAt.UTC().Truncate(time.Second).After(maxExpiresAt) {
		return authKeyExpirationOutOfScopeError(maxExpiresAt)
	}
	return nil
}

func authKeyExpirationOutOfScopeError(maxExpiresAt time.Time) error {
	return core.NewPermissionError(
		fmt.Sprintf("expires_at must be set and must not exceed the credential's own expiration (%s)", maxExpiresAt.Format(time.RFC3339)),
	).WithCode(codeAuthKeyExpirationOutOfScope)
}

// requireAPIAccessWithinCaller keeps a managed key from granting API access
// entries outside its own API access. On updates, entries already held on
// before may be kept or narrowed even when the caller itself does not hold
// them, so a restricted admin key can still revoke broader entries.
func (h *Handler) requireAPIAccessWithinCaller(c *echo.Context, before, after []string) error {
	ctx := c.Request().Context()
	callerID := core.GetAuthKeyID(ctx)
	if callerID == "" {
		return nil
	}
	if ctxAccess, ok := core.GetAuthKeyAPIAccess(ctx); ok {
		if !apiaccess.Covers(slices.Concat(ctxAccess, before), after) {
			return apiAccessOutOfScopeError()
		}
	}
	if h.authKeys != nil {
		if caller, err := h.authKeys.View(callerID); err == nil {
			if !apiaccess.Covers(slices.Concat(caller.APIAccess, before), after) {
				return apiAccessOutOfScopeError()
			}
		}
	}
	return nil
}

func apiAccessOutOfScopeError() error {
	return core.NewPermissionError("api_access must not grant endpoints outside the credential's own api_access").
		WithCode(codeAPIAccessOutOfScope)
}

// requireNotOwnAuthKey stops a managed key from changing its own name,
// labels, model allowlist, or API access, so it cannot lift restrictions placed on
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
	// An import running alongside may have moved the key out of the caller's
	// scope; the write stands, but its new place is not the caller's to see.
	if view != nil && !requestScope(c).Allows(view.UserPath) {
		return handleError(c, core.NewNotFoundError("auth key not found: "+id))
	}
	return c.JSON(http.StatusOK, view)
}

// DeactivateAuthKey handles POST /admin/auth-keys/:id/deactivate. The key
// stops authenticating; the deletion policy (API_KEY_DELETION_POLICY) decides
// whether its record is kept or removed.
func (h *Handler) DeactivateAuthKey(c *echo.Context) error {
	var unavailableErr error
	var deactivate func(context.Context, string) error
	if h.authKeys == nil {
		unavailableErr = featureUnavailableError("auth keys feature is unavailable")
	} else {
		deactivate = func(ctx context.Context, id string) error {
			if err := h.requireAuthKeyInScope(c, id); err != nil {
				return err
			}
			return h.authKeys.Delete(ctx, id)
		}
	}
	return deactivateByID(c, unavailableErr, "auth key", authkeys.ErrNotFound, "auth key not found: ", deactivate, authKeyWriteError)
}

// authKeyInScope is the check an API access write runs on the key it is
// about to change: a key outside the caller's scope is not found. It runs
// again when another instance moved the key since this one last read it.
func authKeyInScope(c *echo.Context) func(authkeys.AuthKey) error {
	scope := requestScope(c)
	return func(key authkeys.AuthKey) error {
		if !scope.Allows(key.UserPath) {
			return authkeys.ErrNotFound
		}
		return nil
	}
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
