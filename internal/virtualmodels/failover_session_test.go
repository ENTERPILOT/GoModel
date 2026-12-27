package virtualmodels

import (
	"context"
	"sync"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sessionRequest resolves source for a session like the request path does and
// returns the request's context and model resolution.
func sessionRequest(t *testing.T, svc *Service, source, session string) (context.Context, *core.RequestModelResolution) {
	t.Helper()
	requested := core.NewRequestedModelSelector(source, "")
	resolution, applied, err := svc.resolveRequested(context.Background(), requested, "", false, session)
	require.NoError(t, err)

	return core.WithSessionID(context.Background(), session), &core.RequestModelResolution{
		Requested:        requested,
		ResolvedSelector: resolution.Resolved,
		AliasApplied:     applied,
		VirtualModelPath: resolution.Path,
	}
}

// failOver records that the failover target served answered a request of
// session that was routed through source.
func failOver(t *testing.T, svc *Service, source, session, served string) {
	t.Helper()
	ctx, resolution := sessionRequest(t, svc, source, session)
	require.NotEqual(t, served, resolution.ResolvedQualifiedModel(), "served must be a failover target")
	selector, err := core.ParseModelSelector(served, "")
	require.NoError(t, err)

	svc.RecordFailover(ctx, resolution, selector)
}

func TestRecordFailover_RepinsSessionToServingTarget(t *testing.T) {
	t.Parallel()
	for _, strategy := range []string{StrategyRoundRobin, StrategyCost, StrategyFailover} {
		t.Run(strategy, func(t *testing.T) {
			svc := newBalancingService(t)
			upsertBalancedVM(t, svc, strategy, nil)

			routed := resolveSession(t, svc, "smart", "sess-a")
			served := "anthropic/claude"
			if routed == served {
				served = "groq/llama"
			}
			failOver(t, svc, "smart", "sess-a", served)

			// The original target stays available — as it does once it
			// recovers — yet the session keeps to the target that served it.
			for range 3 {
				require.Equal(t, served, resolveSession(t, svc, "smart", "sess-a"))
			}
		})
	}
}

func TestRecordFailover_FailoverStrategySendsUnpinnedSessionsToPrimary(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertBalancedVM(t, svc, StrategyFailover, nil)

	require.Equal(t, "openai/gpt-4o", resolveSession(t, svc, "smart", "sess-a"))
	require.Empty(t, svc.sticky.entries, "a session on the primary is not pinned")

	failOver(t, svc, "smart", "sess-a", "groq/llama")
	require.Equal(t, "groq/llama", resolveSession(t, svc, "smart", "sess-a"))
	// Other sessions, and requests with no session, still start at the primary.
	require.Equal(t, "openai/gpt-4o", resolveSession(t, svc, "smart", "sess-b"))
	require.Equal(t, "openai/gpt-4o", resolveSession(t, svc, "smart", ""))
}

func TestRecordFailover_FailoverStrategyKeepsSessionOnFallbackAfterPrimaryReturns(t *testing.T) {
	t.Parallel()
	catalog := balancingCatalog()
	catalog.stale = map[string]bool{"openai/gpt-4o": true}
	svc, err := NewService(newSQLVMStore(t), catalog, true)
	require.NoError(t, err)

	upsertBalancedVM(t, svc, StrategyFailover, nil)

	// The primary is down, so the session starts on the first fallback.
	require.Equal(t, "anthropic/claude", resolveSession(t, svc, "smart", "sess-a"))

	delete(catalog.stale, "openai/gpt-4o")
	require.Equal(t, "anthropic/claude", resolveSession(t, svc, "smart", "sess-a"))
	require.Equal(t, "openai/gpt-4o", resolveSession(t, svc, "smart", "sess-b"))
}

func TestRecordFailover_PinReleasedWhenFallbackBecomesUnavailable(t *testing.T) {
	t.Parallel()
	catalog := balancingCatalog()
	catalog.stale = map[string]bool{}
	svc, err := NewService(newSQLVMStore(t), catalog, true)
	require.NoError(t, err)

	upsertBalancedVM(t, svc, StrategyFailover, nil)
	failOver(t, svc, "smart", "sess-a", "groq/llama")

	catalog.stale["groq/llama"] = true
	require.Equal(t, "openai/gpt-4o", resolveSession(t, svc, "smart", "sess-a"))
	catalog.stale["groq/llama"] = false
	require.Equal(t, "openai/gpt-4o", resolveSession(t, svc, "smart", "sess-a"),
		"a released pin does not come back with its target")
}

func TestRecordFailover_FallbackThatFailsOverRepinsAgain(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertBalancedVM(t, svc, StrategyFailover, nil)

	failOver(t, svc, "smart", "sess-a", "anthropic/claude")
	failOver(t, svc, "smart", "sess-a", "groq/llama")
	require.Equal(t, "groq/llama", resolveSession(t, svc, "smart", "sess-a"))
}

func TestRecordFailover_AffinityOptOutKeepsStatelessRouting(t *testing.T) {
	t.Parallel()
	off := false
	for _, strategy := range []string{StrategyRoundRobin, StrategyFailover} {
		t.Run(strategy, func(t *testing.T) {
			svc := newBalancingService(t)
			upsertBalancedVM(t, svc, strategy, &off)

			failOver(t, svc, "smart", "sess-a", "groq/llama")
			require.Empty(t, svc.sticky.entries)
			if strategy == StrategyFailover {
				require.Equal(t, "openai/gpt-4o", resolveSession(t, svc, "smart", "sess-a"))
			}
		})
	}
}

func TestRecordFailover_IgnoresRequestsWithoutSession(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertBalancedVM(t, svc, StrategyFailover, nil)

	_, resolution := sessionRequest(t, svc, "smart", "")
	svc.RecordFailover(context.Background(), resolution, core.ModelSelector{Provider: "groq", Model: "llama"})
	require.Empty(t, svc.sticky.entries)
}

func TestRecordFailover_IgnoresExplicitProviderRequests(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertRedirect(t, svc, "openai/gpt-4o", StrategyFailover, "openai/gpt-4o", "groq/llama")

	requested := core.NewRequestedModelSelector("gpt-4o", "openai")
	resolution := &core.RequestModelResolution{
		Requested:        requested,
		ResolvedSelector: core.ModelSelector{Provider: "openai", Model: "gpt-4o"},
	}
	ctx := core.WithSessionID(context.Background(), "sess-a")
	svc.RecordFailover(ctx, resolution, core.ModelSelector{Provider: "groq", Model: "llama"})
	require.Empty(t, svc.sticky.entries, "a request that bypassed the redirect is not routed by its pins")
}

func TestRecordFailover_RacingFailoversSettleOnOneTarget(t *testing.T) {
	t.Parallel()
	other := newBalancingService(t)
	upsertBalancedVM(t, other, StrategyRoundRobin, nil)
	ctx, resolution := sessionRequest(t, other, "smart", "sess-a")
	var wg sync.WaitGroup
	for i := range 16 {
		served := core.ModelSelector{Provider: "anthropic", Model: "claude"}
		if i%2 == 1 {
			served = core.ModelSelector{Provider: "groq", Model: "llama"}
		}
		if served.QualifiedModel() == resolution.ResolvedQualifiedModel() {
			served = core.ModelSelector{Provider: "openai", Model: "gpt-4o"}
		}
		wg.Go(func() { other.RecordFailover(ctx, resolution, served) })
	}
	wg.Wait()

	pinned := resolveSession(t, other, "smart", "sess-a")
	assert.NotEqual(t, resolution.ResolvedQualifiedModel(), pinned)
	for range 3 {
		assert.Equal(t, pinned, resolveSession(t, other, "smart", "sess-a"))
	}
}

func TestRecordFailover_ChainRepinsEveryLevelOnTheServingRoute(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertRedirect(t, svc, "cheap", StrategyRoundRobin, "groq/llama", "local/mistral")
	upsertRedirect(t, svc, "resilient", StrategyFailover, "openai/gpt-4o", "cheap")

	require.Equal(t, "openai/gpt-4o", resolveSession(t, svc, "resilient", "sess-a"))
	failOver(t, svc, "resilient", "sess-a", "local/mistral")

	for range 3 {
		require.Equal(t, "local/mistral", resolveSession(t, svc, "resilient", "sess-a"))
	}
	require.Equal(t, "cheap", svc.sticky.entries[stickyKey{source: "resilient", session: "sess-a"}].qualified)
	require.Equal(t, "local/mistral", svc.sticky.entries[stickyKey{source: "cheap", session: "sess-a"}].qualified)
}

func TestRecordFailover_ChainFailoverWithinInnerRedirect(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertRedirect(t, svc, "cheap", StrategyFailover, "groq/llama", "local/mistral")
	upsertRedirect(t, svc, "smart", StrategyRoundRobin, "cheap", "openai/gpt-4o")

	// Round robin starts at the chained leg, whose primary then fails.
	require.Equal(t, "groq/llama", resolveSession(t, svc, "smart", "sess-a"))
	failOver(t, svc, "smart", "sess-a", "local/mistral")

	require.Equal(t, "local/mistral", resolveSession(t, svc, "smart", "sess-a"))
	require.Equal(t, "cheap", svc.sticky.entries[stickyKey{source: "smart", session: "sess-a"}].qualified)
}

func TestRedirectEntry_FollowsFailover(t *testing.T) {
	t.Parallel()
	off := false
	two := []resolvedTarget{{qualified: "a/x"}, {qualified: "b/y"}}
	tests := []struct {
		name      string
		entry     redirectEntry
		hasEngine func(string) bool
		want      bool
	}{
		{"round robin", redirectEntry{strategy: StrategyRoundRobin, targets: two}, nil, true},
		{"failover", redirectEntry{strategy: StrategyFailover, targets: two}, nil, true},
		{"affinity off", redirectEntry{vm: VirtualModel{SessionAffinity: &off}, strategy: StrategyFailover, targets: two}, nil, false},
		{"single target", redirectEntry{strategy: StrategyFailover, targets: two[:1]}, nil, false},
		{"registered engine owns affinity", redirectEntry{strategy: "intelligent", targets: two}, func(s string) bool { return s == "intelligent" }, false},
		{"unregistered engine fallback uses core affinity", redirectEntry{strategy: "intelligent", targets: two}, nil, true},
		{"plugin owns affinity", redirectEntry{strategy: StrategyPlugin, targets: two}, nil, false},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, tt.entry.followsFailover(tt.hasEngine), tt.name)
	}
}

func TestRecordFailover_ProviderlessTargets(t *testing.T) {
	t.Parallel()
	catalog := fakeCatalog{supported: map[string]core.Model{
		"gpt-4o": {ID: "gpt-4o"},
		"llama":  {ID: "llama"},
	}}
	svc, err := NewService(newSQLVMStore(t), catalog, true)
	require.NoError(t, err)
	upsertRedirect(t, svc, "resilient", StrategyFailover, "gpt-4o", "llama")

	ctx, resolution := sessionRequest(t, svc, "resilient", "sess-a")
	require.Equal(t, "gpt-4o", resolution.ResolvedQualifiedModel())
	// The provider router names the provider each attempt ran on.
	resolution.ResolvedSelector = core.ModelSelector{Provider: "openai", Model: "gpt-4o"}
	svc.RecordFailover(ctx, resolution, core.ModelSelector{Provider: "groq", Model: "llama"})

	require.Equal(t, "llama", resolveSession(t, svc, "resilient", "sess-a"))
}

// A redirect lists one model both without a provider and on a named one.
// The named target answered, so it is the one pinned — not the providerless
// target above it, which matches any provider of that model name.
func TestRecordFailover_SameModelWithAndWithoutProvider(t *testing.T) {
	t.Parallel()
	catalog := fakeCatalog{supported: map[string]core.Model{
		"gpt-4o":       {ID: "gpt-4o"},
		"azure/gpt-4o": {ID: "gpt-4o"},
	}}
	svc, err := NewService(newSQLVMStore(t), catalog, true)
	require.NoError(t, err)
	upsertRedirect(t, svc, "resilient", StrategyFailover, "gpt-4o", "azure/gpt-4o")

	ctx, resolution := sessionRequest(t, svc, "resilient", "sess-a")
	require.Equal(t, "gpt-4o", resolution.ResolvedQualifiedModel())
	chain := svc.ResolveFailovers(resolution, core.OperationChatCompletions)
	require.Len(t, chain, 1)
	svc.RecordFailover(ctx, resolution, chain[0])

	require.Equal(t, "azure/gpt-4o", resolveSession(t, svc, "resilient", "sess-a"))
}

// Two branches reach the same concrete model. The session was routed through
// the second; the pin must move off it even though the first declared branch
// also leads to the model that failed.
func TestRecordFailover_SharedLeafUsesTheRoutedBranch(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertRedirect(t, svc, "left", StrategyFailover, "openai/gpt-4o", "local/mistral")
	upsertRedirect(t, svc, "right", StrategyFailover, "openai/gpt-4o", "anthropic/claude")
	upsertRedirect(t, svc, "root", StrategyRoundRobin, "left", "right", "groq/llama")

	require.Equal(t, "openai/gpt-4o", resolveSession(t, svc, "root", "sess-x")) // left
	require.Equal(t, "openai/gpt-4o", resolveSession(t, svc, "root", "sess-a")) // right
	rootKey := stickyKey{source: "root", session: "sess-a"}
	require.Equal(t, "right", svc.sticky.entries[rootKey].qualified)

	failOver(t, svc, "root", "sess-a", "groq/llama")
	require.Equal(t, "groq/llama", svc.sticky.entries[rootKey].qualified)
	require.Equal(t, "groq/llama", resolveSession(t, svc, "root", "sess-a"))
}

// A session failed over into an inner redirect, came back to the primary,
// and later failed over into the inner redirect again. The inner pin left
// from the first visit must follow the target that answered this time.
func TestRecordFailover_MovesStaleInnerPin(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertRedirect(t, svc, "inner", StrategyRoundRobin, "groq/llama", "local/mistral")
	upsertRedirect(t, svc, "outer", StrategyFailover, "openai/gpt-4o", "inner")
	innerKey := stickyKey{source: "inner", session: "sess-a"}
	outerKey := stickyKey{source: "outer", session: "sess-a"}

	failOver(t, svc, "outer", "sess-a", "groq/llama")
	require.Equal(t, "groq/llama", resolveSession(t, svc, "outer", "sess-a"))

	failOver(t, svc, "outer", "sess-a", "openai/gpt-4o")
	require.NotContains(t, svc.sticky.entries, outerKey, "failing back to the primary releases the pin")
	require.Equal(t, "groq/llama", svc.sticky.entries[innerKey].qualified)
	require.Equal(t, "openai/gpt-4o", resolveSession(t, svc, "outer", "sess-a"))

	failOver(t, svc, "outer", "sess-a", "local/mistral")
	require.Equal(t, "local/mistral", svc.sticky.entries[innerKey].qualified)
	require.Equal(t, "local/mistral", resolveSession(t, svc, "outer", "sess-a"))
}

// A single-target redirect between two balancing levels keeps no pin of its
// own and must not stop the level below it from following the failover.
func TestRecordFailover_MovesStaleInnerPinBelowSingleTargetRedirect(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertRedirect(t, svc, "inner", StrategyRoundRobin, "groq/llama", "local/mistral")
	upsertRedirect(t, svc, "bridge", StrategyRoundRobin, "inner")
	upsertRedirect(t, svc, "outer", StrategyFailover, "openai/gpt-4o", "bridge")

	failOver(t, svc, "outer", "sess-a", "groq/llama")
	failOver(t, svc, "outer", "sess-a", "openai/gpt-4o")
	failOver(t, svc, "outer", "sess-a", "local/mistral")

	require.Equal(t, "local/mistral", resolveSession(t, svc, "outer", "sess-a"))
	require.NotContains(t, svc.sticky.entries, stickyKey{source: "bridge", session: "sess-a"})
}

// Failing back to a failover-strategy redirect's primary releases the pin
// instead of pinning the primary, so a later reorder takes effect.
func TestRecordFailover_FailoverStrategyNeverPinsPrimary(t *testing.T) {
	t.Parallel()
	svc := newBalancingService(t)
	upsertRedirect(t, svc, "smart", StrategyFailover, "openai/gpt-4o", "groq/llama")

	failOver(t, svc, "smart", "sess-a", "groq/llama")
	require.Equal(t, "groq/llama", resolveSession(t, svc, "smart", "sess-a"))
	failOver(t, svc, "smart", "sess-a", "openai/gpt-4o")
	require.Empty(t, svc.sticky.entries)

	upsertRedirect(t, svc, "smart", StrategyFailover, "anthropic/claude", "openai/gpt-4o")
	require.Equal(t, "anthropic/claude", resolveSession(t, svc, "smart", "sess-a"))
}
