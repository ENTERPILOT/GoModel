package app

import (
	"fmt"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/admin"
	"github.com/enterpilot/gomodel/internal/admin/dashboard"
	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/budget"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/guardrails"
	"github.com/enterpilot/gomodel/internal/live"
	"github.com/enterpilot/gomodel/internal/mcpgateway"
	"github.com/enterpilot/gomodel/internal/mediastore"
	"github.com/enterpilot/gomodel/internal/metadataoverrides"
	"github.com/enterpilot/gomodel/internal/plugins"
	"github.com/enterpilot/gomodel/internal/pricingoverrides"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/ratelimit"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/runtimesettings"
	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/enterpilot/gomodel/internal/tagging"
	"github.com/enterpilot/gomodel/internal/usage"
	"github.com/enterpilot/gomodel/internal/users"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
	"github.com/enterpilot/gomodel/internal/workflows"
)

// initAdmin wires the admin API and dashboard into the server config, behind
// their separate feature flags, and logs which optional surfaces are on. It
// reads every service the earlier phases built, so it runs after all of them
// and after initServerConfig has created the config it fills in.
func (b *bootstrap) initAdmin() error {
	app := b.app
	appCfg := b.appCfg
	serverCfg := b.serverCfg

	adminCfg := appCfg.Admin
	if !adminCfg.EndpointsEnabled && adminCfg.UIEnabled {
		slog.Warn("ADMIN_UI_ENABLED=true requires ADMIN_ENDPOINTS_ENABLED=true — forcing UI to disabled")
		adminCfg.UIEnabled = false
	}
	if adminCfg.EndpointsEnabled {
		// Nil when the plugin system is disabled; the admin handler then
		// reports the guardrail endpoints unavailable.
		var guardrailService *guardrails.Service
		if app.guardrails != nil {
			guardrailService = app.guardrails.Service
		}
		usageEnabledForDashboard := app.usage.Logger.Config().Enabled
		engineStrategies := routeEngineStrategies(b.routeEngines)
		adminRuntimeConfig := dashboardRuntimeConfig(appCfg, usageEnabledForDashboard, b.cfg.DemoMode, engineStrategies)
		adminRuntimeConfig.VirtualModelStrategies = dashboardVirtualModelStrategies(engineStrategies, plugins.RoutePluginNames(app.pluginCatalog))
		adminRuntimeConfig.QuotaTemplatesEnabled = dashboardEnabledValue(b.quotaTemplatesEnabled)
		adminRuntimeConfig.InvoiceExportEnabled = dashboardEnabledValue(b.invoiceExportEnabled)
		adminRuntimeConfig.BilledBudgetsEnabled = dashboardEnabledValue(b.billedBudgetsEnabled)
		var dashboardAssets fs.FS
		if b.cfg.Extensions != nil {
			if license, ok := b.cfg.Extensions.License(); ok {
				setDashboardLicense(&adminRuntimeConfig, license)
			}
			dashboardAssets = b.cfg.Extensions.DashboardAssets()
			adminRuntimeConfig.ExtensionCapabilities = dashboardExtensionCapabilities(b.cfg.Extensions.Capabilities())
		}
		adminHandler, dashHandler, requestLogReader, adminErr := newAdminHandlers(
			b.usageReader,
			app.storage,
			app.providers.Registry,
			app.providers.ConfiguredProviders,
			app.authKeys.Service,
			app.users.Service,
			app.virtualModels.Service,
			app.pricingOverrides.Service,
			app.metadataOverrides.Service,
			app.workflows.Service,
			guardrailService,
			app.pluginCatalog,
			app.budgets.Service,
			app.rateLimits.Service,
			app.tagging.Service,
			app.runtimeSettings,
			app.mcpGateway,
			app.providerCredentials,
			app.media,
			app,
			adminRuntimeConfig,
			b.quotaTemplatesEnabled,
			b.invoiceExportEnabled,
			b.billedBudgetsEnabled,
			app.live,
			b.requestHealth,
			usagePricingRecalculationConfigured(appCfg),
			usage.Billing{Enabled: appCfg.Pricing.MarkupsEnabled, BillCacheHits: appCfg.Pricing.BillCacheHits},
			appCfg.Server.BasePath,
			adminCfg.UIEnabled,
			dashboardAssets,
		)
		if adminErr != nil {
			slog.Warn("failed to initialize admin", "error", adminErr)
		} else {
			serverCfg.AdminEndpointsEnabled = true
			serverCfg.AdminHandler = adminHandler
			serverCfg.RequestLogReader = requestLogReader
			b.livePublishersEnabled = true
			slog.Info("admin API enabled",
				"api", config.JoinBasePath(appCfg.Server.BasePath, "/admin"),
				"legacy_alias", config.JoinBasePath(appCfg.Server.BasePath, "/admin/api/v1"),
				"legacy_sunset", "2026-08-09")
			if adminCfg.UIEnabled && dashHandler != nil {
				serverCfg.AdminUIEnabled = true
				serverCfg.DashboardHandler = dashHandler
				app.dashboardURL = fmt.Sprintf("%s://localhost:%s%s", appCfg.Server.Scheme(), appCfg.Server.Port, config.JoinBasePath(appCfg.Server.BasePath, "/admin/dashboard"))
				slog.Info("admin UI enabled", "url", app.dashboardURL)
			}
		}
	} else {
		slog.Info("admin API disabled")
	}

	if serverCfg.SwaggerEnabled {
		slog.Info("swagger UI enabled", "path", config.JoinBasePath(appCfg.Server.BasePath, "/swagger/index.html"))
	}
	if appCfg.Server.PprofEnabled {
		slog.Info("pprof enabled", "path", config.JoinBasePath(appCfg.Server.BasePath, "/debug/pprof/"))
	}
	if appCfg.Server.EnablePassthroughRoutes {
		slog.Info("provider passthrough enabled", "path", config.JoinBasePath(appCfg.Server.BasePath, "/p/{provider}/{endpoint}"))
	} else {
		slog.Info("provider passthrough disabled")
	}
	return nil
}

// newAdminHandlers creates the admin API handler and optionally the dashboard handler.
// Returns nil dashboard handler if uiEnabled is false or the dashboard build
// is missing from the binary.
func newAdminHandlers(
	reader usage.UsageReader,
	sharedStorage storage.Storage,
	registry *providers.ModelRegistry,
	configuredProviders []providers.SanitizedProviderConfig,
	authKeyService *authkeys.Service,
	userService *users.Service,
	virtualModelService *virtualmodels.Service,
	pricingOverrideService *pricingoverrides.Service,
	metadataOverrideService *metadataoverrides.Service,
	workflowService *workflows.Service,
	guardrailService *guardrails.Service,
	pluginCatalog *plugins.Catalog,
	budgetService *budget.Service,
	rateLimitService *ratelimit.Service,
	taggingService *tagging.Service,
	runtimeSettingsService *runtimesettings.Service,
	mcpResult *mcpgateway.Result,
	providerCredentialsResult *providers.CredentialsResult,
	mediaResult *mediastore.Result,
	runtimeRefresher admin.RuntimeRefresher,
	runtimeConfig admin.DashboardConfigResponse,
	quotaTemplatesEnabled bool,
	invoiceExportEnabled bool,
	billedBudgetsEnabled bool,
	liveBroker *live.Broker,
	requestHealth admin.RequestHealthSource,
	usagePricingRecalculationEnabled bool,
	billing usage.Billing,
	basePath string,
	uiEnabled bool,
	dashboardAssets fs.FS,
) (*admin.Handler, *dashboard.Handler, requestlog.Reader, error) {
	// Pricing recalculation writes through the same storage the reader uses.
	var pricingRecalculator usage.PricingRecalculator
	if sharedStorage != nil && usagePricingRecalculationEnabled {
		var err error
		pricingRecalculator, err = usage.NewPricingRecalculator(sharedStorage)
		if err != nil {
			slog.Warn("usage pricing recalculation unavailable", "error", err)
			pricingRecalculator = nil
		}
	}
	runtimeConfig.PricingRecalculation = dashboardEnabledValue(usagePricingRecalculationEnabled && pricingRecalculator != nil)

	// Create request log reader from the shared storage.
	var requestLogReader requestlog.Reader
	if sharedStorage != nil {
		var err error
		requestLogReader, err = requestlog.NewReader(sharedStorage)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to create request log reader: %w", err)
		}
	}

	// Assigned conditionally so a disabled MCP gateway leaves the option nil
	// (a typed-nil *mcpgateway.Service stored in the interface field would
	// defeat the handlers' feature-unavailable check).
	var mcpOption admin.Option
	if mcpResult != nil && mcpResult.Service != nil {
		mcpOption = admin.WithMCPServers(mcpResult.Service)
	}
	var providerCredentialsOption admin.Option
	if providerCredentialsResult != nil && providerCredentialsResult.Service != nil {
		providerCredentialsOption = admin.WithProviderCredentials(providerCredentialsResult.Service)
	}
	var mediaOption admin.Option
	if mediaResult != nil && mediaResult.Service != nil {
		mediaOption = admin.WithMediaStore(mediaResult.Service)
	}

	adminHandler := admin.NewHandler(
		reader,
		registry,
		admin.WithConfiguredProviders(configuredProviders),
		admin.WithUsagePricingRecalculator(pricingRecalculator),
		admin.WithPricingResolver(pricingOverrideService),
		admin.WithBilling(billing),
		admin.WithRequestLogReader(requestLogReader),
		admin.WithAuthKeys(authKeyService),
		admin.WithUsers(userService),
		admin.WithVirtualModels(virtualModelService),
		admin.WithPricingOverrides(pricingOverrideService),
		admin.WithMetadataOverrides(metadataOverrideService),
		admin.WithWorkflows(workflowService),
		admin.WithGuardrailService(guardrailService),
		admin.WithPluginCatalog(pluginCatalog),
		admin.WithBudgets(budgetService),
		admin.WithRateLimits(rateLimitService),
		admin.WithQuotaTemplatesEnabled(quotaTemplatesEnabled),
		admin.WithInvoiceExportEnabled(invoiceExportEnabled),
		admin.WithBilledBudgetsEnabled(billedBudgetsEnabled),
		admin.WithTagging(taggingService),
		admin.WithRuntimeSettings(runtimeSettingsService),
		mcpOption,
		providerCredentialsOption,
		mediaOption,
		admin.WithRuntimeRefresher(runtimeRefresher),
		admin.WithDashboardRuntimeConfig(runtimeConfig),
		admin.WithLiveBroker(liveBroker),
		admin.WithRequestHealth(requestHealth),
	)

	var dashHandler *dashboard.Handler
	if uiEnabled {
		h, err := dashboard.NewWithAssets(dashboardAssets, basePath, runtimeConfig.DemoMode == "on")
		if err != nil {
			// The dashboard build is generated, not committed (see
			// docs/adr/0010-dashboard-built-in-ci.md). A binary built without
			// it keeps the gateway and admin API; only the UI is unavailable.
			slog.Error("admin UI disabled: dashboard assets missing from this build", "error", err)
		} else {
			dashHandler = h
		}
	}

	return adminHandler, dashHandler, requestLogReader, nil
}

func dashboardRuntimeConfig(cfg *config.Config, usageEnabled, demoMode bool, engineStrategies []string) admin.DashboardConfigResponse {
	return admin.DashboardConfigResponse{
		DemoMode:               dashboardEnabledValue(demoMode),
		FailoverEnabled:        dashboardEnabledValue(failoverFeatureEnabledGlobally(cfg)),
		LoggingEnabled:         dashboardEnabledValue(cfg != nil && cfg.Logging.Enabled),
		LoggingRetentionDays:   dashboardLoggingRetentionDays(cfg),
		UsageEnabled:           dashboardEnabledValue(cfg != nil && cfg.Usage.Enabled),
		UsageRetentionDays:     dashboardUsageRetentionDays(cfg),
		BudgetsEnabled:         dashboardEnabledValue(cfg != nil && cfg.Budgets.Enabled),
		RateLimitsEnabled:      dashboardEnabledValue(cfg != nil && cfg.RateLimits.Enabled),
		GuardrailsEnabled:      dashboardEnabledValue(cfg != nil && cfg.Guardrails.Enabled),
		PluginsEnabled:         dashboardEnabledValue(pluginsEnabled(cfg)),
		CacheEnabled:           dashboardEnabledValue(cacheAnalyticsConfigured(cfg, usageEnabled)),
		RedisURL:               dashboardEnabledValue(simpleResponseCacheConfigured(cfg)),
		SemanticCacheEnabled:   dashboardEnabledValue(semanticResponseCacheConfigured(cfg)),
		PricingMarkups:         dashboardEnabledValue(cfg != nil && cfg.Pricing.MarkupsEnabled),
		LiveLogsEnabled:        dashboardEnabledValue(cfg != nil && cfg.Admin.LiveLogsEnabled),
		MCPEnabled:             dashboardEnabledValue(cfg != nil && cfg.MCP.Enabled),
		MCPToolDiscovery:       dashboardMCPToolDiscovery(cfg),
		VirtualModelStrategies: dashboardVirtualModelStrategies(engineStrategies, nil),
		UserPathHeader:         dashboardUserPathHeader(cfg),
		APIKeyDeletionPolicy:   dashboardAPIKeyDeletionPolicy(cfg),
	}
}

// setDashboardLicense copies the license a distribution registered into the
// dashboard config. A zero time or window is left out: no countdown, or no
// notice or warning before the end.
func setDashboardLicense(values *admin.DashboardConfigResponse, license ext.License) {
	values.LicenseBadge = license.Badge
	if license.Trial {
		values.LicenseTrial = "on"
	}
	values.LicenseExpiresAt = dashboardTime(license.ExpiresAt)
	values.LicenseValidUntil = dashboardTime(license.ValidUntil)
	values.LicenseNoticeDays = dashboardDays(license.NoticeWindow)
	values.LicenseWarningDays = dashboardDays(license.WarningWindow)
}

// dashboardDays is a window in whole days, rounded down, since the dashboard
// counts days; "" for a window shorter than a day.
func dashboardDays(window time.Duration) string {
	days := int64(window / (24 * time.Hour))
	if days <= 0 {
		return ""
	}
	return strconv.FormatInt(days, 10)
}

func dashboardTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// dashboardMCPToolDiscovery is the default MCP tool discovery mode. Loaded
// config is already normalized; an unset value means the "off" default.
func dashboardMCPToolDiscovery(cfg *config.Config) string {
	if cfg == nil || cfg.MCP.ToolDiscovery == "" {
		return config.MCPToolDiscoveryOff
	}
	return cfg.MCP.ToolDiscovery
}

func dashboardAPIKeyDeletionPolicy(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return cfg.Server.APIKeyDeletionPolicy
}

// dashboardUserPathHeader is the canonical user-path header name the public
// API reads, so the Playground sends the configured USER_PATH_HEADER rather
// than assuming the default.
func dashboardUserPathHeader(cfg *config.Config) string {
	if cfg == nil {
		return core.UserPathHeader
	}
	return core.UserPathHeaderName(cfg.Server.UserPathHeader)
}

func routeEngineStrategies(engines []ext.RouteEngine) []string {
	if len(engines) == 0 {
		return nil
	}
	names := make([]string, 0, len(engines))
	for _, engine := range engines {
		if nilInterface(engine) {
			continue
		}
		if s := safeRouteEngineStrategy(engine); s != "" {
			names = append(names, s)
		}
	}
	return names
}

func safeRouteEngineStrategy(engine ext.RouteEngine) (strategy string) {
	defer func() {
		if recover() != nil {
			strategy = ""
		}
	}()
	return strings.ToLower(strings.TrimSpace(engine.Strategy()))
}

func dashboardExtensionCapabilities(caps []ext.Capability) string {
	if len(caps) == 0 {
		return ""
	}
	parts := make([]string, 0, len(caps))
	for _, c := range caps {
		if s := strings.TrimSpace(string(c)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ",")
}

// dashboardVirtualModelStrategies lists the load-balancing strategies the
// dashboard should offer: built-ins, any registered ext.RouteEngine strategies,
// and every loaded routing-strategy plugin ("plugin:<name>").
func dashboardVirtualModelStrategies(engineStrategies, routePlugins []string) string {
	strategies := []string{virtualmodels.StrategyRoundRobin, virtualmodels.StrategyCost, virtualmodels.StrategyFailover}
	seen := map[string]bool{
		virtualmodels.StrategyRoundRobin: true,
		virtualmodels.StrategyCost:       true,
		virtualmodels.StrategyFailover:   true,
		virtualmodels.StrategyPlugin:     true,
	}
	for _, name := range engineStrategies {
		if name = strings.ToLower(strings.TrimSpace(name)); name != "" && !seen[name] {
			seen[name] = true
			strategies = append(strategies, name)
		}
	}
	for _, name := range routePlugins {
		if name = strings.TrimSpace(name); name != "" {
			entry := virtualmodels.StrategyPlugin + ":" + name
			if !seen[entry] {
				seen[entry] = true
				strategies = append(strategies, entry)
			}
		}
	}
	return strings.Join(strategies, ",")
}

func dashboardLoggingRetentionDays(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return fmt.Sprintf("%d", cfg.Logging.RetentionDays)
}

func dashboardUsageRetentionDays(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	return fmt.Sprintf("%d", cfg.Usage.RetentionDays)
}

func usagePricingRecalculationConfigured(cfg *config.Config) bool {
	return cfg != nil && cfg.Usage.Enabled && cfg.Usage.PricingRecalculationEnabled
}

func cacheAnalyticsConfigured(cfg *config.Config, usageEnabled bool) bool {
	return cfg != nil && usageEnabled && responseCacheConfigured(cfg.Cache.Response)
}

func dashboardEnabledValue(enabled bool) string {
	if enabled {
		return "on"
	}
	return "off"
}
