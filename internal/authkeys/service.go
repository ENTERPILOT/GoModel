package authkeys

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/enterpilot/gomodel/internal/apiaccess"
	"github.com/enterpilot/gomodel/internal/core"
)

const defaultRefreshInterval = time.Minute

type snapshot struct {
	order        []string
	byID         map[string]AuthKey
	bySecretHash map[string]AuthKey
	activeByHash map[string]AuthKey
}

// AuthenticationResult describes one successful managed auth key lookup.
type AuthenticationResult struct {
	ID            string
	UserPath      string
	Labels        []string
	AllowedModels []string
	// APIAccess lists the endpoints the key may call, as apiaccess entries.
	// A result without entries may call none.
	APIAccess []string
}

// Service keeps managed auth keys cached in memory for request authentication.
type Service struct {
	store Store
	// tokenPrefix starts every key Create issues. Authentication does not
	// depend on it, so changing it never invalidates an existing key.
	tokenPrefix string
	// deletionPolicy decides what Delete does; see DeletionPolicy.
	deletionPolicy DeletionPolicy
	// keepLastKey stops hard deletes from emptying storage; see WithKeepLastKey.
	keepLastKey bool

	mu       sync.RWMutex
	snapshot snapshot
	// refreshMu serializes Refresh, from the store read through the swap, and
	// the local applies, so a slower refresh never installs an older snapshot
	// over a newer one.
	refreshMu sync.Mutex
	// accessMu serializes the API access updates, each from its store commit
	// through its local apply, so the cache never ends on the access of an
	// earlier commit than the last one.
	accessMu sync.Mutex
	// createMu serializes policy-checked key creations on this instance so
	// concurrent requests for the same owner cannot both pass an active-key cap.
	createMu sync.Mutex

	// changed is called after every successful write; see SetChangeNotifier.
	changed func(context.Context)
}

// SetChangeNotifier installs fn, called after every successful key write so
// other gateway instances reload the keys, a revocation included. Call it
// before serving.
func (s *Service) SetChangeNotifier(fn func(context.Context)) {
	if s != nil {
		s.changed = fn
	}
}

// Option configures a Service.
type Option func(*Service)

// WithTokenPrefix sets the prefix of newly issued keys. Empty keeps
// DefaultTokenPrefix; NewService rejects a prefix NormalizeTokenPrefix does
// not accept.
func WithTokenPrefix(prefix string) Option {
	return func(s *Service) {
		s.tokenPrefix = prefix
	}
}

// WithDeletionPolicy sets what Delete does to a key. Empty keeps
// DeletionPolicySoft; NewService rejects a value ParseDeletionPolicy does not
// accept.
func WithDeletionPolicy(policy DeletionPolicy) Option {
	return func(s *Service) {
		s.deletionPolicy = policy
	}
}

// WithKeepLastKey makes a hard delete keep a key's record unless another key
// that is not deactivated stays stored; see Service.Delete. Set it when
// nothing but the stored keys makes the gateway require a credential: with
// none left, Enabled turns false and every endpoint opens.
func WithKeepLastKey(keep bool) Option {
	return func(s *Service) {
		s.keepLastKey = keep
	}
}

// NewService creates a managed auth key service backed by storage.
func NewService(store Store, opts ...Option) (*Service, error) {
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	s := &Service{
		store: store,
		snapshot: snapshot{
			order:        []string{},
			byID:         map[string]AuthKey{},
			bySecretHash: map[string]AuthKey{},
			activeByHash: map[string]AuthKey{},
		},
	}
	for _, opt := range opts {
		opt(s)
	}
	prefix, err := NormalizeTokenPrefix(s.tokenPrefix)
	if err != nil {
		return nil, fmt.Errorf("auth key prefix %w", err)
	}
	s.tokenPrefix = prefix
	policy, err := ParseDeletionPolicy(string(s.deletionPolicy))
	if err != nil {
		return nil, fmt.Errorf("auth key deletion policy %w", err)
	}
	s.deletionPolicy = policy
	return s, nil
}

// Refresh reloads keys from storage and atomically swaps the in-memory snapshot.
func (s *Service) Refresh(ctx context.Context) error {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	keys, err := s.store.List(ctx)
	if err != nil {
		return fmt.Errorf("list auth keys: %w", err)
	}

	now := time.Now().UTC()
	next := snapshot{
		order:        make([]string, 0, len(keys)),
		byID:         make(map[string]AuthKey, len(keys)),
		bySecretHash: make(map[string]AuthKey, len(keys)),
		activeByHash: make(map[string]AuthKey, len(keys)),
	}

	for _, key := range keys {
		key.ID = normalizeID(key.ID)
		if key.ID == "" {
			return fmt.Errorf("load auth key %q: missing id", key.Name)
		}
		next.order = append(next.order, key.ID)
		next.byID[key.ID] = key
		next.bySecretHash[key.SecretHash] = key
		if key.Active(now) {
			next.activeByHash[key.SecretHash] = key
		}
	}

	sort.Slice(next.order, func(i, j int) bool {
		left := next.byID[next.order[i]]
		right := next.byID[next.order[j]]
		if !left.CreatedAt.Equal(right.CreatedAt) {
			return left.CreatedAt.After(right.CreatedAt)
		}
		if left.Name != right.Name {
			return left.Name < right.Name
		}
		return left.ID < right.ID
	})

	s.mu.Lock()
	s.snapshot = next
	s.mu.Unlock()
	return nil
}

// Enabled reports whether managed auth keys should be enforced.
func (s *Service) Enabled() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.snapshot.byID) > 0
}

// Total returns the number of persisted managed auth keys in the current snapshot.
func (s *Service) Total() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.snapshot.byID)
}

// ActiveCount returns the number of currently active auth keys.
func (s *Service) ActiveCount() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.snapshot.activeByHash)
}

// ListViews returns all cached keys in admin-facing form.
func (s *Service) ListViews() []View {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	now := time.Now().UTC()
	result := make([]View, 0, len(s.snapshot.order))
	for _, id := range s.snapshot.order {
		key := s.snapshot.byID[id]
		result = append(result, View{
			AuthKey: key.effective(),
			Active:  key.Active(now),
		})
	}
	return result
}

// Create issues a new managed auth key, persists it, updates the in-memory
// snapshot immediately, and then best-effort reconciles from storage.
func (s *Service) Create(ctx context.Context, input CreateInput) (*IssuedKey, error) {
	if s == nil {
		return nil, fmt.Errorf("auth key service is required")
	}

	normalized, err := normalizeCreateInput(input)
	if err != nil {
		return nil, err
	}

	value, redactedValue, secretHash, err := generateTokenMaterial(s.tokenPrefix)
	if err != nil {
		return nil, fmt.Errorf("generate auth key: %w", err)
	}

	now := time.Now().UTC()
	key := AuthKey{
		ID:                uuid.NewString(),
		Name:              normalized.Name,
		Description:       normalized.Description,
		UserPath:          normalized.UserPath,
		Labels:            normalized.Labels,
		AllowedModels:     normalized.AllowedModels,
		APIAccess:         normalized.APIAccess,
		DashboardAccess:   normalized.DashboardAccess,
		PassthroughAccess: normalized.PassthroughAccess,
		RedactedValue:     redactedValue,
		SecretHash:        secretHash,
		OwnerPrincipalID:  normalized.OwnerPrincipalID,
		Enabled:           true,
		ExpiresAt:         normalized.ExpiresAt,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	if err := s.store.Create(ctx, key); err != nil {
		return nil, fmt.Errorf("create auth key: %w", err)
	}
	s.applyUpsert(key, now)
	s.refreshBestEffort(ctx, "create")

	return &IssuedKey{
		AuthKey: key,
		Active:  key.Active(now),
		Value:   value,
	}, nil
}

type ownerAtomicStore interface {
	CreateForOwner(ctx context.Context, ownerPrincipalID string, build func(owned []AuthKey) (AuthKey, error)) (AuthKey, error)
}

// CreateWithAuthorize reads the owner's current keys from storage, invokes
// authorize to approve and optionally modify the creation input, and persists
// the resulting key under serialized/transactional coordination.
func (s *Service) CreateWithAuthorize(ctx context.Context, ownerPrincipalID string, authorize func(owned []AuthKey) (CreateInput, error)) (*IssuedKey, error) {
	if s == nil {
		return nil, fmt.Errorf("auth key service is required")
	}
	if authorize == nil {
		return nil, fmt.Errorf("authorize callback is required")
	}
	ownerPrincipalID = strings.TrimSpace(ownerPrincipalID)

	value, redactedValue, secretHash, err := generateTokenMaterial(s.tokenPrefix)
	if err != nil {
		return nil, fmt.Errorf("generate auth key: %w", err)
	}

	s.createMu.Lock()
	defer s.createMu.Unlock()

	var now time.Time
	build := func(owned []AuthKey) (AuthKey, error) {
		input, err := authorize(owned)
		if err != nil {
			return AuthKey{}, err
		}
		input.OwnerPrincipalID = ownerPrincipalID
		normalized, err := normalizeCreateInput(input)
		if err != nil {
			return AuthKey{}, err
		}
		now = time.Now().UTC()
		return AuthKey{
			ID:                uuid.NewString(),
			Name:              normalized.Name,
			Description:       normalized.Description,
			UserPath:          normalized.UserPath,
			Labels:            normalized.Labels,
			AllowedModels:     normalized.AllowedModels,
			APIAccess:         normalized.APIAccess,
			DashboardAccess:   normalized.DashboardAccess,
			PassthroughAccess: normalized.PassthroughAccess,
			RedactedValue:     redactedValue,
			SecretHash:        secretHash,
			OwnerPrincipalID:  normalized.OwnerPrincipalID,
			Enabled:           true,
			ExpiresAt:         normalized.ExpiresAt,
			CreatedAt:         now,
			UpdatedAt:         now,
		}, nil
	}

	var key AuthKey
	if atomicStore, ok := s.store.(ownerAtomicStore); ok {
		key, err = atomicStore.CreateForOwner(ctx, ownerPrincipalID, build)
		if err != nil {
			return nil, err
		}
	} else {
		all, err := s.store.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("list auth keys: %w", err)
		}
		var owned []AuthKey
		if ownerPrincipalID != "" {
			for _, k := range all {
				if k.OwnerPrincipalID == ownerPrincipalID {
					owned = append(owned, k)
				}
			}
		}
		key, err = build(owned)
		if err != nil {
			return nil, err
		}
		if err := s.store.Create(ctx, key); err != nil {
			return nil, fmt.Errorf("create auth key: %w", err)
		}
	}

	s.applyUpsert(key, now)
	s.refreshBestEffort(ctx, "create")

	return &IssuedKey{
		AuthKey: key,
		Active:  key.Active(now),
		Value:   value,
	}, nil
}

// Import stores a key another gateway issued, by the hash of its token, so
// clients keep using that token. Importing the same token again updates the
// earlier import, so re-running a migration carries over later changes; a
// Disabled input only deactivates it. It returns ErrSecretHashExists only
// when the hash belongs to a key from another source.
func (s *Service) Import(ctx context.Context, input ImportInput) (*View, ImportOutcome, error) {
	if s == nil {
		return nil, ImportSkipped, fmt.Errorf("auth key service is required")
	}

	normalized, err := normalizeImportInput(input)
	if err != nil {
		return nil, ImportSkipped, err
	}
	existing, exists := s.keyBySecretHash(normalized.SecretHash)
	if !exists && normalized.Disabled {
		// Another instance may have imported it since this one last loaded
		// keys; check storage before deciding there is nothing to deactivate.
		if err := s.Refresh(ctx); err != nil {
			return nil, ImportSkipped, err
		}
		if existing, exists = s.keyBySecretHash(normalized.SecretHash); !exists {
			return nil, ImportSkipped, nil
		}
	}
	if !exists {
		view, err := s.createImported(ctx, normalized)
		if !errors.Is(err, ErrSecretHashExists) {
			return view, ImportCreated, err
		}
		// Another instance imported it first: reload and update that key.
		if err := s.Refresh(ctx); err != nil {
			return nil, ImportSkipped, err
		}
		if existing, exists = s.keyBySecretHash(normalized.SecretHash); !exists {
			return nil, ImportSkipped, ErrSecretHashExists
		}
	}
	if existing.ImportedFrom != normalized.ImportedFrom {
		return nil, ImportSkipped, ErrSecretHashExists
	}
	if normalized.Disabled {
		// Only deactivate: the key's other fields, its expiry included, stay
		// as they were, so it is never briefly less restricted.
		if existing.Enabled && existing.DeactivatedAt == nil {
			if err := s.Deactivate(ctx, existing.ID); err != nil {
				return nil, ImportSkipped, err
			}
		}
		view, err := s.viewByID(existing.ID)
		return view, ImportUpdated, err
	}
	// The update keeps the key's access, so the caller authorizes it for the
	// access this instance knows, and the store applies it only while that
	// is still the stored one. When another instance changed it since,
	// reload and ask again, once.
	for attempt := 0; ; attempt++ {
		if input.AuthorizeUpdate != nil {
			if err := input.AuthorizeUpdate(existing.effective()); err != nil {
				return nil, ImportSkipped, err
			}
		}
		view, err := s.updateImported(ctx, existing, normalized)
		if !errors.Is(err, ErrNotFound) || attempt > 0 {
			return view, ImportUpdated, err
		}
		if err := s.Refresh(ctx); err != nil {
			return nil, ImportSkipped, err
		}
		if existing, exists = s.keyBySecretHash(normalized.SecretHash); !exists {
			return nil, ImportSkipped, ErrNotFound
		}
	}
}

// IDBySecretHash returns the id of the key stored under hash, the SHA-256 of
// its token, which is the key an import of that token would update.
func (s *Service) IDBySecretHash(hash string) (string, bool) {
	key, ok := s.keyBySecretHash(strings.ToLower(strings.TrimSpace(hash)))
	return key.ID, ok
}

func (s *Service) keyBySecretHash(hash string) (AuthKey, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	key, ok := s.snapshot.bySecretHash[hash]
	return key, ok
}

func (s *Service) createImported(ctx context.Context, input ImportInput) (*View, error) {
	now := time.Now().UTC()
	key := AuthKey{
		ID:                uuid.NewString(),
		Name:              input.Name,
		Description:       input.Description,
		UserPath:          input.UserPath,
		Labels:            input.Labels,
		AllowedModels:     input.AllowedModels,
		APIAccess:         input.APIAccess,
		DashboardAccess:   input.DashboardAccess,
		PassthroughAccess: input.PassthroughAccess,
		RedactedValue:     input.RedactedValue,
		SecretHash:        input.SecretHash,
		ImportedFrom:      input.ImportedFrom,
		Enabled:           true,
		ExpiresAt:         input.ExpiresAt,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if err := s.store.Create(ctx, key); err != nil {
		if errors.Is(err, ErrSecretHashExists) {
			return nil, ErrSecretHashExists
		}
		return nil, fmt.Errorf("import auth key: %w", err)
	}
	s.applyUpsert(key, now)
	s.refreshBestEffort(ctx, "import")
	return &View{AuthKey: key, Active: key.Active(now)}, nil
}

// updateImported brings an earlier import up to date. The key's API access
// and a deactivation made in GoModel are kept: the import never widens access
// an administrator narrowed.
func (s *Service) updateImported(ctx context.Context, key AuthKey, input ImportInput) (*View, error) {
	now := time.Now().UTC()
	key.Name = input.Name
	key.Description = input.Description
	key.UserPath = input.UserPath
	key.Labels = input.Labels
	key.AllowedModels = input.AllowedModels
	key.RedactedValue = input.RedactedValue
	key.ExpiresAt = input.ExpiresAt
	key.UpdatedAt = now
	if err := s.store.UpdateImported(ctx, key); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("update imported auth key: %w", err)
	}
	// Only what the import sets goes into the cached key: its access or a
	// deactivation may have changed since key was read.
	s.applyKeyUpdate(key.ID, now, func(cached *AuthKey) {
		cached.Name = key.Name
		cached.Description = key.Description
		cached.UserPath = key.UserPath
		cached.Labels = key.Labels
		cached.AllowedModels = key.AllowedModels
		cached.RedactedValue = key.RedactedValue
		cached.ExpiresAt = key.ExpiresAt
	})
	s.refreshBestEffort(ctx, "import")
	return s.viewByID(key.ID)
}

// UpdateName renames a managed auth key, updates the in-memory snapshot
// immediately, best-effort reconciles from storage, and returns the updated
// admin-facing view. The name is normalized as on create and need not be
// unique.
func (s *Service) UpdateName(ctx context.Context, id, name string) (*View, error) {
	if s == nil {
		return nil, fmt.Errorf("auth key service is required")
	}
	id = normalizeID(id)
	if id == "" {
		return nil, newValidationError("auth key id is required", nil)
	}
	name, err := normalizeName(name)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	if err := s.store.UpdateName(ctx, id, name, now); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("update auth key name: %w", err)
	}
	s.applyKeyUpdate(id, now, func(key *AuthKey) {
		key.Name = name
	})
	s.refreshBestEffort(ctx, "update-name")
	return s.viewByID(id)
}

// UpdateLabels replaces a managed auth key's labels, updates the in-memory
// snapshot immediately, best-effort reconciles from storage, and returns the
// updated admin-facing view. Passing no labels clears them.
func (s *Service) UpdateLabels(ctx context.Context, id string, labels []string) (*View, error) {
	if s == nil {
		return nil, fmt.Errorf("auth key service is required")
	}
	id = normalizeID(id)
	if id == "" {
		return nil, newValidationError("auth key id is required", nil)
	}
	labels = core.MergeLabels(labels)

	now := time.Now().UTC()
	if err := s.store.UpdateLabels(ctx, id, labels, now); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("update auth key labels: %w", err)
	}
	s.applyKeyUpdate(id, now, func(key *AuthKey) {
		key.Labels = labels
	})
	s.refreshBestEffort(ctx, "update-labels")
	return s.viewByID(id)
}

// UpdateAllowedModels replaces a managed auth key's model allowlist, updates
// the in-memory snapshot immediately, best-effort reconciles from storage, and
// returns the updated admin-facing view. Passing no selectors lifts the
// key-level restriction.
func (s *Service) UpdateAllowedModels(ctx context.Context, id string, allowedModels []string) (*View, error) {
	if s == nil {
		return nil, fmt.Errorf("auth key service is required")
	}
	id = normalizeID(id)
	if id == "" {
		return nil, newValidationError("auth key id is required", nil)
	}
	allowedModels = NormalizeAllowedModels(allowedModels)

	now := time.Now().UTC()
	if err := s.store.UpdateAllowedModels(ctx, id, allowedModels, now); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("update auth key allowed models: %w", err)
	}
	s.applyKeyUpdate(id, now, func(key *AuthKey) {
		key.AllowedModels = allowedModels
	})
	s.refreshBestEffort(ctx, "update-allowed-models")
	return s.viewByID(id)
}

// UpdateAPIAccess replaces a managed auth key's API access, updates the
// in-memory snapshot immediately, best-effort reconciles from storage, and
// returns the updated admin-facing view. An empty list resets the key to
// apiaccess.Standard.
//
// authorize, when set, is asked about the key the list is written to: the
// write only lands while the key still has the user path and access authorize
// saw, so a key another instance changed is asked about again. So is a key
// authorize refused with ErrAPIAccessChanged, once, after a reload.
func (s *Service) UpdateAPIAccess(ctx context.Context, id string, access []string, authorize func(AuthKey) error) (*View, error) {
	if s == nil {
		return nil, fmt.Errorf("auth key service is required")
	}
	access, err := NormalizeAPIAccess(access)
	if err != nil {
		return nil, err
	}
	return s.updateAccess(ctx, id, "api access", authorize, func([]string) []string { return access })
}

// UpdateDashboardAccess grants or revokes a managed auth key's admin API and
// dashboard access: it adds or removes the admin group of its API access,
// the same way UpdateAPIAccess replaces the list.
func (s *Service) UpdateDashboardAccess(ctx context.Context, id string, allowed bool, authorize func(AuthKey) error) (*View, error) {
	if s == nil {
		return nil, fmt.Errorf("auth key service is required")
	}
	return s.updateAccess(ctx, id, "dashboard access", authorize, groupChange(apiaccess.Admin, allowed))
}

// UpdatePassthroughAccess grants or revokes a managed auth key's access to the
// provider passthrough routes: it adds the passthrough group to its API
// access, or removes the group and every pattern under /p.
func (s *Service) UpdatePassthroughAccess(ctx context.Context, id string, allowed bool, authorize func(AuthKey) error) (*View, error) {
	if s == nil {
		return nil, fmt.Errorf("auth key service is required")
	}
	return s.updateAccess(ctx, id, "passthrough access", authorize, groupChange(apiaccess.Passthrough, allowed))
}

func groupChange(group apiaccess.Group, allowed bool) func([]string) []string {
	return func(access []string) []string {
		if allowed {
			return apiaccess.Grant(access, group)
		}
		return apiaccess.Revoke(access, group)
	}
}

// updateAccess persists the list change returns for the key's current API
// access, mirrors it into the cached key, best-effort reconciles from
// storage, and returns the updated view. name labels errors and the
// reconcile operation.
//
// The write is tied to the user path and access of the cached key authorize
// accepted and change started from. When storage holds the key with another,
// the cache is behind: it is refreshed and the key is authorized and written
// once more.
func (s *Service) updateAccess(
	ctx context.Context,
	id, name string,
	authorize func(AuthKey) error,
	change func(access []string) []string,
) (*View, error) {
	id = normalizeID(id)
	if id == "" {
		return nil, newValidationError("auth key id is required", nil)
	}

	now := time.Now().UTC()
	for attempt := 0; ; attempt++ {
		stale, err := s.writeAccess(ctx, id, name, now, authorize, change)
		if err == nil {
			break
		}
		if !stale || attempt > 0 {
			return nil, err
		}
		if err := s.Refresh(ctx); err != nil {
			return nil, fmt.Errorf("update auth key %s: %w", name, err)
		}
	}
	s.refreshBestEffort(ctx, "update-"+strings.ReplaceAll(name, " ", "-"))
	return s.viewByID(id)
}

// writeAccess makes one attempt at updateAccess's write. stale reports that
// it failed in a way a cached key behind storage explains: the key or its
// access is not what storage or the caller (ErrAPIAccessChanged) holds.
func (s *Service) writeAccess(
	ctx context.Context,
	id, name string,
	now time.Time,
	authorize func(AuthKey) error,
	change func(access []string) []string,
) (stale bool, err error) {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()

	s.mu.RLock()
	stored, exists := s.snapshot.byID[id]
	s.mu.RUnlock()
	if !exists {
		return true, ErrNotFound
	}
	key := stored.effective()
	if authorize != nil {
		if err := authorize(key); err != nil {
			return errors.Is(err, ErrAPIAccessChanged), err
		}
	}
	access := change(key.APIAccess)
	if len(access) == 0 {
		// No list reads as the standard access, which would widen a
		// key that held nothing but what is being taken away.
		return false, newValidationError("revoking "+name+" would leave the key without API access; set api_access instead", nil)
	}
	if err := s.store.UpdateAPIAccess(ctx, stored, access, now); err != nil {
		if errors.Is(err, ErrNotFound) {
			return true, ErrNotFound
		}
		return false, fmt.Errorf("update auth key %s: %w", name, err)
	}
	s.applyKeyUpdate(id, now, func(key *AuthKey) {
		key.setAPIAccess(access)
	})
	return false, nil
}

// View returns the admin-facing view of one cached key, or ErrNotFound.
func (s *Service) View(id string) (*View, error) {
	if s == nil {
		return nil, ErrNotFound
	}
	return s.viewByID(normalizeID(id))
}

// viewByID returns the admin-facing view of one cached key.
func (s *Service) viewByID(id string) (*View, error) {
	s.mu.RLock()
	key, exists := s.snapshot.byID[id]
	s.mu.RUnlock()
	if !exists {
		return nil, ErrNotFound
	}
	return &View{
		AuthKey: key.effective(),
		Active:  key.Active(time.Now().UTC()),
	}, nil
}

// Deactivate marks a managed auth key inactive while preserving its record and
// best-effort reconciles the snapshot from storage afterward.
func (s *Service) Deactivate(ctx context.Context, id string) error {
	if s == nil {
		return fmt.Errorf("auth key service is required")
	}
	id = normalizeID(id)
	if id == "" {
		return newValidationError("auth key id is required", nil)
	}

	now := time.Now().UTC()
	if err := s.store.Deactivate(ctx, id, now); err != nil {
		return fmt.Errorf("deactivate auth key: %w", err)
	}
	s.applyDeactivate(id, now)
	s.refreshBestEffort(ctx, "deactivate")
	return nil
}

// DeletionPolicy returns what Delete does to a key.
func (s *Service) DeletionPolicy() DeletionPolicy {
	if s == nil {
		return DeletionPolicySoft
	}
	return s.deletionPolicy
}

// Delete applies the deletion policy to a key: DeletionPolicyHard removes its
// record, the other policies deactivate it. Under WithKeepLastKey a hard
// delete removes the record only while another key that is not deactivated
// stays stored. Otherwise the key is deactivated and kept, so a leaked key can
// always be revoked, and Delete returns ErrLastKey once it is already inactive.
func (s *Service) Delete(ctx context.Context, id string) error {
	if s == nil {
		return fmt.Errorf("auth key service is required")
	}
	if s.deletionPolicy != DeletionPolicyHard {
		return s.Deactivate(ctx, id)
	}
	id = normalizeID(id)
	if id == "" {
		return newValidationError("auth key id is required", nil)
	}
	if s.keepLastKey {
		if kept, err := s.keepAsLastKey(ctx, id); kept || err != nil {
			return err
		}
	}

	if err := s.store.Delete(ctx, id); err != nil {
		return fmt.Errorf("delete auth key: %w", err)
	}
	s.applyDelete(id)
	s.refreshBestEffort(ctx, "delete")
	return nil
}

// keepAsLastKey reports whether the record under id has to stay stored. It
// deactivates the key first and only then reads storage for another key that
// is not deactivated. Deactivation is permanent, so of two deletes racing for
// the last two keys, on this or another gateway instance, at least one sees
// the other's key already deactivated and keeps its own record. Counting the
// records before deleting would let both through.
//
// Both decisions use what storage returned to this call, never the shared
// snapshot, which a concurrent write may update from an older read.
func (s *Service) keepAsLastKey(ctx context.Context, id string) (bool, error) {
	// Another instance may have deactivated the key already, so ask storage
	// whether this call is what revokes it.
	before, readErr := s.store.List(ctx)

	now := time.Now().UTC()
	if err := s.store.Deactivate(ctx, id, now); err != nil {
		return false, fmt.Errorf("deactivate auth key: %w", err)
	}
	s.applyDeactivate(id, now)
	if readErr != nil {
		// The key is revoked; without a read its record cannot be judged.
		s.refreshBestEffort(ctx, "deactivate")
		return true, fmt.Errorf("list auth keys: %w", readErr)
	}

	after, readErr := s.store.List(ctx)
	// The snapshot has to hold every stored key before this record leaves it,
	// or this instance could briefly see none and stop requiring credentials.
	refreshErr := s.Refresh(ctx)
	if s.changed != nil {
		s.changed(ctx)
	}
	if readErr != nil {
		return true, fmt.Errorf("list auth keys: %w", readErr)
	}
	if refreshErr != nil {
		return true, refreshErr
	}
	if hasLiveRecord(after, func(key AuthKey) bool { return normalizeID(key.ID) != id }) {
		return false, nil
	}
	if hasLiveRecord(before, func(key AuthKey) bool { return normalizeID(key.ID) == id }) {
		return true, nil
	}
	return true, ErrLastKey
}

// hasLiveRecord reports whether keys holds a matching key that was never
// deactivated. An expired key counts: its record cannot be removed without
// being deactivated first.
func hasLiveRecord(keys []AuthKey, match func(AuthKey) bool) bool {
	for _, key := range keys {
		if match(key) && key.Enabled && key.DeactivatedAt == nil {
			return true
		}
	}
	return false
}

// Authenticate validates a presented bearer token against the in-memory snapshot
// and returns the matched auth key metadata on success.
func (s *Service) Authenticate(_ context.Context, token string) (AuthenticationResult, error) {
	if s == nil {
		return AuthenticationResult{}, ErrInvalidToken
	}

	token = strings.TrimSpace(token)
	now := time.Now().UTC()

	// A token only matches keys hashed the way the candidate was: a GoModel
	// secret only keys GoModel issued, a whole LiteLLM token only imported
	// keys. So neither kind can ever pass for the other, even when a custom
	// prefix starts with "sk-" like LiteLLM tokens do.
	legacy, fixed := issuedTokenSecrets(token)
	for _, secret := range [...]string{legacy, fixed} {
		if secret == "" {
			continue
		}
		if key, ok := s.keyBySecretHash(hashSecret(secret)); ok && key.ImportedFrom == "" {
			return authenticateKey(key, now)
		}
	}
	if looksLikeLiteLLMToken(token) {
		if key, ok := s.keyBySecretHash(hashSecret(token)); ok && key.ImportedFrom == ImportedFromLiteLLM {
			return authenticateKey(key, now)
		}
	}
	return AuthenticationResult{}, ErrInvalidToken
}

// StartBackgroundRefresh periodically reloads auth keys from storage until stopped.
func (s *Service) StartBackgroundRefresh(interval time.Duration) func() {
	if interval <= 0 {
		interval = defaultRefreshInterval
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	var once sync.Once

	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refreshCtx, refreshCancel := context.WithTimeout(ctx, 30*time.Second)
				if err := s.Refresh(refreshCtx); err != nil && ctx.Err() == nil {
					slog.Warn("auth key refresh failed", "error", err)
				}
				refreshCancel()
			}
		}
	}()

	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

func authenticateKey(key AuthKey, now time.Time) (AuthenticationResult, error) {
	if !key.Enabled || key.DeactivatedAt != nil {
		return AuthenticationResult{}, ErrInactive
	}
	if key.ExpiresAt != nil && !key.ExpiresAt.After(now) {
		return AuthenticationResult{}, ErrExpired
	}
	if strings.TrimSpace(key.ID) == "" {
		return AuthenticationResult{}, ErrInvalidToken
	}
	return AuthenticationResult{
		ID:            key.ID,
		UserPath:      strings.TrimSpace(key.UserPath),
		Labels:        key.Labels,
		AllowedModels: key.AllowedModels,
		APIAccess:     key.effective().APIAccess,
	}, nil
}

// refreshBestEffort runs after every successful write: it reconciles the
// snapshot from storage and announces the change to other instances.
func (s *Service) refreshBestEffort(ctx context.Context, operation string) {
	if err := s.Refresh(ctx); err != nil {
		slog.Warn("auth key snapshot reconciliation failed", "operation", operation, "error", err)
	}
	if s.changed != nil {
		s.changed(ctx)
	}
}

func (s *Service) applyUpsert(key AuthKey, now time.Time) {
	if s == nil {
		return
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneSnapshot(s.snapshot)
	if previous, exists := next.byID[key.ID]; exists && previous.SecretHash != "" && previous.SecretHash != key.SecretHash {
		delete(next.bySecretHash, previous.SecretHash)
		delete(next.activeByHash, previous.SecretHash)
	}
	if _, exists := next.byID[key.ID]; !exists {
		next.order = append(next.order, key.ID)
	}
	next.byID[key.ID] = key
	next.bySecretHash[key.SecretHash] = key
	if key.Active(now) {
		next.activeByHash[key.SecretHash] = key
	} else {
		delete(next.activeByHash, key.SecretHash)
	}
	sortSnapshotOrder(&next)
	s.snapshot = next
}

// applyKeyUpdate mutates one cached key in a cloned snapshot and swaps it in.
func (s *Service) applyKeyUpdate(id string, now time.Time, mutate func(*AuthKey)) {
	if s == nil {
		return
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneSnapshot(s.snapshot)
	key, exists := next.byID[id]
	if !exists {
		s.snapshot = next
		return
	}
	mutate(&key)
	key.UpdatedAt = now.UTC()
	next.byID[id] = key
	next.bySecretHash[key.SecretHash] = key
	if key.Active(now) {
		next.activeByHash[key.SecretHash] = key
	} else {
		delete(next.activeByHash, key.SecretHash)
	}
	s.snapshot = next
}

func (s *Service) applyDeactivate(id string, now time.Time) {
	if s == nil {
		return
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneSnapshot(s.snapshot)
	key, exists := next.byID[id]
	if !exists {
		s.snapshot = next
		return
	}
	key.Enabled = false
	key.UpdatedAt = now.UTC()
	if key.DeactivatedAt == nil {
		deactivatedAt := now.UTC()
		key.DeactivatedAt = &deactivatedAt
	}
	next.byID[id] = key
	next.bySecretHash[key.SecretHash] = key
	delete(next.activeByHash, key.SecretHash)
	s.snapshot = next
}

func (s *Service) applyDelete(id string) {
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	next := cloneSnapshot(s.snapshot)
	if key, exists := next.byID[id]; exists {
		delete(next.byID, id)
		delete(next.bySecretHash, key.SecretHash)
		delete(next.activeByHash, key.SecretHash)
		next.order = slices.DeleteFunc(next.order, func(other string) bool { return other == id })
	}
	s.snapshot = next
}

func cloneSnapshot(src snapshot) snapshot {
	next := snapshot{
		order:        append([]string(nil), src.order...),
		byID:         make(map[string]AuthKey, len(src.byID)),
		bySecretHash: make(map[string]AuthKey, len(src.bySecretHash)),
		activeByHash: make(map[string]AuthKey, len(src.activeByHash)),
	}
	maps.Copy(next.byID, src.byID)
	maps.Copy(next.bySecretHash, src.bySecretHash)
	maps.Copy(next.activeByHash, src.activeByHash)
	return next
}

func sortSnapshotOrder(next *snapshot) {
	sort.Slice(next.order, func(i, j int) bool {
		left := next.byID[next.order[i]]
		right := next.byID[next.order[j]]
		if !left.CreatedAt.Equal(right.CreatedAt) {
			return left.CreatedAt.After(right.CreatedAt)
		}
		if left.Name != right.Name {
			return left.Name < right.Name
		}
		return left.ID < right.ID
	})
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
