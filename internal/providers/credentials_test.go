package providers

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/encryption"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeCredentialStore is an in-memory CredentialStore for CredentialsService tests.
type fakeCredentialStore struct {
	mu        sync.Mutex
	rows      map[string]ManagedProviderCredential
	listErr   error
	getErr    error
	upsertErr error
	deleteErr error
}

func newFakeCredentialStore() *fakeCredentialStore {
	return &fakeCredentialStore{rows: make(map[string]ManagedProviderCredential)}
}

func requireUpsert(t *testing.T) func(*ManagedProviderCredential, error) {
	return func(_ *ManagedProviderCredential, err error) {
		require.NoError(t, err)
	}
}

func (s *fakeCredentialStore) List(context.Context) ([]ManagedProviderCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return nil, s.listErr
	}
	rows := make([]ManagedProviderCredential, 0, len(s.rows))
	for _, row := range s.rows {
		rows = append(rows, row)
	}
	return rows, nil
}

func (s *fakeCredentialStore) Get(_ context.Context, name string) (*ManagedProviderCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.getErr != nil {
		return nil, s.getErr
	}
	row, ok := s.rows[name]
	if !ok {
		return nil, ErrCredentialNotFound
	}
	return &row, nil
}

func (s *fakeCredentialStore) Upsert(_ context.Context, cred ManagedProviderCredential) (*ManagedProviderCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.upsertErr != nil {
		return nil, s.upsertErr
	}
	if cred.ModelFilterSet != nil && !*cred.ModelFilterSet {
		if existing, ok := s.rows[cred.Name]; ok {
			cred.ModelFilter = existing.ModelFilter.Normalize()
		}
	}
	cred.ModelFilterSet = nil
	s.rows[cred.Name] = cred
	stored := s.rows[cred.Name]
	return &stored, nil
}

// filterChangesDuringUpsert simulates another replica committing a stricter
// filter between this save's last read and its store write.
type filterChangesDuringUpsert struct {
	CredentialStore
	filter config.ModelFilter
}

func (s filterChangesDuringUpsert) Upsert(ctx context.Context, cred ManagedProviderCredential) (*ManagedProviderCredential, error) {
	if cred.ModelFilterSet != nil && !*cred.ModelFilterSet {
		existing, err := s.Get(ctx, cred.Name)
		if err != nil {
			return nil, err
		}
		existing.ModelFilter = s.filter
		if _, err := s.CredentialStore.Upsert(ctx, *existing); err != nil {
			return nil, err
		}
	}
	return s.CredentialStore.Upsert(ctx, cred)
}

func (s *fakeCredentialStore) Delete(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteErr != nil {
		return s.deleteErr
	}
	if _, ok := s.rows[name]; !ok {
		return ErrCredentialNotFound
	}
	delete(s.rows, name)
	return nil
}

func (s *fakeCredentialStore) Close() error { return nil }

func newCredentialsTestFactory(t *testing.T) *ProviderFactory {
	t.Helper()
	factory := NewProviderFactory()
	factory.Add(Registration{
		Type: "test",
		New: func(cfg ProviderConfig, _ ProviderOptions) core.Provider {
			return &registryMockProvider{
				name: cfg.Type,
				modelsResponse: &core.ModelsResponse{
					Object: "list",
					Data:   []core.Model{{ID: "test-model", Object: "model", OwnedBy: "test"}},
				},
			}
		},
	})
	return factory
}

func TestNewCredentialsService_RequiresDependencies(t *testing.T) {
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	tests := []struct {
		name     string
		factory  *ProviderFactory
		registry *ModelRegistry
		store    CredentialStore
		wantErr  string
	}{
		{name: "factory", registry: registry, store: store, wantErr: "provider factory is required"},
		{name: "registry", factory: factory, store: store, wantErr: "model registry is required"},
		{name: "store", factory: factory, registry: registry, wantErr: "credential store is required"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewCredentialsService(t.Context(), tt.factory, tt.registry, tt.store, nil, config.ResilienceConfig{}, nil)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCredentialsService_ReloadErrorPropagates(t *testing.T) {
	store := newFakeCredentialStore()
	store.listErr = errors.New("store unavailable")
	_, err := NewCredentialsService(t.Context(), newCredentialsTestFactory(t), NewModelRegistry(), store, nil, config.ResilienceConfig{}, nil)
	require.ErrorContains(t, err, "list provider credentials")
}

func TestCredentialsService_RegisteredTypesAndList(t *testing.T) {
	store := newFakeCredentialStore()
	store.rows["one"] = ManagedProviderCredential{Name: "one", Type: "test", APIKeys: []string{"sk-one"}, Enabled: true}
	svc, err := NewCredentialsService(t.Context(), newCredentialsTestFactory(t), NewModelRegistry(), store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	assert.Contains(t, svc.RegisteredTypes(), "test")
	rows, err := svc.List(t.Context())
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "one", rows[0].Name)
}

func TestCredentialsService_DeleteStoreErrors(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*fakeCredentialStore)
	}{
		{name: "get", setup: func(s *fakeCredentialStore) { s.getErr = errors.New("get unavailable") }},
		{name: "delete", setup: func(s *fakeCredentialStore) { s.deleteErr = errors.New("delete unavailable") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeCredentialStore()
			store.rows["one"] = ManagedProviderCredential{Name: "one", Type: "test", Enabled: true}
			svc, err := NewCredentialsService(t.Context(), newCredentialsTestFactory(t), NewModelRegistry(), store, nil, config.ResilienceConfig{}, nil)
			require.NoError(t, err)
			tt.setup(store)

			err = svc.Delete(t.Context(), "one")
			require.Error(t, err)
			assert.Contains(t, store.rows, "one")
		})
	}
}

func TestCredentialsService_UpsertStoreErrors(t *testing.T) {
	tests := []struct {
		name  string
		setup func(*fakeCredentialStore)
	}{
		{name: "read", setup: func(s *fakeCredentialStore) { s.getErr = errors.New("read unavailable") }},
		{name: "write", setup: func(s *fakeCredentialStore) { s.upsertErr = errors.New("write unavailable") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeCredentialStore()
			svc, err := NewCredentialsService(t.Context(), newCredentialsTestFactory(t), NewModelRegistry(), store, nil, config.ResilienceConfig{}, nil)
			require.NoError(t, err)
			tt.setup(store)

			err = svc.Upsert(t.Context(), ManagedProviderCredential{Name: "one", Type: "test", APIKeys: []string{"sk-one"}, Enabled: true})
			require.Error(t, err)
		})
	}
}

type changingCredentialStore struct {
	*fakeCredentialStore
	getCalls int
}

func (s *changingCredentialStore) Get(ctx context.Context, name string) (*ManagedProviderCredential, error) {
	s.getCalls++
	row, err := s.fakeCredentialStore.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	if s.getCalls == 2 {
		row.BaseURL = "https://changed.example.com/v1"
	}
	return row, nil
}

func TestCredentialsService_UpsertRejectsConcurrentChange(t *testing.T) {
	store := &changingCredentialStore{fakeCredentialStore: newFakeCredentialStore()}
	store.rows["one"] = ManagedProviderCredential{Name: "one", Type: "test", APIKeys: []string{"sk-old"}, Enabled: true}
	svc, err := NewCredentialsService(t.Context(), newCredentialsTestFactory(t), NewModelRegistry(), store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	err = svc.Upsert(t.Context(), ManagedProviderCredential{Name: "one", Type: "test", APIKeys: []string{"sk-new"}, Enabled: true})
	require.ErrorContains(t, err, "was changed while this save was in progress")
	assert.Equal(t, []string{"sk-old"}, store.rows["one"].APIKeys)
}

func TestCredentialsService_UpsertReportsFactoryCreateError(t *testing.T) {
	factory := newCredentialsTestFactory(t)
	factory.Add(Registration{
		Type: "custom",
		New:  func(ProviderConfig, ProviderOptions) core.Provider { return &registryMockProvider{} },
		Discovery: DiscoveryConfig{CredentialFields: []CredentialField{
			{Name: CredentialFieldModels},
		}},
	})
	invalid := config.ResilienceConfig{CircuitBreaker: config.CircuitBreakerConfig{Scope: "invalid"}}
	svc, err := NewCredentialsService(t.Context(), factory, NewModelRegistry(), newFakeCredentialStore(), nil, invalid, nil)
	require.NoError(t, err)

	err = svc.Upsert(t.Context(), ManagedProviderCredential{Name: "one", Type: "test", APIKeys: []string{"sk-one"}, Enabled: true})
	require.ErrorContains(t, err, "could not be applied")
	var fieldErr *CredentialFieldError
	require.ErrorAs(t, err, &fieldErr)
	assert.Equal(t, CredentialFieldAPIKeys, fieldErr.Field)

	err = svc.Upsert(t.Context(), ManagedProviderCredential{Name: "two", Type: "custom", Enabled: true})
	require.ErrorContains(t, err, "could not be applied")
	fieldErr = nil
	require.ErrorAs(t, err, &fieldErr)
	assert.Empty(t, fieldErr.Field)
}

func TestCredentialsService_BuildProviderPreservesManagedHookIdentity(t *testing.T) {
	var start llmclient.RequestInfo
	var end llmclient.ResponseInfo
	var firstChunk llmclient.ResponseInfo
	factory := NewProviderFactory()
	factory.SetHooks(llmclient.Hooks{
		OnRequestStart: func(ctx context.Context, info llmclient.RequestInfo) context.Context {
			start = info
			return ctx
		},
		OnRequestEnd: func(_ context.Context, info llmclient.ResponseInfo) {
			end = info
		},
		OnStreamFirstChunk: func(_ context.Context, info llmclient.ResponseInfo) {
			firstChunk = info
		},
	})
	var providerHooks llmclient.Hooks
	factory.Add(Registration{
		Type: "test",
		New: func(_ ProviderConfig, opts ProviderOptions) core.Provider {
			providerHooks = opts.Hooks
			return &registryMockProvider{}
		},
	})

	service, err := NewCredentialsService(t.Context(), factory, NewModelRegistry(), newFakeCredentialStore(), nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	row := ManagedProviderCredential{
		Name:    "managed-eu",
		Type:    "test",
		APIKeys: []string{"sk-test"},
		Enabled: true,
	}
	_, err = service.buildProvider(row, row)
	require.NoError(t, err)

	providerHooks.OnRequestStart(t.Context(), llmclient.RequestInfo{})
	providerHooks.OnRequestEnd(t.Context(), llmclient.ResponseInfo{})
	providerHooks.OnStreamFirstChunk(t.Context(), llmclient.ResponseInfo{})
	require.Equal(t, "managed-eu", start.Provider)
	require.Equal(t, "test", start.ProviderType)
	require.Equal(t, "managed-eu", end.Provider)
	require.Equal(t, "test", end.ProviderType)
	require.Equal(t, "managed-eu", firstChunk.Provider)
	require.Equal(t, "test", firstChunk.ProviderType)
}

func TestCredentialsService_UpsertRegistersAndRoutesImmediately(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	err = svc.Upsert(ctx, ManagedProviderCredential{
		Name:        "my-openai",
		Type:        "test",
		APIKeys:     []string{"sk-test"},
		ModelFilter: config.ModelFilter{Include: []string{"test-*"}},
		Enabled:     true,
	})
	require.NoError(t, err)
	assert.True(t, registry.Supports("my-openai/test-model"))

	stored, err := store.Get(ctx, "my-openai")
	require.NoError(t, err)
	assert.Equal(t, "test", stored.Type)
	assert.Equal(t, []string{"test-*"}, stored.ModelFilter.Include)
}

func TestCredentialsService_InstallsFilterPreservedByConcurrentWrite(t *testing.T) {
	ctx := t.Context()
	registry := NewModelRegistry()
	store := filterChangesDuringUpsert{
		CredentialStore: newFakeCredentialStore(),
		filter:          config.ModelFilter{Include: []string{"not-test-model"}},
	}
	requireUpsert(t)(store.CredentialStore.Upsert(ctx, ManagedProviderCredential{
		Name: "raced", Type: "test", APIKeys: []string{"sk-test"}, Enabled: true,
	}))

	svc, err := NewCredentialsService(ctx, newCredentialsTestFactory(t), registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)
	require.NoError(t, svc.Upsert(ctx, ManagedProviderCredential{
		Name: "raced", Type: "test", APIKeys: []string{"sk-test"}, ModelFilterSet: new(false), Enabled: true,
	}))

	stored, err := store.Get(ctx, "raced")
	require.NoError(t, err)
	assert.Equal(t, []string{"not-test-model"}, stored.ModelFilter.Include)
	assert.False(t, registry.Supports("raced/test-model"))
}

func TestCredentialsService_DeletedRowWithOmittedModelFilterClearsCopy(t *testing.T) {
	ctx := t.Context()
	registry := NewModelRegistry()
	store := newFakeCredentialStore()
	svc, err := NewCredentialsService(ctx, newCredentialsTestFactory(t), registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	// The handler resolved this row before another replica deleted it. The
	// omitted field must now save as empty instead of resurrecting the stale
	// filter in routing.
	saved := config.ModelFilter{Include: []string{"not-test-model"}}
	requireUpsert(t)(store.Upsert(ctx, ManagedProviderCredential{
		Name: "deleted", Type: "test", APIKeys: []string{"sk-test"}, ModelFilter: saved, Enabled: true,
	}))
	require.NoError(t, store.Delete(ctx, "deleted"))

	require.NoError(t, svc.Upsert(ctx, ManagedProviderCredential{
		Name: "deleted", Type: "test", APIKeys: []string{"sk-test"}, ModelFilter: saved, ModelFilterSet: new(false), Enabled: true,
	}))

	stored, err := store.Get(ctx, "deleted")
	require.NoError(t, err)
	assert.True(t, stored.ModelFilter.Empty())
	assert.True(t, registry.Supports("deleted/test-model"))
}

func TestCredentialsService_CreateWithOmittedModelFilter(t *testing.T) {
	ctx := t.Context()
	registry := NewModelRegistry()
	svc, err := NewCredentialsService(t.Context(), newCredentialsTestFactory(t), registry, newFakeCredentialStore(), nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)
	require.NoError(t, svc.Upsert(ctx, ManagedProviderCredential{
		Name: "plain", Type: "test", APIKeys: []string{"sk-test"}, ModelFilterSet: new(false), Enabled: true,
	}))

	stored, err := svc.Get(ctx, "plain")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.True(t, stored.ModelFilter.Empty())
	assert.True(t, registry.Supports("plain/test-model"))
}

func TestCredentialsService_OmittedModelFilterKeepsStoredFilter(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()
	requireUpsert(t)(store.Upsert(ctx, ManagedProviderCredential{
		Name:        "filtered",
		Type:        "test",
		APIKeys:     []string{"sk-test"},
		ModelFilter: config.ModelFilter{Include: []string{"not-test-model"}},
		Enabled:     true,
	}))

	svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)
	require.NoError(t, svc.Upsert(ctx, ManagedProviderCredential{
		Name: "filtered", Type: "test", APIKeys: []string{"sk-test"}, ModelFilterSet: new(false), Enabled: true,
	}))

	stored, err := store.Get(ctx, "filtered")
	require.NoError(t, err)
	assert.Equal(t, []string{"not-test-model"}, stored.ModelFilter.Include)
	assert.False(t, registry.Supports("filtered/test-model"))
}

func TestCredentialsService_UpsertAppliesModelFilter(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)
	require.NoError(t, svc.Upsert(ctx, ManagedProviderCredential{
		Name:        "filtered",
		Type:        "test",
		APIKeys:     []string{"sk-test"},
		ModelFilter: config.ModelFilter{Include: []string{"not-test-model"}},
		Enabled:     true,
	}))

	assert.False(t, registry.Supports("filtered/test-model"))
}

// TestCredentialsService_UpsertSucceedsWhenTheProviderRejectsTheKey covers the
// everyday case of a typo'd or expired API key: the row is still valid input
// (a non-empty key, a known type), so Upsert must report success and leave
// the provider registered-but-unhealthy, matching how providers.Init treats
// an unavailable declarative provider (it stays registered for later
// refreshes rather than failing startup). Upsert must not conflate "the
// registry's background /models call failed" with "the save failed".
func TestCredentialsService_UpsertSucceedsWhenTheProviderRejectsTheKey(t *testing.T) {
	ctx := t.Context()
	factory := NewProviderFactory()
	factory.Add(Registration{
		Type: "test",
		New: func(cfg ProviderConfig, _ ProviderOptions) core.Provider {
			return &registryMockProvider{name: cfg.Type, err: errors.New("401 unauthorized")}
		},
	})
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	err = svc.Upsert(ctx, ManagedProviderCredential{
		Name:    "bad-key",
		Type:    "test",
		APIKeys: []string{"sk-wrong"},
		Enabled: true,
	})
	require.NoError(t, err)
	assert.NotNil(t, registry.ProviderByName("bad-key"))
}

// TestCredentialsService_UpsertKeepsThePreviousProviderLiveWhenTheEditIsUnresolvable
// guards against unregistering a working, already-serving provider before
// the replacement is known to be valid. An edit that breaks resolution (e.g.
// stripping the only API key) must be rejected with the old provider still
// registered and routable, not leave the name unregistered.
func TestCredentialsService_UpsertKeepsThePreviousProviderLiveWhenTheEditIsUnresolvable(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)
	err = svc.Upsert(ctx, ManagedProviderCredential{Name: "flaky", Type: "test", APIKeys: []string{"sk-good"}, Enabled: true})
	require.NoError(t, err)
	require.True(t, registry.Supports("flaky/test-model"))

	// An edit that strips the only API key: the "test" registration doesn't
	// allow keyless credentials, so this must fail to resolve.
	err = svc.Upsert(ctx, ManagedProviderCredential{Name: "flaky", Type: "test", Enabled: true})
	require.Error(t, err)
	assert.NotNil(t, registry.ProviderByName("flaky"))
	assert.True(t, registry.Supports("flaky/test-model"))
}

// An adapter learns from ProviderConfig.Managed that a provider was saved
// through the admin API rather than declared by the operator, which decides
// whether it may use credentials taken from the gateway's host.
func TestCredentialsService_MarksSavedProvidersManaged(t *testing.T) {
	ctx := t.Context()
	var managed []bool
	factory := NewProviderFactory()
	factory.Add(Registration{
		Type: "test",
		New: func(cfg ProviderConfig, _ ProviderOptions) core.Provider {
			managed = append(managed, cfg.Managed)
			return &registryMockProvider{name: cfg.Type, modelsResponse: &core.ModelsResponse{Object: "list"}}
		},
	})
	svc, err := NewCredentialsService(ctx, factory, NewModelRegistry(), newFakeCredentialStore(), nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	require.NoError(t, svc.Upsert(ctx, ManagedProviderCredential{Name: "saved", Type: "test", APIKeys: []string{"sk-test"}, Enabled: true}))
	require.NotEmpty(t, managed)
	assert.NotContains(t, managed, false)

	managed = nil
	_, err = factory.Create(ProviderConfig{Name: "declared", Type: "test", APIKeys: []string{"sk-test"}})
	require.NoError(t, err)
	assert.Equal(t, []bool{false}, managed)
}

func TestCredentialsService_UpsertRejectsNameContainingSlash(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	err = svc.Upsert(ctx, ManagedProviderCredential{Name: "my/provider", Type: "test", APIKeys: []string{"sk-test"}, Enabled: true})
	require.Error(t, err)
	assert.Equal(t, 0, registry.ProviderCount())
}

func TestCredentialsService_UpsertRejectsUnresolvableCredential(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	// No API key and the "test" registration has no AllowAPIKeyless discovery
	// config, so this should fail to resolve.
	err = svc.Upsert(ctx, ManagedProviderCredential{
		Name:    "no-key",
		Type:    "test",
		Enabled: true,
	})
	require.Error(t, err)
	assert.Equal(t, 0, registry.ProviderCount())
}

func TestCredentialsService_DeleteUnregistersProvider(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)
	err = svc.Upsert(ctx, ManagedProviderCredential{Name: "gone", Type: "test", APIKeys: []string{"sk-test"}, Enabled: true})
	require.NoError(t, err)
	require.True(t, registry.Supports("gone/test-model"))
	err = svc.Delete(ctx, "gone")
	require.NoError(t, err)
	assert.False(t, registry.Supports("gone/test-model"))
	_, err = store.Get(ctx, "gone")
	assert.ErrorIs(t, err, ErrCredentialNotFound)
}

func TestCredentialsService_BillableFlagFollowsTheRow(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	cred := ManagedProviderCredential{Name: "byok", Type: "test", APIKeys: []string{"sk-test"}, Enabled: true, Billable: new(false)}
	require.NoError(t, svc.Upsert(ctx, cred))
	assert.False(t, registry.ProviderBillable("byok"))

	// An edit that leaves billable alone keeps the flag through the replacement.
	cred.APIKeys = []string{"sk-rotated"}
	require.NoError(t, svc.Upsert(ctx, cred))
	assert.False(t, registry.ProviderBillable("byok"))

	cred.Billable = new(true)
	require.NoError(t, svc.Upsert(ctx, cred))
	assert.True(t, registry.ProviderBillable("byok"))

	cred.Billable = new(false)
	require.NoError(t, svc.Upsert(ctx, cred))
	require.NoError(t, svc.Delete(ctx, "byok"))
	assert.True(t, registry.ProviderBillable("byok"), "a deleted provider leaves no flag behind")
}

func TestCredentialsService_DisablingUnregistersWithoutDeletingTheRow(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	cred := ManagedProviderCredential{Name: "pausable", Type: "test", APIKeys: []string{"sk-test"}, Enabled: true}
	err = svc.Upsert(ctx, cred)
	require.NoError(t, err)

	cred.Enabled = false
	err = svc.Upsert(ctx, cred)
	require.NoError(t, err)
	assert.False(t, registry.Supports("pausable/test-model"))

	stored, err := store.Get(ctx, "pausable")
	require.NoError(t, err)
	assert.False(t, stored.Enabled)
}

func TestCredentialsService_DeclaredNamesAreManagedAndReadOnly(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()

	svc, err := NewCredentialsService(ctx, factory, registry, store, []string{"openai"}, config.ResilienceConfig{}, nil)
	require.NoError(t, err)
	assert.True(t, svc.IsManaged("openai"))
	assert.False(t, svc.IsManaged("not-declared"))

	err = svc.Upsert(ctx, ManagedProviderCredential{Name: "openai", Type: "test", APIKeys: []string{"sk-test"}, Enabled: true})
	require.Error(t, err)

	err = svc.Delete(ctx, "openai")
	require.Error(t, err)
}

func TestCredentialsService_ReloadSkipsShadowedStoreRowsAndAppliesTheRest(t *testing.T) {
	ctx := t.Context()
	factory := newCredentialsTestFactory(t)
	registry := NewModelRegistry()
	store := newFakeCredentialStore()
	// A store row with the same name as a declared (config/env) provider must
	// be shadowed: it should never register, mirroring the mcpgateway store
	// precedence rule.
	_, _ = store.Upsert(ctx, ManagedProviderCredential{Name: "openai", Type: "test", APIKeys: []string{"sk-shadowed"}, Enabled: true})
	_, err := store.Upsert(ctx, ManagedProviderCredential{Name: "extra", Type: "test", APIKeys: []string{"sk-extra"}, Enabled: true})
	require.NoError(t, err)
	_, err = store.Upsert(ctx, ManagedProviderCredential{Name: "disabled", Type: "test", APIKeys: []string{"sk-disabled"}, Enabled: false})
	require.NoError(t, err)

	svc, err := NewCredentialsService(ctx, factory, registry, store, []string{"openai"}, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	_ = svc

	// Reload's model-catalog fetch is deliberately non-blocking (it mirrors
	// providers.Init's async startup so adding the credentials store never
	// turns gateway startup into a synchronous network sweep), so assert on
	// registration state, which register() sets synchronously before the
	// async fetch kicks off, rather than on Supports()/the fetched catalog.
	assert.Nil(t, registry.ProviderByName("openai"))
	assert.NotNil(t, registry.ProviderByName("extra"))
	assert.Nil(t, registry.ProviderByName("disabled"))
}

// TestCredentialsService_ConfiguredProvidersCarryGlobalResilience guards the
// admin status endpoint's view of dashboard-registered providers: the config
// the service exposes must carry the same merged resilience settings
// resolveProviders produces for config.yaml/env providers, and must track
// the credential's lifecycle (disable, delete).
func TestCredentialsService_ConfiguredProvidersCarryGlobalResilience(t *testing.T) {
	ctx := t.Context()
	global := config.ResilienceConfig{
		Retry: config.RetryConfig{
			MaxRetries:     3,
			InitialBackoff: time.Second,
			MaxBackoff:     30 * time.Second,
			BackoffFactor:  2,
			JitterFactor:   0.1,
		},
		CircuitBreaker: config.CircuitBreakerConfig{
			Enabled:          true,
			FailureThreshold: 5,
			SuccessThreshold: 2,
			Timeout:          30 * time.Second,
		},
	}
	want := SanitizeProviderConfigs(map[string]ProviderConfig{
		"my-openai": {Type: "test", Resilience: global},
	})[0]

	svc, err := NewCredentialsService(ctx, newCredentialsTestFactory(t), NewModelRegistry(), newFakeCredentialStore(), nil, global, nil)
	require.NoError(t, err)
	got := svc.ConfiguredProviders()
	require.Empty(t, got)

	cred := ManagedProviderCredential{Name: "my-openai", Type: "test", APIKeys: []string{"sk-test"}, Enabled: true}
	err = svc.Upsert(ctx, cred)
	require.NoError(t, err)

	got = svc.ConfiguredProviders()
	require.Len(t, got, 1)
	assert.Equal(t, want.Name, got[0].Name)
	assert.Equal(t, want.Type, got[0].Type)
	assert.Equal(t, want.Resilience, got[0].Resilience)

	tests := []struct {
		name string
		act  func() error
	}{
		{name: "disabled", act: func() error {
			cred.Enabled = false
			return svc.Upsert(ctx, cred)
		}},
		{name: "deleted", act: func() error {
			cred.Enabled = true
			if err := svc.Upsert(ctx, cred); err != nil {
				return err
			}
			return svc.Delete(ctx, cred.Name)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.act()
			require.NoError(t, err)
			got := svc.ConfiguredProviders()
			assert.Empty(t, got, "ConfiguredProviders() after %s = %#v, want empty", tt.name, got)
		})
	}
}

type unconfirmedCredentialStore struct{ *fakeCredentialStore }

func (s unconfirmedCredentialStore) Upsert(ctx context.Context, cred ManagedProviderCredential) (*ManagedProviderCredential, error) {
	written, err := s.fakeCredentialStore.Upsert(ctx, cred)
	if err != nil {
		return written, err
	}
	return written, encryption.ErrSealUnconfirmed
}

func TestCredentialsService_UpsertAppliesASaveWhoseDataKeyIsUnconfirmed(t *testing.T) {
	ctx := t.Context()
	registry := NewModelRegistry()
	svc, err := NewCredentialsService(ctx, newCredentialsTestFactory(t), registry, unconfirmedCredentialStore{newFakeCredentialStore()}, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	err = svc.Upsert(ctx, ManagedProviderCredential{Name: "my-openai", Type: "test", APIKeys: []string{"sk-test"}, Enabled: true})
	require.ErrorIs(t, err, encryption.ErrSealUnconfirmed, "the caller learns the save is not confirmed")
	assert.True(t, registry.Supports("my-openai/test-model"), "the saved credential is applied like any other save")
}

// The refresh inside a save or delete is bounded by
// credentialSaveRefreshTimeout: a provider whose /models never answers must
// not stretch the request out unbounded, while the other providers of the
// same sweep are still discovered and a stored change is kept.
func TestCredentialsService_SaveAndDeleteReturnWithinTheRefreshBudget(t *testing.T) {
	hanging := &registryMockProvider{listModelsDelay: time.Hour}
	healthy := &registryMockProvider{modelsResponse: modelsList("ok-model")}
	svc, err := NewCredentialsService(t.Context(),
		keyedProviderFactory(map[string]core.Provider{"sk-hang": hanging, "sk-ok": healthy}),
		NewModelRegistry(), newFakeCredentialStore(), nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	old := credentialSaveRefreshTimeout
	credentialSaveRefreshTimeout = 500 * time.Millisecond
	defer func() { credentialSaveRefreshTimeout = old }()

	start := time.Now()
	requireReturns(t, "the hanging save", func() error {
		return svc.Upsert(t.Context(), ManagedProviderCredential{Name: "hang", Type: "test", APIKeys: []string{"sk-hang"}, Enabled: true})
	})
	assert.Less(t, time.Since(start), 5*time.Second, "the save outlived the refresh budget")
	stored, err := svc.Get(t.Context(), "hang")
	require.NoError(t, err)
	assert.True(t, stored.Enabled)

	start = time.Now()
	requireReturns(t, "the save next to the hanging provider", func() error {
		return svc.Upsert(t.Context(), ManagedProviderCredential{Name: "ok", Type: "test", APIKeys: []string{"sk-ok"}, Enabled: true})
	})
	assert.Less(t, time.Since(start), 5*time.Second, "the save outlived the refresh budget")
	assert.Eventually(t, func() bool { return svc.registry.Supports("ok/ok-model") }, 5*time.Second, 5*time.Millisecond,
		"the healthy provider of the same sweep was not discovered")

	// Delete the healthy provider, so the hanging one is still registered
	// when the delete's own sweep runs.
	start = time.Now()
	requireReturns(t, "the delete next to the hanging provider", func() error { return svc.Delete(t.Context(), "ok") })
	assert.Less(t, time.Since(start), 5*time.Second, "the delete outlived the refresh budget")
	assert.Nil(t, svc.registry.ProviderByName("ok"))
	assert.NotNil(t, svc.registry.ProviderByName("hang"), "the hanging provider must still be registered for the delete's sweep")
}
