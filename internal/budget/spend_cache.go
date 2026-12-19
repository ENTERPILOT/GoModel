package budget

import (
	"context"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// SpendCacheTTL is how long admission reuses a spend after reading it.
	// Summing a period reads every usage row in it, and stored spend already
	// trails traffic by the usage flush (5 s by default) plus the requests
	// still running, so a second more adds little to how far a budget can be
	// overspent while one read serves every request of that second.
	SpendCacheTTL = time.Second

	// spendCacheMaxEntries bounds the cache: per-child budgets have a window
	// per child.
	spendCacheMaxEntries = 10_000

	// spendReadTimeout bounds a store read. Requests share it, so it does not
	// end with the request that started it and needs a deadline of its own.
	spendReadTimeout = 30 * time.Second
)

// spendCache is a short-lived read-through cache of spend for admission.
// Everything that reports spend (statuses, alerts) reads the store instead.
// It holds no state another gateway instance needs. The zero value is ready.
type spendCache struct {
	// now replaces time.Now in tests.
	now func() time.Time

	mu      sync.Mutex
	entries map[SpendWindow]spendEntry
	// generation counts resets: a read started before one is neither joined
	// nor cached after it.
	generation uint64
	// flights shares one store read between concurrent misses of the same
	// windows.
	flights singleflight.Group
}

type spendEntry struct {
	spend Spend
	// asOf is the end of the window the spend was summed up to.
	asOf    time.Time
	expires time.Time
}

// spendKey is a window without its moving end. It keeps every other field,
// which is all a store reads, so a new period or a reset, both of which move
// Start, never reuse an older spend.
func spendKey(window SpendWindow) SpendWindow {
	// The form time.Time documents as comparable.
	window.Start = window.Start.UTC().Round(0)
	window.End = time.Time{}
	return window
}

func (c *spendCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// sum is sumSpend that reads the store only for the windows it has no fresh
// spend for. Errors are never cached.
func (c *spendCache) sum(ctx context.Context, store Store, windows []SpendWindow) ([]Spend, error) {
	spends := make([]Spend, len(windows))
	var missing []SpendWindow
	var missingAt []int

	now := c.clock()
	c.mu.Lock()
	for i, window := range windows {
		if entry, ok := c.entries[spendKey(window)]; ok && now.Before(entry.expires) {
			spends[i] = entry.spend
			continue
		}
		missing = append(missing, window)
		missingAt = append(missingAt, i)
	}
	c.mu.Unlock()
	if len(missing) == 0 {
		return spends, nil
	}

	read, err := c.read(ctx, store, missing)
	if err != nil {
		return nil, err
	}
	for i, spend := range read {
		spends[missingAt[i]] = spend
	}
	return spends, nil
}

// read sums windows in the store and caches the result, sharing the query
// with every concurrent caller missing the same windows. A caller whose
// request ends stops waiting; the read goes on for the others.
func (c *spendCache) read(ctx context.Context, store Store, windows []SpendWindow) ([]Spend, error) {
	keys := make([]SpendWindow, len(windows))
	for i, window := range windows {
		keys[i] = spendKey(window)
	}
	c.mu.Lock()
	generation := c.generation
	c.mu.Unlock()
	// %#v quotes every string, so distinct windows never share a flight.
	flight := fmt.Sprintf("%d %#v", generation, keys)
	result := c.flights.DoChan(flight, func() (any, error) {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), spendReadTimeout)
		defer cancel()
		spends, err := sumSpend(readCtx, store, windows)
		if err != nil {
			return nil, err
		}
		// Counted from the end of the read, so one slower than the TTL is
		// still reused.
		c.put(generation, windows, spends, c.clock().Add(SpendCacheTTL))
		return spends, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case read := <-result:
		if read.Err != nil {
			return nil, read.Err
		}
		return read.Val.([]Spend), nil
	}
}

// put caches the spend read for windows. A read from before a reset is
// dropped, and so is a spend older than the live one a window already has:
// reads of different sets of windows overlap and can finish out of order.
// A window the full cache has no room for is not cached.
func (c *spendCache) put(generation uint64, windows []SpendWindow, spends []Spend, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return
	}
	now := c.clock()
	if len(c.entries)+len(windows) > spendCacheMaxEntries {
		// Lapsed entries make room. Live ones stay, so a full cache takes no
		// new window until some lapse, which is at most a TTL away, and a
		// late read still cannot replace a later spend.
		for key, entry := range c.entries {
			if !now.Before(entry.expires) {
				delete(c.entries, key)
			}
		}
	}
	if c.entries == nil {
		c.entries = make(map[SpendWindow]spendEntry)
	}
	for i, window := range windows {
		key := spendKey(window)
		cached, ok := c.entries[key]
		if !ok && len(c.entries) >= spendCacheMaxEntries {
			continue
		}
		if ok && now.Before(cached.expires) && cached.asOf.After(window.End) {
			continue
		}
		c.entries[key] = spendEntry{spend: spends[i], asOf: window.End, expires: expires}
	}
}

// reset drops every cached spend.
func (c *spendCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	clear(c.entries)
}

// sumSpend asks the store for the spend of every window and checks that it
// answered each of them.
func sumSpend(ctx context.Context, store Store, windows []SpendWindow) ([]Spend, error) {
	spends, err := store.SumSpend(ctx, windows)
	if err != nil {
		return nil, err
	}
	if len(spends) != len(windows) {
		return nil, fmt.Errorf("budget store returned %d spends for %d windows", len(spends), len(windows))
	}
	return spends, nil
}
