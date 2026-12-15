package admin

import (
	"context"
	"errors"
	"net/http"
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
	ctx := context.Background()
	store, err := authkeys.NewSQLStore(ctx, sqlxtest.NewSQLite(t))
	require.NoError(t, err)
	svc, err := authkeys.NewService(store)
	require.NoError(t, err)
	require.NoError(t, svc.Refresh(ctx))

	policy := funcKeyPolicy(func(_ context.Context, _ ext.Authentication, req ext.KeyRequest, owned []ext.KeyInfo) (ext.KeyRequest, error) {
		if len(owned) >= 1 {
			return ext.KeyRequest{}, errors.New("max keys reached")
		}
		return req, nil
	})
	h := NewHandler(nil, nil, WithAuthKeys(svc), WithKeyPolicy(policy))

	auth := ext.Authentication{
		PrincipalID:     "oidc:concurrent-alice",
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
	for range workers {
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
