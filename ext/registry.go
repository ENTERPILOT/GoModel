package ext

import (
	"io/fs"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/labstack/echo/v5"
)

// Capability names an optional core behavior that an extension can enable.
// Core remains the source of truth for enforcing capabilities; extensions
// only declare which behaviors their startup configuration has unlocked.
type Capability string

const (
	// CapabilityQuotaTemplates enables per-child user-path templates for
	// budgets and rate limits.
	CapabilityQuotaTemplates Capability = "quota_templates"
	// CapabilityCustomerMarkups enables per-customer markups by user path
	// (pricing.user_path_markups).
	CapabilityCustomerMarkups Capability = "customer_markups"
	// CapabilityInvoiceExport enables the per-customer invoice export of
	// billed usage.
	CapabilityInvoiceExport Capability = "invoice_export"
	// CapabilityBilledBudgets enables budgets enforced on billed cost (provider
	// cost plus markup) instead of provider cost.
	CapabilityBilledBudgets Capability = "billed_budgets"
)

// Registry collects extensions to be consumed by the gateway at startup.
// Register everything before the server is constructed (before run.Run or
// app.New); core snapshots each registration list during initialization.
type Registry struct {
	mu              sync.Mutex
	rewriters       []RequestRewriter
	outerMiddleware []echo.MiddlewareFunc
	middleware      []echo.MiddlewareFunc
	routes          []func(*echo.Echo)
	adminRoutes     []func(*echo.Group)
	healthCheckers  []HealthChecker
	publicPaths     []string
	routeEngines    []RouteEngine
	proxySelector   ProxySelector
	keyPolicy       KeyPolicy
	dashboardAssets fs.FS
	settings        []RuntimeSetting
	authenticators  []RequestAuthenticator
	alertSinks      []AlertSink
	capabilities    map[Capability]struct{}
	plugins         []PluginFactory
	license         License

	updateCheckLicense UpdateCheckLicense

	logHandlerWrappers []func(slog.Handler) slog.Handler
}

// EnableCapability unlocks an optional core behavior for this registry.
func (r *Registry) EnableCapability(capability Capability) {
	if capability == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.capabilities == nil {
		r.capabilities = make(map[Capability]struct{})
	}
	r.capabilities[capability] = struct{}{}
}

// HasCapability reports whether an optional core behavior is enabled.
func (r *Registry) HasCapability(capability Capability) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.capabilities[capability]
	return ok
}

// UseOuterMiddleware adds middleware at the outer HTTP boundary, after
// credential-like request URI values are redacted and before access logging,
// recovery, limits, request log capture, and authentication. It is intended for
// observability and correlation middleware that must cover the whole request.
// It must not depend on an authenticated identity.
func (r *Registry) UseOuterMiddleware(m echo.MiddlewareFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.outerMiddleware = append(r.outerMiddleware, m)
}

// RegisterAuthenticator adds a request authentication mechanism. Core bearer
// tokens keep precedence when a request explicitly supplies one.
func (r *Registry) RegisterAuthenticator(authenticator RequestAuthenticator) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.authenticators = append(r.authenticators, authenticator)
}

// RegisterAlertSink adds a destination for gateway alerts, such as budget
// thresholds. Core offers every alert it raises to every registered sink,
// alongside its generic webhook; delivery is at most once and can miss an
// alert, as AlertSink describes.
//
// A sink is a destination, and budget alerts are evaluated only when one
// exists, so a sink turns them on without a webhook. It does so only where
// budgets are enabled (BUDGETS_ENABLED, the default), which in turn needs
// usage tracking (USAGE_ENABLED, the default): on a gateway without them no
// alert is raised and the sink is never called.
func (r *Registry) RegisterAlertSink(sink AlertSink) {
	if sink == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.alertSinks = append(r.alertSinks, sink)
}

// AlertSinks returns a defensive copy of the registered alert sinks.
func (r *Registry) AlertSinks() []AlertSink {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.alertSinks)
}

// RegisterSetting adds a deployment-wide setting exposed through the generic
// admin settings API.
func (r *Registry) RegisterSetting(setting RuntimeSetting) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settings = append(r.settings, setting)
}

// RegisterRewriter adds a request rewriter. Rewriters run in registration
// order, each receiving the previous rewriter's output.
func (r *Registry) RegisterRewriter(rw RequestRewriter) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rewriters = append(r.rewriters, rw)
}

// UseMiddleware adds an Echo middleware that runs after request log capture and
// before gateway authentication, so it can normalize credentials (for
// example an SSO session) before the gateway auth check.
func (r *Registry) UseMiddleware(m echo.MiddlewareFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.middleware = append(r.middleware, m)
}

// RegisterRoutes adds a callback that registers extra routes after all core
// routes. Paths are relative to the server base path. These routes pass
// gateway authentication only; core applies no admin authorization to them,
// even under /admin. Register admin endpoints with RegisterAdminRoutes.
func (r *Registry) RegisterRoutes(fn func(e *echo.Echo)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, fn)
}

// RegisterAdminRoutes adds a callback that registers admin API routes on the
// core /admin group, after the built-in admin routes. Group paths are
// relative to /admin (itself relative to the server base path), and the
// routes get the same authorization as the built-in admin API: the master
// key passes, and managed keys and extension identities need dashboard
// access. Like the built-in admin API, they are only mounted when admin
// endpoints are enabled. Use RegisterRoutes for routes outside that guard.
func (r *Registry) RegisterAdminRoutes(fn func(g *echo.Group)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adminRoutes = append(r.adminRoutes, fn)
}

// RegisterHealthChecker adds a component reported by GET /health/ready.
func (r *Registry) RegisterHealthChecker(checker HealthChecker) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.healthCheckers = append(r.healthCheckers, checker)
}

// AddPublicPaths appends paths to the authentication skip list (for example
// OAuth callback endpoints). A trailing "/*" matches a prefix.
func (r *Registry) AddPublicPaths(paths ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publicPaths = append(r.publicPaths, paths...)
}

// Capabilities returns a sorted snapshot of all enabled capabilities.
func (r *Registry) Capabilities() []Capability {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.capabilities) == 0 {
		return nil
	}
	out := make([]Capability, 0, len(r.capabilities))
	for c := range r.capabilities {
		out = append(out, c)
	}
	slices.Sort(out)
	return out
}

func isNilValue(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

func safeRouteEngineStrategy(engine RouteEngine) (strategy string) {
	if isNilValue(engine) {
		return ""
	}
	defer func() {
		if recover() != nil {
			strategy = ""
		}
	}()
	return strings.ToLower(strings.TrimSpace(engine.Strategy()))
}

func isBuiltinVirtualModelStrategy(strategy string) bool {
	switch strategy {
	case "round_robin", "cost", "failover", "plugin":
		return true
	default:
		return false
	}
}

// RegisterRouteEngine installs a virtual-model routing strategy engine.
// Registering an engine with the same Strategy() replaces the earlier one.
// Passing nil (including a typed nil pointer), an empty/panicking Strategy(),
// or a built-in strategy name is ignored.
func (r *Registry) RegisterRouteEngine(engine RouteEngine) {
	if isNilValue(engine) {
		return
	}
	strategy := safeRouteEngineStrategy(engine)
	if strategy == "" || isBuiltinVirtualModelStrategy(strategy) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, existing := range r.routeEngines {
		if safeRouteEngineStrategy(existing) == strategy {
			r.routeEngines[i] = engine
			return
		}
	}
	r.routeEngines = append(r.routeEngines, engine)
}

// RouteEngines returns a defensive copy of the registered routing engines.
func (r *Registry) RouteEngines() []RouteEngine {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.routeEngines)
}

// RegisterProxySelector installs the selector consulted for the outbound
// proxy of every upstream request whose provider sets no `proxy_url` of its
// own. Only one selector can be active; a later registration replaces an
// earlier one.
func (r *Registry) RegisterProxySelector(sel ProxySelector) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.proxySelector = sel
}

// ProxySelector returns the registered proxy selector, or nil.
func (r *Registry) ProxySelector() ProxySelector {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.proxySelector
}

// RegisterKeyPolicy installs the key policy consulted when an
// extension-authenticated caller creates a managed auth key. Only one policy
// can be active; a later registration replaces an earlier one.
func (r *Registry) RegisterKeyPolicy(policy KeyPolicy) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if isNilValue(policy) {
		policy = nil
	}
	r.keyPolicy = policy
}

// KeyPolicy returns the registered key policy, or nil.
func (r *Registry) KeyPolicy() KeyPolicy {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.keyPolicy
}

// Rewriters returns a defensive copy of the registered rewriters.
func (r *Registry) Rewriters() []RequestRewriter {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.rewriters)
}

// Middleware returns a defensive copy of the registered middleware.
func (r *Registry) Middleware() []echo.MiddlewareFunc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.middleware)
}

// OuterMiddleware returns a defensive copy of registered outer middleware.
func (r *Registry) OuterMiddleware() []echo.MiddlewareFunc {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.outerMiddleware)
}

// Routes returns a defensive copy of the registered route callbacks.
func (r *Registry) Routes() []func(*echo.Echo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.routes)
}

// AdminRoutes returns a defensive copy of the registered admin route callbacks.
func (r *Registry) AdminRoutes() []func(*echo.Group) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.adminRoutes)
}

// HealthCheckers returns a defensive copy of the registered health checkers.
func (r *Registry) HealthCheckers() []HealthChecker {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.healthCheckers)
}

// PublicPaths returns a defensive copy of the registered public paths.
func (r *Registry) PublicPaths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.publicPaths)
}

// Settings returns a defensive copy of the registered runtime settings.
func (r *Registry) Settings() []RuntimeSetting {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.settings)
}

// Authenticators returns a defensive copy of registered request authenticators.
func (r *Registry) Authenticators() []RequestAuthenticator {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.authenticators)
}

// Default is the process-wide registry used by package-level helpers and, by
// default, by run.Run.
var Default = &Registry{}

// RegisterRewriter registers a rewriter on the Default registry.
func RegisterRewriter(rw RequestRewriter) { Default.RegisterRewriter(rw) }

// UseMiddleware registers middleware on the Default registry.
func UseMiddleware(m echo.MiddlewareFunc) { Default.UseMiddleware(m) }

// UseOuterMiddleware registers outer HTTP middleware on the Default registry.
func UseOuterMiddleware(m echo.MiddlewareFunc) { Default.UseOuterMiddleware(m) }

// RegisterRoutes registers a route callback on the Default registry.
func RegisterRoutes(fn func(e *echo.Echo)) { Default.RegisterRoutes(fn) }

// RegisterAdminRoutes registers an admin route callback on the Default registry.
func RegisterAdminRoutes(fn func(g *echo.Group)) { Default.RegisterAdminRoutes(fn) }

// RegisterHealthChecker registers a health checker on the Default registry.
func RegisterHealthChecker(checker HealthChecker) { Default.RegisterHealthChecker(checker) }

// AddPublicPaths registers auth-skip paths on the Default registry.
func AddPublicPaths(paths ...string) { Default.AddPublicPaths(paths...) }

// RegisterRouteEngine registers a routing strategy engine on the Default registry.
func RegisterRouteEngine(engine RouteEngine) { Default.RegisterRouteEngine(engine) }

// RegisterProxySelector installs a proxy selector on the Default registry.
func RegisterProxySelector(sel ProxySelector) { Default.RegisterProxySelector(sel) }

// RegisterKeyPolicy installs a key policy on the Default registry.
func RegisterKeyPolicy(policy KeyPolicy) { Default.RegisterKeyPolicy(policy) }

// RegisterSetting registers a runtime setting on the Default registry.
func RegisterSetting(setting RuntimeSetting) { Default.RegisterSetting(setting) }

// RegisterAuthenticator registers a request authenticator on the Default registry.
func RegisterAuthenticator(authenticator RequestAuthenticator) {
	Default.RegisterAuthenticator(authenticator)
}

// RegisterAlertSink registers an alert sink on the Default registry.
func RegisterAlertSink(sink AlertSink) { Default.RegisterAlertSink(sink) }

// EnableCapability unlocks an optional core behavior on the Default registry.
func EnableCapability(capability Capability) { Default.EnableCapability(capability) }
