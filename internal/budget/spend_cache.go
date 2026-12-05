package budget

import (
	"context"
	"errors"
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
)

// spendCache is a short-lived read-through cache of spend for admission.
// Everything that reports spend (statuses, alerts) reads the store instead.
// It holds no state another gateway instance needs. The zero value is ready.
type spendCache struct {
	// now replaces time.Now in tests.
	now func() time.Time

	mu      sync.Mutex
	entries map[SpendWindow]spendEntry
	// flights shares one store read between concurrent misses of the same
	// windows.
	flights singleflight.Group
}

type spendEntry struct {
	spend   Spend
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
// with every concurrent caller missing the same windows.
func (c *spendCache) read(ctx context.Context, store Store, windows []SpendWindow) ([]Spend, error) {
	keys := make([]SpendWindow, len(windows))
	for i, window := range windows {
		keys[i] = spendKey(window)
	}
	// %#v quotes every string, so distinct windows never share a flight.
	flight := fmt.Sprintf("%#v", keys)
	for {
		led := false
		value, err, _ := c.flights.Do(flight, func() (any, error) {
			led = true
			spends, err := sumSpend(ctx, store, windows)
			if err != nil {
				return nil, err
			}
			// Counted from the end of the read, so one slower than the TTL
			// is still reused.
			c.put(keys, spends, c.clock().Add(SpendCacheTTL))
			return spends, nil
		})
		if err == nil {
			return value.([]Spend), nil
		}
		// The query ran on the context of the request that led it. When that
		// request was cancelled, the ones waiting on it ask again rather than
		// fail for a client that is not theirs.
		if !led && ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			continue
		}
		return nil, err
	}
}

func (c *spendCache) put(keys []SpendWindow, spends []Spend, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries)+len(keys) > spendCacheMaxEntries {
		now := c.clock()
		for key, entry := range c.entries {
			if !now.Before(entry.expires) {
				delete(c.entries, key)
			}
		}
		// Still full of live entries: start over rather than scan on every
		// write.
		if len(c.entries)+len(keys) > spendCacheMaxEntries {
			clear(c.entries)
		}
	}
	if c.entries == nil {
		c.entries = make(map[SpendWindow]spendEntry)
	}
	for i, key := range keys {
		c.entries[key] = spendEntry{spend: spends[i], expires: expires}
	}
}

// reset drops every cached spend.
func (c *spendCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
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
