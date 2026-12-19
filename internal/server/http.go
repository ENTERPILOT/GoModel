package server

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"net/http"
	httppprof "net/http/pprof"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/ext"

	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/enterpilot/gomodel/internal/admin"
	"github.com/enterpilot/gomodel/internal/admin/dashboard"
	"github.com/enterpilot/gomodel/internal/apiaccess"
	batchstore "github.com/enterpilot/gomodel/internal/batch"
	"github.com/enterpilot/gomodel/internal/conversationstore"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/filestore"
	"github.com/enterpilot/gomodel/internal/gateway"
	"github.com/enterpilot/gomodel/internal/mcpgateway"
	"github.com/enterpilot/gomodel/internal/mediastore"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/responsecache"
	"github.com/enterpilot/gomodel/internal/responsestore"
	"github.com/enterpilot/gomodel/internal/session"
	"github.com/enterpilot/gomodel/internal/tagging"
	"github.com/enterpilot/gomodel/internal/usage"
	"github.com/enterpilot/gomodel/internal/versioncheck"
)

// Server wraps the Echo server
type Server struct {
	echo    *echo.Echo
	handler *Handler
	// routes holds the API access group every route declared.
	routes                  *routeAccess
	responseCacheMiddleware *responsecache.ResponseCacheMiddleware
	responseStore           responsestore.Store
	conversationStore       conversationstore.Store
	tlsConfig               *tls.Config
}

const (
	inboundServerReadTimeout       = 30 * time.Second
	inboundServerReadHeaderTimeout = 10 * time.Second
	inboundServerWriteTimeout      = 30 * time.Second
	// inboundServerIdleTimeout keeps idle keep-alive connections open longer
	// than the common 60s load balancer idle timeout, so the balancer closes
	// first instead of reusing a connection the gateway is closing. Left unset,
	// net/http would fall back to the 30s ReadTimeout.
	inboundServerIdleTimeout = 120 * time.Second

	// GracefulDrainTimeout bounds how long the HTTP server waits for in-flight
	// requests to finish once shutdown begins. Streamed model responses run far
	// longer than any drain window worth waiting for, so this is deliberately a
	// cutoff rather than a promise: past it the remaining connections are cut
	// and shutdown moves on to flushing usage and request log records. It is sized
	// for the short requests that can actually finish — a dashboard fetch, a
	// health check — not for model traffic.
	//
	// It must stay below run.shutdownTimeout, which covers QuiesceTimeout
	// before this drain and the flushes and database close that follow it.
	// Exported so that relationship is checked rather than merely asserted
	// here — see TestGracefulDrainFitsInsideTheShutdownBudget in the run
	// package.
	GracefulDrainTimeout = 10 * time.Second
)

// Config holds server configuration options
type Config struct {
	BasePath                        string                                 // URL path prefix where the app is mounted (default: /)
	MasterKey                       string                                 // Optional: Master key for authentication
	MasterKeyDisabled               bool                                   // Master key authentication turned off: require a credential and never open admin bootstrap
	Authenticator                   BearerTokenAuthenticator               // Optional: managed API key authenticator
	MetricsEnabled                  bool                                   // Whether to expose Prometheus metrics endpoint
	MetricsEndpoint                 string                                 // HTTP path for metrics endpoint (default: /metrics)
	MetricsRequireAuth              bool                                   // Stop exempting the metrics endpoint from authentication; no effect when the gateway has none configured
	BodySizeLimit                   string                                 // Max request body size (e.g., "10M", "1024K")
	StreamStallTimeout              time.Duration                          // Max time one response write on a model route waits for the client to read; 0 disables
	PprofEnabled                    bool                                   // Whether to expose debug profiling routes at /debug/pprof/*
	AccessLogEnabled                bool                                   // Emit per-request HTTP access logs to stdout (default: false)
	RequestLogger                   requestlog.LoggerInterface             // Optional: Request logger for request/response logging
	RequestLogReader                requestlog.Reader                      // Optional: request log lookup used for dashboard interaction continuations
	UsageLogger                     usage.LoggerInterface                  // Optional: Usage logger for token tracking
	ResponseCostEnabled             bool                                   // Return each model request's calculated cost to its caller (usage.cost in the body, and X-GoModel-Cost headers on buffered responses)
	ResponseCostBilled              bool                                   // With ResponseCostEnabled: return the billed cost instead of the provider cost (markups enabled)
	BudgetChecker                   BudgetChecker                          // Optional: per-user-path budget checker
	RateLimiter                     RateLimiter                            // Optional: per-user-path rate limiter
	UsageSummarizer                 UsageSummarizer                        // Optional: usage aggregates for the self-service GET /v1/usage endpoint
	PricingResolver                 usage.PricingResolver                  // Optional: Resolves pricing for cost calculation
	ModelResolver                   RequestModelResolver                   // Optional: explicit model resolver used during workflow resolution
	ModelAuthorizer                 RequestModelAuthorizer                 // Optional: request-scoped concrete model access controller
	UserPathAPIAccess               UserPathAPIAccess                      // Optional: the API access limits user paths set on the requests under them
	WorkflowPolicyResolver          RequestWorkflowPolicyResolver          // Optional: persisted workflow resolver used during workflow resolution
	FailoverResolver                RequestFailoverResolver                // Optional: translated-route failover resolver
	FailoverPolicy                  *gateway.FailoverPolicy                // Optional: which errors trigger failover and how many targets to try; nil applies the defaults
	TranslatedRequestPatcher        TranslatedRequestPatcher               // Optional: request patcher for translated routes after workflow resolution
	PluginChainsResolver            PluginChainsResolver                   // Optional: response/stream phase plugin chains per request workflow
	BatchRequestPreparer            BatchRequestPreparer                   // Optional: batch request preparer before native provider submission
	ExposedModelLister              ExposedModelLister                     // Optional: additional public models to merge into GET /v1/models
	KeepOnlyAliasesAtModelsEndpoint bool                                   // Whether GET /v1/models should hide concrete provider models
	VLLMDiscoveryCompat             bool                                   // Whether GET /v1/models should advertise models the way a vLLM runtime does
	PassthroughSemanticEnrichers    []core.PassthroughSemanticEnricher     // Optional: provider-owned passthrough semantic enrichers before workflow resolution
	BatchStore                      batchstore.Store                       // Optional: Batch lifecycle persistence store
	FileStore                       filestore.Store                        // Optional: File provider mapping persistence store
	MediaStore                      *mediastore.Service                    // Optional: where logged audio and image payloads are stored
	ResponseStore                   responsestore.Store                    // Optional: Responses lifecycle persistence store
	ConversationStore               conversationstore.Store                // Optional: Conversations lifecycle persistence store
	LogOnlyModelInteractions        bool                                   // Only log AI model endpoints (default: true)
	DisablePassthroughRoutes        bool                                   // Disable /p/{provider}/{endpoint} route registration
	DisableLiteLLMTags              bool                                   // Leave LiteLLM tags alone: no labels from them and no stripping
	RealtimeEnabled                 bool                                   // Enable the realtime websocket routes (/v1/realtime, /v1/realtime/translations) and passthrough upgrades
	AuthVerifyEnabled               bool                                   // Enable the credential check route (GET /v1/auth/verify); off by default
	MCPEnabled                      bool                                   // Enable the MCP gateway routes /mcp and /mcp/{server}
	MCPGateway                      *mcpgateway.Service                    // MCP gateway service (nil if disabled or not wired)
	EnabledPassthroughProviders     []string                               // Provider types enabled on /p/{provider}/... passthrough routes
	AllowPassthroughV1Alias         *bool                                  // Allow /p/{provider}/v1/... aliases; nil defaults to true
	UserPathHeader                  string                                 // Header carrying the request user path (default: X-GoModel-User-Path)
	AdminEndpointsEnabled           bool                                   // Whether admin API endpoints are enabled
	AdminUIEnabled                  bool                                   // Whether admin dashboard UI is enabled
	AdminHandler                    *admin.Handler                         // Admin API handler (nil if disabled)
	DashboardHandler                *dashboard.Handler                     // Dashboard UI handler (nil if disabled)
	SwaggerEnabled                  bool                                   // Whether to expose the Swagger UI at /swagger/index.html
	ResponseCacheMiddleware         *responsecache.ResponseCacheMiddleware // Optional: response cache middleware for cacheable endpoints
	GuardrailsHash                  string                                 // Optional: SHA-256 hash of active guardrail rules; stored in context post-patch for semantic cache
	IPExtractor                     echo.IPExtractor                       // Optional: trusted client IP extraction strategy for proxied deployments
	StorageProbe                    ReadinessProbe                         // Optional: primary storage connectivity check; failure makes /health/ready report not_ready (503)
	CacheProbe                      ReadinessProbe                         // Optional: Redis cache connectivity check; failure makes /health/ready report degraded (200, non-blocking)
	ModelInventory                  ModelInventory                         // Optional: model registry; no models with providers configured makes /health/ready report degraded (200, non-blocking)
	HealthCheckers                  []ext.HealthChecker                    // Optional: extension components reported by /health/ready (degraded: 200, down: 503)
	RequestRewriters                []ext.RequestRewriter                  // Optional: raw-body rewriters invoked on inference ingress (post-auth, pre-workflow-resolution)
	OuterMiddleware                 []echo.MiddlewareFunc                  // Optional: extension middleware after sensitive URI redaction, before logging/recovery/limits
	ExtraMiddleware                 []echo.MiddlewareFunc                  // Optional: extension middleware registered after request logging, before gateway auth
	ExtraRoutes                     []func(*echo.Echo)                     // Optional: extension route registration callbacks invoked after core routes
	ExtraAdminRoutes                []func(*echo.Group)                    // Optional: extension callbacks mounted on the /admin group behind the admin gate
	ExtraAuthSkipPaths              []string                               // Optional: extension paths appended to the auth skip list ("/*" suffix matches a prefix)
	RequestAuthenticators           []ext.RequestAuthenticator             // Optional extension-provided request authentication mechanisms
	Tagging                         *tagging.Service                       // Optional: request labelling based on configured tagging headers
	SessionDetector                 *session.Detector                      // Optional: client session identification for sticky routing and request log grouping
	VersionChecker                  *versioncheck.Checker                  // Optional: daily update check backing GET /version
	TLSConfig                       *tls.Config                            // Optional: serve HTTPS with this configuration; nil serves plain HTTP
	ClientCertificatesRequired      bool                                   // With TLSConfig: reject requests without a verified client certificate, except the health probes
}

// effectiveMasterKey returns the master key this gateway accepts as a
// credential. A deployment that disabled master key authentication accepts
// none, whatever the field still holds.
func (c *Config) effectiveMasterKey() string {
	if c == nil || c.MasterKeyDisabled {
		return ""
	}
	return c.MasterKey
}

// ReadinessProbe verifies that a dependency the gateway owns is reachable.
// It is deliberately narrow so the server stays decoupled from concrete storage
// and cache types. Upstream provider reachability is intentionally NOT a probe:
// an external provider outage must not pull a healthy gateway out of rotation.
type ReadinessProbe interface {
	Ping(ctx context.Context) error
}

// ModelInventory reports how many models are routable and how many providers
// are configured. Providers with no models means model discovery has not
// succeeded yet and nothing is cached: requests fail with 503 until it does.
type ModelInventory interface {
	ModelCount() int
	ProviderCount() int
}

// New creates a new HTTP server
func New(provider core.RoutableProvider, cfg *Config) *Server {
	// The router-level NotFoundHandler fires only when no route matches the
	// path at all, so unknown routes get a dialect-aware canonical error
	// envelope while echo's 405 handling for known paths stays intact (a
	// wildcard RouteNotFound route would shadow it and turn 405s into 404s).
	e := echo.NewWithConfig(echo.Config{
		Router: echo.NewRouter(echo.RouterConfig{
			AllowOverwritingRoute: true,
			NotFoundHandler:       handleRouteNotFound,
		}),
		JSONSerializer: goJSONSerializer{},
		// Errors no handler reported (recovered panics, responses the JSON
		// serializer could not encode) get the canonical envelope and a log
		// line instead of echo's silent, bare "Internal Server Error".
		HTTPErrorHandler: gatewayErrorHandler,
	})
	e.Logger = slog.Default()
	// HSTS runs first so responses the base path rejects carry it too.
	if cfg != nil && cfg.TLSConfig != nil {
		e.Pre(strictTransportSecurity)
	}
	basePath := configuredBasePath(cfg)
	if basePath != "/" {
		e.Pre(stripBasePathMiddleware(basePath))
	}
	if cfg != nil && cfg.TLSConfig != nil && cfg.ClientCertificatesRequired {
		e.Pre(requireClientCertificate)
	}
	// Keep client IP handling explicit after Echo v5.1.0 changed RealIP defaults.
	// Direct extraction is the safe baseline unless a caller opts into trusted
	// proxy header handling via Config.IPExtractor.
	e.IPExtractor = echo.ExtractIPDirect()
	if cfg != nil && cfg.IPExtractor != nil {
		e.IPExtractor = cfg.IPExtractor
	}

	// Get loggers from config (may be nil)
	var requestLogger requestlog.LoggerInterface
	var usageLogger usage.LoggerInterface
	var budgetChecker BudgetChecker
	var pricingResolver usage.PricingResolver
	if cfg != nil {
		requestLogger = cfg.RequestLogger
		usageLogger = cfg.UsageLogger
		budgetChecker = cfg.BudgetChecker
		pricingResolver = cfg.PricingResolver
	}

	var modelResolver RequestModelResolver
	var modelAuthorizer RequestModelAuthorizer
	var workflowPolicyResolver RequestWorkflowPolicyResolver
	var failoverResolver RequestFailoverResolver
	var translatedRequestPatcher TranslatedRequestPatcher
	var userPathAPIAccess UserPathAPIAccess
	if cfg != nil {
		modelResolver = cfg.ModelResolver
		modelAuthorizer = cfg.ModelAuthorizer
		userPathAPIAccess = cfg.UserPathAPIAccess
		workflowPolicyResolver = cfg.WorkflowPolicyResolver
		failoverResolver = cfg.FailoverResolver
		translatedRequestPatcher = cfg.TranslatedRequestPatcher
	}

	handler := newHandlerWithAuthorizer(provider, requestLogger, usageLogger, pricingResolver, modelResolver, modelAuthorizer, workflowPolicyResolver, failoverResolver, translatedRequestPatcher)
	handler.budgetChecker = budgetChecker
	if cfg != nil {
		handler.failoverPolicy = cfg.FailoverPolicy
		handler.rateLimiter = cfg.RateLimiter
		handler.usageSummarizer = cfg.UsageSummarizer
	}
	if cfg != nil {
		handler.batchRequestPreparer = cfg.BatchRequestPreparer
		handler.pluginChains = cfg.PluginChainsResolver
		handler.exposedModelLister = cfg.ExposedModelLister
		handler.keepOnlyAliasesAtModelsEndpoint = cfg.KeepOnlyAliasesAtModelsEndpoint
		handler.vllmDiscoveryCompat = cfg.VLLMDiscoveryCompat
		handler.responseCache = cfg.ResponseCacheMiddleware
		handler.guardrailsHash = cfg.GuardrailsHash
		handler.storageProbe = cfg.StorageProbe
		handler.cacheProbe = cfg.CacheProbe
		handler.modelInventory = cfg.ModelInventory
		handler.healthCheckers = validHealthCheckers(cfg.HealthCheckers)
	}
	if cfg != nil && cfg.EnabledPassthroughProviders != nil {
		handler.setEnabledPassthroughProviders(cfg.EnabledPassthroughProviders)
	}
	// Mirror the route-registration default below: a nil config enables realtime
	// so the documented default and the registered route stay consistent.
	handler.realtimeEnabled = cfg == nil || cfg.RealtimeEnabled
	if cfg != nil {
		handler.versionChecker = cfg.VersionChecker
		handler.masterKey = cfg.effectiveMasterKey()
	}
	if cfg != nil {
		handler.mcpEnabled = cfg.MCPEnabled
		handler.mcpGateway = cfg.MCPGateway
	}
	if cfg != nil && !passthroughV1PrefixNormalizationEnabled(cfg) {
		handler.normalizePassthroughV1Prefix = false
	}
	if cfg != nil && cfg.BatchStore != nil {
		handler.SetBatchStore(cfg.BatchStore)
	}
	if cfg != nil && cfg.FileStore != nil {
		handler.SetFileStore(cfg.FileStore)
	}
	if cfg != nil && cfg.MediaStore != nil {
		handler.SetMediaStore(cfg.MediaStore)
	}
	if cfg != nil && cfg.ResponseStore != nil {
		handler.SetResponseStore(cfg.ResponseStore)
	}
	if cfg != nil && cfg.ConversationStore != nil {
		handler.SetConversationStore(cfg.ConversationStore)
	}

	// Build list of paths that skip authentication
	authSkipPaths := []string{"/health", "/health/ready", "/version"}
	var authRequiredPaths []string

	// Determine metrics path
	metricsPath := config.ResolveMetricsEndpoint("")
	if cfg != nil && cfg.MetricsEnabled {
		configuredPath := path.Clean("/" + cfg.MetricsEndpoint)
		metricsPath = config.ResolveMetricsEndpointWithPprof(cfg.MetricsEndpoint, cfg.PprofEnabled)
		// Prevent metrics endpoint from shadowing API routes (security: auth bypass)
		if metricsPath != configuredPath && cfg.MetricsEndpoint != "" {
			slog.Warn("metrics endpoint conflicts with API routes or is a route pattern, using /metrics instead",
				"configured", cfg.MetricsEndpoint,
				"normalized", configuredPath)
		}
		if cfg.MetricsRequireAuth {
			// Named explicitly so a custom path under another exemption, such
			// as /swagger/* or an extension's public path, stays protected.
			authRequiredPaths = append(authRequiredPaths, metricsPath)
		} else {
			authSkipPaths = append(authSkipPaths, metricsPath)
		}
	}

	// Admin dashboard pages and static assets skip auth (/* enables prefix matching)
	if cfg != nil && cfg.AdminUIEnabled && cfg.DashboardHandler != nil {
		authSkipPaths = append(authSkipPaths, "/admin/dashboard", "/admin/dashboard/*", "/admin/static/*")
	}
	// When no bootstrap master key is configured, keep admin APIs reachable so
	// the dashboard can recover managed-key access instead of locking itself
	// out. A master key that was deliberately turned off is not an absent one:
	// that deployment wants managed keys enforced, admin API included.
	if cfg != nil && cfg.effectiveMasterKey() == "" && !cfg.MasterKeyDisabled && !hasRequestAuthenticators(cfg.RequestAuthenticators) && cfg.AdminEndpointsEnabled && cfg.AdminHandler != nil {
		authSkipPaths = append(authSkipPaths, "/admin/*")
	}
	// The MCP OAuth callback is reached by a browser redirect from an
	// authorization server, without the dashboard's bearer token; its
	// single-use state and binding cookie authenticate it instead.
	if cfg != nil && cfg.AdminEndpointsEnabled && cfg.AdminHandler != nil {
		authSkipPaths = append(authSkipPaths, admin.MCPOAuthCallbackPath)
	}
	if cfg != nil && cfg.SwaggerEnabled && SwaggerAvailable() {
		authSkipPaths = append(authSkipPaths, "/swagger/*")
	}
	if cfg != nil && cfg.PprofEnabled {
		authSkipPaths = append(authSkipPaths, "/debug/pprof", "/debug/pprof/*")
	}
	if cfg != nil {
		authSkipPaths = append(authSkipPaths, cfg.ExtraAuthSkipPaths...)
	}

	// Global middleware stack (order matters)
	// Scrub credential-like query values before the outer access logger
	// snapshots RequestURI. URL.RawQuery remains intact for handlers.
	e.Use(redactSensitiveRequestURI())
	e.Use(middleware.Recover())
	// Outer extension middleware covers the complete HTTP request while still
	// seeing the credential-redacted URI. It runs before access logging,
	// limits, request logging, and auth, so it must not depend on identity.
	if cfg != nil {
		for _, m := range cfg.OuterMiddleware {
			e.Use(m)
		}
	}
	// Access logger (Echo's RequestLogger) is opt-in (ACCESS_LOG_ENABLED=true)
	// to avoid per-request stdout formatting and I/O overhead on the hot path.
	if cfg != nil && cfg.AccessLogEnabled {
		if cfg.LogOnlyModelInteractions {
			e.Use(middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
				Skipper: func(c *echo.Context) bool {
					return !core.IsModelInteractionPath(c.Request().URL.Path)
				},
				LogStatus:        true,
				LogURI:           true,
				LogMethod:        true,
				LogLatency:       true,
				LogProtocol:      true,
				LogRemoteIP:      true,
				LogHost:          true,
				LogURIPath:       true,
				LogUserAgent:     true,
				LogRequestID:     true,
				LogContentLength: true,
				LogResponseSize:  true,
				// LogAttrs with typed attrs: slog.Info's variadic ...any would box
				// every value (an allocation each) on every model request.
				LogValuesFunc: func(c *echo.Context, v middleware.RequestLoggerValues) error {
					slog.LogAttrs(context.Background(), slog.LevelInfo, "REQUEST",
						slog.String("method", v.Method),
						slog.String("uri", v.URI),
						slog.Int("status", v.Status),
						slog.String("latency", v.Latency.String()),
						slog.String("host", v.Host),
						slog.String("bytes_in", v.ContentLength),
						slog.Int64("bytes_out", v.ResponseSize),
						slog.String("user_agent", v.UserAgent),
						slog.String("remote_ip", v.RemoteIP),
						slog.String("request_id", v.RequestID),
					)
					return nil
				},
			}))
		} else {
			e.Use(middleware.RequestLogger())
		}
	}
	// Body size limit (default: 10MB)
	bodySizeLimit := "10M"
	if cfg != nil && cfg.BodySizeLimit != "" {
		bodySizeLimit = cfg.BodySizeLimit
	}
	bodyLimitBytes := parseBodySizeLimitBytes(bodySizeLimit)
	e.Use(middleware.BodyLimit(bodyLimitBytes))

	e.Use(modelInteractionWriteDeadlineMiddleware(streamStallTimeout(cfg)))

	// Ingress capture (before auth/request logging/model validation so they can consume
	// shared request state; the body is added after auth). Also assigns the
	// per-request ID: the snapshot middleware runs unconditionally and calls
	// ensureRequestID first thing, so a separate request-ID middleware would
	// just repeat that work (a second context wrap + request copy) on every
	// request.
	userPathHeaderName := configuredUserPathHeader(cfg)
	handler.userPathHeaderName = userPathHeaderName
	e.Use(RequestSnapshotCapture(userPathHeaderName))

// markLiteLLMTagsDoNotPass marks the LiteLLM tags header do-not-pass in
// the request context when the client sent it. Header-only (no body
// read), so it is safe before authentication; session detection further
// down the chain then never adopts the raw tags value as a session id.
func markLiteLLMTagsDoNotPass() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			req := c.Request()
			if len(req.Header.Values(liteLLMTagsHeader)) > 0 {
				ctx := core.WithTaggingStripHeaders(req.Context(), withStripHeader(core.TaggingStripHeadersFromContext(req.Context()), liteLLMTagsHeader))
				c.SetRequest(req.WithContext(ctx))
			}
			return next(c)
		}
	}
}

	// Mark the LiteLLM tags header do-not-pass before session detection
	// (which runs post-auth, ahead of LiteLLMTags): detection must never
	// adopt that header as a session id. Header-only, no body read, so
	// it is safe pre-auth; LiteLLMTags re-marks it idempotently later.
	if cfg == nil || !cfg.DisableLiteLLMTags {
		e.Use(markLiteLLMTagsDoNotPass())
	}

	// Request labelling from configured tagging headers (after snapshot capture so
	// request logging still sees the original headers, before request logging so
	// entries can record the labels)
	if cfg != nil && cfg.Tagging != nil {
		e.Use(TaggingCapture(cfg.Tagging))
	}

	if cfg != nil && len(cfg.PassthroughSemanticEnrichers) > 0 {
		e.Use(PassthroughSemanticEnrichment(provider, cfg.PassthroughSemanticEnrichers, passthroughV1PrefixNormalizationEnabled(cfg)))
	}

	// Request logging runs before workflow resolution so early workflow resolution/validation
	// failures are still logged. The middleware defers request capture and
	// dynamically gates response capture on the final resolved workflow, so
	// RequestLogs=false still suppresses per-request capture work.
	if cfg != nil && cfg.RequestLogger != nil && cfg.RequestLogger.Config().Enabled {
		e.Use(requestlog.Middleware(cfg.RequestLogger))
	}

	// Registered after the request log middleware, so the request log capture
	// sees the response as the client receives it, cost included. Not
	// registered while off, so responses stay exactly as they are.
	if cfg != nil && cfg.ResponseCostEnabled {
		e.Use(responseCostMiddleware(cfg.ResponseCostBilled))
	}

	// Extension middleware runs after request log capture and before gateway auth so
	// extensions (e.g. SSO sessions) can normalize credentials for the auth check.
	if cfg != nil {
		for _, m := range cfg.ExtraMiddleware {
			e.Use(m)
		}
	}

	// Authentication (skips public paths)
	// Register by authenticator presence; its Enabled state can change at runtime.
	authMiddlewareRegistered := cfg != nil && (cfg.effectiveMasterKey() != "" || cfg.Authenticator != nil || hasRequestAuthenticators(cfg.RequestAuthenticators) || cfg.MasterKeyDisabled)
	if authMiddlewareRegistered {
		e.Use(NewAuthMiddleware(AuthMiddlewareConfig{
			MasterKey:             cfg.effectiveMasterKey(),
			Authenticator:         cfg.Authenticator,
			RequestAuthenticators: cfg.RequestAuthenticators,
			SkipPaths:             authSkipPaths,
			RequiredPaths:         authRequiredPaths,
			// The dashboard redirects skip auth by route, not by path, so a
			// handler an extension registers at the same path stays protected.
			SkipRouteNames:    []string{dashboardRedirectRouteName},
			UserPathHeader:    userPathHeaderName,
			RequireCredential: cfg.MasterKeyDisabled,
		}))
	}

	// API access: which routes the authenticated credential may call. Every
	// route below declares the group it belongs to by registering through
	// routes; the guard denies before the body is read.
	routes := newRouteAccess(e, userPathAPIAccess)
	e.Use(routes.guard())

	// The body is read only once the caller is authenticated: a request
	// without credentials must not make the gateway decompress or buffer it.
	e.Use(requestDecompression(bodyLimitBytes))
	e.Use(RequestBodyCapture())

	// Session identification runs after auth so session ids are scoped by the
	// EFFECTIVE user path (a managed key's bound path, not the ingress header)
	// and before workflow resolution, which consumes the id for sticky
	// virtual-model routing. The request log middleware re-reads the id after the
	// handler returns, so persisted entries carry it even though they are
	// created earlier in the chain.
	if cfg != nil && cfg.SessionDetector != nil {
		e.Use(sessionCapture(cfg.SessionDetector, cfg.RequestLogReader, handler.previousResponseSession, !authMiddlewareRegistered))
	}

	// LiteLLM tags become labels post-auth (only authenticated bodies are
	// read) and before request rewriters and workflow resolution, which see
	// the body without them. Turned off, requests keep their tags untouched.
	if cfg == nil || !cfg.DisableLiteLLMTags {
		e.Use(LiteLLMTags(requestLogger))
	}

	// Request rewriters run post-auth (rewriters only see authenticated
	// traffic) and pre-workflow-resolution (body rewrites, including "model",
	// affect routing, failover, guardrails, budgets, and caching). Not
	// registered when no rewriters exist, so the default build pays nothing.
	if cfg != nil && len(cfg.RequestRewriters) > 0 {
		e.Use(RequestRewriteMiddleware(cfg.RequestRewriters, requestLogger))
	}

	// File references are checked on the body the handlers will read, so
	// after the rewriters, and before routing spends anything on the request.
	e.Use(fileReferenceScope(routes, func() filestore.Store { return handler.fileStore }))

	// Workflow resolution resolves the request-scoped workflow after auth so
	// managed auth key user-path overrides are visible to policy resolution while
	// still keeping workflow resolution failures loggable through the request log middleware.
	e.Use(WorkflowResolutionWithResolverAndPolicy(provider, modelResolver, workflowPolicyResolver))

	// Public routes
	public := routes.in(publicRoutes)
	public.GET("/health", handler.Health)
	public.GET("/health/ready", handler.Ready)
	public.GET("/version", handler.Version)
	registerSwagger(public, cfg)
	if cfg != nil && cfg.MetricsEnabled {
		// Metrics take no credential unless METRICS_REQUIRE_AUTH asks for
		// one; then they are something a key reads about the gateway.
		metrics := public
		if cfg.MetricsRequireAuth {
			metrics = routes.in(apiaccess.Info)
		}
		metrics.GET(metricsPath, echo.WrapHandler(promhttp.Handler()))
	}
	if cfg != nil && cfg.PprofEnabled {
		public.GET("/debug/pprof", echo.WrapHandler(http.HandlerFunc(httppprof.Index)))
		public.GET("/debug/pprof/", echo.WrapHandler(http.HandlerFunc(httppprof.Index)))
		public.GET("/debug/pprof/cmdline", echo.WrapHandler(http.HandlerFunc(httppprof.Cmdline)))
		public.GET("/debug/pprof/profile", echo.WrapHandler(http.HandlerFunc(httppprof.Profile)))
		public.GET("/debug/pprof/symbol", echo.WrapHandler(http.HandlerFunc(httppprof.Symbol)))
		public.GET("/debug/pprof/trace", echo.WrapHandler(http.HandlerFunc(httppprof.Trace)))
		public.GET("/debug/pprof/:profile", func(c *echo.Context) error {
			httppprof.Handler(c.Param("profile")).ServeHTTP(c.Response(), c.Request())
			return nil
		})
	}

	// API routes, by the API access group that opens them to a managed key.
	// OpenAI holds the /v1 routes no other group claims.
	openai := routes.in(apiaccess.OpenAI)
	anthropic := routes.in(apiaccess.Anthropic)
	gemini := routes.in(apiaccess.Gemini)
	info := routes.in(apiaccess.Info)
	if cfg == nil || !cfg.DisablePassthroughRoutes {
		passthrough := routes.in(apiaccess.Passthrough)
		passthrough.GET("/p/:provider/*", handler.ProviderPassthrough)
		passthrough.POST("/p/:provider/*", handler.ProviderPassthrough)
		passthrough.PUT("/p/:provider/*", handler.ProviderPassthrough)
		passthrough.PATCH("/p/:provider/*", handler.ProviderPassthrough)
		passthrough.DELETE("/p/:provider/*", handler.ProviderPassthrough)
		passthrough.HEAD("/p/:provider/*", handler.ProviderPassthrough)
		passthrough.OPTIONS("/p/:provider/*", handler.ProviderPassthrough)
	}
	info.GET("/v1/models", handler.ListModels)
	// Model IDs carry the provider prefix and may contain several slashes, so
	// retrieve is a wildcard route; it only matches under /v1/models/ and
	// therefore shadows no other /v1 route.
	info.GET("/v1/models/*", handler.RetrieveModel)
	info.GET("/v1/usage", handler.UsageStatus)
	// Opt-in: the route answers questions about credentials, so it is only
	// mounted where an operator asked for it.
	if cfg != nil && cfg.AuthVerifyEnabled {
		info.GET("/v1/auth/verify", handler.AuthVerify)
	}
	openai.POST("/v1/chat/completions", handler.ChatCompletion)
	anthropic.POST("/v1/messages", handler.Messages)
	anthropic.POST("/v1/messages/count_tokens", handler.CountMessageTokens)
	anthropic.POST("/v1/messages/batches", handler.MessagesBatches)
	anthropic.GET("/v1/messages/batches", handler.ListMessagesBatches)
	anthropic.GET("/v1/messages/batches/:id", handler.GetMessagesBatch)
	anthropic.POST("/v1/messages/batches/:id/cancel", handler.CancelMessagesBatch)
	anthropic.DELETE("/v1/messages/batches/:id", handler.DeleteMessagesBatch)
	anthropic.GET("/v1/messages/batches/:id/results", handler.MessagesBatchResults)
	// Gemini API dialect. The model, which may contain slashes, and the method
	// share the last path segment ({model}:generateContent), so both verbs are
	// wildcard routes; they only match under /v1beta/models/.
	gemini.GET("/v1beta/models", handler.ListGeminiModels)
	gemini.GET("/v1beta/models/*", handler.GetGeminiModel)
	gemini.POST("/v1beta/models/*", handler.GeminiModelMethod)
	openai.POST("/v1/responses/input_tokens", handler.ResponseInputTokens)
	openai.POST("/v1/responses/compact", handler.CompactResponse)
	openai.GET("/v1/responses/:id/input_items", handler.ListResponseInputItems)
	openai.POST("/v1/responses/:id/cancel", handler.CancelResponse)
	openai.GET("/v1/responses/:id", handler.GetResponse)
	openai.DELETE("/v1/responses/:id", handler.DeleteResponse)
	openai.POST("/v1/responses", handler.Responses)
	openai.POST("/v1/conversations", handler.CreateConversation)
	openai.POST("/v1/conversations/:id/items", handler.CreateConversationItems)
	openai.GET("/v1/conversations/:id/items", handler.ListConversationItems)
	openai.GET("/v1/conversations/:id/items/:item_id", handler.GetConversationItem)
	openai.DELETE("/v1/conversations/:id/items/:item_id", handler.DeleteConversationItem)
	openai.GET("/v1/conversations/:id", handler.GetConversation)
	openai.POST("/v1/conversations/:id", handler.UpdateConversation)
	openai.DELETE("/v1/conversations/:id", handler.DeleteConversation)
	openai.POST("/v1/embeddings", handler.Embeddings)
	openai.POST("/v1/audio/speech", handler.AudioSpeech)
	// GoModel extension (not OpenAI): voice discovery for a TTS model.
	openai.GET("/v1/audio/voices", handler.AudioVoices)
	openai.POST("/v1/audio/transcriptions", handler.AudioTranscriptions)
	openai.POST("/v1/audio/translations", handler.AudioTranslations)
	openai.POST("/v1/images/generations", handler.ImageGenerations)
	openai.POST("/v1/images/edits", handler.ImageEdits)
	openai.POST("/v1/moderations", handler.Moderations)
	// System One decisions (Jev / Kev, Microsoft-Decision-1). The handler
	// answers 404 until a jev, openrouter, or azure provider is configured.
	openai.POST("/v1/systemone", handler.SystemOne)
	openai.POST("/v1/systemone/permute", handler.SystemOnePermute)
	openai.POST("/v1/systemone/separate", handler.SystemOneSeparate)
	// OpenAI Decisions. The handler answers 404 until an openai, jev,
	// openrouter, or azure provider is configured.
	openai.POST("/v1/decisions", handler.Decisions)
	if cfg == nil || cfg.RealtimeEnabled {
		openai.GET("/v1/realtime", handler.Realtime)
		openai.POST("/v1/realtime/calls", handler.RealtimeCalls)
		openai.POST("/v1/realtime/client_secrets", handler.RealtimeClientSecrets)
		// Speech translation sessions have their own provider surface; the
		// gateway mirrors it so OpenAI clients need no rewriting.
		openai.GET("/v1/realtime/translations", handler.RealtimeTranslations)
		openai.POST("/v1/realtime/translations/calls", handler.RealtimeTranslationCalls)
		openai.POST("/v1/realtime/translations/client_secrets", handler.RealtimeTranslationClientSecrets)
	}
	if cfg != nil && cfg.MCPEnabled && cfg.MCPGateway != nil {
		mcp := routes.in(apiaccess.MCP)
		mcp.POST("/mcp", handler.MCP)
		mcp.GET("/mcp", handler.MCP)
		mcp.DELETE("/mcp", handler.MCP)
		mcp.POST("/mcp/:server", handler.MCPServer)
		mcp.GET("/mcp/:server", handler.MCPServer)
		mcp.DELETE("/mcp/:server", handler.MCPServer)
	}
	openai.POST("/v1/files", handler.CreateFile)
	openai.GET("/v1/files", handler.ListFiles)
	openai.GET("/v1/files/:id", handler.GetFile)
	openai.DELETE("/v1/files/:id", handler.DeleteFile)
	openai.GET("/v1/files/:id/content", handler.GetFileContent)
	openai.POST("/v1/batches", handler.Batches)
	openai.GET("/v1/batches", handler.ListBatches)
	openai.GET("/v1/batches/:id", handler.GetBatch)
	openai.POST("/v1/batches/:id/cancel", handler.CancelBatch)
	openai.GET("/v1/batches/:id/results", handler.BatchResults)

	// Admin API routes (behind ADMIN_ENDPOINTS_ENABLED flag). They form the
	// admin group: a managed key needs it in its API access and an extension
	// identity needs dashboard access; the master key always passes.
	if cfg != nil && cfg.AdminEndpointsEnabled && cfg.AdminHandler != nil {
		// Admin responses are large, highly compressible JSON (request log entries
		// carrying request/response bodies, usage aggregates), so gzip cuts
		// the wire size roughly an order of magnitude. The live-log SSE
		// stream is exempt: each event must flush to the client immediately,
		// and buffering it behind a compressor delays delivery.
		adminGzip := middleware.GzipWithConfig(middleware.GzipConfig{
			Skipper: func(c *echo.Context) bool {
				return strings.HasSuffix(c.Request().URL.Path, "/live/logs")
			},
		})
		public.GET(admin.MCPOAuthCallbackPath, cfg.AdminHandler.MCPOAuthCallback)
		adminGroup := routes.mount(apiaccess.Admin, "/admin", adminGzip)
		cfg.AdminHandler.RegisterRoutes(routes.on(adminGroup, apiaccess.Admin))
		// Extension admin routes share the group, so they get exactly the
		// built-in admin API's authorization; an identity limited to named
		// admin permissions needs the settings permissions for them. They
		// are not mirrored onto the deprecated legacy alias below.
		extensionAdminGroup := adminGroup.Group("", admin.RequireExtensionRoutePermission())
		routes.declareNew(apiaccess.Admin, func() {
			for _, register := range cfg.ExtraAdminRoutes {
				register(extensionAdminGroup)
			}
		})

		// Legacy alias under /admin/api/v1/* — accepted until adminLegacySunset
		// to give operators a window to migrate. Responses carry Deprecation,
		// Sunset, and Link headers per RFC 8594 / draft-ietf-httpapi-deprecation-header.
		legacy := routes.on(routes.mount(apiaccess.Admin, "/admin/api/v1", adminLegacyDeprecationMiddleware, adminGzip), apiaccess.Admin)
		cfg.AdminHandler.RegisterRoutes(legacy)
		// DashboardConfig moved within /admin from /dashboard/config to
		// /runtime/config; preserve the historical legacy path explicitly.
		legacy.GET("/dashboard/config", cfg.AdminHandler.DashboardConfig)
	}

	// Admin dashboard UI routes (behind ADMIN_UI_ENABLED flag)
	if cfg != nil && cfg.AdminUIEnabled && cfg.DashboardHandler != nil {
		public.GET("/admin/dashboard", cfg.DashboardHandler.Index)
		public.GET("/admin/dashboard/*", cfg.DashboardHandler.Index)
		public.GET("/admin/static/*", cfg.DashboardHandler.Static)
		// Probes and link checkers use HEAD; it answers with GET's headers.
		public.HEAD("/admin/dashboard", cfg.DashboardHandler.Index)
		public.HEAD("/admin/dashboard/*", cfg.DashboardHandler.Index)
		public.HEAD("/admin/static/*", cfg.DashboardHandler.Static)

		// A browser opening the gateway's root or /admin lands on the
		// dashboard. The redirect is temporary (302): a permanent one is cached
		// by browsers and would outlive turning the UI off or moving BASE_PATH.
		// A path something else already serves (METRICS_ENDPOINT=/) keeps it,
		// and extension routes register later and may still claim these paths.
		registerDashboardRedirects(e, routes, config.JoinBasePath(basePath, "/admin/dashboard"))
	}

	// Extension routes register after all core routes. They are a group of
	// their own, which the standard API access covers.
	if cfg != nil {
		routes.declareNew(apiaccess.Extension, func() {
			for _, register := range cfg.ExtraRoutes {
				register(e)
			}
		})
	}

	var rcm *responsecache.ResponseCacheMiddleware
	if cfg != nil {
		rcm = cfg.ResponseCacheMiddleware
	}
	srv := &Server{
		echo:                    e,
		handler:                 handler,
		routes:                  routes,
		responseCacheMiddleware: rcm,
		responseStore:           handler.currentResponseStore(),
		conversationStore:       handler.conversationStore,
	}
	if cfg != nil {
		srv.tlsConfig = cfg.TLSConfig
	}
	return srv
}

// adminLegacySunset is the sunset date advertised on responses served from the
// deprecated /admin/api/v1/* alias. Format follows RFC 7231 HTTP-date.
const adminLegacySunset = "Sun, 09 Aug 2026 00:00:00 GMT"

// adminLegacyDeprecationMiddleware tags responses on the legacy /admin/api/v1/*
// alias with deprecation signals so clients can detect the move to /admin/*.
func adminLegacyDeprecationMiddleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		h := c.Response().Header()
		h.Set("Deprecation", "true")
		h.Set("Sunset", adminLegacySunset)
		h.Set("Link", `</admin/>; rel="successor-version"`)
		return next(c)
	}
}

func passthroughV1PrefixNormalizationEnabled(cfg *Config) bool {
	if cfg == nil || cfg.AllowPassthroughV1Alias == nil {
		return true
	}
	return *cfg.AllowPassthroughV1Alias
}

// Start starts the HTTP server on the given address and exits when ctx is canceled.
func (s *Server) Start(ctx context.Context, addr string) error {
	sc := newGatewayStartConfig(addr)
	sc.TLSConfig = s.tlsConfig
	return sc.Start(ctx, s.echo)
}

// StartWithListener starts the HTTP server using a pre-bound listener. The
// gateway serves this way in production — the listening socket outlives each
// configuration a reload installs — and tests use it to reserve a loopback
// port up front, so it configures the server exactly like Start does: same
// inbound timeouts, same drain window. Unlike Start, it quiesces before that
// drain (see QuiesceTimeout), since the socket it serves outlives it.
func (s *Server) StartWithListener(ctx context.Context, listener net.Listener) error {
	if listener == nil {
		return errors.New("listener is required")
	}
	// The listening socket outlives this server, so stopping is quiesced
	// before Echo shuts down: see QuiesceTimeout.
	q := newQuiescer()
	served := q.listen(listener)
	// Echo wraps only listeners it creates itself, so a pre-bound one is
	// wrapped here. net/http then negotiates HTTP/2 through ALPN.
	if s.tlsConfig != nil {
		served = tls.NewListener(served, s.tlsConfig)
	}
	sc := newGatewayStartConfigForListener(served)
	configure := sc.BeforeServeFunc
	sc.BeforeServeFunc = func(server *http.Server) error {
		if err := configure(server); err != nil {
			return err
		}
		q.instrument(server)
		return nil
	}

	// Echo shuts the server down when its context ends; that happens only
	// once ctx has ended and the accepted connections have been quiesced.
	echoCtx, stopEcho := context.WithCancel(context.WithoutCancel(ctx))
	defer stopEcho()
	go func() {
		select {
		case <-ctx.Done():
			q.quiesce(listener, QuiesceTimeout)
			stopEcho()
		case <-echoCtx.Done():
		}
	}()
	return sc.Start(echoCtx, s.echo)
}

// Shutdown releases server resources. The HTTP server itself is stopped by
// cancelling the context passed to Start; this method drains any in-flight
// response cache and snapshot writes, closes the cache store, and closes the
// response and conversation stores.
func (s *Server) Shutdown(_ context.Context) error {
	var firstErr error
	if s.responseCacheMiddleware != nil {
		if err := s.responseCacheMiddleware.Close(); err != nil {
			firstErr = err
		}
	}
	s.handler.drainSnapshotWrites()
	if s.responseStore != nil {
		if err := s.responseStore.Close(); err != nil {
			if firstErr == nil {
				firstErr = err
			} else {
				slog.Warn("response store close failed during shutdown", "error", err)
			}
		}
	}
	if s.conversationStore != nil {
		if err := s.conversationStore.Close(); err != nil {
			if firstErr == nil {
				firstErr = err
			} else {
				slog.Warn("conversation store close failed during shutdown", "error", err)
			}
		}
	}
	return firstErr
}

// ServeHTTP implements the http.Handler interface, allowing Server to be used with httptest
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.echo.ServeHTTP(w, r)
}

func newGatewayStartConfig(addr string) echo.StartConfig {
	return echo.StartConfig{
		Address:    addr,
		HideBanner: true,
		BeforeServeFunc: func(server *http.Server) error {
			return configureGatewayHTTPServer(server)
		},
		// Echo's own default is an implicit 10s that reports the cutoff as an
		// unexplained error. Both are set here so the drain window is sized
		// against the application's shutdown budget and so cutting a stream
		// short on Ctrl+C reads as the routine event it is.
		GracefulTimeout: GracefulDrainTimeout,
		OnShutdownError: func(err error) {
			slog.Warn("closing requests still in flight at the shutdown deadline",
				"graceful_timeout", GracefulDrainTimeout,
				"error", err,
			)
		},
	}
}

// newGatewayStartConfig with a pre-bound listener. Echo ignores Address once
// Listener is set; it is filled in anyway so the two describe the same server.
func newGatewayStartConfigForListener(listener net.Listener) echo.StartConfig {
	sc := newGatewayStartConfig(listener.Addr().String())
	sc.Listener = listener
	return sc
}

func configureGatewayHTTPServer(server *http.Server) error {
	if server == nil {
		return nil
	}

	// Keep an explicit server-wide write timeout for ordinary routes. Long-lived
	// model interaction routes clear it per request before provider work begins.
	server.ReadTimeout = inboundServerReadTimeout
	server.ReadHeaderTimeout = inboundServerReadHeaderTimeout
	server.WriteTimeout = inboundServerWriteTimeout
	server.IdleTimeout = inboundServerIdleTimeout
	return nil
}

// modelInteractionWriteDeadlineMiddleware swaps the server-wide absolute
// write deadline for a per-write stall deadline on model interaction routes:
// a model response may run for minutes, but no single write to the client
// should wait longer than stallTimeout for the client to read. A stallTimeout
// of zero only clears the absolute deadline, leaving writes unbounded.
func modelInteractionWriteDeadlineMiddleware(stallTimeout time.Duration) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if !core.IsModelInteractionPath(c.Request().URL.Path) {
				return next(c)
			}
			ctl := http.NewResponseController(c.Response())
			if err := ctl.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
				slog.Warn("failed to clear write deadline for model interaction",
					"path", c.Request().URL.Path,
					"request_id", requestIDFromContextOrHeader(c.Request()),
					"error", err,
				)
			}
			if stallTimeout <= 0 {
				return next(c)
			}
			// Installed beneath echo's Response rather than around it, so the
			// stall writer sees the connection's own flush errors and stays
			// hidden from the wrappers later middleware adds on top.
			res, err := echo.UnwrapResponse(c.Response())
			if err != nil {
				slog.Warn("stream stall timeout not applied: response writer cannot be unwrapped",
					"path", c.Request().URL.Path,
					"request_id", requestIDFromContextOrHeader(c.Request()),
					"error", err,
				)
				return next(c)
			}
			res.ResponseWriter = newStallDeadlineWriter(res.ResponseWriter, stallTimeout)
			err = next(c)
			// The handler's last deadline would otherwise still apply to the
			// trailing writes net/http makes after it returns (the chunked
			// terminator), which may come much later than the last body write.
			_ = ctl.SetWriteDeadline(time.Time{})
			return err
		}
	}
}

// streamStallTimeout resolves the per-write client stall deadline for model
// interaction routes. A nil config (tests constructing the server directly)
// gets the documented default; an explicit zero disables it.
func streamStallTimeout(cfg *Config) time.Duration {
	if cfg == nil {
		return time.Duration(config.DefaultStreamStallTimeoutSeconds) * time.Second
	}
	return cfg.StreamStallTimeout
}

func parseBodySizeLimitBytes(limit string) int64 {
	limit = strings.TrimSpace(limit)
	if limit == "" {
		return config.DefaultBodySizeLimit
	}

	value, err := config.ParseBodySizeLimitBytes(limit)
	if err != nil {
		slog.Warn("invalid body size limit, falling back to default", "configured", limit)
		return config.DefaultBodySizeLimit
	}

	return value
}

// dashboardRedirectPaths are the paths a browser is sent from to the dashboard.
var dashboardRedirectPaths = []string{"/", "/admin", "/admin/"}

// dashboardRedirectRouteName names the redirect routes, which the auth
// middleware lets through without a credential (see SkipRouteNames).
const dashboardRedirectRouteName = "gomodel.dashboard-redirect"

// registerDashboardRedirects answers GET and HEAD on dashboardRedirectPaths
// with a temporary redirect to target, the dashboard's public URL (BASE_PATH
// included). A path that already has a GET or HEAD route is left alone, so a
// HEAD request is never redirected away from what GET serves.
func registerDashboardRedirects(e *echo.Echo, access *routeAccess, target string) {
	redirect := func(c *echo.Context) error {
		return c.Redirect(http.StatusFound, target)
	}
	routes := e.Router().Routes()
	methods := []string{http.MethodGet, http.MethodHead}
	for _, path := range dashboardRedirectPaths {
		if slices.ContainsFunc(methods, func(method string) bool {
			_, err := routes.FindByMethodPath(method, path)
			return err == nil
		}) {
			continue
		}
		for _, method := range methods {
			route, err := e.AddRoute(echo.Route{Method: method, Path: path, Name: dashboardRedirectRouteName, Handler: redirect})
			if err != nil {
				slog.Warn("dashboard redirect not registered", "method", method, "path", path, "error", err)
				continue
			}
			access.declare(publicRoutes, route)
		}
	}
}
