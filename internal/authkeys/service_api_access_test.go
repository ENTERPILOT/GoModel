package authkeys

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/apiaccess"
)

const seatEndpoint = "POST /p/openrouter/v1/chat/completions"

func TestServiceCreateAPIAccess(t *testing.T) {
	tests := []struct {
		name            string
		input           CreateInput
		want            []string
		wantDashboard   bool
		wantPassthrough bool
		wantErr         string
	}{
		{name: "no list", input: CreateInput{}, want: []string{"standard"}},
		{name: "canonical list", input: CreateInput{APIAccess: []string{" Admin", "post /v1/embeddings", "gemini"}}, want: []string{"gemini", "admin", "POST /v1/embeddings"}, wantDashboard: true},
		{name: "seat key", input: CreateInput{APIAccess: []string{seatEndpoint}}, want: []string{seatEndpoint}},
		{name: "flags add their groups", input: CreateInput{APIAccess: []string{"openai"}, DashboardAccess: true, PassthroughAccess: true}, want: []string{"openai", "passthrough", "admin"}, wantDashboard: true, wantPassthrough: true},
		{name: "flags alone", input: CreateInput{PassthroughAccess: true}, want: []string{"standard", "passthrough"}, wantPassthrough: true},
		{name: "unknown group", input: CreateInput{APIAccess: []string{"embeddings"}}, wantErr: "invalid api_access"},
		{name: "admin pattern", input: CreateInput{APIAccess: []string{"/admin/auth-keys"}}, wantErr: "invalid api_access"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestStore()
			service, err := NewService(store)
			require.NoError(t, err)
			tt.input.Name = "k"

			issued, err := service.Create(context.Background(), tt.input)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.True(t, IsValidationError(err))
				assert.Empty(t, store.keys)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, issued.APIAccess)
			assert.Equal(t, tt.wantDashboard, issued.DashboardAccess)
			assert.Equal(t, tt.wantPassthrough, issued.PassthroughAccess)

			stored := store.keys[issued.ID]
			assert.Equal(t, tt.want, stored.APIAccess)
			assert.Equal(t, tt.wantDashboard, stored.DashboardAccess, "the flag is stored for versions that know only it")
			assert.Equal(t, tt.wantPassthrough, stored.PassthroughAccess)

			authenticated, err := service.Authenticate(context.Background(), issued.Value)
			require.NoError(t, err)
			assert.Equal(t, tt.want, authenticated.APIAccess)
		})
	}
}

// A record stored before the list existed holds only its two flags.
func TestServiceReadsARecordWithoutAListFromItsFlags(t *testing.T) {
	now := time.Now().UTC()
	record := func(id string, dashboard, passthrough bool) AuthKey {
		return AuthKey{ID: id, Name: id, SecretHash: hashSecret(id), DashboardAccess: dashboard, PassthroughAccess: passthrough, Enabled: true, CreatedAt: now, UpdatedAt: now}
	}
	store := newTestStore(record("plain", false, false), record("proxy", false, true), record("ops", true, true))
	service, err := NewService(store)
	require.NoError(t, err)
	require.NoError(t, service.Refresh(context.Background()))

	want := map[string][]string{
		"plain": {"standard"},
		"proxy": {"standard", "passthrough"},
		"ops":   {"standard", "passthrough", "admin"},
	}
	for _, view := range service.ListViews() {
		assert.Equal(t, want[view.ID], view.APIAccess, view.ID)
		assert.Equal(t, store.keys[view.ID].DashboardAccess, view.DashboardAccess, view.ID)
		assert.Equal(t, store.keys[view.ID].PassthroughAccess, view.PassthroughAccess, view.ID)

		authenticated, err := service.Authenticate(context.Background(), DefaultTokenPrefix+view.ID)
		require.NoError(t, err)
		assert.Equal(t, want[view.ID], authenticated.APIAccess, view.ID)
		assert.Nil(t, store.keys[view.ID].APIAccess, "reading rewrites nothing")
	}

	// Changing such a record gives it a list.
	view, err := service.UpdateDashboardAccess(context.Background(), "proxy", true, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"standard", "passthrough", "admin"}, view.APIAccess)
	assert.Equal(t, []string{"standard", "passthrough", "admin"}, store.keys["proxy"].APIAccess)
	assert.True(t, store.keys["proxy"].DashboardAccess)
}

// An older version writes a flag alone. What it revoked stays revoked, and
// what it granted to a key that already has a list is not taken on.
func TestServiceReadsAFlagAnOlderVersionChanged(t *testing.T) {
	now := time.Now().UTC()
	tests := []struct {
		name        string
		access      []string
		dashboard   bool
		passthrough bool
		want        []string
	}{
		{name: "dashboard access revoked", access: []string{"standard", "passthrough", "admin"}, passthrough: true, want: []string{"standard", "passthrough"}},
		{name: "passthrough access revoked", access: []string{"openai", "passthrough"}, want: []string{"openai"}},
		{name: "the only entry revoked", access: []string{"admin"}, want: []string{}},
		{name: "a flag granted", access: []string{"openai", seatEndpoint}, dashboard: true, passthrough: true, want: []string{"openai", seatEndpoint}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key := AuthKey{ID: "k", Name: "k", SecretHash: hashSecret("k"), APIAccess: tt.access, DashboardAccess: tt.dashboard, PassthroughAccess: tt.passthrough, Enabled: true, CreatedAt: now, UpdatedAt: now}
			service, err := NewService(newTestStore(key))
			require.NoError(t, err)
			require.NoError(t, service.Refresh(context.Background()))

			view, err := service.View("k")
			require.NoError(t, err)
			assert.Equal(t, tt.want, view.APIAccess)
			wantDashboard, wantPassthrough := apiaccess.Flags(tt.want)
			assert.Equal(t, wantDashboard, view.DashboardAccess)
			assert.Equal(t, wantPassthrough, view.PassthroughAccess)

			authenticated, err := service.Authenticate(context.Background(), DefaultTokenPrefix+"k")
			require.NoError(t, err)
			assert.Equal(t, tt.want, authenticated.APIAccess)
		})
	}
}

func TestServiceUpdateAPIAccess(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	service, err := NewService(store)
	require.NoError(t, err)
	issued, err := service.Create(ctx, CreateInput{Name: "seat", UserPath: "/team/alpha", DashboardAccess: true})
	require.NoError(t, err)

	var asked AuthKey
	view, err := service.UpdateAPIAccess(ctx, issued.ID, []string{"info", "post /p/openrouter/v1/chat/completions", "info"}, func(key AuthKey) error {
		asked = key
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"standard", "admin"}, asked.APIAccess, "asked about the key as it was")
	assert.Equal(t, "/team/alpha", asked.UserPath)
	assert.Equal(t, []string{"info", seatEndpoint}, view.APIAccess)
	assert.False(t, view.DashboardAccess)
	assert.False(t, view.PassthroughAccess, "part of the passthrough routes is not the passthrough flag")
	assert.Equal(t, []string{"info", seatEndpoint}, store.keys[issued.ID].APIAccess)
	assert.False(t, store.keys[issued.ID].DashboardAccess, "the flags are stored with the list")

	authenticated, err := service.Authenticate(ctx, issued.Value)
	require.NoError(t, err)
	assert.Equal(t, []string{"info", seatEndpoint}, authenticated.APIAccess)

	view, err = service.UpdateAPIAccess(ctx, issued.ID, []string{"passthrough", "admin"}, nil)
	require.NoError(t, err)
	assert.True(t, view.DashboardAccess)
	assert.True(t, view.PassthroughAccess)
	assert.True(t, store.keys[issued.ID].PassthroughAccess)

	view, err = service.UpdateAPIAccess(ctx, issued.ID, []string{}, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"standard"}, view.APIAccess, "an empty list resets the key")
	assert.False(t, store.keys[issued.ID].DashboardAccess)

	_, err = service.UpdateAPIAccess(ctx, issued.ID, []string{"embeddings"}, nil)
	require.ErrorContains(t, err, "invalid api_access")
	assert.True(t, IsValidationError(err))
	assert.Equal(t, []string{"standard"}, store.keys[issued.ID].APIAccess)

	refused := errors.New("refused")
	_, err = service.UpdateAPIAccess(ctx, issued.ID, []string{"admin"}, func(AuthKey) error { return refused })
	require.ErrorIs(t, err, refused)
	assert.Equal(t, []string{"standard"}, store.keys[issued.ID].APIAccess)

	_, err = service.UpdateAPIAccess(ctx, "missing", []string{"openai"}, nil)
	require.ErrorIs(t, err, ErrNotFound)
	_, err = service.UpdateAPIAccess(ctx, " ", []string{"openai"}, nil)
	assert.True(t, IsValidationError(err))
}

// The two flag updates add or remove one group of the list.
func TestServiceFlagUpdatesChangeTheList(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		access  []string
		update  func(*Service, string) (*View, error)
		want    []string
		wantErr string
	}{
		{name: "grant dashboard access", access: []string{"openai", "/v1/files/*"}, update: func(s *Service, id string) (*View, error) { return s.UpdateDashboardAccess(ctx, id, true, nil) }, want: []string{"openai", "admin", "/v1/files/*"}},
		{name: "revoke dashboard access", access: []string{"openai", "admin"}, update: func(s *Service, id string) (*View, error) { return s.UpdateDashboardAccess(ctx, id, false, nil) }, want: []string{"openai"}},
		{name: "grant passthrough access", access: []string{"info", seatEndpoint}, update: func(s *Service, id string) (*View, error) { return s.UpdatePassthroughAccess(ctx, id, true, nil) }, want: []string{"info", "passthrough", seatEndpoint}},
		{name: "revoke passthrough access takes the /p patterns", access: []string{"info", "passthrough", seatEndpoint, "/v1/files/*"}, update: func(s *Service, id string) (*View, error) { return s.UpdatePassthroughAccess(ctx, id, false, nil) }, want: []string{"info", "/v1/files/*"}},
		{name: "revoke passthrough access from a narrowed key", access: []string{"info", seatEndpoint}, update: func(s *Service, id string) (*View, error) { return s.UpdatePassthroughAccess(ctx, id, false, nil) }, want: []string{"info"}},
		{name: "revoke what is not held", access: []string{"gemini"}, update: func(s *Service, id string) (*View, error) { return s.UpdatePassthroughAccess(ctx, id, false, nil) }, want: []string{"gemini"}},
		{name: "revoke the only access", access: []string{seatEndpoint}, update: func(s *Service, id string) (*View, error) { return s.UpdatePassthroughAccess(ctx, id, false, nil) }, wantErr: "would leave the key without API access"},
		{name: "revoke the only group", access: []string{"admin"}, update: func(s *Service, id string) (*View, error) { return s.UpdateDashboardAccess(ctx, id, false, nil) }, wantErr: "would leave the key without API access"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newTestStore()
			service, err := NewService(store)
			require.NoError(t, err)
			issued, err := service.Create(ctx, CreateInput{Name: "k", APIAccess: tt.access})
			require.NoError(t, err)

			view, err := tt.update(service, issued.ID)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.True(t, IsValidationError(err))
				assert.Equal(t, tt.access, store.keys[issued.ID].APIAccess, "a key is never widened to the default by a revoke")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, view.APIAccess)
			assert.Equal(t, tt.want, store.keys[issued.ID].APIAccess)
		})
	}
}

// Another instance changed the key's access after this one loaded it: the
// write must not land on the strength of the stale copy.
func TestServiceAPIAccessWriteAsksAgainAboutAKeyAnotherInstanceChanged(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	service, err := NewService(store)
	require.NoError(t, err)
	issued, err := service.Create(ctx, CreateInput{Name: "k"})
	require.NoError(t, err)
	stored := store.keys[issued.ID]
	stored.setAPIAccess([]string{"standard", "admin"})
	store.keys[issued.ID] = stored

	refused := errors.New("refused")
	var asked [][]string
	plainOnly := func(key AuthKey) error {
		asked = append(asked, key.APIAccess)
		if key.DashboardAccess {
			return refused
		}
		return nil
	}
	_, err = service.UpdateAPIAccess(ctx, issued.ID, []string{"openai"}, plainOnly)
	require.ErrorIs(t, err, refused)
	assert.Equal(t, [][]string{{"standard"}, {"standard", "admin"}}, asked, "asked again with the stored access")
	assert.Equal(t, []string{"standard", "admin"}, store.keys[issued.ID].APIAccess, "the key keeps its access")

	// A flag update starts from the stored list, not from the stale one.
	stored.setAPIAccess([]string{"gemini"})
	store.keys[issued.ID] = stored
	view, err := service.UpdatePassthroughAccess(ctx, issued.ID, true, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"gemini", "passthrough"}, view.APIAccess)
}

func TestServiceImportKeepsTheStoredAPIAccess(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	service, err := NewService(store)
	require.NoError(t, err)
	first := importLiteLLMKey(t, service, ImportInput{Name: "k", APIAccess: []string{"openai", seatEndpoint}})
	assert.Equal(t, []string{"openai", seatEndpoint}, first.APIAccess)

	view, outcome, err := service.Import(ctx, ImportInput{
		Name: "again", UserPath: "/new", APIAccess: []string{"standard", "admin"}, PassthroughAccess: true,
		ImportedFrom: ImportedFromLiteLLM, SecretHash: hashSecret(liteLLMToken),
	})
	require.NoError(t, err)
	assert.Equal(t, ImportUpdated, outcome)
	assert.Equal(t, "/new", view.UserPath)
	assert.Equal(t, []string{"openai", seatEndpoint}, view.APIAccess, "a re-import never widens the access")
	assert.Equal(t, []string{"openai", seatEndpoint}, store.keys[first.ID].APIAccess)
	assert.False(t, store.keys[first.ID].DashboardAccess)
	assert.False(t, store.keys[first.ID].PassthroughAccess)
}

// accessHookStore calls afterAccess once an API access write is stored, and
// afterImported, when set, once a re-import is.
type accessHookStore struct {
	*testStore
	afterAccess   func()
	afterImported func()
}

func (s *accessHookStore) UpdateImported(ctx context.Context, key AuthKey) error {
	err := s.testStore.UpdateImported(ctx, key)
	if err == nil && s.afterImported != nil {
		s.afterImported()
	}
	return err
}

func (s *accessHookStore) UpdateAPIAccess(ctx context.Context, seen AuthKey, apiAccess []string, now time.Time) error {
	err := s.testStore.UpdateAPIAccess(ctx, seen, apiAccess, now)
	if err == nil {
		s.afterAccess()
	}
	return err
}

// An update that was stored first must not put its list into the cache over
// the list of an update stored after it.
func TestServiceAccessUpdatesReachTheCacheInStoredOrder(t *testing.T) {
	ctx := context.Background()
	store := &accessHookStore{testStore: newTestStore(), afterAccess: func() {}}
	service, err := NewService(store)
	require.NoError(t, err)
	issued, err := service.Create(ctx, CreateInput{Name: "k", APIAccess: []string{"standard", "passthrough"}})
	require.NoError(t, err)

	var writes atomic.Int32
	revoked := make(chan error, 1)
	store.afterAccess = func() {
		if writes.Add(1) != 1 {
			return
		}
		// The timer below cannot tell a late revocation from a waiting one,
		// so the lock that makes it wait is checked here as well.
		if !assert.False(t, service.accessMu.TryLock(), "the grant is stored and cached under the access lock") {
			service.accessMu.Unlock()
		}
		// The grant is stored and not yet cached. Give a revocation the time
		// to be stored and cached ahead of it, which it must not manage.
		go func() {
			_, err := service.UpdatePassthroughAccess(ctx, issued.ID, false, nil)
			revoked <- err
		}()
		select {
		case err := <-revoked:
			revoked <- err
		case <-time.After(50 * time.Millisecond):
		}
		// Without a reload from storage the cache keeps what the updates left.
		store.listErr = errors.New("database unavailable")
	}
	_, err = service.UpdateDashboardAccess(ctx, issued.ID, true, nil)
	require.NoError(t, err)
	require.NoError(t, <-revoked)

	want := []string{"standard", "admin"}
	view, err := service.View(issued.ID)
	require.NoError(t, err)
	assert.Equal(t, want, view.APIAccess, "the cache holds the list stored last")
	assert.Equal(t, want, store.keys[issued.ID].APIAccess)
}

// A caller that edits the list it read is refused when the key holds another
// one, but not on the word of a cache that is only behind storage.
func TestServiceUpdateAPIAccessChecksTheExpectedListAgainstStorage(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	service, err := NewService(store)
	require.NoError(t, err)
	issued, err := service.Create(ctx, CreateInput{Name: "k"})
	require.NoError(t, err)
	expecting := func(expected ...string) func(AuthKey) error {
		return func(key AuthKey) error {
			if !slices.Equal(key.APIAccess, expected) {
				return ErrAPIAccessChanged
			}
			return nil
		}
	}

	// Another instance stored a list this one has not loaded yet, and the
	// caller read it there.
	stored := store.keys[issued.ID]
	stored.setAPIAccess([]string{"gemini"})
	store.keys[issued.ID] = stored
	view, err := service.UpdateAPIAccess(ctx, issued.ID, []string{"openai"}, expecting("gemini"))
	require.NoError(t, err)
	assert.Equal(t, []string{"openai"}, view.APIAccess)

	_, err = service.UpdateAPIAccess(ctx, issued.ID, []string{"standard", "admin"}, expecting("gemini"))
	require.ErrorIs(t, err, ErrAPIAccessChanged)
	assert.Equal(t, []string{"openai"}, store.keys[issued.ID].APIAccess, "the key keeps its access")
}
