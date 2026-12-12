package ext

import (
	"maps"
	"slices"
)

// AdminPermission names one thing an identity may do in the admin API, as
// "<area>:<action>". Core declares one on every admin route.
type AdminPermission string

// Admin permissions. A read permission covers the GET endpoints of its area
// and a write permission the endpoints that change it; holding write does not
// imply read.
const (
	AdminUsageRead  AdminPermission = "usage:read"
	AdminUsageWrite AdminPermission = "usage:write" // recalculate stored prices

	// AdminRequestLogsRead covers request log lists, sessions, and stats,
	// which carry no bodies. AdminRequestBodiesRead covers what does: an
	// entry's detail, its conversation, stored media, and the live log.
	AdminRequestLogsRead   AdminPermission = "request_logs:read"
	AdminRequestBodiesRead AdminPermission = "request_bodies:read"

	AdminKeysRead  AdminPermission = "keys:read"
	AdminKeysWrite AdminPermission = "keys:write"
	// AdminKeysGrantAccess is needed, with AdminKeysWrite, to give a key
	// admin or passthrough access, or to take it away: any write that changes
	// the privileged entries of a key's API access.
	AdminKeysGrantAccess AdminPermission = "keys:grant_access"

	AdminUsersRead       AdminPermission = "users:read"
	AdminUsersWrite      AdminPermission = "users:write"
	AdminBudgetsRead     AdminPermission = "budgets:read"
	AdminBudgetsWrite    AdminPermission = "budgets:write"
	AdminRateLimitsRead  AdminPermission = "rate_limits:read"
	AdminRateLimitsWrite AdminPermission = "rate_limits:write"

	AdminProvidersRead   AdminPermission = "providers:read"
	AdminProvidersWrite  AdminPermission = "providers:write"
	AdminModelsRead      AdminPermission = "models:read"
	AdminModelsWrite     AdminPermission = "models:write" // virtual models, pricing overrides
	AdminGuardrailsRead  AdminPermission = "guardrails:read"
	AdminGuardrailsWrite AdminPermission = "guardrails:write"
	AdminWorkflowsRead   AdminPermission = "workflows:read"
	AdminWorkflowsWrite  AdminPermission = "workflows:write"
	AdminMCPRead         AdminPermission = "mcp:read"
	AdminMCPWrite        AdminPermission = "mcp:write"
	// AdminSettingsRead and AdminSettingsWrite also cover admin routes an
	// extension registers with RegisterAdminRoutes.
	AdminSettingsRead  AdminPermission = "settings:read"
	AdminSettingsWrite AdminPermission = "settings:write"
)

var adminPermissions = []AdminPermission{
	AdminUsageRead, AdminUsageWrite,
	AdminRequestLogsRead, AdminRequestBodiesRead,
	AdminKeysRead, AdminKeysWrite, AdminKeysGrantAccess,
	AdminUsersRead, AdminUsersWrite,
	AdminBudgetsRead, AdminBudgetsWrite,
	AdminRateLimitsRead, AdminRateLimitsWrite,
	AdminProvidersRead, AdminProvidersWrite,
	AdminModelsRead, AdminModelsWrite,
	AdminGuardrailsRead, AdminGuardrailsWrite,
	AdminWorkflowsRead, AdminWorkflowsWrite,
	AdminMCPRead, AdminMCPWrite,
	AdminSettingsRead, AdminSettingsWrite,
}

// AdminPermissions returns every permission this build of Core knows.
func AdminPermissions() []AdminPermission {
	return slices.Clone(adminPermissions)
}

// Known reports whether this build of Core declares the permission.
func (p AdminPermission) Known() bool {
	return slices.Contains(adminPermissions, p)
}

// AdminAccess limits what an extension identity may do in the admin API.
//
// Without it an identity with dashboard access holds every permission over
// its UserPath subtree, like a managed API key. With it the identity holds
// only the listed permissions, each over its own subtree, so one person can
// read usage for the whole gateway and manage keys on their own path only.
// It applies to the admin API alone: model requests and the objects they
// create stay bound to UserPath.
type AdminAccess struct {
	// Role is a short name for the set of grants, reported by
	// GET /admin/access. Core attaches no meaning to it.
	Role string
	// Grants maps a permission to the user path it is held over: "/" for the
	// whole gateway, or a subtree root such as "/team/alpha". A permission
	// that is absent is denied. Gateway-wide endpoints (providers,
	// guardrails, workflows, settings, ...) need the grant on "/".
	Grants map[AdminPermission]string
}

// Clone returns a copy that shares no memory with the receiver.
func (a *AdminAccess) Clone() *AdminAccess {
	if a == nil {
		return nil
	}
	return &AdminAccess{Role: a.Role, Grants: maps.Clone(a.Grants)}
}
