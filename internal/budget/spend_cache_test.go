package budget

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeClock is the wall clock of a spend cache under test.
type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) advance(d time.Duration) { c.now = c.now.Add(d) }

// newCachedService returns a service whose spend cache runs on the returned
// clock.
func newCachedService(t *testing.T, store Store, options ...ServiceOption) (*Service, *fakeClock) {
	t.Helper()
	service, err := NewService(context.Background(), store, options...)
	require.NoError(t, err)
	clock := &fakeClock{now: time.Date(2026, time.April, 25, 12, 0, 0, 0, time.UTC)}
	service.spend.now = clock.Now
	return service, clock
}

// admissionBudgets has a budget of every kind the admission checks read.
func admissionBudgets() []Budget {
	return []Budget{
		{Scope: ScopeUserPath, Subject: "/team", PeriodSeconds: PeriodDailySeconds, Amount: 10},
		{Scope: ScopeLabel, Subject: "acme", CostBasis: CostBasisBilled, PeriodSeconds: PeriodDailySeconds, Amount: 10},
		{Scope: ScopeProvider, Subject: "openai", PeriodSeconds: PeriodDailySeconds, Amount: 10},
	}
}

// Every check a request runs reads the store once per SpendCacheTTL.
func TestAdmissionReusesSpendWithinTTL(t *testing.T) {
	evalAt := time.Date(2026, time.April, 25, 12, 0, 0, 0, time.UTC)
	subjects := Subjects{UserPath: "/team/app", Labels: []string{"acme"}, Provider: "openai"}
	tests := []struct {
		name string
		// reads is the store reads one admitted check makes with nothing
		// cached.
		reads int
		check func(ctx context.Context, service *Service) bool
	}{
		{name: "Check", reads: 1, check: func(ctx context.Context, service *Service) bool {
			return service.Check(ctx, subjects, evalAt) == nil
		}},
		{name: "CheckWithResults", reads: 1, check: func(ctx context.Context, service *Service) bool {
			_, err := service.CheckWithResults(ctx, subjects, evalAt)
			return err == nil
		}},
		{name: "CheckCacheHit", reads: 1, check: func(ctx context.Context, service *Service) bool {
			return service.CheckCacheHit(ctx, subjects, evalAt) == nil
		}},
		{name: "ProviderWithinBudget", reads: 1, check: func(ctx context.Context, service *Service) bool {
			return service.ProviderWithinBudget(ctx, "openai")
		}},
		// The target's provider budgets, then the consumer budgets admission
		// skipped for the non-billable primary.
		{name: "FailoverWithinBudget", reads: 2, check: func(ctx context.Context, service *Service) bool {
			return service.FailoverWithinBudget(ctx, "byok", "openai")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := core.WithRequestLabels(core.WithEffectiveUserPath(context.Background(), "/team/app"), []string{"acme"})
			spent := 1.0
			store := &fakeStore{
				budgets: admissionBudgets(),
				sum:     func(SpendWindow) (float64, bool, error) { return spent, true, nil },
			}
			service, clock := newCachedService(t, store, WithBilledCacheHits(true))
			service.SetProviderBillable(func(name string) bool { return name != "byok" })

			for range 3 {
				require.True(t, tt.check(ctx, service))
			}
			require.Equal(t, tt.reads, store.sumCalls, "checks within the TTL share their reads")

			// The budget is spent in the store, and admission sees it once
			// the read it holds has lapsed.
			spent = 50
			clock.advance(SpendCacheTTL - time.Nanosecond)
			require.True(t, tt.check(ctx, service))
			require.Equal(t, tt.reads, store.sumCalls)

			clock.advance(time.Nanosecond)
			for range 3 {
				require.False(t, tt.check(ctx, service), "an exhausted budget blocks")
			}
			require.Equal(t, tt.reads+1, store.sumCalls, "the exhausted spend is reused too")
		})
	}
}

// The TTL counts from the end of a read, so a read slower than the TTL is
// still reused.
func TestAdmissionReusesSlowRead(t *testing.T) {
	ctx := context.Background()
	evalAt := time.Date(2026, time.April, 25, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		budgets: []Budget{{Scope: ScopeUserPath, Subject: "/team", PeriodSeconds: PeriodDailySeconds, Amount: 10}},
	}
	service, clock := newCachedService(t, store)
	store.sum = func(SpendWindow) (float64, bool, error) {
		clock.advance(3 * SpendCacheTTL)
		return 1, true, nil
	}

	require.NoError(t, service.Check(ctx, path("/team"), evalAt))
	require.NoError(t, service.Check(ctx, path("/team"), evalAt))
	require.Equal(t, 1, store.sumCalls)
}

// A request reads the store only for the windows another request has not
// already read.
func TestAdmissionReadsOnlyMissingWindows(t *testing.T) {
	ctx := context.Background()
	evalAt := time.Date(2026, time.April, 25, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		budgets: admissionBudgets(),
		sum: func(window SpendWindow) (float64, bool, error) {
			return map[Scope]float64{ScopeUserPath: 1, ScopeProvider: 2, ScopeLabel: 3}[window.Scope], true, nil
		},
	}
	service, _ := newCachedService(t, store)

	results, err := service.CheckWithResults(ctx, Subjects{UserPath: "/team", Provider: "openai"}, evalAt)
	require.NoError(t, err)
	require.Len(t, results, 2)
	require.Len(t, store.lastWindows, 2)

	results, err = service.CheckWithResults(ctx, Subjects{UserPath: "/team", Labels: []string{"acme"}, Provider: "openai"}, evalAt)
	require.NoError(t, err)
	require.Equal(t, 2, store.sumCalls)
	require.Len(t, store.lastWindows, 1)
	assert.Equal(t, ScopeLabel, store.lastWindows[0].Scope)

	require.Len(t, results, 3)
	for _, result := range results {
		want := map[Scope]float64{ScopeUserPath: 1, ScopeProvider: 2, ScopeLabel: 3}[result.Budget.Scope]
		assert.Equal(t, want, result.Spent, "%s budget", result.Budget.Scope)
		assert.True(t, result.HasUsage)
	}
}

// A new period or a reset moves the window start, so the spend of the period
// before is never reused.
func TestAdmissionDoesNotReuseSpendAcrossPeriods(t *testing.T) {
	ctx := context.Background()
	evalAt := time.Date(2026, time.April, 25, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		budgets: []Budget{{Scope: ScopeUserPath, Subject: "/team", PeriodSeconds: PeriodDailySeconds, Amount: 10}},
		sum:     func(SpendWindow) (float64, bool, error) { return 1, true, nil },
	}
	service, _ := newCachedService(t, store)

	require.NoError(t, service.Check(ctx, path("/team"), evalAt))
	// Later in the same day: the same period.
	require.NoError(t, service.Check(ctx, path("/team"), evalAt.Add(time.Hour)))
	require.Equal(t, 1, store.sumCalls)
	firstStart := store.lastWindows[0].Start

	require.NoError(t, service.Check(ctx, path("/team"), evalAt.Add(24*time.Hour)))
	require.Equal(t, 2, store.sumCalls, "the next day is a new window")
	assert.Equal(t, firstStart.Add(24*time.Hour), store.lastWindows[0].Start)

	// A reset inside the period starts it at the reset. Installed without
	// Refresh, so only the moved start can make the check read again.
	resetAt := evalAt.Add(-time.Hour)
	service.mu.Lock()
	service.budgets = []Budget{{Scope: ScopeUserPath, Subject: "/team", PeriodSeconds: PeriodDailySeconds, Amount: 10, LastResetAt: &resetAt}}
	service.mu.Unlock()
	require.NoError(t, service.Check(ctx, path("/team"), evalAt))
	require.Equal(t, 3, store.sumCalls, "a reset period is a new window")
	assert.Equal(t, resetAt, store.lastWindows[0].Start)
}

// Any write to the budgets or their settings, and a reload after another
// instance wrote, makes the next check read the store.
func TestBudgetChangesDropCachedSpend(t *testing.T) {
	evalAt := time.Date(2026, time.April, 25, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		change func(ctx context.Context, service *Service) error
	}{
		{name: "refresh", change: func(ctx context.Context, service *Service) error { return service.Refresh(ctx) }},
		{name: "upsert", change: func(ctx context.Context, service *Service) error {
			return service.UpsertBudgets(ctx, []Budget{{Scope: ScopeUserPath, Subject: "/team", PeriodSeconds: PeriodDailySeconds, Amount: 20}})
		}},
		{name: "delete", change: func(ctx context.Context, service *Service) error {
			return service.DeleteBudget(ctx, ScopeUserPath, "/other", PeriodDailySeconds)
		}},
		{name: "replace config", change: func(ctx context.Context, service *Service) error {
			return service.ReplaceConfigBudgets(ctx, nil)
		}},
		{name: "save settings", change: func(ctx context.Context, service *Service) error {
			_, err := service.SaveSettings(ctx, DefaultSettings())
			return err
		}},
		{name: "reset one", change: func(ctx context.Context, service *Service) error {
			return service.ResetBudget(ctx, ScopeUserPath, "/team", PeriodDailySeconds, evalAt)
		}},
		{name: "reset all", change: func(ctx context.Context, service *Service) error { return service.ResetAll(ctx, evalAt) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := &fakeStore{
				budgets: []Budget{{Scope: ScopeUserPath, Subject: "/team", PeriodSeconds: PeriodDailySeconds, Amount: 10}},
				sum:     func(SpendWindow) (float64, bool, error) { return 1, true, nil },
			}
			service, _ := newCachedService(t, store)

			require.NoError(t, service.Check(ctx, path("/team"), evalAt))
			require.NoError(t, service.Check(ctx, path("/team"), evalAt))
			require.Equal(t, 1, store.sumCalls)

			require.NoError(t, tt.change(ctx, service))
			require.NoError(t, service.Check(ctx, path("/team"), evalAt))
			require.Equal(t, 2, store.sumCalls)
		})
	}
}

// A failed read is not remembered: the check fails closed and the next one
// asks the store again.
func TestAdmissionDoesNotCacheStoreErrors(t *testing.T) {
	ctx := context.Background()
	evalAt := time.Date(2026, time.April, 25, 12, 0, 0, 0, time.UTC)
	storeDown := errors.New("store down")
	tests := []struct {
		name string
		sum  func(SpendWindow) (float64, bool, error)
		// spends, when set, replaces what the store returns for any windows.
		spends []Spend
	}{
		{name: "store error", sum: func(SpendWindow) (float64, bool, error) { return 0, false, storeDown }},
		{name: "wrong number of spends", spends: []Spend{{Total: 1, HasUsage: true}, {Total: 1, HasUsage: true}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner := &fakeStore{
				budgets: []Budget{{Scope: ScopeUserPath, Subject: "/team", PeriodSeconds: PeriodDailySeconds, Amount: 10}},
				sum:     tt.sum,
			}
			store := &fixedSpendStore{fakeStore: inner, spends: tt.spends}
			service, _ := newCachedService(t, store)

			require.Error(t, service.Check(ctx, path("/team"), evalAt))
			require.Error(t, service.Check(ctx, path("/team"), evalAt))
			require.Equal(t, 2, inner.sumCalls)

			inner.sum = func(SpendWindow) (float64, bool, error) { return 1, true, nil }
			store.spends = nil
			require.NoError(t, service.Check(ctx, path("/team"), evalAt))
			require.NoError(t, service.Check(ctx, path("/team"), evalAt))
			require.Equal(t, 3, inner.sumCalls)
		})
	}
}

// fixedSpendStore answers SumSpend with spends, whatever was asked, when set.
type fixedSpendStore struct {
	*fakeStore
	spends []Spend
}

func (s *fixedSpendStore) SumSpend(ctx context.Context, windows []SpendWindow) ([]Spend, error) {
	spends, err := s.fakeStore.SumSpend(ctx, windows)
	if err == nil && s.spends != nil {
		return s.spends, nil
	}
	return spends, err
}

// Statuses, the usage endpoint and alerting report spend as stored: they never
// read the cache admission fills, nor fill it.
func TestReportingReadsStoredSpend(t *testing.T) {
	ctx := context.Background()
	evalAt := time.Date(2026, time.April, 25, 12, 0, 0, 0, time.UTC)
	spent := 1.0
	store := &fakeStore{
		budgets: []Budget{{Scope: ScopeUserPath, Subject: "/team", PeriodSeconds: PeriodDailySeconds, Amount: 10}},
		sum:     func(SpendWindow) (float64, bool, error) { return spent, true, nil },
	}
	service, _ := newCachedService(t, store)
	require.NoError(t, service.Check(ctx, path("/team"), evalAt))
	require.Equal(t, 1, store.sumCalls)

	spent = 50
	reports := []struct {
		name string
		read func() ([]CheckResult, error)
	}{
		{name: "Statuses", read: func() ([]CheckResult, error) { return service.Statuses(ctx, evalAt) }},
		{name: "StatusesFor", read: func() ([]CheckResult, error) { return service.StatusesFor(ctx, path("/team"), evalAt) }},
		{name: "alert evaluation", read: func() ([]CheckResult, error) {
			return service.evaluatePeriod(ctx, service.Budgets(), evalAt, evalAt, service.Settings())
		}},
	}
	for i, report := range reports {
		results, err := report.read()
		require.NoError(t, err, report.name)
		require.Len(t, results, 1, report.name)
		assert.Equal(t, 50.0, results[0].Spent, report.name)
		assert.Equal(t, 2+i, store.sumCalls, report.name)
	}

	require.NoError(t, service.Check(ctx, path("/team"), evalAt), "admission still holds the spend it read")
	assert.Equal(t, 1+len(reports), store.sumCalls)
}

// blockingStore holds every SumSpend until released or the caller's context
// ends.
type blockingStore struct {
	*fakeStore
	calls   atomic.Int32
	release chan struct{}
}

func (s *blockingStore) SumSpend(ctx context.Context, windows []SpendWindow) ([]Spend, error) {
	s.calls.Add(1)
	select {
	case <-s.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	spends := make([]Spend, len(windows))
	for i := range spends {
		spends[i] = Spend{Total: 1, HasUsage: true}
	}
	return spends, nil
}

func newBlockingService(t *testing.T) (*Service, *blockingStore) {
	t.Helper()
	store := &blockingStore{
		fakeStore: &fakeStore{
			budgets: []Budget{{Scope: ScopeUserPath, Subject: "/team", PeriodSeconds: PeriodDailySeconds, Amount: 10}},
		},
		release: make(chan struct{}),
	}
	service, err := NewService(context.Background(), store)
	require.NoError(t, err)
	return service, store
}

// Requests that miss the same windows at once wait for one store read.
func TestConcurrentAdmissionSharesOneRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, store := newBlockingService(t)
		const requests = 20
		errs := make([]error, requests)
		var wg sync.WaitGroup
		for i := range requests {
			wg.Go(func() {
				errs[i] = service.Check(context.Background(), path("/team/app"), time.Time{})
			})
		}
		synctest.Wait()
		require.EqualValues(t, 1, store.calls.Load(), "every request waits on the same read")

		close(store.release)
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		assert.EqualValues(t, 1, store.calls.Load())
	})
}

// The shared read does not run on the context of the request that started
// it: when that request is cancelled it stops waiting, and the ones still
// waiting get the same read.
func TestAdmissionReadOutlivesCancelledLeader(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, store := newBlockingService(t)
		leaderCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var leaderErr, waiterErr error
		var leader, waiter sync.WaitGroup
		leader.Go(func() { leaderErr = service.Check(leaderCtx, path("/team/app"), time.Time{}) })
		synctest.Wait()
		waiter.Go(func() { waiterErr = service.Check(context.Background(), path("/team/app"), time.Time{}) })
		synctest.Wait()
		require.EqualValues(t, 1, store.calls.Load())

		cancel()
		leader.Wait()
		require.ErrorIs(t, leaderErr, context.Canceled)
		synctest.Wait()
		require.EqualValues(t, 1, store.calls.Load(), "the read goes on for the waiting request")

		close(store.release)
		waiter.Wait()
		require.NoError(t, waiterErr)
		assert.EqualValues(t, 1, store.calls.Load())
	})
}

// A request waiting on a read another one started leaves when its own
// context ends, without waiting for that read.
func TestAdmissionWaiterLeavesWhenCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, store := newBlockingService(t)
		waiterCtx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var leaderErr, waiterErr error
		var leader, waiter sync.WaitGroup
		leader.Go(func() { leaderErr = service.Check(context.Background(), path("/team/app"), time.Time{}) })
		synctest.Wait()
		waiter.Go(func() { waiterErr = service.Check(waiterCtx, path("/team/app"), time.Time{}) })
		synctest.Wait()

		cancel()
		waiter.Wait()
		require.ErrorIs(t, waiterErr, context.Canceled)

		close(store.release)
		leader.Wait()
		require.NoError(t, leaderErr)
		assert.EqualValues(t, 1, store.calls.Load())
	})
}

// A read that no request waits for any more still ends: it has a deadline of
// its own.
func TestAbandonedAdmissionReadTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, store := newBlockingService(t)
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Go(func() { _ = service.Check(ctx, path("/team/app"), time.Time{}) })
		synctest.Wait()
		cancel()
		wg.Wait()

		time.Sleep(spendReadTimeout)
		synctest.Wait()
		// The abandoned read is over, so this one starts its own.
		wg.Go(func() { assert.NoError(t, service.Check(context.Background(), path("/team/app"), time.Time{})) })
		synctest.Wait()
		require.EqualValues(t, 2, store.calls.Load())
		close(store.release)
		wg.Wait()
	})
}

// A read that was running when the budgets changed is not joined by a check
// made after the change, and its result is not cached.
func TestBudgetChangeDuringReadIsNotCached(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, store := newBlockingService(t)
		var before, after sync.WaitGroup
		before.Go(func() { assert.NoError(t, service.Check(context.Background(), path("/team/app"), time.Time{})) })
		synctest.Wait()
		require.EqualValues(t, 1, store.calls.Load())

		require.NoError(t, service.Refresh(context.Background()))
		after.Go(func() { assert.NoError(t, service.Check(context.Background(), path("/team/app"), time.Time{})) })
		synctest.Wait()
		require.EqualValues(t, 2, store.calls.Load(), "the check after the change reads for itself")

		close(store.release)
		before.Wait()
		after.Wait()
		require.NoError(t, service.Check(context.Background(), path("/team/app"), time.Time{}))
		assert.EqualValues(t, 2, store.calls.Load(), "the later read is the one cached")
	})
}

// A read from before a reset that finishes after it does not replace, or
// stand in for, what was read since.
func TestSpendCacheDropsReadFromBeforeReset(t *testing.T) {
	cache := &spendCache{}
	window := SpendWindow{Scope: ScopeUserPath, Subject: "/team"}
	key := spendKey(window)
	expires := time.Now().Add(time.Minute)
	cache.put(cache.generation, []SpendWindow{window}, []Spend{{Total: 1}}, expires)
	require.Len(t, cache.entries, 1)

	stale := cache.generation
	cache.reset()
	cache.put(stale, []SpendWindow{window}, []Spend{{Total: 1}}, expires)
	require.Empty(t, cache.entries)

	cache.put(cache.generation, []SpendWindow{window}, []Spend{{Total: 2}}, expires)
	cache.put(stale, []SpendWindow{window}, []Spend{{Total: 1}}, expires)
	assert.InDelta(t, 2, cache.entries[key].spend.Total, 0, "the read made after the reset stays cached")
}

// Reads of different sets of windows overlap. One that summed a window up to
// an earlier moment and finishes last does not replace the later spend.
func TestSpendCacheKeepsTheLaterSpend(t *testing.T) {
	cache := &spendCache{}
	start := time.Date(2026, time.April, 25, 0, 0, 0, 0, time.UTC)
	window := func(end time.Duration) SpendWindow {
		return SpendWindow{Scope: ScopeUserPath, Subject: "/team", Start: start, End: start.Add(end)}
	}
	key := spendKey(window(0))
	expires := time.Now().Add(time.Minute)

	cache.put(cache.generation, []SpendWindow{window(2 * time.Second)}, []Spend{{Total: 10}}, expires)
	cache.put(cache.generation, []SpendWindow{window(time.Second)}, []Spend{{Total: 9}}, expires)
	require.InDelta(t, 10, cache.entries[key].spend.Total, 0, "an earlier sum does not replace a later one")

	cache.put(cache.generation, []SpendWindow{window(3 * time.Second)}, []Spend{{Total: 11}}, expires)
	require.InDelta(t, 11, cache.entries[key].spend.Total, 0, "a later sum does")

	// A lapsed entry is replaced whatever it was summed up to.
	cache.put(cache.generation, []SpendWindow{window(4 * time.Second)}, []Spend{{Total: 12}}, time.Now().Add(-time.Second))
	cache.put(cache.generation, []SpendWindow{window(time.Second)}, []Spend{{Total: 9}}, expires)
	assert.InDelta(t, 9, cache.entries[key].spend.Total, 0)
}

// A cache full of live entries keeps them: a late read of a window it holds
// still cannot replace the later spend, and a window it has no room for is
// left out.
func TestSpendCacheKeepsTheLaterSpendWhenFull(t *testing.T) {
	cache := &spendCache{}
	start := time.Date(2026, time.April, 25, 0, 0, 0, 0, time.UTC)
	expires := time.Now().Add(time.Minute)
	live := make([]SpendWindow, spendCacheMaxEntries)
	for i := range live {
		live[i] = SpendWindow{Scope: ScopeUserPath, Subject: fmt.Sprintf("/users/%d", i), Start: start, End: start.Add(2 * time.Second)}
	}
	cache.put(cache.generation, live, make([]Spend, len(live)), expires)
	cache.put(cache.generation, live[:1], []Spend{{Total: 10}}, expires)
	require.Len(t, cache.entries, spendCacheMaxEntries)

	older := live[0]
	older.End = start.Add(time.Second)
	other := SpendWindow{Scope: ScopeProvider, Subject: "openai", Start: start, End: older.End}
	cache.put(cache.generation, []SpendWindow{older, other}, []Spend{{Total: 9}, {Total: 1}}, expires)

	assert.Len(t, cache.entries, spendCacheMaxEntries)
	assert.InDelta(t, 10, cache.entries[spendKey(older)].spend.Total, 0, "the later spend stays cached")
	assert.NotContains(t, cache.entries, spendKey(other))
}

// One read of more windows than the cache holds does not push it past its
// bound.
func TestSpendCacheBoundHoldsForOneLargeRead(t *testing.T) {
	cache := &spendCache{}
	keys := make([]SpendWindow, spendCacheMaxEntries+10)
	for i := range keys {
		keys[i] = spendKey(SpendWindow{Scope: ScopeUserPath, Subject: fmt.Sprintf("/users/%d", i)})
	}
	cache.put(cache.generation, keys, make([]Spend, len(keys)), time.Now().Add(time.Minute))
	assert.Len(t, cache.entries, spendCacheMaxEntries)
}

// Per-child budgets have a window per child, so the cache drops lapsed
// entries, and takes no new window while it is full of live ones.
func TestSpendCacheIsBounded(t *testing.T) {
	ctx := context.Background()
	evalAt := time.Date(2026, time.April, 25, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		budgets: []Budget{{Scope: ScopeUserPath, Subject: "/users", PerChild: true, PeriodSeconds: PeriodDailySeconds, Amount: 10}},
		sum:     func(SpendWindow) (float64, bool, error) { return 1, true, nil },
	}
	service, clock := newCachedService(t, store)
	check := func(child int) {
		require.NoError(t, service.Check(ctx, path(fmt.Sprintf("/users/%d", child)), evalAt))
	}
	cached := func() int {
		service.spend.mu.Lock()
		defer service.spend.mu.Unlock()
		return len(service.spend.entries)
	}

	for child := range spendCacheMaxEntries - 1 {
		check(child)
	}
	clock.advance(SpendCacheTTL / 2)
	check(spendCacheMaxEntries - 1)
	require.Equal(t, spendCacheMaxEntries, cached())

	// Full, and all but the last entry have lapsed.
	clock.advance(SpendCacheTTL / 2)
	check(spendCacheMaxEntries)
	require.Equal(t, 2, cached(), "lapsed entries make room")
	calls := store.sumCalls
	check(spendCacheMaxEntries - 1)
	require.Equal(t, calls, store.sumCalls, "a live entry survives the sweep")

	// Full of live entries.
	for child := range spendCacheMaxEntries {
		check(spendCacheMaxEntries + 1 + child)
	}
	assert.LessOrEqual(t, cached(), spendCacheMaxEntries)
}
