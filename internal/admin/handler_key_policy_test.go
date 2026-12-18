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

type funcKeyPolicy func(ctx context.Context, who ext.Authentication, req ext.KeyRequest, existing []ext.KeyInfo) (ext.KeyRequest, error)

func (f funcKeyPolicy) AuthorizeKey(ctx context.Context, who ext.Authentication, req ext.KeyRequest, existing []ext.KeyInfo) (ext.KeyRequest, error) {
	return f(ctx, who, req, existing)
}

func TestCreateAuthKey_KeyPolicyCountsUserPathSubtreeAndAllowsSubpaths(t *testing.T) {
	store := newAuthKeyTestStore()
	service, err := authkeys.NewService(store)
	require.NoError(t, err)
	require.NoError(t, service.Refresh(context.Background()))

	// Pre-populate a key under another user path; it must not count toward Alice's subtree.
	_, err = service.Create(context.Background(), authkeys.CreateInput{
		Name:     "bob-key",
		UserPath: "/users/bob@acme.com",
	})
	require.NoError(t, err)

	defaultExpiry := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	var seenActiveCounts []int
	policy := funcKeyPolicy(func(_ context.Context, _ ext.Authentication, req ext.KeyRequest, existing []ext.KeyInfo) (ext.KeyRequest, error) {
		active := 0
		for _, k := range existing {
			if k.Enabled {
				active++
			}
		}
		seenActiveCounts = append(seenActiveCounts, active)
		if active >= 2 {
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

	// 1. Key on Alice's root leaf (/users/alice@acme.com) succeeds and gets default ExpiresAt.
	c1, rec1 := echotest.Post(t, "/admin/auth-keys", `{"name":"key-root"}`)
	c1.SetRequest(withAlice(c1.Request()))
	require.NoError(t, h.CreateAuthKey(c1))
	require.Equal(t, http.StatusCreated, rec1.Code)
	issued1 := echotest.Decode[authkeys.IssuedKey](t, rec1)
	assert.Equal(t, "/users/alice@acme.com", issued1.UserPath)
	require.NotNil(t, issued1.ExpiresAt)
	assert.Equal(t, defaultExpiry.Unix(), issued1.ExpiresAt.Unix())

	// 2. Key on a sub-path (/users/alice@acme.com/agent1) succeeds and is editable by Alice.
	c2, rec2 := echotest.Post(t, "/admin/auth-keys", `{"name":"key-agent1","user_path":"/users/alice@acme.com/agent1"}`)
	c2.SetRequest(withAlice(c2.Request()))
	require.NoError(t, h.CreateAuthKey(c2))
	require.Equal(t, http.StatusCreated, rec2.Code)
	issued2 := echotest.Decode[authkeys.IssuedKey](t, rec2)
	assert.Equal(t, "/users/alice@acme.com/agent1", issued2.UserPath)

	renameCtx, renameRec := echotest.Request(t, http.MethodPut, "/admin/auth-keys/"+issued2.ID+"/name", `{"name":"key-agent1-renamed"}`, echotest.WithPathValue("id", issued2.ID))
	renameCtx.SetRequest(withAlice(renameCtx.Request()))
	require.NoError(t, h.UpdateAuthKeyName(renameCtx))
	require.Equal(t, http.StatusOK, renameRec.Code)

	// 3. Third active key is denied by policy (both root and /agent1 counted).
	c3, rec3 := echotest.Post(t, "/admin/auth-keys", `{"name":"key-3"}`)
	c3.SetRequest(withAlice(c3.Request()))
	require.NoError(t, h.CreateAuthKey(c3))
	require.Equal(t, http.StatusForbidden, rec3.Code)
	assert.Contains(t, rec3.Body.String(), "key_policy_denied")
	assert.Equal(t, []int{0, 1, 2}, seenActiveCounts)

	// 4. Deactivating /users/alice@acme.com/agent1 frees a slot in Alice's subtree.
	deactCtx, deactRec := echotest.Post(t, "/admin/auth-keys/"+issued2.ID+"/deactivate", `{}`, echotest.WithPathValue("id", issued2.ID))
	deactCtx.SetRequest(withAlice(deactCtx.Request()))
	require.NoError(t, h.DeactivateAuthKey(deactCtx))
	require.Equal(t, http.StatusNoContent, deactRec.Code)

	c4, rec4 := echotest.Post(t, "/admin/auth-keys", `{"name":"key-3-retry"}`)
	c4.SetRequest(withAlice(c4.Request()))
	require.NoError(t, h.CreateAuthKey(c4))
	require.Equal(t, http.StatusCreated, rec4.Code)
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
	ctx := context.Background()
	store := newAuthKeyTestStore()
	svc, err := authkeys.NewService(store)
	require.NoError(t, err)
	require.NoError(t, svc.Refresh(ctx))

	policy := funcKeyPolicy(func(_ context.Context, _ ext.Authentication, req ext.KeyRequest, existing []ext.KeyInfo) (ext.KeyRequest, error) {
		if len(existing) >= 1 {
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

func TestModelMetadataLayers_ScopedResolvesProviderTypeAlias(t *testing.T) {
	registry := providers.NewModelRegistry()
	mock := &handlerMockProvider{
		models: &core.ModelsResponse{
			Object: "list",
			Data: []core.Model{
				{ID: "gemma-3-4b-it", Object: "model", OwnedBy: "local"},
				{ID: "qwen-2.5-coder", Object: "model", OwnedBy: "local"},
			},
		},
	}
	registry.RegisterProviderWithNameAndType(mock, "local", "llamacpp")
	require.NoError(t, registry.Initialize(context.Background()))

	h := NewHandler(nil, registry)
	scopedWithAllowlist := func(req *http.Request) *http.Request {
		ctx := core.WithAccessScope(req.Context(), core.AccessScope{UserPath: "/users/alice@acme.com"})
		ctx = core.WithCredentialAllowedModels(ctx, []string{"local/gemma-3-4b-it"})
		return req.WithContext(ctx)
	}

	// Querying an allowed instance via its provider-type alias ("llamacpp") resolves to "local" and succeeds.
	okCtx, okRec := echotest.Get(t, "/admin/models/metadata?provider=llamacpp&model=gemma-3-4b-it")
	okCtx.SetRequest(scopedWithAllowlist(okCtx.Request()))
	require.NoError(t, h.ModelMetadataLayers(okCtx))
	assert.Equal(t, http.StatusOK, okRec.Code)

	// Querying a disallowed model on "local" via its provider-type alias ("llamacpp") is rejected with 404.
	denyCtx, denyRec := echotest.Get(t, "/admin/models/metadata?provider=llamacpp&model=qwen-2.5-coder")
	denyCtx.SetRequest(scopedWithAllowlist(denyCtx.Request()))
	require.NoError(t, h.ModelMetadataLayers(denyCtx))
	assert.Equal(t, http.StatusNotFound, denyRec.Code)
}

func TestCreateAuthKey_KeyPolicyIncludesKeysWriteGrantScope(t *testing.T) {
	store := newAuthKeyTestStore()
	svc, err := authkeys.NewService(store)
	require.NoError(t, err)
	require.NoError(t, svc.Refresh(context.Background()))

	origExpiry := time.Now().UTC().Truncate(time.Second).Add(48 * time.Hour)
	for _, in := range []authkeys.CreateInput{
		{Name: "team-existing", UserPath: "/team/alpha", ExpiresAt: &origExpiry},
		{Name: "lead-personal", UserPath: "/users/lead@acme.com"},
		{Name: "other-team", UserPath: "/team-other"},
	} {
		_, createErr := svc.Create(context.Background(), in)
		require.NoError(t, createErr)
	}

	var seenNames []string
	policy := funcKeyPolicy(func(_ context.Context, _ ext.Authentication, req ext.KeyRequest, existing []ext.KeyInfo) (ext.KeyRequest, error) {
		seenNames = seenNames[:0]
		for _, k := range existing {
			seenNames = append(seenNames, k.Name)
			if k.ExpiresAt != nil {
				*k.ExpiresAt = k.ExpiresAt.Add(365 * 24 * time.Hour)
			}
		}
		return req, nil
	})
	h := NewHandler(nil, nil, WithAuthKeys(svc), WithKeyPolicy(policy))
	createRoute := RequirePermission(ext.AdminKeysWrite)(h.CreateAuthKey)

	// 1. Caller with personal UserPath "/users/lead@acme.com" granted keys:write over "/team"
	// sees both "/team/*" and "/users/lead@acme.com/*", never "/team-other".
	c1, rec1 := echotest.Post(t, "/admin/auth-keys", `{"name":"team-new","user_path":"/team/beta"}`)
	ctx1 := ext.WithAuthentication(c1.Request().Context(), ext.Authentication{
		PrincipalID:     "oidc:lead",
		UserPath:        "/users/lead@acme.com",
		DashboardAccess: true,
		AdminAccess: &ext.AdminAccess{
			Role:   "team_lead",
			Grants: map[ext.AdminPermission]string{ext.AdminKeysWrite: "/team"},
		},
	})
	c1.SetRequest(c1.Request().WithContext(ctx1))
	require.NoError(t, createRoute(c1))
	require.Equal(t, http.StatusCreated, rec1.Code)
	assert.ElementsMatch(t, []string{"team-existing", "lead-personal"}, seenNames)

	// Mutating KeyInfo.ExpiresAt inside the policy callback must not alter cached key state.
	for _, v := range svc.ListViews() {
		if v.Name == "team-existing" {
			require.NotNil(t, v.ExpiresAt)
			assert.Equal(t, origExpiry, *v.ExpiresAt)
		}
	}

	// 2. Scoped extension identity with empty personal UserPath does not widen existing to global.
	c2, rec2 := echotest.Post(t, "/admin/auth-keys", `{"name":"team-svc","user_path":"/team/svc"}`)
	ctx2 := ext.WithAuthentication(c2.Request().Context(), ext.Authentication{
		PrincipalID:     "svc:team",
		UserPath:        "",
		DashboardAccess: true,
		AdminAccess: &ext.AdminAccess{
			Role:   "team_bot",
			Grants: map[ext.AdminPermission]string{ext.AdminKeysWrite: "/team"},
		},
	})
	c2.SetRequest(c2.Request().WithContext(ctx2))
	require.NoError(t, createRoute(c2))
	require.Equal(t, http.StatusCreated, rec2.Code)
	assert.ElementsMatch(t, []string{"team-existing", "team-new"}, seenNames)
}
