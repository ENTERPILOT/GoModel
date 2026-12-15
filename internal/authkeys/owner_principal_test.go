package authkeys

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/storage/sqlx"
)

func TestStorePersistsOwnerPrincipalID(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		svc, err := NewService(store)
		require.NoError(t, err)

		issued, err := svc.Create(ctx, CreateInput{
			Name:             "self-service-key",
			UserPath:         "/users/alice@acme.com",
			OwnerPrincipalID: "oidc:sub-alice",
		})
		require.NoError(t, err)
		assert.Equal(t, "oidc:sub-alice", issued.OwnerPrincipalID)

		reloaded, err := NewService(store)
		require.NoError(t, err)
		require.NoError(t, reloaded.Refresh(ctx))

		views := reloaded.ListViews()
		require.Len(t, views, 1)
		assert.Equal(t, "oidc:sub-alice", views[0].OwnerPrincipalID)
		assert.Equal(t, "/users/alice@acme.com", views[0].UserPath)
	})
}

func TestStoreCreateWithAuthorizeEnforcesCapAcrossServices(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		if sqlStore, ok := store.(*SQLStore); ok && sqlStore.db.Dialect() == sqlx.SQLite {
			// In-memory shared-cache SQLite in sqlxtest uses multiple pooled
			// connections; set busy_timeout so concurrent BEGIN IMMEDIATE
			// writers wait as production SQLite does.
			_, err := sqlStore.db.Exec(ctx, `PRAGMA busy_timeout = 5000`)
			require.NoError(t, err)
		}

		svcA, err := NewService(store)
		require.NoError(t, err)
		svcB, err := NewService(store)
		require.NoError(t, err)
		services := []*Service{svcA, svcB}

		errCap := errors.New("owner active key cap reached")
		const (
			capLimit = 2
			workers  = 8
		)
		var (
			wg      sync.WaitGroup
			created atomic.Int32
			capped  atomic.Int32
		)
		errs := make(chan error, workers)
		start := make(chan struct{})
		for i := range workers {
			svc := services[i%len(services)]
			idx := i
			wg.Go(func() {
				<-start
				_, createErr := svc.CreateWithAuthorize(ctx, "oidc:cap-owner", func(owned []AuthKey) (CreateInput, error) {
					active := 0
					for _, k := range owned {
						if k.Enabled {
							active++
						}
					}
					if active >= capLimit {
						return CreateInput{}, errCap
					}
					return CreateInput{
						Name:     fmt.Sprintf("cap-key-%d", idx),
						UserPath: "/users/cap-owner@acme.com",
					}, nil
				})
				switch {
				case createErr == nil:
					created.Add(1)
				case errors.Is(createErr, errCap):
					capped.Add(1)
				default:
					errs <- createErr
				}
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for unexpected := range errs {
			require.NoError(t, unexpected)
		}
		assert.Equal(t, int32(capLimit), created.Load())
		assert.Equal(t, int32(workers-capLimit), capped.Load())
	})
}
