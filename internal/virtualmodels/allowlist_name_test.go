package virtualmodels

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/users"
)

// allowlist stands in for one API key's allowed models, matched the way the
// users service matches every list on a request's chain.
type allowlist []string

func (a allowlist) AllowsModel(_ context.Context, selector core.ModelSelector, virtualModel string) bool {
	return users.Allows(a, selector, virtualModel)
}

func named(model string) core.RequestedModelSelector {
	return core.NewRequestedModelSelector(model, "")
}

// An allowlist that names a virtual model grants a request for that name the
// models the virtual model routes to, and nothing else.
func TestNameGrant(t *testing.T) {
	t.Parallel()
	llama := core.ModelSelector{Provider: "groq", Model: "llama"}
	claude := core.ModelSelector{Provider: "anthropic", Model: "claude"}
	gpt := core.ModelSelector{Provider: "openai", Model: "gpt-4o"}

	tests := []struct {
		name      string
		allowed   allowlist
		requested core.RequestedModelSelector
		selector  core.ModelSelector
		want      bool
	}{
		{"request for the named virtual model", allowlist{"smart"}, named("smart"), llama, true},
		{"its other target, as failover reaches it", allowlist{"smart"}, named("smart"), claude, true},
		{"the target requested directly", allowlist{"smart"}, named("groq/llama"), llama, false},
		{"the target requested with an explicit provider", allowlist{"smart"}, core.NewRequestedModelSelector("llama", "groq"), llama, false},
		{"a model the virtual model does not route to", allowlist{"smart"}, named("smart"), gpt, false},
		{"no requested name", allowlist{"smart"}, core.RequestedModelSelector{}, llama, false},
		{"another virtual model with the same target", allowlist{"smart"}, named("other"), llama, false},
		{"a target on the list still passes", allowlist{"groq/llama"}, named("smart"), llama, true},
		{"a target off the list is still denied", allowlist{"groq/llama"}, named("smart"), claude, false},
		{"the outer name covers a chained virtual model", allowlist{"outer"}, named("outer"), claude, true},
		{"a chained name does not cover the outer request", allowlist{"smart"}, named("outer"), claude, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			svc := newBalancingService(t)
			upsertRedirect(t, svc, "smart", StrategyFailover, "groq/llama", "anthropic/claude")
			upsertRedirect(t, svc, "other", "", "groq/llama")
			upsertRedirect(t, svc, "outer", "", "smart")
			svc.SetAccessPolicy(tt.allowed)
			ctx := context.Background()

			assert.Equal(t, tt.want, svc.AllowsModel(ctx, tt.requested, tt.selector))
			err := svc.ValidateModelAccess(ctx, tt.requested, tt.selector)
			if tt.want {
				assert.NoError(t, err)
				return
			}
			gatewayErr, ok := err.(*core.GatewayError)
			require.True(t, ok, "err = %v", err)
			require.NotNil(t, gatewayErr.Code)
			assert.Equal(t, "model_access_denied", *gatewayErr.Code)
		})
	}
}

// Routing treats every target of a named virtual model as usable, so a load
// balancer across providers keeps balancing for a key that lists only its name.
func TestNameGrantKeepsEveryTargetInRotation(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertRedirect(t, svc, "balanced", StrategyRoundRobin, "groq/llama", "anthropic/claude")
	upsertRedirect(t, svc, "outer", "", "balanced")
	svc.SetAccessPolicy(allowlist{"balanced", "outer"})
	ctx := context.Background()

	for _, source := range []string{"balanced", "outer"} {
		got := []string{resolveForRequest(t, ctx, svc, source), resolveForRequest(t, ctx, svc, source)}
		assert.ElementsMatch(t, []string{"groq/llama", "anthropic/claude"}, got, source)
	}
}

// The model-side rows still decide first: a name on an allowlist does not
// reach a disabled target or a virtual model outside the caller's user paths.
func TestNameGrantKeepsModelSideRows(t *testing.T) {
	t.Parallel()
	llama := core.ModelSelector{Provider: "groq", Model: "llama"}

	t.Run("disabled target", func(t *testing.T) {
		t.Parallel()
		svc := newBalancingService(t)
		upsertRedirect(t, svc, "smart", StrategyFailover, "groq/llama", "anthropic/claude")
		disableModel(t, svc, "groq/llama")
		svc.SetAccessPolicy(allowlist{"smart"})

		assert.False(t, svc.AllowsModel(context.Background(), named("smart"), llama))
		assert.Equal(t, "anthropic/claude", resolveForRequest(t, context.Background(), svc, "smart"))
	})

	t.Run("scoped virtual model", func(t *testing.T) {
		t.Parallel()
		svc := newBalancingService(t)
		err := svc.Upsert(context.Background(), VirtualModel{
			Source: "smart", Targets: []Target{{Model: "groq/llama"}}, UserPaths: []string{"/team"}, Enabled: true,
		})
		require.NoError(t, err)
		svc.SetAccessPolicy(allowlist{"smart"})

		inScope := core.WithEffectiveUserPath(context.Background(), "/team/alice")
		outOfScope := core.WithEffectiveUserPath(context.Background(), "/other")
		assert.True(t, svc.AllowsModel(inScope, named("smart"), llama))
		assert.False(t, svc.AllowsModel(outOfScope, named("smart"), llama))
	})
}

// A virtual model an allowlist names is listed for the caller, and reported as
// granted by name only when no target is allowed on its own.
func TestNameGrantIsListed(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertRedirect(t, svc, "smart", StrategyFailover, "groq/llama", "anthropic/claude")
	upsertRedirect(t, svc, "plain", "", "openai/gpt-4o")
	upsertRedirect(t, svc, "hidden", "", "local/mistral")
	svc.SetAccessPolicy(allowlist{"smart", "openai/gpt-4o"})
	ctx := context.Background()

	listed := svc.ExposedModelsForUserPath("", func(source string, target core.ModelSelector) bool {
		return svc.AllowsModel(ctx, named(source), target)
	})
	ids := make([]string, 0, len(listed))
	for _, model := range listed {
		ids = append(ids, model.ID)
	}
	assert.Equal(t, []string{"plain", "smart"}, ids)
	assert.Equal(t, []string{"smart"}, svc.GrantedByName(ctx))
}

func TestIsVirtualModel(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertRedirect(t, svc, "team/cheap", "", "groq/llama")
	disableModel(t, svc, "openai/gpt-4o")

	assert.True(t, svc.IsVirtualModel(" team/cheap "))
	assert.False(t, svc.IsVirtualModel("openai/gpt-4o"), "a model policy is not a virtual model to request")
	assert.False(t, svc.IsVirtualModel("missing"))
}

// routerStub resolves model names the way the provider router would for the
// balancing catalog: a bare ID gains its provider, a slash-shaped ID that is
// not a provider prefix belongs to groq, and the "oai" provider type is the
// provider named openai.
func routerStub(requested core.RequestedModelSelector) (core.ModelSelector, bool, error) {
	routes := map[string]core.ModelSelector{
		"gpt-4o":           {Provider: "openai", Model: "gpt-4o"},
		"meta-llama/Llama": {Provider: "groq", Model: "meta-llama/Llama"},
		"oai/gpt-4o":       {Provider: "openai", Model: "gpt-4o"},
	}
	if selector, ok := routes[requested.Model]; ok {
		return selector, true, nil
	}
	selector, err := requested.Normalize()
	return selector, false, err
}

// The router may run a target on a selector spelled differently from its
// declaration. A name on an allowlist covers the target either way.
func TestNameGrantFollowsRouterResolution(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		target string
		routed core.ModelSelector
	}{
		{"bare model", "gpt-4o", core.ModelSelector{Provider: "openai", Model: "gpt-4o"}},
		{"slash-shaped model id", "meta-llama/Llama", core.ModelSelector{Provider: "groq", Model: "meta-llama/Llama"}},
		{"provider type", "oai/gpt-4o", core.ModelSelector{Provider: "openai", Model: "gpt-4o"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			catalog := balancingCatalog()
			catalog.supported[tt.target] = core.Model{ID: tt.target, Object: "model"}
			svc, err := NewService(newSQLVMStore(t), catalog, true)
			require.NoError(t, err)
			svc.SetTargetRouter(routerStub)
			upsertRedirect(t, svc, "smart", "", tt.target)
			svc.SetAccessPolicy(allowlist{"smart"})
			ctx := context.Background()

			require.NoError(t, svc.ValidateModelAccess(ctx, named("smart"), tt.routed))
			require.Error(t, svc.ValidateModelAccess(ctx, named("smart"), core.ModelSelector{Provider: "anthropic", Model: "claude"}))
		})
	}
}

// Listings ask about a target as the router names it, so a virtual model with
// a bare target is listed under a list that allows the target's provider.
func TestNameGrantListsBareTargetByRoutedProvider(t *testing.T) {
	t.Parallel()
	catalog := balancingCatalog()
	catalog.supported["gpt-4o"] = catalog.supported["openai/gpt-4o"]
	svc, err := NewService(newSQLVMStore(t), catalog, true)
	require.NoError(t, err)
	svc.SetTargetRouter(routerStub)
	upsertRedirect(t, svc, "smart", "", "gpt-4o")
	ctx := context.Background()

	// The key names the virtual model; its user path allows the provider.
	svc.SetAccessPolicy(allowlistChain{{"smart"}, {"openai/"}})

	assert.Equal(t, []string{"smart"}, svc.GrantedByName(ctx))
	listed := svc.ExposedModelsForUserPath("", func(source string, target core.ModelSelector) bool {
		return svc.AllowsModel(ctx, named(source), target)
	})
	require.Len(t, listed, 1)
	assert.Equal(t, "smart", listed[0].ID)
}

// allowlistChain is several lists that must each pass, like a key's list and
// the lists of its user path.
type allowlistChain []allowlist

func (c allowlistChain) AllowsModel(ctx context.Context, selector core.ModelSelector, virtualModel string) bool {
	for _, list := range c {
		if !list.AllowsModel(ctx, selector, virtualModel) {
			return false
		}
	}
	return true
}
