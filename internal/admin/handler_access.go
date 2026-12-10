package admin

import (
	"net/http"

	"github.com/labstack/echo/v5"
)

const (
	accessScopeGlobal   = "global"
	accessScopeUserPath = "user_path"
)

// accessResponse describes how far the caller's admin credential reaches.
type accessResponse struct {
	// Scope is "global" for the master key and unscoped credentials, or
	// "user_path" for a credential confined to one user-path subtree.
	Scope string `json:"scope"`
	// UserPath is the subtree root of a user_path-scoped credential.
	UserPath string `json:"user_path,omitempty"`
	// Role names the permission set of an identity limited to one, such as
	// an SSO login with a role.
	Role string `json:"role,omitempty"`
	// Permissions is set only for an identity limited to named permissions:
	// each one it holds, mapped to the user path it is held over ("/" for
	// the whole gateway). They replace Scope for the endpoints they govern.
	// When absent, the credential holds every permission over Scope; an
	// identity that holds none reports an empty object, hence omitzero.
	Permissions map[string]string `json:"permissions,omitzero"`
}

// Access handles GET /admin/access.
//
// @Summary      Describe the caller's admin scope
// @Description  Reports whether the credential administers the whole gateway
// @Description  or only one user-path subtree, and which admin permissions it
// @Description  is limited to, so clients can adapt what they offer before
// @Description  hitting endpoints that would refuse them.
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Success      200  {object}  accessResponse
// @Failure      401  {object}  core.GatewayError
// @Router       /admin/access [get]
func (h *Handler) Access(c *echo.Context) error {
	response := accessResponse{Scope: accessScopeGlobal}
	if scope := requestScope(c); !scope.Global() {
		response.Scope, response.UserPath = accessScopeUserPath, scope.UserPath
	}
	if access, restricted := restrictedAdminAccess(c.Request().Context()); restricted {
		response.Role = access.Role
		response.Permissions = adminPermissionGrants(access)
	}
	return c.JSON(http.StatusOK, response)
}
