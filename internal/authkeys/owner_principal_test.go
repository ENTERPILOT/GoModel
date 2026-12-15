package authkeys

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
