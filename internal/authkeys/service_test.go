package authkeys

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testStore struct {
	keys          map[string]AuthKey
	listErr       error
	createErr     error
	deactivateErr error
}

func newTestStore(keys ...AuthKey) *testStore {
	store := &testStore{keys: make(map[string]AuthKey, len(keys))}
	for _, key := range keys {
		store.keys[key.ID] = key
	}
	return store
}

func (s *testStore) List(_ context.Context) ([]AuthKey, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	result := make([]AuthKey, 0, len(s.keys))
	for _, key := range s.keys {
		result = append(result, key)
	}
	return result, nil
}

func (s *testStore) Create(_ context.Context, key AuthKey) error {
	if s.createErr != nil {
		return s.createErr
	}
	for _, existing := range s.keys {
		if existing.SecretHash == key.SecretHash {
			return ErrSecretHashExists
		}
	}
	s.keys[key.ID] = key
	return nil
}

func (s *testStore) UpdateImported(_ context.Context, key AuthKey) error {
	stored, ok := s.keys[key.ID]
	if !ok || !sameStoredAccess(stored, key) {
		return ErrNotFound
	}
	s.keys[key.ID] = key
	return nil
}

func (s *testStore) UpdateName(_ context.Context, id, name string, now time.Time) error {
	key, ok := s.keys[id]
	if !ok {
		return ErrNotFound
	}
	key.Name = name
	key.UpdatedAt = now.UTC()
	s.keys[id] = key
	return nil
}

func (s *testStore) UpdateLabels(_ context.Context, id string, labels []string, now time.Time) error {
	key, ok := s.keys[id]
	if !ok {
		return ErrNotFound
	}
	key.Labels = labels
	key.UpdatedAt = now.UTC()
	s.keys[id] = key
	return nil
}

func (s *testStore) UpdateAllowedModels(_ context.Context, id string, allowedModels []string, now time.Time) error {
	key, ok := s.keys[id]
	if !ok {
		return ErrNotFound
	}
	key.AllowedModels = allowedModels
	key.UpdatedAt = now.UTC()
	s.keys[id] = key
	return nil
}

func (s *testStore) UpdateAllowedMCP(_ context.Context, id string, allowedMCP []string, now time.Time) error {
	key, ok := s.keys[id]
	if !ok {
		return ErrNotFound
	}
	key.AllowedMCP = allowedMCP
	key.UpdatedAt = now.UTC()
	s.keys[id] = key
	return nil
}

func (s *testStore) UpdateAPIAccess(_ context.Context, seen AuthKey, apiAccess []string, now time.Time) error {
	key, ok := s.keys[seen.ID]
	if !ok || key.UserPath != seen.UserPath || !sameStoredAccess(key, seen) {
		return ErrNotFound
	}
	key.setAPIAccess(apiAccess)
	key.UpdatedAt = now.UTC()
	s.keys[seen.ID] = key
	return nil
}

// sameStoredAccess reports whether two records hold the same list and flags,
// which is what the stores' conditional writes compare.
func sameStoredAccess(a, b AuthKey) bool {
	return a.DashboardAccess == b.DashboardAccess && a.PassthroughAccess == b.PassthroughAccess &&
		slices.Equal(a.APIAccess, b.APIAccess)
}

func (s *testStore) Deactivate(_ context.Context, id string, now time.Time) error {
	if s.deactivateErr != nil {
		return s.deactivateErr
	}
	key, ok := s.keys[id]
	if !ok {
		return ErrNotFound
	}
	key.Enabled = false
	key.UpdatedAt = now.UTC()
	if key.DeactivatedAt == nil {
		timestamp := now.UTC()
		key.DeactivatedAt = &timestamp
	}
	s.keys[id] = key
	return nil
}

func (s *testStore) Delete(_ context.Context, id string) error {
	if _, ok := s.keys[id]; !ok {
		return ErrNotFound
	}
	delete(s.keys, id)
	return nil
}

func (s *testStore) Close() error { return nil }

func TestServiceCreateAuthenticateAndDeactivate(t *testing.T) {
	service, err := NewService(newTestStore())
	require.NoError(t, err)
	require.False(t, service.Enabled())

	issued, err := service.Create(context.Background(), CreateInput{Name: "primary"})
	require.NoError(t, err)
	require.NotNil(t, issued)
	require.Greater(t, len(issued.Value), len(DefaultTokenPrefix))
	require.Equal(t, DefaultTokenPrefix, issued.Value[:len(DefaultTokenPrefix)])
	require.True(t, service.Enabled())

	authKeyID, err := service.Authenticate(context.Background(), issued.Value)
	require.NoError(t, err)
	require.Equal(t, issued.ID, authKeyID.ID)
	err = service.Deactivate(context.Background(), issued.ID)
	require.NoError(t, err)
	_, err = service.Authenticate(context.Background(), issued.Value)
	require.ErrorIs(t, err, ErrInactive)

	views := service.ListViews()
	require.Len(t, views, 1)
	require.False(t, views[0].Active)
}

func TestServiceAuthenticateExpiredKey(t *testing.T) {
	expiredAt := time.Now().UTC().Add(-time.Minute)
	key := AuthKey{
		ID:            "key-expired",
		Name:          "expired",
		RedactedValue: DefaultTokenPrefix + "...zzzz",
		SecretHash:    hashSecret("secret"),
		Enabled:       true,
		ExpiresAt:     &expiredAt,
		CreatedAt:     time.Now().UTC().Add(-2 * time.Hour),
		UpdatedAt:     time.Now().UTC().Add(-2 * time.Hour),
	}
	service, err := NewService(newTestStore(key))
	require.NoError(t, err)
	err = service.Refresh(context.Background())
	require.NoError(t, err)
	_, err = service.Authenticate(context.Background(), DefaultTokenPrefix+"secret")
	require.ErrorIs(t, err, ErrExpired)
}

func TestServiceAuthenticateRechecksStaleActiveSnapshot(t *testing.T) {
	expiredAt := time.Now().UTC().Add(-time.Minute)
	key := AuthKey{
		ID:            "key-expired",
		Name:          "expired",
		RedactedValue: DefaultTokenPrefix + "...zzzz",
		SecretHash:    hashSecret("secret"),
		Enabled:       true,
		ExpiresAt:     &expiredAt,
		CreatedAt:     time.Now().UTC().Add(-2 * time.Hour),
		UpdatedAt:     time.Now().UTC().Add(-2 * time.Hour),
	}
	service, err := NewService(newTestStore())
	require.NoError(t, err)

	service.snapshot = snapshot{
		order:        []string{key.ID},
		byID:         map[string]AuthKey{key.ID: key},
		bySecretHash: map[string]AuthKey{key.SecretHash: key},
		activeByHash: map[string]AuthKey{key.SecretHash: key},
	}
	_, err = service.Authenticate(context.Background(), DefaultTokenPrefix+"secret")
	require.ErrorIs(t, err, ErrExpired)
}

func TestServiceWriteOperationsIgnoreRefreshReconciliationFailures(t *testing.T) {
	t.Run("create still succeeds when refresh reconciliation fails", func(t *testing.T) {
		store := newTestStore()
		service, err := NewService(store)
		require.NoError(t, err)

		store.listErr = errors.New("transient list failure")
		issued, err := service.Create(context.Background(), CreateInput{Name: "primary"})
		require.NoError(t, err)
		require.NotNil(t, issued)
		got, err := service.Authenticate(context.Background(), issued.Value)
		require.NoError(t, err)
		require.Equal(t, issued.ID, got.ID)
	})

	t.Run("deactivate still succeeds when refresh reconciliation fails", func(t *testing.T) {
		key := AuthKey{
			ID:            "key-1",
			Name:          "primary",
			RedactedValue: DefaultTokenPrefix + "...abcd",
			SecretHash:    hashSecret("secret"),
			Enabled:       true,
			CreatedAt:     time.Now().UTC().Add(-time.Hour),
			UpdatedAt:     time.Now().UTC().Add(-time.Hour),
		}
		store := newTestStore(key)
		service, err := NewService(store)
		require.NoError(t, err)
		err = service.Refresh(context.Background())
		require.NoError(t, err)

		store.listErr = errors.New("transient list failure")
		err = service.Deactivate(context.Background(), key.ID)
		require.NoError(t, err)
		_, err = service.Authenticate(context.Background(), DefaultTokenPrefix+"secret")
		require.ErrorIs(t, err, ErrInactive)
	})

	t.Run("rename updates the cache when refresh reconciliation fails", func(t *testing.T) {
		store := newTestStore()
		service, err := NewService(store)
		require.NoError(t, err)
		issued, err := service.Create(context.Background(), CreateInput{Name: "primary"})
		require.NoError(t, err)

		store.listErr = errors.New("transient list failure")
		view, err := service.UpdateName(context.Background(), issued.ID, "renamed")
		require.NoError(t, err)
		assert.Equal(t, "renamed", view.Name)
		cached, err := service.View(issued.ID)
		require.NoError(t, err)
		assert.Equal(t, "renamed", cached.Name)
		_, err = service.Authenticate(context.Background(), issued.Value)
		require.NoError(t, err, "the token keeps working")
	})
}

func TestServiceCreateNormalizesUserPathAndReturnsItOnAuthenticate(t *testing.T) {
	service, err := NewService(newTestStore())
	require.NoError(t, err)

	issued, err := service.Create(context.Background(), CreateInput{
		Name:     "scoped",
		UserPath: " team//alpha/service/ ",
	})
	require.NoError(t, err)
	require.Equal(t, "/team/alpha/service", issued.UserPath)

	authenticated, err := service.Authenticate(context.Background(), issued.Value)
	require.NoError(t, err)
	require.Equal(t, "/team/alpha/service", authenticated.UserPath)
}

func TestServiceCreateNormalizesLabelsAndReturnsThemOnAuthenticate(t *testing.T) {
	service, err := NewService(newTestStore())
	require.NoError(t, err)

	issued, err := service.Create(context.Background(), CreateInput{
		Name:   "labelled",
		Labels: []string{" team-a ", "batch", "team-a", ""},
	})
	require.NoError(t, err)

	want := []string{"team-a", "batch"}
	require.Equal(t, want, issued.Labels)

	authenticated, err := service.Authenticate(context.Background(), issued.Value)
	require.NoError(t, err)
	require.Equal(t, want, authenticated.Labels)
}

func TestServiceUpdateLabelsAppliesImmediatelyToAuthenticate(t *testing.T) {
	service, err := NewService(newTestStore())
	require.NoError(t, err)

	issued, err := service.Create(context.Background(), CreateInput{
		Name:   "labelled",
		Labels: []string{"old"},
	})
	require.NoError(t, err)

	view, err := service.UpdateLabels(context.Background(), issued.ID, []string{" new-a ", "new-b", "new-a", ""})
	require.NoError(t, err)

	want := []string{"new-a", "new-b"}
	require.Equal(t, want, view.Labels)

	authenticated, err := service.Authenticate(context.Background(), issued.Value)
	require.NoError(t, err)
	require.Equal(t, want, authenticated.Labels)

	cleared, err := service.UpdateLabels(context.Background(), issued.ID, nil)
	require.NoError(t, err)
	require.Nil(t, cleared.Labels)

	authenticated, err = service.Authenticate(context.Background(), issued.Value)
	require.NoError(t, err)
	require.Nil(t, authenticated.Labels)
}

func TestServiceDashboardAccessLifecycle(t *testing.T) {
	service, err := NewService(newTestStore())
	require.NoError(t, err)

	issued, err := service.Create(context.Background(), CreateInput{
		Name:            "ops",
		DashboardAccess: true,
	})
	require.NoError(t, err)
	require.True(t, issued.DashboardAccess)
	require.Equal(t, []string{"standard", "admin"}, issued.APIAccess)

	authenticated, err := service.Authenticate(context.Background(), issued.Value)
	require.NoError(t, err)
	require.Equal(t, []string{"standard", "admin"}, authenticated.APIAccess)

	view, err := service.UpdateDashboardAccess(context.Background(), issued.ID, false, nil)
	require.NoError(t, err)
	require.False(t, view.DashboardAccess)

	authenticated, err = service.Authenticate(context.Background(), issued.Value)
	require.NoError(t, err)
	require.Equal(t, []string{"standard"}, authenticated.APIAccess)
	_, err = service.UpdateDashboardAccess(context.Background(), "missing", true, nil)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestServiceCreateDefaultsToStandardAccess(t *testing.T) {
	service, err := NewService(newTestStore())
	require.NoError(t, err)

	issued, err := service.Create(context.Background(), CreateInput{Name: "plain"})
	require.NoError(t, err)
	require.False(t, issued.DashboardAccess)
	require.False(t, issued.PassthroughAccess, "new keys start without passthrough")
	require.Equal(t, []string{"standard"}, issued.APIAccess)

	authenticated, err := service.Authenticate(context.Background(), issued.Value)
	require.NoError(t, err)
	require.Equal(t, []string{"standard"}, authenticated.APIAccess)
}

func TestServicePassthroughAccessLifecycle(t *testing.T) {
	ctx := context.Background()
	service, err := NewService(newTestStore())
	require.NoError(t, err)

	plain, err := service.Create(ctx, CreateInput{Name: "plain"})
	require.NoError(t, err)
	granted, err := service.Create(ctx, CreateInput{Name: "proxy", PassthroughAccess: true})
	require.NoError(t, err)
	require.True(t, granted.PassthroughAccess)
	require.Equal(t, []string{"standard", "passthrough"}, granted.APIAccess)

	view, err := service.UpdatePassthroughAccess(ctx, plain.ID, true, nil)
	require.NoError(t, err)
	require.True(t, view.PassthroughAccess)
	authenticated, err := service.Authenticate(ctx, plain.Value)
	require.NoError(t, err)
	require.Equal(t, []string{"standard", "passthrough"}, authenticated.APIAccess)

	_, err = service.UpdatePassthroughAccess(ctx, granted.ID, false, nil)
	require.NoError(t, err)
	authenticated, err = service.Authenticate(ctx, granted.Value)
	require.NoError(t, err)
	require.Equal(t, []string{"standard"}, authenticated.APIAccess)

	_, err = service.UpdatePassthroughAccess(ctx, "missing", true, nil)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestServiceAllowedMCPLifecycle(t *testing.T) {
	ctx := context.Background()
	service, err := NewService(newTestStore())
	require.NoError(t, err)

	issued, err := service.Create(ctx, CreateInput{Name: "agent", AllowedMCP: []string{" exa/* ", "exa/*", ""}})
	require.NoError(t, err)
	require.Equal(t, []string{"exa/*"}, issued.AllowedMCP)

	authenticated, err := service.Authenticate(ctx, issued.Value)
	require.NoError(t, err)
	require.Equal(t, []string{"exa/*"}, authenticated.AllowedMCP)

	view, err := service.UpdateAllowedMCP(ctx, issued.ID, []string{"exa/web_search_exa"})
	require.NoError(t, err)
	require.Equal(t, []string{"exa/web_search_exa"}, view.AllowedMCP)
	authenticated, err = service.Authenticate(ctx, issued.Value)
	require.NoError(t, err)
	require.Equal(t, []string{"exa/web_search_exa"}, authenticated.AllowedMCP)

	_, err = service.UpdateAllowedMCP(ctx, issued.ID, nil)
	require.NoError(t, err)
	authenticated, err = service.Authenticate(ctx, issued.Value)
	require.NoError(t, err)
	require.Nil(t, authenticated.AllowedMCP)

	_, err = service.UpdateAllowedMCP(ctx, "missing", []string{"exa/*"})
	require.ErrorIs(t, err, ErrNotFound)
}

func TestServiceUpdateName(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	service, err := NewService(store)
	require.NoError(t, err)
	notified := 0
	service.SetChangeNotifier(func(context.Context) { notified++ })

	issued, err := service.Create(ctx, CreateInput{Name: "ci-deploy"})
	require.NoError(t, err)
	other, err := service.Create(ctx, CreateInput{Name: "other"})
	require.NoError(t, err)
	notified = 0

	tests := []struct {
		name     string
		id       string
		input    string
		wantName string
		wantErr  error
		invalid  bool
	}{
		{name: "trims the new name", id: issued.ID, input: "  ci-deploy-old ", wantName: "ci-deploy-old"},
		{name: "allows a name another key has", id: issued.ID, input: "other", wantName: "other"},
		{name: "keeps case", id: issued.ID, input: "CI", wantName: "CI"},
		{name: "rejects an empty name", id: issued.ID, input: "   ", invalid: true},
		{name: "rejects an empty id", id: " ", input: "x", invalid: true},
		{name: "unknown id", id: "missing", input: "x", wantErr: ErrNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := notified
			view, err := service.UpdateName(ctx, tt.id, tt.input)
			switch {
			case tt.invalid:
				require.Error(t, err)
				assert.True(t, IsValidationError(err), "error %v is not a validation error", err)
				assert.Equal(t, before, notified, "a rejected rename announces nothing")
				return
			case tt.wantErr != nil:
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantName, view.Name)
			assert.Equal(t, tt.wantName, store.keys[issued.ID].Name, "persisted")
			cached, err := service.View(issued.ID)
			require.NoError(t, err)
			assert.Equal(t, tt.wantName, cached.Name, "cached")
			assert.Equal(t, before+1, notified, "other instances are told to reload")
		})
	}

	// The token keeps working, and the other key keeps its name.
	_, err = service.Authenticate(ctx, issued.Value)
	require.NoError(t, err)
	otherView, err := service.View(other.ID)
	require.NoError(t, err)
	assert.Equal(t, "other", otherView.Name)
}

func TestServiceUpdateLabelsUnknownKeyReturnsNotFound(t *testing.T) {
	service, err := NewService(newTestStore())
	require.NoError(t, err)
	_, err = service.UpdateLabels(context.Background(), "missing", []string{"x"})
	require.ErrorIs(t, err, ErrNotFound)
}

func TestServiceCreateRejectsInvalidUserPath(t *testing.T) {
	service, err := NewService(newTestStore())
	require.NoError(t, err)

	_, err = service.Create(context.Background(), CreateInput{
		Name:     "invalid",
		UserPath: "/team/../alpha",
	})
	require.Error(t, err)
	require.True(t, IsValidationError(err))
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
		{in: " Soft-And-Hide ", want: DeletionPolicySoftAndHide},
		{in: "HARD", want: DeletionPolicyHard},
		{in: "soft_and_hide", wantErr: true},
		{in: "purge", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseDeletionPolicy(tt.in)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNewServiceRejectsUnknownDeletionPolicy(t *testing.T) {
	_, err := NewService(newTestStore(), WithDeletionPolicy("purge"))
	require.ErrorContains(t, err, "deletion policy")
}

func TestServiceDeleteKeepsTheRecordUnlessThePolicyIsHard(t *testing.T) {
	tests := []struct {
		name       string
		opts       []Option
		wantStored bool
	}{
		{name: "default", wantStored: true},
		{name: "soft", opts: []Option{WithDeletionPolicy(DeletionPolicySoft)}, wantStored: true},
		{name: "soft-and-hide", opts: []Option{WithDeletionPolicy(DeletionPolicySoftAndHide)}, wantStored: true},
		{name: "hard", opts: []Option{WithDeletionPolicy(DeletionPolicyHard)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store := newTestStore()
			service, err := NewService(store, tt.opts...)
			require.NoError(t, err)
			issued, err := service.Create(ctx, CreateInput{Name: "primary"})
			require.NoError(t, err)
			other, err := service.Create(ctx, CreateInput{Name: "other"})
			require.NoError(t, err)

			require.NoError(t, service.Delete(ctx, issued.ID))

			_, err = service.Authenticate(ctx, issued.Value)
			_, stored := store.keys[issued.ID]
			assert.Equal(t, tt.wantStored, stored)
			if tt.wantStored {
				require.ErrorIs(t, err, ErrInactive)
				// The admin API lists the key under every soft policy; only
				// the dashboard hides it.
				view, err := service.View(issued.ID)
				require.NoError(t, err)
				assert.False(t, view.Active)
				assert.Len(t, service.ListViews(), 2)
			} else {
				require.ErrorIs(t, err, ErrInvalidToken)
				_, err = service.View(issued.ID)
				require.ErrorIs(t, err, ErrNotFound)
				assert.Len(t, service.ListViews(), 1)
			}
			_, err = service.Authenticate(ctx, other.Value)
			require.NoError(t, err)
		})
	}
}

func TestServiceHardDeleteRemovesAnInactiveKey(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	service, err := NewService(store, WithDeletionPolicy(DeletionPolicyHard))
	require.NoError(t, err)
	issued, err := service.Create(ctx, CreateInput{Name: "primary"})
	require.NoError(t, err)
	require.NoError(t, service.Deactivate(ctx, issued.ID))

	require.NoError(t, service.Delete(ctx, issued.ID))
	assert.Empty(t, store.keys)
	assert.False(t, service.Enabled())
	require.ErrorIs(t, service.Delete(ctx, issued.ID), ErrNotFound)
}

// With no master key the stored keys are what keeps the gateway closed, so a
// record is removed only while another key that was never deactivated stays.
func TestServiceHardDeleteKeepsTheLastKey(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	service, err := NewService(store, WithDeletionPolicy(DeletionPolicyHard), WithKeepLastKey(true))
	require.NoError(t, err)
	first, err := service.Create(ctx, CreateInput{Name: "first"})
	require.NoError(t, err)
	last, err := service.Create(ctx, CreateInput{Name: "last"})
	require.NoError(t, err)

	require.NoError(t, service.Delete(ctx, first.ID))
	require.NotContains(t, store.keys, first.ID)

	require.NoError(t, service.Delete(ctx, last.ID))
	require.Contains(t, store.keys, last.ID)
	_, err = service.Authenticate(ctx, last.Value)
	require.ErrorIs(t, err, ErrInactive)
	assert.True(t, service.Enabled())

	require.ErrorIs(t, service.Delete(ctx, last.ID), ErrLastKey)
	require.Contains(t, store.keys, last.ID)
	require.ErrorIs(t, service.Delete(ctx, "missing"), ErrNotFound)

	// A new key takes over, and the old record can go.
	_, err = service.Create(ctx, CreateInput{Name: "replacement"})
	require.NoError(t, err)
	require.NoError(t, service.Delete(ctx, last.ID))
	require.NotContains(t, store.keys, last.ID)
}

// Two gateway instances deleting the last two keys at once must not both
// remove their record: each deactivates its key before it looks for another
// one, so the second to look finds none and keeps its own.
func TestServiceConcurrentHardDeletesNeverEmptyStorage(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	opts := []Option{WithDeletionPolicy(DeletionPolicyHard), WithKeepLastKey(true)}
	instanceA, err := NewService(store, opts...)
	require.NoError(t, err)
	instanceB, err := NewService(store, opts...)
	require.NoError(t, err)
	first, err := instanceA.Create(ctx, CreateInput{Name: "first"})
	require.NoError(t, err)
	second, err := instanceA.Create(ctx, CreateInput{Name: "second"})
	require.NoError(t, err)
	require.NoError(t, instanceB.Refresh(ctx))

	// Instance B has started deleting the second key: it is deactivated in
	// storage, and B has not yet looked for another key.
	require.NoError(t, store.Deactivate(ctx, second.ID, time.Now().UTC()))

	// Instance A still caches the second key as active, and keeps its record.
	require.NoError(t, instanceA.Delete(ctx, first.ID))
	require.Contains(t, store.keys, first.ID)

	// Instance B finishes, and keeps its record too. Its cache still shows
	// the key as active, but storage says it was revoked already.
	require.ErrorIs(t, instanceB.Delete(ctx, second.ID), ErrLastKey)
	require.Len(t, store.keys, 2)
	require.ErrorIs(t, instanceA.Delete(ctx, first.ID), ErrLastKey)
	assert.True(t, instanceA.Enabled())
	assert.True(t, instanceB.Enabled())
}

// A key the source gateway blocked stays stored under the hard policy, so a
// later import of the same token cannot bring it back to life.
func TestServiceImportDisabledKeepsTheRecordUnderHardPolicy(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	service, err := NewService(store, WithDeletionPolicy(DeletionPolicyHard))
	require.NoError(t, err)
	input := ImportInput{
		Name:         "imported",
		ImportedFrom: ImportedFromLiteLLM,
		SecretHash:   hashSecret("sk-imported"),
	}
	view, _, err := service.Import(ctx, input)
	require.NoError(t, err)

	input.Disabled = true
	_, outcome, err := service.Import(ctx, input)
	require.NoError(t, err)
	assert.Equal(t, ImportUpdated, outcome)
	require.Contains(t, store.keys, view.ID)

	input.Disabled = false
	_, _, err = service.Import(ctx, input)
	require.NoError(t, err)
	_, err = service.Authenticate(ctx, "sk-imported")
	require.ErrorIs(t, err, ErrInactive)
}

// A revocation that reached storage is announced to other instances even
// when this instance then fails to reload its own snapshot.
func TestServiceGuardedHardDeleteNotifiesWhenReloadFails(t *testing.T) {
	ctx := context.Background()
	store := &failingListStore{testStore: newTestStore()}
	service, err := NewService(store, WithDeletionPolicy(DeletionPolicyHard), WithKeepLastKey(true))
	require.NoError(t, err)
	issued, err := service.Create(ctx, CreateInput{Name: "only"})
	require.NoError(t, err)
	notified := 0
	service.SetChangeNotifier(func(context.Context) { notified++ })

	// The first read succeeds; the one after the deactivation fails.
	store.failFrom = store.lists + 2
	require.Error(t, service.Delete(ctx, issued.ID))

	assert.Equal(t, 1, notified)
	require.Contains(t, store.keys, issued.ID)
	assert.False(t, store.keys[issued.ID].Enabled)
	_, err = service.Authenticate(ctx, issued.Value)
	require.ErrorIs(t, err, ErrInactive)
}

// A key can be revoked even while storage cannot be read: the delete fails,
// but only after the key stopped authenticating, and its record stays.
func TestServiceGuardedHardDeleteRevokesWhenStorageCannotBeRead(t *testing.T) {
	ctx := context.Background()
	store := &failingListStore{testStore: newTestStore()}
	service, err := NewService(store, WithDeletionPolicy(DeletionPolicyHard), WithKeepLastKey(true))
	require.NoError(t, err)
	leaked, err := service.Create(ctx, CreateInput{Name: "leaked"})
	require.NoError(t, err)
	_, err = service.Create(ctx, CreateInput{Name: "other"})
	require.NoError(t, err)
	notified := 0
	service.SetChangeNotifier(func(context.Context) { notified++ })

	store.failFrom = store.lists + 1
	require.Error(t, service.Delete(ctx, leaked.ID))

	assert.Equal(t, 1, notified)
	require.Contains(t, store.keys, leaked.ID)
	assert.False(t, store.keys[leaked.ID].Enabled)
	_, err = service.Authenticate(ctx, leaked.Value)
	require.ErrorIs(t, err, ErrInactive)
}

// The guard judges by what storage holds, not by this instance's snapshot,
// which a concurrent write may have updated from an older read.
func TestServiceGuardedHardDeleteIgnoresAStaleSnapshot(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	service, err := NewService(store, WithDeletionPolicy(DeletionPolicyHard), WithKeepLastKey(true))
	require.NoError(t, err)
	first, err := service.Create(ctx, CreateInput{Name: "first"})
	require.NoError(t, err)
	second, err := service.Create(ctx, CreateInput{Name: "second"})
	require.NoError(t, err)

	// Storage has the first key deactivated. A concurrent write then puts
	// its older, active copy back into the snapshot, after the delete has
	// reloaded and before it decides.
	require.NoError(t, store.Deactivate(ctx, first.ID, time.Now().UTC()))
	service.SetChangeNotifier(func(context.Context) {
		service.applyUpsert(first.AuthKey, time.Now().UTC())
	})

	require.NoError(t, service.Delete(ctx, second.ID))
	require.Contains(t, store.keys, second.ID)
	require.Len(t, store.keys, 2)
}

// failingListStore fails List from the failFrom-th call on; 0 never fails.
type failingListStore struct {
	*testStore
	lists    int
	failFrom int
}

func (s *failingListStore) List(ctx context.Context) ([]AuthKey, error) {
	s.lists++
	if s.failFrom > 0 && s.lists >= s.failFrom {
		return nil, errors.New("storage unavailable")
	}
	return s.testStore.List(ctx)
}

// A record leaves storage only once this instance's snapshot holds every
// stored key: otherwise removing it could leave the snapshot empty, and the
// gateway open, until the next successful reload.
func TestServiceGuardedHardDeleteKeepsTheRecordWhenTheSnapshotCannotReload(t *testing.T) {
	ctx := context.Background()
	store := &failingListStore{testStore: newTestStore()}
	service, err := NewService(store, WithDeletionPolicy(DeletionPolicyHard), WithKeepLastKey(true))
	require.NoError(t, err)
	cached, err := service.Create(ctx, CreateInput{Name: "cached"})
	require.NoError(t, err)
	// Another instance created a key this one has not loaded yet.
	other := cached.AuthKey
	other.ID, other.SecretHash = "other-instance-key", hashSecret("other")
	store.keys[other.ID] = other

	// Both guard reads succeed and see the other key; the reload then fails.
	store.failFrom = store.lists + 3
	require.Error(t, service.Delete(ctx, cached.ID))

	require.Contains(t, store.keys, cached.ID)
	assert.True(t, service.Enabled())
}
