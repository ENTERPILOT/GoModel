package app

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/guardrails"
	"github.com/enterpilot/gomodel/internal/mcpgateway"
	"github.com/enterpilot/gomodel/internal/plugins"
	"github.com/enterpilot/gomodel/internal/ratelimit"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/responsecache"
	"github.com/enterpilot/gomodel/internal/server"
	"github.com/enterpilot/gomodel/internal/servertls"
	"github.com/enterpilot/gomodel/internal/session"
	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/enterpilot/gomodel/internal/usage"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

// The failover sweep re-pins sessions through this optional capability of the
// failover resolver; keep the virtual models service implementing it.
var _ gateway.FailoverRecorder = (*virtualmodels.Service)(nil)

// initServerDependencies builds the request-path collaborators the server
// config needs: guardrail patchers and batch preparers, the rate-limit usage
// tap, the MCP gateway, the usage reader, and the version checker.
func (b *bootstrap) initServerDependencies() error {
	app := b.app
	appCfg := b.appCfg
	vm := app.virtualModels.Service

	// Build runtime execution dependencies. Policy is passed explicitly into the
	// server; the live provider dependency remains the bare router.
	b.provider = app.providers.Router
	var batchRequestPreparers []server.BatchRequestPreparer
	if b.featureCaps.Guardrails {
		if app.guardrails != nil && app.guardrails.Service != nil {
			b.translatedRequestPatcher = guardrails.NewWorkflowRequestPatcher(app.workflows.Service)
			b.pluginChains = app.workflows.Service
			if appCfg.Guardrails.EnableForBatchProcessing {
				batchRequestPreparers = append(batchRequestPreparers, guardrails.NewWorkflowBatchPreparer(b.provider, app.workflows.Service))
			}
			slog.Info(
				"guardrails enabled",
				"count", app.guardrails.Service.Len(),
				"enable_for_batch_processing", appCfg.Guardrails.EnableForBatchProcessing,
			)
		}
	}
	if vm != nil {
		// One combined preparer rewrites redirect sources and validates access,
		// replacing the previous two-preparer pipeline.
		batchRequestPreparers = append([]server.BatchRequestPreparer{
			virtualmodels.NewBatchPreparer(b.provider, vm),
		}, batchRequestPreparers...)
	}
	b.batchRequestPreparer = server.ComposeBatchRequestPreparers(providerAsNativeFileRouter(b.provider), batchRequestPreparers...)

	b.swaggerEnabled = appCfg.Server.SwaggerEnabled && server.SwaggerAvailable()
	if appCfg.Server.SwaggerEnabled && !server.SwaggerAvailable() {
		slog.Warn("swagger UI requested but not available in this build",
			"recommendation", "rebuild with -tags=swagger")
	}

	// The usage tap feeds recorded token counts into rate limit token windows
	// before delegating to the real logger; it is transparent when no rate
	// limit service exists.
	b.serverUsageLogger = usage.LoggerInterface(app.usage.Logger)
	if app.rateLimits.Service != nil {
		b.serverUsageLogger = ratelimit.NewUsageTap(b.serverUsageLogger, app.rateLimits.Service)
	}
	b.serverUsageLogger = wrapUsageLoggerForRouteEngines(b.serverUsageLogger, b.routeEngines, appCfg.Usage.Enabled)

	// Initialize the MCP gateway (aggregated upstream MCP servers behind /mcp).
	if appCfg.MCP.Enabled {
		// Replicas on one database share MCP sessions through the shared
		// store; without it each instance keeps its own.
		var mcpSessions ext.SharedStore
		if app.sharedStore != nil && mcpSharesSessions(appCfg) {
			mcpSessions = app.sharedStore
		}
		providerServers := app.providers.ProviderMCPServers(appCfg.MCP.ProviderServers)
		mcpResult, err := mcpgateway.New(b.ctx, appCfg, app.storage, app.secrets, nil, b.serverUsageLogger, b.cfg.AppConfig.Secrets, providerServers, mcpSessions)
		if err != nil {
			return fmt.Errorf("failed to initialize mcp gateway: %w", err)
		}
		app.mcpGateway = mcpResult
		app.register(subsystemMCPGateway, ownedByShutdown, app.mcpGateway.Close)
		if previous := b.cfg.Replaces; previous != nil && previous.mcpGateway != nil {
			if err := keepServingEntities("mcp servers", mcpResult.Service.Skipped(), previous.mcpGateway.Service.Running); err != nil {
				return err
			}
		}
		app.secretRotation.watchEntities(mcpgateway.ServerSecretEntity+".", mcpResult.Service)
		slog.Info("mcp gateway enabled",
			"path", config.JoinBasePath(appCfg.Server.BasePath, "/mcp"),
			"configured_servers", len(appCfg.MCP.Servers),
			"provider_servers", slices.Sorted(maps.Keys(providerServers)))
	} else {
		slog.Info("mcp gateway disabled")
	}

	// The self-service GET /v1/usage endpoint and the admin dashboard read
	// usage aggregates through one shared reader.
	if app.storage != nil {
		usageReader, err := usage.NewReader(app.storage)
		if err != nil {
			slog.Warn("usage reader unavailable; usage endpoints will omit usage data", "error", err)
		} else {
			// Assigned only on success so a typed-nil reader never reaches the
			// nil checks downstream (same guard as pricingRecalculator).
			b.usageReader = usageReader
		}
	}

	// The update check owns the only outbound connection core makes that is
	// not a provider call. It is constructed even when disabled so GET
	// /version keeps reporting the local build.
	app.versionCheck = newVersionChecker(b.ctx, appCfg.VersionCheck, app.storage, b.cfg.Extensions.UpdateCheckLicense())
	warnIfDataDirEphemeral(appCfg.Storage.BackendConfig())
	warnIfMediaDirEphemeral(appCfg)
	return nil
}

// initServerConfig assembles the server configuration from every subsystem
// built so far. Later phases (admin, response cache) add to it before
// initServer hands it to server.New.
func (b *bootstrap) initServerConfig() error {
	app := b.app
	appCfg := b.appCfg
	vm := app.virtualModels.Service

	allowPassthroughV1Alias := appCfg.Server.AllowPassthroughV1Alias
	serverCfg := &server.Config{
		BasePath:                        appCfg.Server.BasePath,
		MasterKey:                       appCfg.Server.MasterKey,
		MasterKeyDisabled:               appCfg.Server.MasterKeyDisabled,
		Authenticator:                   app.authKeys.Service,
		MetricsEnabled:                  appCfg.Metrics.Enabled,
		MetricsEndpoint:                 appCfg.Metrics.Endpoint,
		MetricsRequireAuth:              appCfg.Metrics.RequireAuth,
		BodySizeLimit:                   appCfg.Server.BodySizeLimit,
		StreamStallTimeout:              time.Duration(appCfg.Server.StreamStallTimeout) * time.Second,
		PprofEnabled:                    appCfg.Server.PprofEnabled,
		AccessLogEnabled:                appCfg.Server.AccessLogEnabled,
		RequestLogger:                   app.requestLog.Logger,
		UsageLogger:                     b.serverUsageLogger,
		BudgetChecker:                   app.budgets.Service,
		PricingResolver:                 b.pricingResolver,
		ModelResolver:                   vm,
		ModelAuthorizer:                 vm,
		UserPathAPIAccess:               app.users.Service,
		FailoverResolver:                failoverResolver(appCfg, vm),
		FailoverPolicy:                  gateway.NewFailoverPolicy(appCfg.Failover),
		WorkflowPolicyResolver:          app.workflows.Service,
		TranslatedRequestPatcher:        b.translatedRequestPatcher,
		PluginChainsResolver:            b.pluginChains,
		BatchRequestPreparer:            b.batchRequestPreparer,
		ExposedModelLister:              vm,
		KeepOnlyAliasesAtModelsEndpoint: appCfg.Models.KeepOnlyAliasesAtModelsEndpoint,
		VLLMDiscoveryCompat:             appCfg.Models.VLLMDiscoveryCompat,
		PassthroughSemanticEnrichers:    b.cfg.Factory.PassthroughSemanticEnrichers(),
		PassthroughCostOnlyFilters:      b.cfg.Factory.PassthroughCostOnlyFilters(),
		BatchStore:                      app.batch,
		FileStore:                       app.fileStore,
		MediaStore:                      app.media.Service,
		ResponseStore:                   app.responseStore,
		ConversationStore:               app.conversations,
		LogOnlyModelInteractions:        appCfg.Logging.OnlyModelInteractions,
		DisablePassthroughRoutes:        !appCfg.Server.EnablePassthroughRoutes,
		DisableLiteLLMTags:              !appCfg.Tagging.LiteLLMTagsEnabled,
		EnabledPassthroughProviders:     appCfg.Server.EnabledPassthroughProviders,
		RealtimeEnabled:                 appCfg.Server.RealtimeEnabled,
		AuthVerifyEnabled:               appCfg.Server.AuthVerifyEnabled,
		AllowPassthroughV1Alias:         &allowPassthroughV1Alias,
		UserPathHeader:                  appCfg.Server.UserPathHeader,
		SwaggerEnabled:                  b.swaggerEnabled,
		Tagging:                         app.tagging.Service,
		SessionDetector:                 session.NewDetectorFromConfig(appCfg.Session),
		MCPEnabled:                      appCfg.MCP.Enabled,
		IPExtractor:                     server.ClientIPExtractor(appCfg.Server.ClientIP),
		VersionChecker:                  app.versionCheck,
	}
	if app.mcpGateway != nil {
		serverCfg.MCPGateway = app.mcpGateway.Service
	}
	tlsSource, err := serverTLSSource(appCfg.Server)
	if err != nil {
		return err
	}
	if tlsSource != nil {
		serverCfg.TLSConfig = tlsSource.ServerConfig()
		serverCfg.ClientCertificatesRequired = tlsSource.MutualTLS()
	}

	// Assigned conditionally so a disabled feature leaves the interface nil
	// (a typed-nil *ratelimit.Service would defeat the fast nil check).
	if app.rateLimits.Service != nil {
		serverCfg.RateLimiter = app.rateLimits.Service
	}
	if b.usageReader != nil {
		serverCfg.UsageSummarizer = b.usageReader
	}

	applyResponseCost(serverCfg, appCfg)
	applyExtensions(serverCfg, b.cfg.Extensions)
	if app.telemetry != nil {
		// Outermost, so the HTTP server span also covers extension middleware.
		serverCfg.OuterMiddleware = append([]echo.MiddlewareFunc{app.telemetry.Middleware()}, serverCfg.OuterMiddleware...)
	}

	// Wire the readiness storage probe. Storage is a required dependency, so a
	// failed ping makes /health/ready report not_ready (503). When no storage
	// backend is active, readiness simply collapses to liveness.
	if hc, ok := app.storage.(storage.HealthChecker); ok {
		serverCfg.StorageProbe = hc
	}
	// The model registry is reported but never blocks traffic: see
	// server.ModelInventory.
	if app.providers.Registry != nil {
		serverCfg.ModelInventory = app.providers.Registry
	}
	b.serverCfg = serverCfg
	return nil
}

// serverTLSSource loads the listener's certificate when server TLS is
// configured, and returns nil for plain HTTP. Each generation loads the files
// afresh, so a configuration reload can change the paths, and a reload whose
// files are unusable is rejected while the running generation keeps serving.
func serverTLSSource(cfg config.ServerConfig) (*servertls.Source, error) {
	if !cfg.TLSEnabled() {
		return nil, nil
	}
	source, err := servertls.New(servertls.Settings{
		CertFile:     cfg.TLSCertFile,
		KeyFile:      cfg.TLSKeyFile,
		ClientCAFile: cfg.TLSClientCAFile,
	})
	if err != nil {
		return nil, err
	}
	leaf := source.Leaf()
	slog.Info("server TLS enabled",
		"subject", leaf.Subject.String(),
		"not_after", leaf.NotAfter,
		"client_certificates_required", source.MutualTLS())
	return source, nil
}

// initResponseCache builds the response cache middleware and the internal
// chat executor guardrails use for LLM-based rules. The executor needs the
// finished server config (failover policy, usage tap, cache), so this is the
// last fallible phase before the server is created.
func (b *bootstrap) initResponseCache() error {
	app := b.app
	appCfg := b.appCfg
	serverCfg := b.serverCfg

	rcm, err := responsecache.NewResponseCacheMiddleware(appCfg.Cache.Response, app.providers.CredentialResolvedProviders, app.usage.Logger, b.pricingResolver)
	if err != nil {
		return fmt.Errorf("failed to initialize response cache: %w", err)
	}
	app.register(subsystemResponseCache, ownedByServer, rcm.Close)
	b.responseCache = rcm
	serverCfg.ResponseCacheMiddleware = rcm

	// Wire the readiness cache probe only when a Redis-backed exact cache is
	// configured. The cache is a performance optimization, so a failed ping
	// reports degraded (200) rather than blocking traffic.
	if rcm.UsesRedis() {
		serverCfg.CacheProbe = rcm
	}

	vm := app.virtualModels.Service
	internalCfg := server.InternalChatCompletionExecutorConfig{
		ModelResolver:          vm,
		ModelAuthorizer:        vm,
		WorkflowPolicyResolver: app.workflows.Service,
		FailoverResolver:       serverCfg.FailoverResolver,
		FailoverPolicy:         serverCfg.FailoverPolicy,
		RequestLogger:          app.requestLog.Logger,
		// The tapped logger, so guardrail LLM calls count toward the
		// request's rate limit token windows like any other completion.
		UsageLogger:     b.serverUsageLogger,
		PricingResolver: b.pricingResolver,
		ResponseCache:   rcm,
	}
	internalGuardrailExecutor := server.NewInternalChatCompletionExecutor(b.provider, internalCfg)
	decider := pluginDecider{
		InternalDecisionsExecutor: server.NewInternalDecisionsExecutor(b.provider, internalCfg),
		router:                    app.providers.Router,
		virtualModels:             vm,
	}
	// Instances pick the executors up on their next call; no rebuild needed.
	if app.guardrails != nil && app.guardrails.Service != nil {
		app.guardrails.Service.SetChatCompleter(internalGuardrailExecutor)
		app.guardrails.Service.SetDecider(decider)
	}
	// Rewriters call models before their request is admitted, so their
	// executors admit every call themselves.
	extensionCfg := internalCfg
	if app.rateLimits.Service != nil {
		extensionCfg.RateLimiter = app.rateLimits.Service
	}
	if app.budgets.Service != nil {
		extensionCfg.BudgetChecker = app.budgets.Service
	}
	b.internalInference = plugins.HostDeps{
		Chat: server.NewInternalChatCompletionExecutor(b.provider, extensionCfg),
		Decisions: pluginDecider{
			InternalDecisionsExecutor: server.NewInternalDecisionsExecutor(b.provider, extensionCfg),
			router:                    app.providers.Router,
			virtualModels:             vm,
		},
	}
	return nil
}

// initServer creates the HTTP server and binds the extension authenticators,
// inference-aware rewriters, and the extension shared store.
// It is infallible and runs last: everything before it can fail, and a
// failed replacement generation must not have rebound shared registries.
func (b *bootstrap) initServer() error {
	app := b.app

	if b.livePublishersEnabled {
		app.attachLivePublishers()
		app.startRemoteLiveLogs()
	}
	app.server = server.New(b.provider, b.serverCfg)

	// Registries are reused across reload generations, so their authenticators
	// are shared too. Rebind only after every fallible construction step has
	// succeeded: otherwise a failed replacement would leave the still-serving
	// generation pointing at the replacement's already-closed request logger.
	bindAuthenticationEventRecorders(b.cfg.Extensions, requestlog.NewAuthenticationEventRecorder(app.requestLog.Logger))
	bindRewriterInference(b.cfg.Extensions, b.internalInference)
	if app.sharedStore != nil {
		bindSharedStore(b.cfg.Extensions, app.sharedStore)
	}
	b.installRequestCallersForMetrics()
	return nil
}

// applyResponseCost sets whether responses carry their cost, and which: the
// billed cost exactly when markups are enabled, so a reseller's customer never
// sees the provider cost, and the provider cost otherwise.
func applyResponseCost(serverCfg *server.Config, appCfg *config.Config) {
	serverCfg.ResponseCostEnabled = appCfg.Usage.ResponseCostEnabled
	serverCfg.ResponseCostBilled = appCfg.Pricing.MarkupsEnabled
}

// applyExtensions snapshots a registered extension set into the server
// configuration. A nil registry leaves the config untouched.
func applyExtensions(serverCfg *server.Config, extensions *ext.Registry) {
	if extensions == nil {
		return
	}
	serverCfg.RequestRewriters = extensions.Rewriters()
	serverCfg.OuterMiddleware = extensions.OuterMiddleware()
	serverCfg.ExtraMiddleware = extensions.Middleware()
	serverCfg.ExtraRoutes = extensions.Routes()
	serverCfg.ExtraAdminRoutes = extensions.AdminRoutes()
	serverCfg.HealthCheckers = extensions.HealthCheckers()
	serverCfg.ExtraAuthSkipPaths = extensions.PublicPaths()
	serverCfg.RequestAuthenticators = extensions.Authenticators()
}

func providerAsNativeFileRouter(provider core.RoutableProvider) core.NativeFileRoutableProvider {
	if fileRouter, ok := provider.(core.NativeFileRoutableProvider); ok {
		return fileRouter
	}
	return nil
}
