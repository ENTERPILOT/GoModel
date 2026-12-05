package authkeys

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Timestamps are whole seconds: the SQL stores keep Unix seconds, so a
// sub-second value would not round-trip on every backend.
var storeTestNow = time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)

func newTestKey(id string, createdAt time.Time) AuthKey {
	return AuthKey{
		ID:            id,
		Name:          id,
		RedactedValue: DefaultTokenPrefix + "..." + id,
		SecretHash:    "hash-" + id,
		Enabled:       true,
		CreatedAt:     createdAt,
		UpdatedAt:     createdAt,
	}
}

func listByID(t *testing.T, store Store) map[string]AuthKey {
	t.Helper()
	keys, err := store.List(context.Background())
	require.NoError(t, err)
	byID := make(map[string]AuthKey, len(keys))
	for _, key := range keys {
		require.Empty(t, byID[key.ID].ID, "List() returned duplicate key %s", key.ID)
		byID[key.ID] = key
	}
	return byID
}

func TestStore_RoundTrip(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		now := storeTestNow
		expires := now.Add(48 * time.Hour)
		deactivated := now.Add(-time.Minute)

		full := AuthKey{
			ID:                "key-full",
			Name:              "full",
			Description:       "every field set",
			UserPath:          "/team/alpha",
			Labels:            []string{"team-a", "batch"},
			AllowedModels:     []string{"anthropic/", "openai/gpt-4o"},
			DashboardAccess:   true,
			PassthroughAccess: true,
			RedactedValue:     DefaultTokenPrefix + "...full",
			SecretHash:        "hash-full",
			ImportedFrom:      ImportedFromLiteLLM,
			Enabled:           false,
			ExpiresAt:         &expires,
			DeactivatedAt:     &deactivated,
			HiddenAt:          &deactivated,
			CreatedAt:         now,
			UpdatedAt:         now.Add(time.Minute),
		}
		minimal := newTestKey("key-minimal", now.Add(-time.Hour))
		emptySlices := newTestKey("key-empty-slices", now.Add(-2*time.Hour))
		emptySlices.Labels = []string{}
		emptySlices.AllowedModels = []string{}

		for _, key := range []AuthKey{full, minimal, emptySlices} {
			require.NoError(t, store.Create(ctx, key))
		}

		keys, err := store.List(ctx)
		require.NoError(t, err)
		require.Len(t, keys, 3)
		// Newest first.
		require.Equal(t, "key-full", keys[0].ID)
		require.Equal(t, "key-minimal", keys[1].ID)
		require.Equal(t, "key-empty-slices", keys[2].ID)

		got := keys[0]
		require.Equal(t, full.Name, got.Name)
		require.Equal(t, full.Description, got.Description)
		require.Equal(t, full.UserPath, got.UserPath)
		require.Equal(t, full.Labels, got.Labels)
		require.Equal(t, full.AllowedModels, got.AllowedModels)
		require.True(t, got.DashboardAccess)
		require.True(t, got.PassthroughAccess)
		require.Equal(t, full.RedactedValue, got.RedactedValue)
		require.Equal(t, full.SecretHash, got.SecretHash)
		require.Equal(t, ImportedFromLiteLLM, got.ImportedFrom)
		require.False(t, got.Enabled)
		require.NotNil(t, got.ExpiresAt)
		require.True(t, got.ExpiresAt.Equal(expires), "ExpiresAt = %v, want %v", got.ExpiresAt, expires)
		require.NotNil(t, got.DeactivatedAt)
		require.True(t, got.DeactivatedAt.Equal(deactivated), "DeactivatedAt = %v, want %v", got.DeactivatedAt, deactivated)
		require.NotNil(t, got.HiddenAt)
		require.True(t, got.HiddenAt.Equal(deactivated), "HiddenAt = %v, want %v", got.HiddenAt, deactivated)
		require.True(t, got.CreatedAt.Equal(full.CreatedAt), "CreatedAt = %v, want %v", got.CreatedAt, full.CreatedAt)
		require.True(t, got.UpdatedAt.Equal(full.UpdatedAt), "UpdatedAt = %v, want %v", got.UpdatedAt, full.UpdatedAt)

		for _, got := range keys[1:] {
			require.Equal(t, got.ID, got.Name)
			require.Empty(t, got.Description)
			require.Empty(t, got.UserPath)
			require.Nil(t, got.Labels, "%s: Labels = %#v, want nil", got.ID, got.Labels)
			require.Nil(t, got.AllowedModels, "%s: AllowedModels = %#v, want nil", got.ID, got.AllowedModels)
			require.False(t, got.DashboardAccess)
			require.False(t, got.PassthroughAccess)
			require.Empty(t, got.ImportedFrom)
			require.True(t, got.Enabled)
			require.Nil(t, got.ExpiresAt)
			require.Nil(t, got.DeactivatedAt)
			require.Nil(t, got.HiddenAt)
		}
		require.True(t, keys[1].CreatedAt.Equal(minimal.CreatedAt), "minimal CreatedAt = %v, want %v", keys[1].CreatedAt, minimal.CreatedAt)
	})
}

func TestStore_ListOrdersNewestFirstThenID(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		now := storeTestNow
		for _, key := range []AuthKey{
			newTestKey("key-b-old", now.Add(-time.Hour)),
			newTestKey("key-z-new", now),
			newTestKey("key-a-new", now),
			newTestKey("key-a-old", now.Add(-time.Hour)),
		} {
			require.NoError(t, store.Create(ctx, key))
		}

		keys, err := store.List(ctx)
		require.NoError(t, err)
		ids := make([]string, 0, len(keys))
		for _, key := range keys {
			ids = append(ids, key.ID)
		}
		require.Equal(t, []string{"key-a-new", "key-z-new", "key-a-old", "key-b-old"}, ids)
	})
}

func TestStore_ListEmpty(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		keys, err := store.List(context.Background())
		require.NoError(t, err)
		require.NotNil(t, keys)
		require.Empty(t, keys)
	})
}

func TestStore_CreateRejectsDuplicates(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		key := newTestKey("key-one", storeTestNow)
		require.NoError(t, store.Create(ctx, key))

		require.Error(t, store.Create(ctx, key), "duplicate id")

		sameSecret := newTestKey("key-two", storeTestNow)
		sameSecret.SecretHash = key.SecretHash
		require.ErrorIs(t, store.Create(ctx, sameSecret), ErrSecretHashExists)

		keys, err := store.List(ctx)
		require.NoError(t, err)
		require.Len(t, keys, 1)
		require.Equal(t, "key-one", keys[0].ID)
	})
}

func TestStore_UpdateName(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		now := storeTestNow
		// Both keys share a name that differs from their ids, so an update
		// matched by name instead of id would rename both.
		for _, key := range []AuthKey{newTestKey("key-a", now), newTestKey("key-b", now.Add(-time.Hour))} {
			key.Name = "shared"
			require.NoError(t, store.Create(ctx, key))
		}

		later := now.Add(time.Hour)
		require.NoError(t, store.UpdateName(ctx, "key-a", "renamed", later))
		require.ErrorIs(t, store.UpdateName(ctx, "missing", "x", later), ErrNotFound)

		byID := listByID(t, store)
		assert.Equal(t, "renamed", byID["key-a"].Name)
		assert.True(t, byID["key-a"].UpdatedAt.Equal(later), "key-a UpdatedAt = %v, want %v", byID["key-a"].UpdatedAt, later)
		assert.Equal(t, "hash-key-a", byID["key-a"].SecretHash, "key-a keeps its secret hash")
		assert.Equal(t, "shared", byID["key-b"].Name, "only the addressed key is renamed")
		assert.True(t, byID["key-b"].UpdatedAt.Equal(now.Add(-time.Hour)), "key-b UpdatedAt = %v, want unchanged", byID["key-b"].UpdatedAt)

		// Names are not unique: a second key may take the same one.
		require.NoError(t, store.UpdateName(ctx, "key-b", "renamed", later))
		assert.Equal(t, "renamed", listByID(t, store)["key-b"].Name)
	})
}

func TestStore_UpdateLabels(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		now := storeTestNow
		labelled := newTestKey("key-labelled", now)
		labelled.Labels = []string{"team-a", "batch"}
		unlabelled := newTestKey("key-unlabelled", now.Add(-time.Hour))
		for _, key := range []AuthKey{labelled, unlabelled} {
			require.NoError(t, store.Create(ctx, key))
		}

		byID := listByID(t, store)
		require.Equal(t, []string{"team-a", "batch"}, byID["key-labelled"].Labels)
		require.Nil(t, byID["key-unlabelled"].Labels)

		later := now.Add(time.Hour)
		require.NoError(t, store.UpdateLabels(ctx, "key-unlabelled", []string{"added"}, later))
		require.NoError(t, store.UpdateLabels(ctx, "key-labelled", nil, later))
		require.ErrorIs(t, store.UpdateLabels(ctx, "missing", []string{"x"}, later), ErrNotFound)

		byID = listByID(t, store)
		require.Equal(t, []string{"added"}, byID["key-unlabelled"].Labels)
		require.True(t, byID["key-unlabelled"].UpdatedAt.Equal(later), "updated key UpdatedAt = %v, want %v", byID["key-unlabelled"].UpdatedAt, later)
		require.Nil(t, byID["key-labelled"].Labels)
		require.True(t, byID["key-labelled"].UpdatedAt.Equal(later), "cleared key UpdatedAt = %v, want %v", byID["key-labelled"].UpdatedAt, later)

		// An empty slice clears like nil does.
		require.NoError(t, store.UpdateLabels(ctx, "key-unlabelled", []string{}, later))
		byID = listByID(t, store)
		require.Nil(t, byID["key-unlabelled"].Labels)
	})
}

func TestStore_UpdateAllowedModels(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		now := storeTestNow
		key := newTestKey("key-restricted", now)
		key.AllowedModels = []string{"anthropic/", "openai/gpt-4o"}
		require.NoError(t, store.Create(ctx, key))
		require.NoError(t, store.Create(ctx, newTestKey("key-other", now)))

		byID := listByID(t, store)
		require.Equal(t, key.AllowedModels, byID["key-restricted"].AllowedModels)
		require.Nil(t, byID["key-other"].AllowedModels)

		later := now.Add(time.Hour)
		require.NoError(t, store.UpdateAllowedModels(ctx, "key-restricted", nil, later))
		require.NoError(t, store.UpdateAllowedModels(ctx, "key-other", []string{"openai/"}, later))
		require.ErrorIs(t, store.UpdateAllowedModels(ctx, "missing", []string{"openai/"}, later), ErrNotFound)

		byID = listByID(t, store)
		require.Nil(t, byID["key-restricted"].AllowedModels)
		require.True(t, byID["key-restricted"].UpdatedAt.Equal(later), "cleared key = %#v, want nil allowed models and bumped updated_at", byID["key-restricted"])
		require.Equal(t, []string{"openai/"}, byID["key-other"].AllowedModels)
		require.True(t, byID["key-other"].UpdatedAt.Equal(later), "restricted key = %#v, want bumped updated_at", byID["key-other"])
	})
}

func TestStore_UpdateDashboardAccess(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		now := storeTestNow
		admin := newTestKey("key-admin", now)
		admin.DashboardAccess = true
		require.NoError(t, store.Create(ctx, admin))
		require.NoError(t, store.Create(ctx, newTestKey("key-plain", now)))

		assertAccess := func(want map[string]bool) {
			t.Helper()
			byID := listByID(t, store)
			require.Len(t, byID, len(want))
			for id, wantAccess := range want {
				require.Contains(t, byID, id)
				require.Equal(t, wantAccess, byID[id].DashboardAccess, "%s dashboard access", id)
			}
		}
		assertAccess(map[string]bool{"key-admin": true, "key-plain": false})

		later := now.Add(time.Hour)
		require.NoError(t, store.UpdateDashboardAccess(ctx, "key-plain", true, later))
		require.NoError(t, store.UpdateDashboardAccess(ctx, "key-admin", false, later))
		require.ErrorIs(t, store.UpdateDashboardAccess(ctx, "missing", true, later), ErrNotFound)

		assertAccess(map[string]bool{"key-admin": false, "key-plain": true})
		byID := listByID(t, store)
		require.True(t, byID["key-plain"].UpdatedAt.Equal(later), "UpdatedAt = %v, want %v", byID["key-plain"].UpdatedAt, later)
	})
}

func TestStore_UpdatePassthroughAccess(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		now := storeTestNow
		granted := newTestKey("key-granted", now)
		granted.PassthroughAccess = true
		require.NoError(t, store.Create(ctx, granted))
		require.NoError(t, store.Create(ctx, newTestKey("key-plain", now)))

		later := now.Add(time.Hour)
		require.NoError(t, store.UpdatePassthroughAccess(ctx, "key-plain", true, later))
		require.NoError(t, store.UpdatePassthroughAccess(ctx, "key-granted", false, later))
		require.ErrorIs(t, store.UpdatePassthroughAccess(ctx, "missing", true, later), ErrNotFound)

		byID := listByID(t, store)
		require.True(t, byID["key-plain"].PassthroughAccess)
		require.False(t, byID["key-granted"].PassthroughAccess)
		require.True(t, byID["key-plain"].UpdatedAt.Equal(later), "UpdatedAt = %v, want %v", byID["key-plain"].UpdatedAt, later)
	})
}

func TestStore_Deactivate(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		now := storeTestNow
		require.NoError(t, store.Create(ctx, newTestKey("key-active", now)))
		require.NoError(t, store.Create(ctx, newTestKey("key-untouched", now)))

		first := now.Add(time.Hour)
		require.NoError(t, store.Deactivate(ctx, "key-active", first))
		require.ErrorIs(t, store.Deactivate(ctx, "missing", first), ErrNotFound)

		byID := listByID(t, store)
		got := byID["key-active"]
		require.False(t, got.Enabled)
		require.NotNil(t, got.DeactivatedAt)
		require.True(t, got.DeactivatedAt.Equal(first), "DeactivatedAt = %v, want %v", got.DeactivatedAt, first)
		require.True(t, got.UpdatedAt.Equal(first), "UpdatedAt = %v, want %v", got.UpdatedAt, first)
		require.False(t, got.Active(first))
		require.True(t, byID["key-untouched"].Enabled)
		require.Nil(t, byID["key-untouched"].DeactivatedAt)

		// Deactivating again keeps the original deactivation time but still
		// bumps updated_at.
		second := now.Add(2 * time.Hour)
		require.NoError(t, store.Deactivate(ctx, "key-active", second))
		got = listByID(t, store)["key-active"]
		require.False(t, got.Enabled)
		require.True(t, got.DeactivatedAt.Equal(first), "DeactivatedAt = %v, want first deactivation %v", got.DeactivatedAt, first)
		require.True(t, got.UpdatedAt.Equal(second), "UpdatedAt = %v, want %v", got.UpdatedAt, second)
	})
}

func TestStore_Hide(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		now := storeTestNow
		require.NoError(t, store.Create(ctx, newTestKey("key-active", now)))
		deactivated := newTestKey("key-deactivated", now)
		deactivated.Enabled = false
		deactivatedAt := now.Add(-time.Hour)
		deactivated.DeactivatedAt = &deactivatedAt
		require.NoError(t, store.Create(ctx, deactivated))
		require.NoError(t, store.Create(ctx, newTestKey("key-untouched", now)))

		first := now.Add(time.Hour)
		require.NoError(t, store.Hide(ctx, "key-active", first))
		require.NoError(t, store.Hide(ctx, "key-deactivated", first))
		require.ErrorIs(t, store.Hide(ctx, "missing", first), ErrNotFound)

		byID := listByID(t, store)
		got := byID["key-active"]
		require.False(t, got.Enabled, "hiding an active key deactivates it")
		require.NotNil(t, got.DeactivatedAt)
		require.True(t, got.DeactivatedAt.Equal(first), "DeactivatedAt = %v, want %v", got.DeactivatedAt, first)
		require.NotNil(t, got.HiddenAt)
		require.True(t, got.HiddenAt.Equal(first), "HiddenAt = %v, want %v", got.HiddenAt, first)
		require.True(t, got.UpdatedAt.Equal(first), "UpdatedAt = %v, want %v", got.UpdatedAt, first)
		require.True(t, got.Hidden())

		got = byID["key-deactivated"]
		require.True(t, got.DeactivatedAt.Equal(deactivatedAt), "the first deactivation time is kept")
		require.True(t, got.HiddenAt.Equal(first))

		require.Nil(t, byID["key-untouched"].HiddenAt)
		require.True(t, byID["key-untouched"].Enabled)

		// Hiding again keeps the original hide time.
		second := now.Add(2 * time.Hour)
		require.NoError(t, store.Hide(ctx, "key-active", second))
		got = listByID(t, store)["key-active"]
		require.True(t, got.HiddenAt.Equal(first), "HiddenAt = %v, want first hide %v", got.HiddenAt, first)
		require.True(t, got.UpdatedAt.Equal(second))
	})
}

func TestStore_DeleteInactive(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		now := storeTestNow
		past := now.Add(-time.Hour)
		future := now.Add(time.Hour)

		active := newTestKey("key-active", now)
		activeUntilLater := newTestKey("key-expires-later", now)
		activeUntilLater.ExpiresAt = &future
		expired := newTestKey("key-expired", now)
		expired.ExpiresAt = &past
		disabled := newTestKey("key-disabled", now)
		disabled.Enabled = false
		deactivated := newTestKey("key-deactivated", now)
		deactivated.DeactivatedAt = &past
		for _, key := range []AuthKey{active, activeUntilLater, expired, disabled, deactivated} {
			require.NoError(t, store.Create(ctx, key))
		}

		for _, id := range []string{"key-active", "key-expires-later", "missing"} {
			require.ErrorIs(t, store.DeleteInactive(ctx, id, now), ErrNotFound, id)
		}
		for _, id := range []string{"key-expired", "key-disabled", "key-deactivated"} {
			require.NoError(t, store.DeleteInactive(ctx, id, now), id)
		}
		require.ErrorIs(t, store.DeleteInactive(ctx, "key-expired", now), ErrNotFound, "a deleted key is gone")

		byID := listByID(t, store)
		require.Len(t, byID, 2)
		require.Contains(t, byID, "key-active")
		require.Contains(t, byID, "key-expires-later")

		// The secret hash of a deleted key is free again.
		require.NoError(t, store.Create(ctx, newTestKey("key-expired", now)))
	})
}

func TestStore_UpdateImported(t *testing.T) {
	runStoreSuite(t, func(t *testing.T, store Store) {
		ctx := context.Background()
		expires := storeTestNow.Add(24 * time.Hour)
		key := newTestKey("key-imported", storeTestNow)
		key.ImportedFrom = ImportedFromLiteLLM
		key.Description = "old"
		key.UserPath = "/old"
		key.Labels = []string{"a"}
		key.AllowedModels = []string{"openai/gpt-4o"}
		key.DashboardAccess = true
		key.PassthroughAccess = true
		key.ExpiresAt = &expires
		require.NoError(t, store.Create(ctx, key))

		updated := key
		updated.Name = "renamed"
		updated.Description = ""
		updated.UserPath = "/new"
		updated.Labels = nil
		updated.AllowedModels = []string{"openai/gpt-4o-mini"}
		updated.RedactedValue = "sk-...wxyz"
		updated.ExpiresAt = nil
		updated.DashboardAccess = false
		updated.PassthroughAccess = false
		updated.UpdatedAt = storeTestNow.Add(time.Hour)
		require.NoError(t, store.UpdateImported(ctx, updated))

		got := listByID(t, store)["key-imported"]
		require.Equal(t, "renamed", got.Name)
		require.Empty(t, got.Description)
		require.Equal(t, "/new", got.UserPath)
		require.Nil(t, got.Labels)
		require.Equal(t, []string{"openai/gpt-4o-mini"}, got.AllowedModels)
		require.Equal(t, "sk-...wxyz", got.RedactedValue)
		require.Nil(t, got.ExpiresAt)
		require.True(t, got.DashboardAccess, "dashboard access is not an import field")
		require.True(t, got.PassthroughAccess, "passthrough access is not an import field")
		require.Equal(t, key.SecretHash, got.SecretHash)
		require.True(t, got.UpdatedAt.Equal(updated.UpdatedAt))

		missing := newTestKey("missing", storeTestNow)
		require.ErrorIs(t, store.UpdateImported(ctx, missing), ErrNotFound)
	})
}
