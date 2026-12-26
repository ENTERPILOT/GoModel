package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/batch"
	"github.com/enterpilot/gomodel/internal/budget"
	"github.com/enterpilot/gomodel/internal/clustersync"
	"github.com/enterpilot/gomodel/internal/conversationstore"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/filestore"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/mediastore"
	"github.com/enterpilot/gomodel/internal/plugins"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/health"
	"github.com/enterpilot/gomodel/internal/ratelimit"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/responsestore"
	"github.com/enterpilot/gomodel/internal/runtimesettings"
	"github.com/enterpilot/gomodel/internal/sharedstore"
	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/enterpilot/gomodel/internal/telemetry"
	"github.com/enterpilot/gomodel/internal/usage"
)

// initStorage opens the one storage connection every subsystem shares, then
// the runtime settings service that reconciles live configuration through it
// and the shared store extensions coordinate through.
func (b *bootstrap) initStorage() error {
	app := b.app

	// One storage connection serves every subsystem. Each used to be able to
	// open its own, which meant a deployment with request logging and usage
	// tracking both disabled opened a separate connection per subsystem to the
	// same database.
	sharedStorage, err := storage.New(b.ctx, b.appCfg.Storage.BackendConfig())
	if err != nil {
		return fmt.Errorf("failed to create storage: %w", err)
	}
	app.storage = sharedStorage
	app.register(subsystemStorage, ownedByShutdown, sharedStorage.Close)

	// Opened before any admin-managed snapshot loads: the revisions it
	// records now are the ones those snapshots include, so a change saved on
	// another instance from here on is refreshed once this generation serves.
	app.clusterSync, err = clustersync.New(b.ctx, sharedStorage)
	if err != nil {
		return fmt.Errorf("failed to initialize cluster config sync: %w", err)
	}
	app.register(subsystemClusterSync, ownedByShutdown, app.clusterSync.Close)

	// Dashboard-managed secrets are sealed with the database's data keys;
	// every store that holds one is built after this point.
	app.secrets, err = openSecretBox(b.ctx, sharedStorage, b.cfg.AppConfig)
	if err != nil {
		return fmt.Errorf("failed to load encryption keys: %w", err)
	}

	var registeredSettings []ext.RuntimeSetting
	if b.cfg.Extensions != nil {
		registeredSettings = b.cfg.Extensions.Settings()
	}
	app.runtimeSettings, err = runtimesettings.New(b.ctx, sharedStorage, registeredSettings)
	if err != nil {
		return fmt.Errorf("failed to initialize runtime settings: %w", err)
	}
	if app.runtimeSettings != nil {
		app.register(subsystemRuntimeSettings, ownedByShutdown, app.runtimeSettings.Close)
	}

	// The shared store exists only when a registered component asks for it
	// or the MCP gateway shares sessions through it, so a gateway without
	// either creates no table. initServer binds it once the generation has
	// built.
	if len(sharedStoreAwareComponents(b.cfg.Extensions)) > 0 || mcpSharesSessions(b.appCfg) {
		app.sharedStore, err = sharedstore.New(b.ctx, sharedStorage)
		if err != nil {
			return fmt.Errorf("failed to initialize shared store: %w", err)
		}
		app.register(subsystemSharedStore, ownedByShutdown, app.sharedStore.Close)
	}
	return nil
}

// mcpSharesSessions reports whether MCP downstream sessions are shared
// between replicas. Only a database several replicas can share needs it: a
// SQLite file belongs to one instance, which keeps its sessions in memory.
func mcpSharesSessions(cfg *config.Config) bool {
	return cfg.MCP.Enabled && cfg.Storage.BackendConfig().Type != storage.TypeSQLite
}

// initProviders composes every upstream client hook, then builds the
// providers. Hooks must be attached to the factory before the first provider
// exists, because providers capture the hook set at construction.
func (b *bootstrap) initProviders() error {
	app := b.app

	// Track real-traffic outcomes per provider/model for the dashboard's
	// provider status; hooks must be composed before any provider is created.
	b.requestHealth = health.NewTracker()
	b.cfg.Factory.AddHooks(b.requestHealth.Hooks())

	// Registered extension route engines observe every upstream attempt —
	// primaries, retries, failovers, and stream closures. Like the health
	// tracker, their hooks must be attached before any provider exists.
	if b.cfg.Extensions != nil {
		b.routeEngines = b.cfg.Extensions.RouteEngines()
	}
	for _, engine := range b.routeEngines {
		b.cfg.Factory.AddHooks(routeEngineHooks(engine))
	}
	// An extension proxy selector steers the egress of every provider without
	// its own proxy_url. Providers capture their transport at construction,
	// so it too must be installed before the first one exists.
	if b.cfg.Extensions != nil {
		if selector := b.cfg.Extensions.ProxySelector(); selector != nil {
			b.cfg.Factory.SetProxySelector(selector)
			slog.Info("outbound proxy selector enabled", "selector", selector.Name())
		}
	}
	// Routing-strategy plugins learn target health from every upstream
	// attempt, so the plugin catalog and the strategy resolver are built here,
	// before the first provider captures the hook set. Guardrails, admin and
	// virtual models reuse the same catalog. With the plugin system off
	// nothing plugin-related exists: no catalog, no .so loading, no resolver.
	if pluginsEnabled(b.appCfg) {
		catalog, err := buildPluginCatalog(b.appCfg, b.cfg.Extensions)
		if err != nil {
			return err
		}
		app.pluginCatalog = catalog
		app.routeStrategies = plugins.NewRouteResolver(catalog, plugins.HostDeps{Logger: slog.Default()})
		app.routeStrategies.SetInstanceConfigs(guardrailInstanceConfig(app))
		app.register(subsystemRouteStrategies, ownedByShutdown, app.closeRouteStrategies)
		b.cfg.Factory.AddHooks(routeStrategyHooks(app.routeStrategies))
	} else {
		slog.Info("plugin system disabled", "hint", "set PLUGINS_ENABLED=true (or GUARDRAILS_ENABLED=true) to load plugins and guardrails")
	}
	// OpenTelemetry instruments provider calls through the same hooks, so it
	// too must exist before the first provider is constructed.
	if b.appCfg.OpenTelemetry.Enabled {
		metricsEndpoint := config.ResolveMetricsEndpointWithPprof(b.appCfg.Metrics.Endpoint, b.appCfg.Server.PprofEnabled)
		var err error
		app.telemetry, err = telemetry.New(b.ctx, b.appCfg.OpenTelemetry, metricsEndpoint, b.cfg.ProductName)
		if err != nil {
			return fmt.Errorf("failed to initialize opentelemetry: %w", err)
		}
		app.register(subsystemTelemetry, ownedByShutdown, app.telemetry.Close)
		b.cfg.Factory.AddHooks(app.telemetry.Hooks())
	}

	providerResult, err := providers.Init(b.ctx, b.cfg.AppConfig, b.cfg.Factory)
	if err != nil {
		return fmt.Errorf("failed to initialize providers: %w", err)
	}
	app.providers = providerResult
	app.register(subsystemProviders, ownedByShutdown, app.providers.Close)

	// Secret references were all resolved by now (config, then provider env
	// vars), so the watcher compares against everything this generation uses.
	if secrets := b.cfg.AppConfig.Secrets; secrets != nil {
		app.secretRotation = &secretRotation{
			secrets:  secrets,
			planKeys: providerKeyPlanner(providerResult),
			pinned:   []string{semanticEmbedderProvider(b.appCfg)},
			reload:   b.cfg.RequestReload,
		}
		// Started by startServer, once this generation serves.
		app.register(subsystemSecretRotation, ownedByShutdown, app.secretRotation.Close)
	}
	return nil
}

// initTracking builds the request-accounting subsystems: request logging,
// usage tracking, and the budgets and rate limits that consume usage.
func (b *bootstrap) initTracking() error {
	app := b.app
	appCfg := b.appCfg

	requestLogResult, err := requestlog.New(b.ctx, appCfg, app.storage)
	if err != nil {
		return fmt.Errorf("failed to initialize request logging: %w", err)
	}
	app.requestLog = requestLogResult
	app.register(subsystemRequestLog, ownedByShutdown, app.requestLog.Close)

	// Initialize usage tracking. Disabled tracking yields a noop logger.
	usageResult, err := usage.New(b.ctx, appCfg, app.storage)
	if err != nil {
		return fmt.Errorf("failed to initialize usage tracking: %w", err)
	}
	if usageResult == nil || usageResult.Logger == nil {
		if usageResult != nil {
			app.register(subsystemUsage, ownedByShutdown, usageResult.Close)
		}
		return errors.New("usage tracking initialization returned nil result")
	}
	app.usage = usageResult
	app.usageBase = usageResult.Logger
	app.register(subsystemUsage, ownedByShutdown, app.usage.Close)

	var budgetResult *budget.Result
	if appCfg.Budgets.Enabled {
		budgetResult, err = budget.New(b.ctx, appCfg, app.storage, b.quotaTemplatesEnabled, b.billedBudgetsEnabled)
		if err != nil {
			return fmt.Errorf("failed to initialize budgets: %w", err)
		}
	} else {
		budgetResult = &budget.Result{}
		slog.Info("budgets disabled")
	}
	app.budgets = budgetResult
	app.register(subsystemBudgets, ownedByShutdown, app.budgets.Close)
	if app.budgets.Service != nil && app.providers != nil && app.providers.Registry != nil {
		// A request served by a billable: false provider is checked against
		// provider budgets only; see providers.ModelRegistry.ProviderBillable.
		app.budgets.Service.SetProviderBillable(app.providers.Registry.ProviderBillable)
	}
	if err := b.initBudgetAlerts(); err != nil {
		return err
	}

	var rateLimitResult *ratelimit.Result
	if appCfg.RateLimits.Enabled {
		rateLimitResult, err = ratelimit.New(b.ctx, appCfg, app.storage, b.quotaTemplatesEnabled)
		if err != nil {
			return fmt.Errorf("failed to initialize rate limits: %w", err)
		}
		if rateLimitResult.Service.HasTokenRules() && !appCfg.Usage.Enabled {
			slog.Warn("token rate limits configured but usage tracking is disabled; max_tokens limits will not be enforced",
				"usage_enabled", false,
				"hint", "enable usage tracking to enforce token rate limits, or remove max_tokens from rate limit rules",
			)
		}
	} else {
		rateLimitResult = &ratelimit.Result{}
		slog.Info("rate limits disabled")
	}
	app.rateLimits = rateLimitResult
	app.register(subsystemRateLimits, ownedByShutdown, app.rateLimits.Close)
	return nil
}

// initStores opens the lifecycle stores behind the OpenAI-compatible Batches,
// Files, Responses, and Conversations surfaces.
func (b *bootstrap) initStores() error {
	app := b.app
	var err error

	// Initialize batch lifecycle storage.
	app.batch, err = batch.New(b.ctx, app.storage)
	if err != nil {
		return fmt.Errorf("failed to initialize batch storage: %w", err)
	}
	app.register(subsystemBatch, ownedByShutdown, app.batch.Close)

	// Initialize file provider mapping storage for OpenAI-compatible Files/Batches workflows.
	app.fileStore, err = filestore.New(b.ctx, app.storage)
	if err != nil {
		return fmt.Errorf("failed to initialize file mapping storage: %w", err)
	}
	app.register(subsystemFileStore, ownedByShutdown, app.fileStore.Close)

	// Initialize media storage: records on the shared storage, bytes in the
	// configured blob backend. Request logging stores audio and image payloads
	// through it (docs/adr/0013-media-storage.md).
	// A config built without config.Load (test harnesses, embedders) still
	// gets the documented defaults.
	if err := config.ResolveMediaConfig(&b.appCfg.Media); err != nil {
		return fmt.Errorf("invalid media storage config: %w", err)
	}
	blobs, err := mediastore.OpenBlobStore(b.appCfg.Media.Storage.Type, b.appCfg.Media.Storage.Path)
	if err != nil {
		// A path nothing will write to must not keep the gateway from
		// starting; a path a feature depends on must.
		if mediaCaptureEnabled(b.appCfg) {
			return fmt.Errorf("failed to open media storage: %w", err)
		}
		slog.Warn("media storage unavailable; using in-memory media storage until it is fixed",
			"type", b.appCfg.Media.Storage.Type, "path", b.appCfg.Media.Storage.Path, "error", err)
		blobs, _ = mediastore.OpenBlobStore(mediastore.StorageMemory, "")
	}
	mediaResult, err := mediastore.New(b.ctx, app.storage, blobs)
	if err != nil {
		_ = blobs.Close()
		return fmt.Errorf("failed to initialize media storage: %w", err)
	}
	app.media = mediaResult
	app.register(subsystemMediaStore, ownedByShutdown, app.media.Close)

	// Initialize Responses/Conversations lifecycle persistence so agentic
	// response chains and conversation history land in storage instead of
	// accumulating in process memory.
	app.responseStore, err = responsestore.New(b.ctx, app.storage)
	if err != nil {
		return fmt.Errorf("failed to initialize response snapshot storage: %w", err)
	}
	app.register(subsystemResponseStore, ownedByServer, app.responseStore.Close)

	app.conversations, err = conversationstore.New(b.ctx, app.storage)
	if err != nil {
		return fmt.Errorf("failed to initialize conversation storage: %w", err)
	}
	app.register(subsystemConversationStore, ownedByServer, app.conversations.Close)
	return nil
}

// routeEngineHooks adapts upstream client lifecycle events into route
// engine observations. Engine callbacks are extension code running on the
// request path, so panics are contained rather than failing the request.
func routeEngineHooks(engine ext.RouteEngine) llmclient.Hooks {
	name := engineLabel(engine)
	observe := func(event string, fn func()) {
		defer func() {
			if recover() != nil {
				slog.Error("route engine panicked during observation",
					"engine", name, "event", event)
			}
		}()
		fn()
	}
	validModelTarget := func(provider, model string) bool {
		return provider != "" && model != "" && model != llmclient.UnknownModel
	}
	return llmclient.Hooks{
		OnAttemptStart: func(_ context.Context, info llmclient.RequestInfo) {
			if !validModelTarget(info.Provider, info.Model) {
				return
			}
			observe("attempt_start", func() {
				engine.OnAttemptStart(ext.RouteTarget{Provider: info.Provider, Model: info.Model})
			})
		},
		OnAttemptEnd: func(ctx context.Context, info llmclient.ResponseInfo) {
			if !validModelTarget(info.Provider, info.Model) {
				return
			}
			observe("attempt_header", func() {
				source, sessionID := routeAffinityContext(ctx)
				engine.OnAttemptHeader(ext.AttemptHeaderOutcome{
					Provider: info.Provider, Model: info.Model,
					Source:     source,
					SessionID:  sessionID,
					Endpoint:   info.Endpoint,
					StatusCode: info.StatusCode,
					Duration:   info.Duration,
					RetryAfter: info.RetryAfter,
					Stream:     info.Stream,
					Err:        info.Error,
				})
			})
		},
		OnStreamClose: func(ctx context.Context, info llmclient.StreamCloseInfo) {
			if !validModelTarget(info.Provider, info.Model) {
				return
			}
			observe("stream_close", func() {
				source, sessionID := routeAffinityContext(ctx)
				engine.OnStreamClose(ext.StreamCloseOutcome{
					Provider: info.Provider, Model: info.Model,
					Source:       source,
					SessionID:    sessionID,
					BodyDuration: info.BodyDuration,
					OutputTokens: info.OutputTokens,
					Err:          info.Error,
				})
			})
		},
	}
}

func routeAffinityContext(ctx context.Context) (source, sessionID string) {
	sessionID = core.SessionIDFromContext(ctx)
	workflow := core.GetWorkflow(ctx)
	if workflow == nil || workflow.Resolution == nil || !workflow.Resolution.AliasApplied {
		return "", sessionID
	}
	if plan := workflow.Resolution.RoutePlan; plan != nil && strings.TrimSpace(plan.OwnerSource) != "" {
		return strings.TrimSpace(plan.OwnerSource), sessionID
	}
	return workflow.Resolution.RequestedQualifiedModel(), sessionID
}

// engineLabel returns the engine's name for logs, tolerating a panicking
// Name implementation, so recovery paths never re-enter extension code.
func engineLabel(engine ext.RouteEngine) (name string) {
	if engine == nil {
		return ""
	}
	defer func() {
		if recover() != nil {
			name = "unknown"
		}
	}()
	return engine.Name()
}

// mediaCaptureEnabled reports whether any enabled feature writes media: today
// that is request log capture of audio or image bodies.
func mediaCaptureEnabled(cfg *config.Config) bool {
	return cfg.Logging.Enabled && cfg.Logging.LogBodies && (cfg.Logging.LogAudioBodies || cfg.Logging.LogImageBodies)
}
