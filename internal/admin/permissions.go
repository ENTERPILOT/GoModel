package admin

import (
	"context"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
)

// Admin permissions. Every admin route declares the permission it needs (see
// routes.go). The master key and managed API keys hold all of them over their
// scope, as do extension identities without an ext.AdminAccess, so for those
// credentials a permission check never fails and only the scope rules of
// scope.go apply.
//
// An extension identity that carries an ext.AdminAccess holds only the
// permissions it lists, each over its own subtree. The check replaces the
// request's access scope with that subtree, so the handlers' scope rules then
// apply to the reach the permission was granted over.

const (
	codeAdminPermissionDenied    = "admin_permission_denied"
	adminPermissionDeniedMessage = "this identity lacks the admin permission "
)

func permissionDeniedError(permission ext.AdminPermission) error {
	return core.NewPermissionError(adminPermissionDeniedMessage + string(permission)).WithCode(codeAdminPermissionDenied)
}

// restrictedAdminAccess returns the admin access of an extension identity
// that carries one. Every other credential reports false.
func restrictedAdminAccess(ctx context.Context) (*ext.AdminAccess, bool) {
	authentication, ok := ext.AuthenticationFromContext(ctx)
	if !ok || authentication.AdminAccess == nil {
		return nil, false
	}
	return authentication.AdminAccess, true
}

// grantedScope returns the subtree a restricted identity holds permission
// over. A grant whose path is empty or malformed is no grant: an empty path
// would otherwise read as the global scope.
func grantedScope(access *ext.AdminAccess, permission ext.AdminPermission) (core.AccessScope, bool) {
	raw, ok := access.Grants[permission]
	if !ok {
		return core.AccessScope{}, false
	}
	userPath, err := core.NormalizeUserPath(raw)
	if err != nil || userPath == "" {
		return core.AccessScope{}, false
	}
	return core.AccessScope{UserPath: userPath}, true
}

// authorize checks permission for the request's credential. For a restricted
// identity it returns a context whose access scope is the subtree the
// permission is held over; for every other credential it returns ctx as is.
func authorize(ctx context.Context, permission ext.AdminPermission) (context.Context, error) {
	access, restricted := restrictedAdminAccess(ctx)
	if !restricted {
		return ctx, nil
	}
	scope, ok := grantedScope(access, permission)
	if !ok {
		return ctx, permissionDeniedError(permission)
	}
	return core.WithAccessScope(ctx, scope), nil
}

// RequirePermission admits credentials that hold permission and scopes the
// request to the subtree it is held over.
func RequirePermission(permission ext.AdminPermission) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			ctx, err := authorize(c.Request().Context(), permission)
			if err != nil {
				return handleError(c, err)
			}
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	}
}

// RequireGlobalPermission is RequirePermission for a gateway-wide endpoint:
// the permission must be held over the whole gateway, and credentials scoped
// to a user path get 403 admin_scope_denied as before.
func RequireGlobalPermission(permission ext.AdminPermission) echo.MiddlewareFunc {
	requirePermission, requireGlobal := RequirePermission(permission), RequireGlobalScope()
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return requirePermission(requireGlobal(next))
	}
}

// RequirePermissions admits credentials that hold every listed permission
// and scopes the request to the subtree they all cover: the narrowest one.
// Permissions held over subtrees that do not contain one another share no
// path, so the request is refused.
func RequirePermissions(first ext.AdminPermission, rest ...ext.AdminPermission) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			ctx, err := authorizeAll(c.Request().Context(), append([]ext.AdminPermission{first}, rest...))
			if err != nil {
				return handleError(c, err)
			}
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	}
}

func authorizeAll(ctx context.Context, permissions []ext.AdminPermission) (context.Context, error) {
	access, restricted := restrictedAdminAccess(ctx)
	if !restricted {
		return ctx, nil
	}
	var common core.AccessScope
	for i, permission := range permissions {
		scope, ok := grantedScope(access, permission)
		switch {
		case !ok:
			return ctx, permissionDeniedError(permission)
		case i == 0 || common.Allows(scope.UserPath):
			common = scope
		case !scope.Allows(common.UserPath):
			return ctx, permissionDeniedError(permission)
		}
	}
	return core.WithAccessScope(ctx, common), nil
}

// RequireExtensionRoutePermission guards admin routes an extension registers:
// a restricted identity needs settings:read for a read and settings:write for
// anything else, over the whole gateway. Other credentials are unaffected, so
// an extension route keeps the authorization it had.
func RequireExtensionRoutePermission() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			ctx := c.Request().Context()
			access, restricted := restrictedAdminAccess(ctx)
			if !restricted {
				return next(c)
			}
			permission := ext.AdminSettingsWrite
			if method := c.Request().Method; method == http.MethodGet || method == http.MethodHead {
				permission = ext.AdminSettingsRead
			}
			scope, ok := grantedScope(access, permission)
			if !ok {
				return handleError(c, permissionDeniedError(permission))
			}
			if !scope.Global() {
				return handleError(c, scopeDeniedError())
			}
			c.SetRequest(c.Request().WithContext(core.WithAccessScope(ctx, scope)))
			return next(c)
		}
	}
}

// requirePermissionOver checks a second permission inside a handler, for an
// action on userPath that the route's own permission does not cover. An
// empty userPath is the gateway itself, which only a grant on "/" reaches.
func requirePermissionOver(c *echo.Context, permission ext.AdminPermission, userPath string) error {
	access, restricted := restrictedAdminAccess(c.Request().Context())
	if !restricted {
		return nil
	}
	scope, ok := grantedScope(access, permission)
	if !ok {
		return permissionDeniedError(permission)
	}
	// Grants hold canonical paths, so compare the canonical form of the
	// target: "team/alpha" is the stored "/team/alpha".
	canonical, err := core.NormalizeUserPath(userPath)
	if err != nil || !scope.Allows(canonical) {
		return permissionDeniedError(permission)
	}
	return nil
}

// respondAsReader answers a write with the list its GET endpoint returns. A
// restricted identity may hold the write permission without the read one, or
// over a wider subtree, so the list is built under the read grant and left
// out, with 204, when there is none: a write must not show what the GET
// would refuse.
func respondAsReader(c *echo.Context, permission ext.AdminPermission, list echo.HandlerFunc) error {
	ctx := c.Request().Context()
	access, restricted := restrictedAdminAccess(ctx)
	if !restricted {
		return list(c)
	}
	scope, ok := grantedScope(access, permission)
	if !ok {
		return c.NoContent(http.StatusNoContent)
	}
	c.SetRequest(c.Request().WithContext(core.WithAccessScope(ctx, scope)))
	return list(c)
}

// adminPermissionGrants reports a restricted identity's usable grants for
// GET /admin/access, with canonical paths.
func adminPermissionGrants(access *ext.AdminAccess) map[string]string {
	grants := make(map[string]string, len(access.Grants))
	for permission := range access.Grants {
		if scope, ok := grantedScope(access, permission); ok && permission.Known() {
			grants[string(permission)] = scope.UserPath
		}
	}
	return grants
}
