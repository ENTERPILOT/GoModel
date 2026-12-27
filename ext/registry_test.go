package ext

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type namedRewriter struct{ name string }

type namedAuthenticator struct{ name string }

func (a *namedAuthenticator) Name() string { return a.name }

func (a *namedAuthenticator) AuthenticateRequest(context.Context, *http.Request) (*Authentication, error) {
	return nil, nil
}

type testRuntimeSetting struct{ value string }

func (s *testRuntimeSetting) Descriptor() SettingDescriptor {
	return SettingDescriptor{Key: "test.setting", Value: s.value}
}

func (s *testRuntimeSetting) Apply(value string) error {
	s.value = value
	return nil
}

func (r *namedRewriter) Name() string { return r.name }

func (r *namedRewriter) Rewrite(_ context.Context, _ Input) (*Result, error) {
	return nil, nil
}

func TestRegistryPreservesRegistrationOrder(t *testing.T) {
	reg := &Registry{}
	names := []string{"first", "second", "third"}
	for _, name := range names {
		reg.RegisterRewriter(&namedRewriter{name: name})
	}

	got := reg.Rewriters()
	require.Len(t, got, len(names))
	for i, rw := range got {
		assert.Equal(t, names[i], rw.Name())
	}
}

func TestRegistrySnapshotsAreIsolated(t *testing.T) {
	reg := &Registry{}
	reg.RegisterRewriter(&namedRewriter{name: "one"})
	reg.AddPublicPaths("/sso/callback")

	rewriters := reg.Rewriters()
	paths := reg.PublicPaths()

	reg.RegisterRewriter(&namedRewriter{name: "two"})
	reg.AddPublicPaths("/sso/login")

	assert.Len(t, rewriters, 1, "earlier snapshot must not grow")
	assert.Equal(t, []string{"/sso/callback"}, paths)
	assert.Len(t, reg.Rewriters(), 2)
	assert.Len(t, reg.PublicPaths(), 2)
}

func TestRegistryCollectsMiddlewareAndRoutes(t *testing.T) {
	reg := &Registry{}
	reg.UseOuterMiddleware(func(next echo.HandlerFunc) echo.HandlerFunc { return next })
	reg.UseMiddleware(func(next echo.HandlerFunc) echo.HandlerFunc { return next })
	reg.RegisterRoutes(func(_ *echo.Echo) {})
	reg.RegisterAdminRoutes(func(_ *echo.Group) {})

	assert.Len(t, reg.OuterMiddleware(), 1)
	assert.Len(t, reg.Middleware(), 1)
	assert.Len(t, reg.Routes(), 1)
	assert.Len(t, reg.AdminRoutes(), 1)
}

type namedHealthChecker struct{ name string }

func (c namedHealthChecker) Name() string { return c.name }

func (namedHealthChecker) CheckHealth(context.Context) HealthStatus { return HealthOK }

func TestRegistryCollectsHealthCheckers(t *testing.T) {
	reg := &Registry{}
	reg.RegisterHealthChecker(namedHealthChecker{name: "vaults"})

	snapshot := reg.HealthCheckers()
	require.Len(t, snapshot, 1)
	assert.Equal(t, "vaults", snapshot[0].Name())
	reg.RegisterHealthChecker(namedHealthChecker{name: "other"})
	assert.Len(t, snapshot, 1, "earlier snapshot must not grow")
	assert.Len(t, reg.HealthCheckers(), 2)
}

func TestRegistryCollectsRequestAuthenticators(t *testing.T) {
	reg := &Registry{}
	reg.RegisterAuthenticator(&namedAuthenticator{name: "oidc"})

	snapshot := reg.Authenticators()
	require.Len(t, snapshot, 1)
	assert.Equal(t, "oidc", snapshot[0].Name())
	reg.RegisterAuthenticator(&namedAuthenticator{name: "other"})
	assert.Len(t, snapshot, 1, "earlier snapshot must not grow")
}

func TestRegistryCollectsRuntimeSettings(t *testing.T) {
	reg := &Registry{}
	reg.RegisterSetting(&testRuntimeSetting{value: "high"})

	snapshot := reg.Settings()
	require.Len(t, snapshot, 1)
	reg.RegisterSetting(&testRuntimeSetting{value: "low"})
	assert.Len(t, snapshot, 1, "earlier snapshot must not grow")
	assert.Len(t, reg.Settings(), 2)
}

func TestRegistryCapabilitiesDefaultOffAndCanBeEnabled(t *testing.T) {
	reg := &Registry{}

	assert.False(t, reg.HasCapability(CapabilityQuotaTemplates))
	reg.EnableCapability("")
	assert.False(t, reg.HasCapability(CapabilityQuotaTemplates))

	reg.EnableCapability(CapabilityQuotaTemplates)
	assert.True(t, reg.HasCapability(CapabilityQuotaTemplates))
}

func TestRegistryConcurrentRegistration(t *testing.T) {
	reg := &Registry{}
	const workers = 16

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			reg.RegisterRewriter(&namedRewriter{name: "w"})
			reg.UseOuterMiddleware(func(next echo.HandlerFunc) echo.HandlerFunc { return next })
			reg.UseMiddleware(func(next echo.HandlerFunc) echo.HandlerFunc { return next })
			reg.AddPublicPaths("/p")
			reg.EnableCapability(CapabilityQuotaTemplates)
			reg.WrapLogHandler(func(h slog.Handler) slog.Handler { return h })
			_ = reg.Rewriters()
			_ = reg.LogHandlerWrappers()
			_ = reg.HasCapability(CapabilityQuotaTemplates)
		})
	}
	wg.Wait()

	assert.Len(t, reg.Rewriters(), workers)
	assert.Len(t, reg.OuterMiddleware(), workers)
	assert.Len(t, reg.Middleware(), workers)
	assert.Len(t, reg.PublicPaths(), workers)
	assert.Len(t, reg.LogHandlerWrappers(), workers)
	assert.True(t, reg.HasCapability(CapabilityQuotaTemplates))
}

type namedRouteEngine struct {
	name     string
	strategy string
}

func (e *namedRouteEngine) Name() string                                          { return e.name }
func (e *namedRouteEngine) Strategy() string                                      { return e.strategy }
func (e *namedRouteEngine) ValidateConfig(map[string]any, []map[string]any) error { return nil }
func (e *namedRouteEngine) Route(context.Context, RouteContext) (RoutePlan, bool) {
	return RoutePlan{}, false
}
func (e *namedRouteEngine) OnAttemptStart(RouteTarget)          {}
func (e *namedRouteEngine) OnAttemptHeader(AttemptHeaderOutcome) {}
func (e *namedRouteEngine) OnStreamClose(StreamCloseOutcome)    {}

type panicStrategyRouteEngine struct{}

func (panicStrategyRouteEngine) Name() string                                          { return "bad" }
func (panicStrategyRouteEngine) Strategy() string                                      { panic("boom") }
func (panicStrategyRouteEngine) ValidateConfig(map[string]any, []map[string]any) error { return nil }
func (panicStrategyRouteEngine) Route(context.Context, RouteContext) (RoutePlan, bool) {
	return RoutePlan{}, false
}
func (panicStrategyRouteEngine) OnAttemptStart(RouteTarget)           {}
func (panicStrategyRouteEngine) OnAttemptHeader(AttemptHeaderOutcome) {}
func (panicStrategyRouteEngine) OnStreamClose(StreamCloseOutcome)     {}

func TestRegistryRouteEngines(t *testing.T) {
	reg := &Registry{}
	assert.Empty(t, reg.RouteEngines())

	reg.RegisterRouteEngine(nil)
	var typedNil *namedRouteEngine
	reg.RegisterRouteEngine(typedNil)
	reg.RegisterRouteEngine(&namedRouteEngine{name: "blank", strategy: ""})
	reg.RegisterRouteEngine(panicStrategyRouteEngine{})
	for _, builtin := range []string{"round_robin", "COST", " failover ", "plugin"} {
		reg.RegisterRouteEngine(&namedRouteEngine{name: "hijack", strategy: builtin})
	}
	assert.Empty(t, reg.RouteEngines())

	reg.RegisterRouteEngine(&namedRouteEngine{name: "first", strategy: "intelligent"})
	reg.RegisterRouteEngine(&namedRouteEngine{name: "other", strategy: "custom"})
	reg.RegisterRouteEngine(&namedRouteEngine{name: "replacement", strategy: "INTELLIGENT"})

	got := reg.RouteEngines()
	require.Len(t, got, 2)
	assert.Equal(t, "replacement", got[0].Name())
	assert.Equal(t, "other", got[1].Name())
}

func TestRegistryDashboardAssets(t *testing.T) {
	reg := &Registry{}
	assert.Nil(t, reg.DashboardAssets())

	fsys := fstest.MapFS{"static/dist/index.html": {Data: []byte("<html></html>")}}
	reg.SetDashboardAssets(fsys)
	require.NotNil(t, reg.DashboardAssets())

	reg.SetDashboardAssets(nil)
	assert.Nil(t, reg.DashboardAssets())
}

func TestRouteTargetQualified(t *testing.T) {
	tests := []struct {
		name   string
		target RouteTarget
		want   string
	}{
		{name: "provider and model", target: RouteTarget{Provider: "openai", Model: "gpt-4o"}, want: "openai/gpt-4o"},
		{name: "empty provider keeps the separator", target: RouteTarget{Model: "gpt-4o"}, want: "/gpt-4o"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.target.Qualified())
		})
	}
}

func TestRejectionErrorMessage(t *testing.T) {
	err := &RejectionError{Status: 422, Code: "policy_violation", Message: "blocked by policy"}
	assert.Equal(t, "request rejected (422 policy_violation): blocked by policy", err.Error())
}

type namedProxySelector struct{ name string }

func (s *namedProxySelector) Name() string { return s.name }

func (s *namedProxySelector) SelectProxy(ProxyRequest) (*url.URL, error) { return nil, nil }

func TestRegistryProxySelectorSingleSlot(t *testing.T) {
	reg := &Registry{}
	assert.Nil(t, reg.ProxySelector())

	reg.RegisterProxySelector(&namedProxySelector{name: "first"})
	reg.RegisterProxySelector(&namedProxySelector{name: "second"})
	got := reg.ProxySelector()
	require.NotNil(t, got)
	assert.Equal(t, "second", got.Name())

	reg.RegisterProxySelector(nil)
	assert.Nil(t, reg.ProxySelector())
}

func TestRegistryLicenseDefaultsToNoneAndClearsOnEmptyBadge(t *testing.T) {
	var reg Registry
	_, ok := reg.License()
	assert.False(t, ok)

	expires := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	want := License{Badge: "PRO", Trial: true, ExpiresAt: expires, ValidUntil: expires, WarningWindow: 7 * 24 * time.Hour}
	reg.SetLicense(want)
	got, ok := reg.License()
	require.True(t, ok)
	assert.Equal(t, want, got)

	reg.SetLicense(License{})
	_, ok = reg.License()
	assert.False(t, ok)
}
