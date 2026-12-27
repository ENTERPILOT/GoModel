package server

import (
	"context"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/apiaccess"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

// publicRoutes marks routes that take no credential: health checks, the
// dashboard's own pages and assets, callbacks a browser reaches without one.
// The authentication skip list decides that they take none; the mark records
// that leaving them out of every API access group is deliberate.
const publicRoutes apiaccess.Group = "public"

// routeAccess records the API access group of every registered route. Core
// routes declare theirs by registering through in; routes an extension adds
// get one from declareNew. TestEveryRouteDeclaresItsAPIAccessGroup fails for
// a route registered any other way.
type routeAccess struct {
	e *echo.Echo
	// groups maps a route's path, then its method, to its group.
	groups map[string]map[string]apiaccess.Group
	// userPaths holds the limits user paths set; nil when there are none.
	userPaths UserPathAPIAccess
}

// UserPathAPIAccess is the API access limits user paths set on the requests
// under them.
type UserPathAPIAccess interface {
	// DeniedAPIAccess returns the user path whose list keeps a request on
	// userPath from a route of group, or "" when none does.
	DeniedAPIAccess(userPath string, group apiaccess.Group, method, escapedPath string) string
}

func newRouteAccess(e *echo.Echo, userPaths UserPathAPIAccess) *routeAccess {
	return &routeAccess{e: e, groups: map[string]map[string]apiaccess.Group{}, userPaths: userPaths}
}

func (a *routeAccess) declare(group apiaccess.Group, route echo.RouteInfo) {
	methods := a.groups[route.Path]
	if methods == nil {
		methods = map[string]apiaccess.Group{}
		a.groups[route.Path] = methods
	}
	methods[route.Method] = group
}

func (a *routeAccess) declared(method, path string) (apiaccess.Group, bool) {
	group, ok := a.groups[path][method]
	return group, ok
}

// declareNew declares every route register adds as part of group. It is for
// routes an extension registers on Echo itself, which cannot go through in.
// A route it registers in place of a core route under another name, such as
// a page at "/" instead of the dashboard redirect, is new as well.
func (a *routeAccess) declareNew(group apiaccess.Group, register func()) {
	type route struct{ method, path, name string }
	known := map[route]bool{}
	for _, info := range a.e.Router().Routes() {
		known[route{info.Method, info.Path, info.Name}] = true
	}
	register()
	for _, info := range a.e.Router().Routes() {
		if !known[route{info.Method, info.Path, info.Name}] {
			a.declare(group, info)
		}
	}
}

// routeAdder is what *echo.Echo and *echo.Group share.
type routeAdder interface {
	Add(method, path string, handler echo.HandlerFunc, middleware ...echo.MiddlewareFunc) echo.RouteInfo
}

// groupRoutes registers routes that belong to one API access group.
type groupRoutes struct {
	access *routeAccess
	group  apiaccess.Group
	target routeAdder
}

// in returns a registrar whose routes belong to group.
func (a *routeAccess) in(group apiaccess.Group) groupRoutes {
	return a.on(a.e, group)
}

// on is in for routes registered on target, an Echo group.
func (a *routeAccess) on(target routeAdder, group apiaccess.Group) groupRoutes {
	return groupRoutes{access: a, group: group, target: target}
}

// mount returns an Echo group at prefix whose routes belong to group. Echo
// gives a group with middleware catch-all routes of its own; they belong to
// group too, so a path below prefix that no route serves is refused like the
// routes next to it.
func (a *routeAccess) mount(group apiaccess.Group, prefix string, m ...echo.MiddlewareFunc) *echo.Group {
	var mounted *echo.Group
	a.declareNew(group, func() { mounted = a.e.Group(prefix, m...) })
	return mounted
}

func (r groupRoutes) Add(method, path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo {
	route := r.target.Add(method, path, h, m...)
	r.access.declare(r.group, route)
	return route
}

func (r groupRoutes) GET(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo {
	return r.Add(http.MethodGet, path, h, m...)
}

func (r groupRoutes) HEAD(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo {
	return r.Add(http.MethodHead, path, h, m...)
}

func (r groupRoutes) POST(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo {
	return r.Add(http.MethodPost, path, h, m...)
}

func (r groupRoutes) PUT(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo {
	return r.Add(http.MethodPut, path, h, m...)
}

func (r groupRoutes) PATCH(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo {
	return r.Add(http.MethodPatch, path, h, m...)
}

func (r groupRoutes) DELETE(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo {
	return r.Add(http.MethodDelete, path, h, m...)
}

func (r groupRoutes) OPTIONS(path string, h echo.HandlerFunc, m ...echo.MiddlewareFunc) echo.RouteInfo {
	return r.Add(http.MethodOptions, path, h, m...)
}

// matchedGroup returns the group of the route the request matched. matched is
// false when the router found no route, so nothing but its own 404 or 405
// answer runs. A matched route without a declared group has the empty group,
// which no group entry opens.
func (a *routeAccess) matchedGroup(c *echo.Context) (group apiaccess.Group, matched bool) {
	if group, ok := a.declared(c.Request().Method, c.Path()); ok {
		return group, true
	}
	// Rare: a route registered under another method (echo.RouteAny, a
	// group's catch-all), or no route at all.
	route := c.RouteInfo()
	if route.Name == echo.NotFoundRouteName || route.Name == echo.MethodNotAllowedRouteName {
		return "", false
	}
	group, _ = a.declared(route.Method, route.Path)
	return group, true
}

// credentialAPIAccessKey holds the API access of the request's credential: a
// managed key's own list, or what an extension identity may call. The master
// key and requests that took no credential carry none.
type credentialAPIAccessKey struct{}

func withCredentialAPIAccess(ctx context.Context, access []string) context.Context {
	return context.WithValue(ctx, credentialAPIAccessKey{}, access)
}

func credentialAPIAccess(ctx context.Context) (access []string, limited bool) {
	access, limited = ctx.Value(credentialAPIAccessKey{}).([]string)
	return access, limited
}

// unlimitedAPIAccessKey marks a request no API access list applies to: one
// the master key sent, or one for a route that skips authentication. A
// request without the mark and without a credential comes from a gateway that
// asks for none, and still answers to the lists user paths set.
type unlimitedAPIAccessKey struct{}

func setUnlimitedAPIAccess(c *echo.Context) {
	req := c.Request()
	c.SetRequest(req.WithContext(context.WithValue(req.Context(), unlimitedAPIAccessKey{}, true)))
}

func unlimitedAPIAccess(ctx context.Context) bool {
	unlimited, _ := ctx.Value(unlimitedAPIAccessKey{}).(bool)
	return unlimited
}

// An extension identity may call every endpoint but the admin API, which
// takes dashboard access. API access lists are a managed key's; these two
// only put that rule in the guard's terms.
var (
	extensionAPIAccess          = apiaccess.FromFlags(false, true)
	extensionDashboardAPIAccess = apiaccess.FromFlags(true, true)
)

// guard is the one place that decides whether a request may call the route it
// matched: its credential's API access must open the route, and so must the
// list of every user path the request is under. It runs after authentication,
// which puts the credential's API access and bound user path in the request
// context, and before the request body is read. Handlers still apply the
// model checks of the route they serve.
func (a *routeAccess) guard() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			req := c.Request()
			access, limited := credentialAPIAccess(req.Context())
			if !limited && unlimitedAPIAccess(req.Context()) {
				return next(c)
			}
			group, matched := a.matchedGroup(c)
			if !matched || group == publicRoutes {
				return next(c)
			}
			// The escaped path is the one the router matched, as the client
			// sent it.
			if limited && !apiaccess.Allows(access, group, req.Method, req.URL.EscapedPath()) {
				return apiAccessDenied(c, group)
			}
			if a.userPaths != nil {
				if by := a.userPaths.DeniedAPIAccess(requestUserPath(req), group, req.Method, req.URL.EscapedPath()); by != "" {
					return handleError(c, core.NewPermissionError("user path "+by+" does not allow this endpoint").WithCode("user_path_api_access_denied"))
				}
			}
			return next(c)
		}
	}
}

// requestUserPath returns the user path the request runs under: the one its
// credential is bound to or its snapshot holds, else the one its header names.
// Handlers of routes that take no snapshot (GET /v1/models) lift the header
// only later, see applyUserPathHeaderToContext, and they are the ones that
// reject a malformed header; such a request answers to the root here.
func requestUserPath(req *http.Request) string {
	ctx := req.Context()
	if userPath := core.UserPathFromContext(ctx); userPath != "" {
		return userPath
	}
	userPath, err := core.NormalizeUserPath(req.Header.Get(core.UserPathHeaderNameFromContext(ctx)))
	if err != nil {
		return ""
	}
	return userPath
}

// apiAccessDenied answers 403. The admin API and the passthrough routes keep
// the answers they gave when each had a flag of its own.
func apiAccessDenied(c *echo.Context, group apiaccess.Group) error {
	switch group {
	case apiaccess.Admin:
		const message = "identity does not have dashboard access"
		requestlog.EnrichEntryWithError(c, string(core.ErrorTypeAuthentication), message)
		return writeGatewayError(c, (&core.GatewayError{
			Type:       core.ErrorTypeAuthentication,
			Message:    message,
			StatusCode: http.StatusForbidden,
		}).WithCode("dashboard_access_denied"))
	case apiaccess.Passthrough:
		return handleError(c, core.NewPermissionError("this API key does not have passthrough access").WithCode("passthrough_access_denied"))
	}
	return handleError(c, core.NewPermissionError("this API key does not have access to this endpoint").WithCode("api_access_denied"))
}
