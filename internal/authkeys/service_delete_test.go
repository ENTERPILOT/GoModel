package authkeys

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newDeleteTestService(t *testing.T, policy DeletionPolicy, store Store) *Service {
	t.Helper()
	service, err := NewService(store, WithDeletionPolicy(policy))
	require.NoError(t, err)
	require.NoError(t, service.Refresh(context.Background()))
	return service
}

// deleteErr runs Delete for tests that only check its error.
func deleteErr(ctx context.Context, service *Service, id string) error {
	_, err := service.Delete(ctx, id)
	return err
}

// Delete returns the key it acted on, under hard as it was before removal,
// so the admin API can log which key went.
func TestServiceDeleteReturnsTheKey(t *testing.T) {
	for _, policy := range []DeletionPolicy{DeletionPolicySoft, DeletionPolicySoftAndHide, DeletionPolicyHard} {
		t.Run(string(policy), func(t *testing.T) {
			now := time.Now().UTC()
			store := newTestStore(AuthKey{ID: "k1", Name: "ci", UserPath: "/team/alpha", SecretHash: "hash-k1", DeactivatedAt: &now, CreatedAt: now, UpdatedAt: now})
			service := newDeleteTestService(t, policy, store)

			key, err := service.Delete(context.Background(), "k1")
			require.NoError(t, err)
			assert.Equal(t, "k1", key.ID)
			assert.Equal(t, "ci", key.Name)
			assert.Equal(t, "/team/alpha", key.UserPath)
			assert.Equal(t, policy == DeletionPolicySoftAndHide, key.Hidden())
		})
	}
}

func TestParseDeletionPolicy(t *testing.T) {
	tests := []struct {
		in      string
		want    DeletionPolicy
		wantErr bool
	}{
		{in: "", want: DeletionPolicySoft},
		{in: "  ", want: DeletionPolicySoft},
		{in: "soft", want: DeletionPolicySoft},
		{in: "soft-and-hide", want: DeletionPolicySoftAndHide},
		{in: " Hard ", want: DeletionPolicyHard},
		{in: "soft_and_hide", wantErr: true},
		{in: "delete", wantErr: true},
	}
	for _, tt := range tests {
		got, err := ParseDeletionPolicy(tt.in)
		if tt.wantErr {
			require.Error(t, err, tt.in)
			assert.Contains(t, err.Error(), "must be one of soft, soft-and-hide, hard", tt.in)
			continue
		}
		require.NoError(t, err, tt.in)
		assert.Equal(t, tt.want, got, tt.in)
	}
}

func TestNewServiceDeletionPolicy(t *testing.T) {
	service, err := NewService(newTestStore())
	require.NoError(t, err)
	assert.Equal(t, DeletionPolicySoft, service.DeletionPolicy(), "soft is the default")

	service, err = NewService(newTestStore(), WithDeletionPolicy("HARD"))
	require.NoError(t, err)
	assert.Equal(t, DeletionPolicyHard, service.DeletionPolicy())

	_, err = NewService(newTestStore(), WithDeletionPolicy("purge"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "auth key deletion policy must be one of")
}

func TestServiceDeleteSoftDeactivatesAndKeepsTheKeyListed(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	service := newDeleteTestService(t, DeletionPolicySoft, store)
	issued, err := service.Create(ctx, CreateInput{Name: "primary"})
	require.NoError(t, err)

	require.NoError(t, deleteErr(ctx, service, issued.ID))
	require.NoError(t, deleteErr(ctx, service, issued.ID), "deleting again is a no-op")

	stored := store.keys[issued.ID]
	assert.False(t, stored.Enabled)
	assert.NotNil(t, stored.DeactivatedAt)
	assert.Nil(t, stored.HiddenAt, "soft deletion never hides")
	views := service.ListViews()
	require.Len(t, views, 1)
	assert.False(t, views[0].Active)
	_, err = service.Authenticate(ctx, issued.Value)
	require.ErrorIs(t, err, ErrInactive)
	require.ErrorIs(t, deleteErr(ctx, service, "missing"), ErrNotFound)
}

func TestServiceDeleteSoftAndHideKeepsTheRecord(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	service := newDeleteTestService(t, DeletionPolicySoftAndHide, store)
	issued, err := service.Create(ctx, CreateInput{Name: "primary"})
	require.NoError(t, err)

	// An active key is deactivated and hidden in one step.
	require.NoError(t, deleteErr(ctx, service, issued.ID))

	stored := store.keys[issued.ID]
	assert.False(t, stored.Enabled)
	assert.NotNil(t, stored.DeactivatedAt)
	require.NotNil(t, stored.HiddenAt)
	view, err := service.View(issued.ID)
	require.NoError(t, err)
	assert.True(t, view.Hidden())
	assert.False(t, view.Active)
	// The record still enforces authentication and still rejects its token
	// as inactive rather than unknown.
	assert.True(t, service.Enabled())
	_, err = service.Authenticate(ctx, issued.Value)
	require.ErrorIs(t, err, ErrInactive)
	require.ErrorIs(t, deleteErr(ctx, service, "missing"), ErrNotFound)
}

func TestServiceDeleteHardRemovesOnlyInactiveKeys(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	past := now.Add(-time.Hour)
	expired := AuthKey{ID: "expired", Name: "expired", SecretHash: "hash-expired", Enabled: true, ExpiresAt: &past, CreatedAt: past, UpdatedAt: past}
	store := newTestStore(expired)
	service := newDeleteTestService(t, DeletionPolicyHard, store)
	issued, err := service.Create(ctx, CreateInput{Name: "primary"})
	require.NoError(t, err)

	require.ErrorIs(t, deleteErr(ctx, service, issued.ID), ErrActive)
	require.Contains(t, store.keys, issued.ID, "an active key is never removed")

	require.NoError(t, deleteErr(ctx, service, "expired"), "an expired key is inactive")
	require.NoError(t, service.Deactivate(ctx, issued.ID))
	require.NoError(t, deleteErr(ctx, service, issued.ID))

	assert.Empty(t, store.keys)
	assert.Empty(t, service.ListViews())
	_, err = service.View(issued.ID)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = service.Authenticate(ctx, issued.Value)
	require.ErrorIs(t, err, ErrInvalidToken)
	require.ErrorIs(t, deleteErr(ctx, service, issued.ID), ErrNotFound, "a deleted key is gone")
}

// A key another instance deactivated after this one last loaded keys is
// deleted from the stored state, not refused from the stale snapshot.
func TestServiceDeleteHardReadsStoredStateWhenSnapshotIsStale(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	key := AuthKey{ID: "k1", Name: "k1", SecretHash: "hash-k1", Enabled: true, CreatedAt: now, UpdatedAt: now}
	store := newTestStore(key)
	service := newDeleteTestService(t, DeletionPolicyHard, store)

	require.NoError(t, store.Deactivate(ctx, "k1", now))
	require.NoError(t, deleteErr(ctx, service, "k1"))
	assert.Empty(t, store.keys)

	// Unknown to the snapshot but stored: reloaded, then judged.
	store.keys["k2"] = AuthKey{ID: "k2", Name: "k2", SecretHash: "hash-k2", Enabled: true, CreatedAt: now, UpdatedAt: now}
	require.ErrorIs(t, deleteErr(ctx, service, "k2"), ErrActive)
}

func TestServiceDeleteNotifiesOtherInstances(t *testing.T) {
	for _, policy := range []DeletionPolicy{DeletionPolicySoft, DeletionPolicySoftAndHide, DeletionPolicyHard} {
		t.Run(string(policy), func(t *testing.T) {
			ctx := context.Background()
			now := time.Now().UTC()
			store := newTestStore(AuthKey{ID: "k1", Name: "k1", SecretHash: "hash-k1", Enabled: false, DeactivatedAt: &now, CreatedAt: now, UpdatedAt: now})
			service := newDeleteTestService(t, policy, store)
			notified := 0
			service.SetChangeNotifier(func(context.Context) { notified++ })

			require.NoError(t, deleteErr(ctx, service, "k1"))
			assert.Equal(t, 1, notified)
		})
	}
}

func TestServiceDeleteRequiresID(t *testing.T) {
	service := newDeleteTestService(t, DeletionPolicyHard, newTestStore())
	_, err := service.Delete(context.Background(), "  ")
	require.Error(t, err)
	assert.True(t, IsValidationError(err))
}
