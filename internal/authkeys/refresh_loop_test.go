package authkeys

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refreshLoopStore counts List calls and, when told to, fails them or holds
// them until their context ends.
type refreshLoopStore struct {
	*testStore
	lists atomic.Int32
	fail  atomic.Bool
	stall atomic.Bool
}

func (s *refreshLoopStore) List(ctx context.Context) ([]AuthKey, error) {
	s.lists.Add(1)
	if s.stall.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if s.fail.Load() {
		return nil, errors.New("storage unavailable")
	}
	return s.testStore.List(ctx)
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func TestBackgroundRefreshLogsFailuresAndKeepsRunning(t *testing.T) {
	logs := captureLogs(t)

	synctest.Test(t, func(t *testing.T) {
		store := &refreshLoopStore{testStore: newTestStore()}
		service, err := NewService(store)
		require.NoError(t, err)
		_, err = service.Create(context.Background(), CreateInput{Name: "cached"})
		require.NoError(t, err)
		loaded := store.lists.Load()

		store.fail.Store(true)
		stop := service.StartBackgroundRefresh(time.Minute)
		defer stop()
		time.Sleep(2*time.Minute + 30*time.Second)
		synctest.Wait()
		require.Equal(t, loaded+2, store.lists.Load())
		assert.True(t, service.Enabled(), "a failed refresh keeps the last good snapshot")

		store.fail.Store(false)
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, loaded+3, store.lists.Load(), "the loop keeps ticking after failures")
		stop()
	})

	assert.Equal(t, 2, strings.Count(logs.String(), "auth key refresh failed"), "every failed refresh is logged")
	assert.Contains(t, logs.String(), "storage unavailable")
}

func TestBackgroundRefreshDoesNotLogARefreshInterruptedByStop(t *testing.T) {
	logs := captureLogs(t)

	synctest.Test(t, func(t *testing.T) {
		store := &refreshLoopStore{testStore: newTestStore()}
		service, err := NewService(store)
		require.NoError(t, err)
		loaded := store.lists.Load()

		store.stall.Store(true)
		stop := service.StartBackgroundRefresh(time.Minute)
		defer stop()
		time.Sleep(time.Minute + time.Second)
		synctest.Wait()
		require.Equal(t, loaded+1, store.lists.Load(), "a refresh is in flight")
		stop()
	})

	assert.NotContains(t, logs.String(), "auth key refresh failed")
}
