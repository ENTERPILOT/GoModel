package admin

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
	"github.com/enterpilot/gomodel/internal/users"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

type funcKeyPolicy func(ctx context.Context, who ext.Authentication, req ext.KeyRequest, owned []ext.KeyInfo) (ext.KeyRequest, error)

func (f funcKeyPolicy) AuthorizeKey(ctx context.Context, who ext.Authentication, req ext.KeyRequest, owned []ext.KeyInfo) (ext.KeyRequest, error) {
	return f(ctx, who, req, owned)
}

func TestCreateAuthKey_KeyPolicySetsOwnerAppliesDefaultAndCountsOwned(t *testing.T) {
	store := newAuthKeyTestStore()
	service, err := authkeys.NewService(store)
	require.NoError(t, err)
	require.NoError(t, service.Refresh(context.Background()))

	defaultExpiry := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	var seenOwnedCounts []int
	policy := funcKeyPolicy(func(_ context.Context, who ext.Authentication, req ext.KeyRequest, owned []ext.KeyInfo) (ext.KeyRequest, error) {
		seenOwnedCounts = append(seenOwnedCounts, len(owned))
		if len(owned) >= 1 {
			return ext.KeyRequest{}, errors.New("maximum active keys reached")
		}
		if req.ExpiresAt == nil {
			req.ExpiresAt = &defaultExpiry
		}
		return req, nil
	})

	h := NewHandler(nil, nil, WithAuthKeys(service), WithKeyPolicy(policy))

	auth := ext.Authentication{
		PrincipalID:     "oidc:alice",
		UserPath:        "/users/alice@acme.com",
		DashboardAccess: true,
	}
	withAlice := func(req *http.Request) *http.Request {
		ctx := ext.WithAuthentication(req.Context(), auth)
		ctx = core.WithAccessScope(ctx, core.AccessScope{UserPath: "/users/alice@acme.com"})
		return req.WithContext(ctx)
	}

	// First key succeeds, records OwnerPrincipalID, and receives policy's default ExpiresAt.
	c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"key-1"}`)
	c.SetRequest(withAlice(c.Request()))
	require.NoError(t, h.CreateAuthKey(c))
	require.Equal(t, http.StatusCreated, rec.Code)

	issued := echotest.Decode[authkeys.IssuedKey](t, rec)
	assert.Equal(t, "oidc:alice", issued.OwnerPrincipalID)
	assert.Equal(t, "/users/alice@acme.com", issued.UserPath)
	require.NotNil(t, issued.ExpiresAt)
	assert.Equal(t, defaultExpiry.Unix(), issued.ExpiresAt.Unix())

	// Second key is denied by policy with 403 key_policy_denied.
	c2, rec2 := echotest.Post(t, "/admin/auth-keys", `{"name":"key-2"}`)
	c2.SetRequest(withAlice(c2.Request()))
	require.NoError(t, h.CreateAuthKey(c2))
	require.Equal(t, http.StatusForbidden, rec2.Code)
	assert.Contains(t, rec2.Body.String(), "key_policy_denied")
	assert.Equal(t, []int{0, 1}, seenOwnedCounts)
}

func TestListModels_ScopedCallerSeesOnlyAllowedModelsWithSanitizedAccess(t *testing.T) {
	registry := providers.NewModelRegistry()
	mock := &handlerMockProvider{
		models: &core.ModelsResponse{
			Object: "list",
			Data: []core.Model{
				{ID: "gpt-4o", Object: "model", OwnedBy: "openai"},
				{ID: "o3-pro", Object: "model", OwnedBy: "openai"},
			},
		},
	}
	registry.RegisterProviderWithNameAndType(mock, "openai", "openai")
	require.NoError(t, registry.Initialize(context.Background()))

	ctx := context.Background()
	userStore, err := users.NewSQLStore(ctx, sqlxtest.NewSQLite(t))
	require.NoError(t, err)
	userService, err := users.NewService(userStore, userTestCatalog{"openai"})
	require.NoError(t, err)
	require.NoError(t, userService.Refresh(ctx))
	_, err = userService.Upsert(ctx, users.User{
		UserPath:      "/engineering",
		AllowedModels: []string{"openai/gpt-4o"},
	})
	require.NoError(t, err)

	vmService := newVMServiceForRegistry(t, registry, true, virtualmodels.VirtualModel{
		Source:    "openai/gpt-4o",
		UserPaths: []string{"/other-team", "/engineering"},
		Enabled:   true,
	})
	vmService.SetAccessPolicy(userService)

	h := NewHandler(nil, registry, WithUsers(userService), WithVirtualModels(vmService))

	c, rec := echotest.Get(t, "/admin/models")
	reqCtx := core.WithAccessScope(c.Request().Context(), core.AccessScope{UserPath: "/engineering/alice@acme.com"})
	c.SetRequest(c.Request().WithContext(reqCtx))

	require.NoError(t, h.ListModels(c))
	require.Equal(t, http.StatusOK, rec.Code)

	body := echotest.Decode[[]modelInventoryResponse](t, rec)
	require.Len(t, body, 1)
	assert.Equal(t, "gpt-4o", body[0].Model.ID)
	assert.Equal(t, "openai/gpt-4o", body[0].Access.Selector)
	assert.True(t, body[0].Access.DefaultEnabled)
	assert.True(t, body[0].Access.EffectiveEnabled)
	assert.Empty(t, body[0].Access.UserPaths)
	assert.Nil(t, body[0].Access.Override)
	assert.Nil(t, body[0].Access.ModelPolicy)

	// Scoped /admin/models/categories reflects only the allowed model count.
	catCtx, catRec := echotest.Get(t, "/admin/models/categories")
	catReqCtx := core.WithAccessScope(catCtx.Request().Context(), core.AccessScope{UserPath: "/engineering/alice@acme.com"})
	catCtx.SetRequest(catCtx.Request().WithContext(catReqCtx))
	require.NoError(t, h.ListCategories(catCtx))
	require.Equal(t, http.StatusOK, catRec.Code)
	cats := echotest.Decode[[]providers.CategoryCount](t, catRec)
	var allCount int
	for _, cc := range cats {
		if cc.Category == core.CategoryAll {
			allCount = cc.Count
		}
	}
	assert.Equal(t, 1, allCount)

	// Scoped /admin/models/metadata allows allowed models and hides disallowed ones with 404.
	metaOKCtx, metaOKRec := echotest.Get(t, "/admin/models/metadata?provider=openai&model=gpt-4o")
	metaOKCtx.SetRequest(metaOKCtx.Request().WithContext(
		core.WithAccessScope(metaOKCtx.Request().Context(), core.AccessScope{UserPath: "/engineering/alice@acme.com"}),
	))
	require.NoError(t, h.ModelMetadataLayers(metaOKCtx))
	assert.Equal(t, http.StatusOK, metaOKRec.Code)

	metaDenyCtx, metaDenyRec := echotest.Get(t, "/admin/models/metadata?provider=openai&model=o3-pro")
	metaDenyCtx.SetRequest(metaDenyCtx.Request().WithContext(
		core.WithAccessScope(metaDenyCtx.Request().Context(), core.AccessScope{UserPath: "/engineering/alice@acme.com"}),
	))
	require.NoError(t, h.ModelMetadataLayers(metaDenyCtx))
	assert.Equal(t, http.StatusNotFound, metaDenyRec.Code)
}

func TestListModels_ScopedCredentialAllowedModelsWithoutAuthorizers(t *testing.T) {
	registry := providers.NewModelRegistry()
	mock := &handlerMockProvider{
		models: &core.ModelsResponse{
			Object: "list",
			Data: []core.Model{
				{ID: "gpt-4o", Object: "model", OwnedBy: "openai"},
				{ID: "o3-pro", Object: "model", OwnedBy: "openai"},
			},
		},
	}
	registry.RegisterProviderWithNameAndType(mock, "openai", "openai")
	require.NoError(t, registry.Initialize(context.Background()))

	h := NewHandler(nil, registry)
	c, rec := echotest.Get(t, "/admin/models")
	reqCtx := core.WithAccessScope(c.Request().Context(), core.AccessScope{UserPath: "/users/alice@acme.com"})
	reqCtx = core.WithCredentialAllowedModels(reqCtx, []string{"openai/gpt-4o"})
	c.SetRequest(c.Request().WithContext(reqCtx))

	require.NoError(t, h.ListModels(c))
	require.Equal(t, http.StatusOK, rec.Code)

	body := echotest.Decode[[]modelInventoryResponse](t, rec)
	require.Len(t, body, 1)
	assert.Equal(t, "gpt-4o", body[0].Model.ID)
}

func TestListModels_ScopedVirtualAliasDoesNotAdmitDisabledConcreteModel(t *testing.T) {
	registry := providers.NewModelRegistry()
	mock := &handlerMockProvider{
		models: &core.ModelsResponse{
			Object: "list",
			Data: []core.Model{
				{ID: "gpt-4o", Object: "model", OwnedBy: "openai"},
				{ID: "gpt-4o-mini", Object: "model", OwnedBy: "openai"},
			},
		},
	}
	registry.RegisterProviderWithNameAndType(mock, "openai", "openai")
	require.NoError(t, registry.Initialize(context.Background()))

	ctx := context.Background()
	userStore, err := users.NewSQLStore(ctx, sqlxtest.NewSQLite(t))
	require.NoError(t, err)
	userService, err := users.NewService(userStore, userTestCatalog{"openai"})
	require.NoError(t, err)
	require.NoError(t, userService.Refresh(ctx))
	_, err = userService.Upsert(ctx, users.User{
		UserPath:      "/engineering",
		AllowedModels: []string{"gpt-4o", "openai/gpt-4o-mini"},
	})
	require.NoError(t, err)

	vmService := newVMServiceForRegistry(t, registry, true,
		virtualmodels.VirtualModel{
			Source:  "gpt-4o",
			Targets: []virtualmodels.Target{{Model: "openai/gpt-4o-mini"}},
			Enabled: true,
		},
		virtualmodels.VirtualModel{
			Source:  "openai/gpt-4o",
			Enabled: false,
		},
	)
	vmService.SetAccessPolicy(userService)

	h := NewHandler(nil, registry, WithUsers(userService), WithVirtualModels(vmService))
	c, rec := echotest.Get(t, "/admin/models")
	reqCtx := core.WithAccessScope(c.Request().Context(), core.AccessScope{UserPath: "/engineering/alice@acme.com"})
	c.SetRequest(c.Request().WithContext(reqCtx))

	require.NoError(t, h.ListModels(c))
	require.Equal(t, http.StatusOK, rec.Code)

	body := echotest.Decode[[]modelInventoryResponse](t, rec)
	require.Len(t, body, 1)
	assert.Equal(t, "gpt-4o-mini", body[0].Model.ID)
}

func TestCreateAuthKey_KeyPolicyConcurrentCapEnforced(t *testing.T) {
	policy := funcKeyPolicy(func(_ context.Context, _ ext.Authentication, req ext.KeyRequest, owned []ext.KeyInfo) (ext.KeyRequest, error) {
		if len(owned) >= 1 {
			return ext.KeyRequest{}, errors.New("max keys reached")
		}
		return req, nil
	})

	runConcurrentBurst := func(t *testing.T, handlers []*Handler, principalID string) {
		t.Helper()
		auth := ext.Authentication{
			PrincipalID:     principalID,
			UserPath:        "/users/concurrent-alice@acme.com",
			DashboardAccess: true,
		}
		const workers = 8
		var (
			wg      sync.WaitGroup
			created atomic.Int32
			denied  atomic.Int32
		)
		errs := make(chan error, workers)
		start := make(chan struct{})
		for i := range workers {
			h := handlers[i%len(handlers)]
			wg.Go(func() {
				<-start
				c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"race-key"}`)
				reqCtx := ext.WithAuthentication(c.Request().Context(), auth)
				reqCtx = core.WithAccessScope(reqCtx, core.AccessScope{UserPath: auth.UserPath})
				c.SetRequest(c.Request().WithContext(reqCtx))
				if err := h.CreateAuthKey(c); err != nil {
					errs <- err
					return
				}
				switch rec.Code {
				case http.StatusCreated:
					created.Add(1)
				case http.StatusForbidden:
					denied.Add(1)
				}
			})
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		assert.Equal(t, int32(1), created.Load())
		assert.Equal(t, int32(workers-1), denied.Load())
	}

	t.Run("single service", func(t *testing.T) {
		ctx := context.Background()
		store, err := authkeys.NewSQLStore(ctx, sqlxtest.NewSQLite(t))
		require.NoError(t, err)
		svc, err := authkeys.NewService(store)
		require.NoError(t, err)
		require.NoError(t, svc.Refresh(ctx))

		h := NewHandler(nil, nil, WithAuthKeys(svc), WithKeyPolicy(policy))
		runConcurrentBurst(t, []*Handler{h}, "oidc:single-service-alice")
	})

	t.Run("independent services sharing database", func(t *testing.T) {
		sqlxtest.Run(t, func(t *testing.T, db sqlx.DB) {
			ctx := context.Background()
			if db.Dialect() == sqlx.SQLite {
				// File-backed SQLite with busy_timeout exercises true multi-handle
				// lock contention across two independent store/service instances.
				dbPath := filepath.Join(t.TempDir(), "authkeys.db")
				openHandle := func() sqlx.DB {
					raw, err := sql.Open("sqlite", dbPath+"?_journal=WAL&_busy_timeout=5000")
					require.NoError(t, err)
					raw.SetMaxOpenConns(1)
					t.Cleanup(func() { _ = raw.Close() })
					_, err = raw.ExecContext(ctx, "PRAGMA busy_timeout = 5000")
					require.NoError(t, err)
					wrapped, err := sqlx.NewSQLite(raw)
					require.NoError(t, err)
					return wrapped
				}
				storeA, err := authkeys.NewSQLStore(ctx, openHandle())
				require.NoError(t, err)
				storeB, err := authkeys.NewSQLStore(ctx, openHandle())
				require.NoError(t, err)
				svcA, err := authkeys.NewService(storeA)
				require.NoError(t, err)
				svcB, err := authkeys.NewService(storeB)
				require.NoError(t, err)
				require.NoError(t, svcA.Refresh(ctx))
				require.NoError(t, svcB.Refresh(ctx))

				hA := NewHandler(nil, nil, WithAuthKeys(svcA), WithKeyPolicy(policy))
				hB := NewHandler(nil, nil, WithAuthKeys(svcB), WithKeyPolicy(policy))
				runConcurrentBurst(t, []*Handler{hA, hB}, "oidc:multi-service-alice")
				return
			}

			// PostgreSQL: pool already uses separate connections per transaction,
			// so two independent Store/Service instances rely strictly on the
			// per-owner advisory lock inside CreateForOwner.
			storeA, err := authkeys.NewSQLStore(ctx, db)
			require.NoError(t, err)
			storeB, err := authkeys.NewSQLStore(ctx, db)
			require.NoError(t, err)
			svcA, err := authkeys.NewService(storeA)
			require.NoError(t, err)
			svcB, err := authkeys.NewService(storeB)
			require.NoError(t, err)
			require.NoError(t, svcA.Refresh(ctx))
			require.NoError(t, svcB.Refresh(ctx))

			hA := NewHandler(nil, nil, WithAuthKeys(svcA), WithKeyPolicy(policy))
			hB := NewHandler(nil, nil, WithAuthKeys(svcB), WithKeyPolicy(policy))
			runConcurrentBurst(t, []*Handler{hA, hB}, "oidc:multi-service-pg-alice")
		})
	})
}

func TestCreateAuthKey_KeyPolicyDoesNotDeadlockSingleConnSQLite(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	dbPath := filepath.Join(t.TempDir(), "single-conn.db")
	raw, err := sql.Open("sqlite", dbPath+"?_journal=WAL&_busy_timeout=5000")
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	// Match production SQLite configuration (SetMaxOpenConns(1)).
	raw.SetMaxOpenConns(1)
	raw.SetMaxIdleConns(1)

	db, err := sqlx.NewSQLite(raw)
	require.NoError(t, err)
	require.NoError(t, db.Schema(ctx, `CREATE TABLE IF NOT EXISTS policy_markers (id TEXT PRIMARY KEY)`))

	store, err := authkeys.NewSQLStore(ctx, db)
	require.NoError(t, err)
	svc, err := authkeys.NewService(store)
	require.NoError(t, err)
	require.NoError(t, svc.Refresh(ctx))

	// Policy writes to the same single-connection SQLite DB (as a SharedStore-backed
	// extension would). If CreateForOwner held the SQLite transaction open across
	// the callback, this Exec would block until ctx expires.
	policy := funcKeyPolicy(func(pCtx context.Context, who ext.Authentication, req ext.KeyRequest, _ []ext.KeyInfo) (ext.KeyRequest, error) {
		_, execErr := db.Exec(pCtx, `INSERT INTO policy_markers (id) VALUES (?)`, who.PrincipalID)
		if execErr != nil {
			return ext.KeyRequest{}, execErr
		}
		return req, nil
	})

	h := NewHandler(nil, nil, WithAuthKeys(svc), WithKeyPolicy(policy))
	c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"sqlite-shared-key"}`)
	reqCtx := ext.WithAuthentication(ctx, ext.Authentication{
		PrincipalID:     "oidc:sqlite-alice",
		UserPath:        "/users/sqlite-alice@acme.com",
		DashboardAccess: true,
	})
	reqCtx = core.WithAccessScope(reqCtx, core.AccessScope{UserPath: "/users/sqlite-alice@acme.com"})
	c.SetRequest(c.Request().WithContext(reqCtx))

	require.NoError(t, h.CreateAuthKey(c))
	require.Equal(t, http.StatusCreated, rec.Code)
}

func TestCreateAuthKey_WholeSecondExpiryNormalization(t *testing.T) {
	store := newAuthKeyTestStore()
	svc, err := authkeys.NewService(store)
	require.NoError(t, err)
	require.NoError(t, svc.Refresh(context.Background()))

	t.Run("rejects sub-second policy expiry that truncates to current or past second", func(t *testing.T) {
		subSecond := time.Now().UTC().Truncate(time.Second).Add(999 * time.Millisecond)
		policy := funcKeyPolicy(func(_ context.Context, _ ext.Authentication, req ext.KeyRequest, _ []ext.KeyInfo) (ext.KeyRequest, error) {
			req.ExpiresAt = &subSecond
			return req, nil
		})
		h := NewHandler(nil, nil, WithAuthKeys(svc), WithKeyPolicy(policy))
		c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"sub-second-expired"}`)
		reqCtx := ext.WithAuthentication(c.Request().Context(), ext.Authentication{
			PrincipalID:     "oidc:exp-alice",
			UserPath:        "/users/exp-alice@acme.com",
			DashboardAccess: true,
		})
		reqCtx = core.WithAccessScope(reqCtx, core.AccessScope{UserPath: "/users/exp-alice@acme.com"})
		c.SetRequest(c.Request().WithContext(reqCtx))

		require.NoError(t, h.CreateAuthKey(c))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
	})

	t.Run("truncates valid future fractional expiry to whole seconds in response", func(t *testing.T) {
		future := time.Now().UTC().Truncate(time.Second).Add(10*time.Minute + 650*time.Millisecond)
		policy := funcKeyPolicy(func(_ context.Context, _ ext.Authentication, req ext.KeyRequest, _ []ext.KeyInfo) (ext.KeyRequest, error) {
			req.ExpiresAt = &future
			return req, nil
		})
		h := NewHandler(nil, nil, WithAuthKeys(svc), WithKeyPolicy(policy))
		c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"whole-second-valid"}`)
		reqCtx := ext.WithAuthentication(c.Request().Context(), ext.Authentication{
			PrincipalID:     "oidc:exp-alice",
			UserPath:        "/users/exp-alice@acme.com",
			DashboardAccess: true,
		})
		reqCtx = core.WithAccessScope(reqCtx, core.AccessScope{UserPath: "/users/exp-alice@acme.com"})
		c.SetRequest(c.Request().WithContext(reqCtx))

		require.NoError(t, h.CreateAuthKey(c))
		require.Equal(t, http.StatusCreated, rec.Code)
		issued := echotest.Decode[authkeys.IssuedKey](t, rec)
		require.NotNil(t, issued.ExpiresAt)
		assert.Equal(t, 0, issued.ExpiresAt.Nanosecond())
		assert.Equal(t, future.Truncate(time.Second), *issued.ExpiresAt)
	})
}

func TestWithKeyPolicy_TypedNilIgnored(t *testing.T) {
	store := newAuthKeyTestStore()
	svc, err := authkeys.NewService(store)
	require.NoError(t, err)
	require.NoError(t, svc.Refresh(context.Background()))

	var typedNil funcKeyPolicy
	h := NewHandler(nil, nil, WithAuthKeys(svc), WithKeyPolicy(typedNil))

	c, rec := echotest.Post(t, "/admin/auth-keys", `{"name":"typed-nil-safe"}`)
	reqCtx := ext.WithAuthentication(c.Request().Context(), ext.Authentication{
		PrincipalID:     "oidc:typed-nil-alice",
		UserPath:        "/users/typed-nil-alice@acme.com",
		DashboardAccess: true,
	})
	reqCtx = core.WithAccessScope(reqCtx, core.AccessScope{UserPath: "/users/typed-nil-alice@acme.com"})
	c.SetRequest(c.Request().WithContext(reqCtx))

	require.NoError(t, h.CreateAuthKey(c))
	assert.Equal(t, http.StatusCreated, rec.Code)
}
