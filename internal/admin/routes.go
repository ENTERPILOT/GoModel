package admin

import (
	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/ext"
)

// RouteRegistrar is the subset of *echo.Group / *echo.Echo that RegisterRoutes
// uses. Decoupling from a concrete echo type keeps the admin package useful for
// callers that want to mount the API under a different path prefix or wrap the
// routes with extra middleware.
type RouteRegistrar interface {
	GET(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo
	POST(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo
	PUT(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo
	DELETE(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo
}

// RegisterRoutes mounts the admin REST API on the given route group.
// Callers typically pass an *echo.Group rooted at /admin.
//
// Every route but the two that describe the caller and the dashboard declares
// the permission it needs (see permissions.go). Gateway-wide routes also
// refuse credentials scoped to a user path with 403 admin_scope_denied; the
// others serve tenant data filtered to the caller's scope.
func (h *Handler) RegisterRoutes(g RouteRegistrar) {
	// can admits a credential that holds the permission and scopes the
	// request to the subtree it is held over; gateway is the same for a
	// gateway-wide endpoint, which a credential scoped to a user path cannot
	// use at all. Only the two routes that describe the caller and the
	// dashboard carry neither.
	can, gateway := RequirePermission, RequireGlobalPermission

	g.GET("/access", h.Access)
	g.GET("/runtime/config", h.DashboardConfig)
	g.GET("/runtime/settings", h.RuntimeSettings, gateway(ext.AdminSettingsRead))
	g.PUT("/runtime/settings/:key", h.UpdateRuntimeSetting, gateway(ext.AdminSettingsWrite))
	g.GET("/cache/overview", h.CacheOverview, gateway(ext.AdminUsageRead))
	g.GET("/live/logs", h.LiveLogs, gateway(ext.AdminRequestBodiesRead))

	g.GET("/usage/summary", h.UsageSummary, can(ext.AdminUsageRead))
	g.GET("/usage/daily", h.DailyUsage, can(ext.AdminUsageRead))
	g.GET("/usage/models", h.UsageByModel, can(ext.AdminUsageRead))
	g.GET("/usage/user-paths", h.UsageByUserPath, can(ext.AdminUsageRead))
	g.GET("/usage/labels", h.UsageByLabel, can(ext.AdminUsageRead))
	g.GET("/usage/endpoints", h.UsageByEndpoint, can(ext.AdminUsageRead))
	g.GET("/usage/breakdown", h.UsageBreakdown, can(ext.AdminUsageRead))
	g.GET("/usage/invoice", h.UsageInvoice, can(ext.AdminUsageRead))
	g.GET("/usage/benchmark", h.UsageBenchmark, can(ext.AdminUsageRead))
	g.GET("/usage/sessions", h.UsageBySession, can(ext.AdminUsageRead))
	g.GET("/usage/log", h.UsageLog, can(ext.AdminUsageRead))
	g.GET("/usage/throughput", h.TokenThroughput, gateway(ext.AdminUsageRead))
	g.POST("/usage/recalculate-pricing", h.RecalculateUsagePricing, gateway(ext.AdminUsageWrite))

	// Lists, sessions, and stats carry no bodies; an entry's detail, its
	// conversation, and stored media do.
	g.GET("/request-logs", h.RequestLog, can(ext.AdminRequestLogsRead))
	g.GET("/request-logs/sessions", h.RequestLogSessions, can(ext.AdminRequestLogsRead))
	g.GET("/request-logs/stats", h.RequestLogStats, can(ext.AdminRequestLogsRead))
	g.GET("/request-logs/detail", h.RequestLogDetail, can(ext.AdminRequestBodiesRead))
	g.GET("/request-logs/conversation", h.RequestLogConversation, can(ext.AdminRequestBodiesRead))
	// Deprecated aliases: the request log was served under /audit before it
	// was renamed. Existing clients keep working and are told where to move.
	g.GET("/audit/log", h.RequestLog, can(ext.AdminRequestLogsRead), deprecatedInFavorOf("/admin/request-logs"))
	g.GET("/audit/sessions", h.RequestLogSessions, can(ext.AdminRequestLogsRead), deprecatedInFavorOf("/admin/request-logs/sessions"))
	g.GET("/audit/stats", h.RequestLogStats, can(ext.AdminRequestLogsRead), deprecatedInFavorOf("/admin/request-logs/stats"))
	g.GET("/audit/detail", h.RequestLogDetail, can(ext.AdminRequestBodiesRead), deprecatedInFavorOf("/admin/request-logs/detail"))
	g.GET("/audit/conversation", h.RequestLogConversation, can(ext.AdminRequestBodiesRead), deprecatedInFavorOf("/admin/request-logs/conversation"))
	g.GET("/media/:id", h.Media, can(ext.AdminRequestBodiesRead))

	g.GET("/providers/status", h.ProviderStatus, gateway(ext.AdminProvidersRead))
	g.POST("/runtime/refresh", h.RefreshRuntime, gateway(ext.AdminProvidersWrite))

	g.GET("/provider-credentials", h.ListProviderCredentials, gateway(ext.AdminProvidersRead))
	g.GET("/provider-credentials/types", h.ProviderCredentialTypes, gateway(ext.AdminProvidersRead))
	g.PUT("/provider-credentials", h.UpsertProviderCredential, gateway(ext.AdminProvidersWrite))
	g.DELETE("/provider-credentials/:name", h.DeleteProviderCredential, gateway(ext.AdminProvidersWrite))

	g.GET("/budgets", h.ListBudgets, can(ext.AdminBudgetsRead))
	g.PUT("/budgets", h.UpsertBudget, can(ext.AdminBudgetsWrite))
	g.DELETE("/budgets", h.DeleteBudget, can(ext.AdminBudgetsWrite))
	g.GET("/budgets/settings", h.BudgetSettings, can(ext.AdminBudgetsRead))
	g.PUT("/budgets/settings", h.UpdateBudgetSettings, gateway(ext.AdminBudgetsWrite))
	g.POST("/budgets/reset-one", h.ResetBudget, can(ext.AdminBudgetsWrite))
	g.POST("/budgets/reset", h.ResetBudgets, gateway(ext.AdminBudgetsWrite))

	g.GET("/rate-limits", h.ListRateLimits, can(ext.AdminRateLimitsRead))
	g.PUT("/rate-limits", h.UpsertRateLimit, can(ext.AdminRateLimitsWrite))
	g.DELETE("/rate-limits", h.DeleteRateLimit, can(ext.AdminRateLimitsWrite))
	g.POST("/rate-limits/reset-one", h.ResetRateLimit, can(ext.AdminRateLimitsWrite))
	g.POST("/rate-limits/reset", h.ResetRateLimits, gateway(ext.AdminRateLimitsWrite))

	g.GET("/tagging/settings", h.TaggingSettings, gateway(ext.AdminSettingsRead))
	g.PUT("/tagging/settings", h.UpdateTaggingSettings, gateway(ext.AdminSettingsWrite))

	g.GET("/models", h.ListModels, can(ext.AdminModelsRead))
	g.GET("/models/categories", h.ListCategories, can(ext.AdminModelsRead))
	g.GET("/models/metadata", h.ModelMetadataLayers, can(ext.AdminModelsRead))

	g.GET("/virtual-models", h.ListVirtualModels, gateway(ext.AdminModelsRead))
	g.PUT("/virtual-models", h.UpsertVirtualModel, gateway(ext.AdminModelsWrite))
	g.DELETE("/virtual-models", h.DeleteVirtualModel, gateway(ext.AdminModelsWrite))

	g.GET("/mcp-servers", h.ListMCPServers, gateway(ext.AdminMCPRead))
	g.GET("/mcp-servers/catalog", h.MCPToolCatalog, gateway(ext.AdminMCPRead))
	g.PUT("/mcp-servers", h.UpsertMCPServer, gateway(ext.AdminMCPWrite))
	g.DELETE("/mcp-servers/:name", h.DeleteMCPServer, gateway(ext.AdminMCPWrite))
	g.POST("/mcp-servers/:name/reconnect", h.ReconnectMCPServer, gateway(ext.AdminMCPWrite))
	g.GET("/mcp-servers/:name/catalog", h.MCPServerCatalog, gateway(ext.AdminMCPRead))
	g.POST("/mcp-servers/:name/oauth/start", h.StartMCPServerOAuth, gateway(ext.AdminMCPWrite))
	g.DELETE("/mcp-servers/:name/oauth", h.SignOutMCPServerOAuth, gateway(ext.AdminMCPWrite))
	g.GET("/mcp-virtual-servers", h.ListMCPVirtualServers, gateway(ext.AdminMCPRead))
	g.PUT("/mcp-virtual-servers", h.UpsertMCPVirtualServer, gateway(ext.AdminMCPWrite))
	g.DELETE("/mcp-virtual-servers/:name", h.DeleteMCPVirtualServer, gateway(ext.AdminMCPWrite))

	g.GET("/model-pricing-overrides", h.ListModelPricingOverrides, gateway(ext.AdminModelsRead))
	g.PUT("/model-pricing-overrides", h.UpsertModelPricingOverride, gateway(ext.AdminModelsWrite))
	g.DELETE("/model-pricing-overrides", h.DeleteModelPricingOverride, gateway(ext.AdminModelsWrite))

	g.GET("/model-metadata-overrides", h.ListModelMetadataOverrides, gateway(ext.AdminModelsRead))
	g.PUT("/model-metadata-overrides", h.UpsertModelMetadataOverride, gateway(ext.AdminModelsWrite))
	g.DELETE("/model-metadata-overrides", h.DeleteModelMetadataOverride, gateway(ext.AdminModelsWrite))

	// Giving a key admin or passthrough access, or taking it away, needs
	// keys:grant_access besides keys:write: the two flag routes require both,
	// and the create, import and api-access handlers check it for a write
	// that changes a key's privileged entries.
	grantAccess := RequirePermissions(ext.AdminKeysWrite, ext.AdminKeysGrantAccess)
	g.GET("/auth-keys", h.ListAuthKeys, can(ext.AdminKeysRead))
	g.POST("/auth-keys", h.CreateAuthKey, can(ext.AdminKeysWrite))
	g.POST("/auth-keys/import", h.ImportAuthKey, gateway(ext.AdminKeysWrite))
	g.PUT("/auth-keys/:id/name", h.UpdateAuthKeyName, can(ext.AdminKeysWrite))
	g.PUT("/auth-keys/:id/labels", h.UpdateAuthKeyLabels, can(ext.AdminKeysWrite))
	g.PUT("/auth-keys/:id/allowed-models", h.UpdateAuthKeyAllowedModels, can(ext.AdminKeysWrite))
	g.PUT("/auth-keys/:id/api-access", h.UpdateAuthKeyAPIAccess, can(ext.AdminKeysWrite))
	g.PUT("/auth-keys/:id/dashboard-access", h.UpdateAuthKeyDashboardAccess, grantAccess)
	g.PUT("/auth-keys/:id/passthrough-access", h.UpdateAuthKeyPassthroughAccess, grantAccess)
	g.POST("/auth-keys/:id/deactivate", h.DeactivateAuthKey, can(ext.AdminKeysWrite))

	g.GET("/users", h.ListUsers, can(ext.AdminUsersRead))
	g.PUT("/users", h.UpsertUser, can(ext.AdminUsersWrite))
	g.DELETE("/users", h.DeleteUser, can(ext.AdminUsersWrite))

	g.GET("/plugins", h.ListPlugins, gateway(ext.AdminGuardrailsRead))
	g.GET("/guardrails/types", h.ListGuardrailTypes, gateway(ext.AdminGuardrailsRead))
	g.GET("/guardrails", h.ListGuardrails, gateway(ext.AdminGuardrailsRead))
	g.PUT("/guardrails", h.UpsertGuardrail, gateway(ext.AdminGuardrailsWrite))
	g.DELETE("/guardrails", h.DeleteGuardrail, gateway(ext.AdminGuardrailsWrite))

	g.GET("/workflows", h.ListWorkflows, gateway(ext.AdminWorkflowsRead))
	g.GET("/workflows/guardrails", h.ListWorkflowGuardrails, gateway(ext.AdminWorkflowsRead))
	g.GET("/workflows/:id", h.GetWorkflow, gateway(ext.AdminWorkflowsRead))
	g.POST("/workflows", h.CreateWorkflow, gateway(ext.AdminWorkflowsWrite))
	g.POST("/workflows/:id/deactivate", h.DeactivateWorkflow, gateway(ext.AdminWorkflowsWrite))
}

// deprecatedInFavorOf marks a route as a deprecated alias of successor. The
// response carries the same signals as the legacy /admin/api/v1 alias: a
// Deprecation header and a Link to the replacement. There is no Sunset header
// because no removal date is set.
func deprecatedInFavorOf(successor string) echo.MiddlewareFunc {
	link := "<" + successor + `>; rel="successor-version"`
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			header := c.Response().Header()
			header.Set("Deprecation", "true")
			header.Set("Link", link)
			return next(c)
		}
	}
}
