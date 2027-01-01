package server

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/budget"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/filestore"
	"github.com/enterpilot/gomodel/internal/ratelimit"
	"github.com/enterpilot/gomodel/internal/users"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

type staticUserPolicyStore struct {
	rows []users.User
}

func (s *staticUserPolicyStore) List(context.Context) ([]users.User, error) {
	return append([]users.User(nil), s.rows...), nil
}
func (s *staticUserPolicyStore) Upsert(context.Context, users.User) error { return nil }
func (s *staticUserPolicyStore) Delete(context.Context, string) error     { return nil }
func (s *staticUserPolicyStore) Close() error                             { return nil }

func newFilesTestModelAuthorizer(
	t *testing.T,
	vms []virtualmodels.VirtualModel,
	userRows []users.User,
) *virtualmodels.Service {
	t.Helper()
	catalog := &aliasesTestCatalog{
		supported: map[string]bool{
			"openai/gpt-4o-mini":          true,
			"anthropic/claude-sonnet-4-6": true,
			"groq/llama-3.3-70b":          true,
		},
		providerTypes: map[string]string{
			"openai/gpt-4o-mini":          "openai",
			"anthropic/claude-sonnet-4-6": "anthropic",
			"groq/llama-3.3-70b":          "groq",
		},
		models: map[string]core.Model{
			"openai/gpt-4o-mini":          {ID: "openai/gpt-4o-mini", Object: "model"},
			"anthropic/claude-sonnet-4-6": {ID: "anthropic/claude-sonnet-4-6", Object: "model"},
			"groq/llama-3.3-70b":          {ID: "groq/llama-3.3-70b", Object: "model"},
		},
	}

	userPolicy, err := users.NewService(&staticUserPolicyStore{rows: userRows}, catalog)
	require.NoError(t, err)
	require.NoError(t, userPolicy.Refresh(context.Background()))

	vmSvc, err := virtualmodels.NewService(newAliasesTestStore(vms...), catalog, true)
	require.NoError(t, err)
	vmSvc.SetAccessPolicy(userPolicy)
	require.NoError(t, vmSvc.Refresh(context.Background()))
	return vmSvc
}

func newFilesTestMockProvider() *mockProvider {
	return &mockProvider{
		supportedModels: []string{"gpt-4o-mini", "claude-sonnet-4-6"},
		providerTypes: map[string]string{
			"openai/gpt-4o-mini":          "openai",
			"gpt-4o-mini":                 "openai",
			"anthropic/claude-sonnet-4-6": "anthropic",
			"claude-sonnet-4-6":           "anthropic",
		},
		modelsResponse: &core.ModelsResponse{
			Object: "list",
			Data: []core.Model{
				{ID: "openai/gpt-4o-mini", Object: "model"},
				{ID: "anthropic/claude-sonnet-4-6", Object: "model"},
			},
		},
		fileCreateResponse: &core.FileObject{
			ID:        "file_uploaded_openai",
			Object:    "file",
			Bytes:     20,
			CreatedAt: 200,
			Filename:  "requests.jsonl",
			Purpose:   "batch",
			Provider:  "openai",
		},
		fileGetByProvider: map[string]*core.FileObject{
			"openai": {
				ID:        "file_untracked_openai",
				Object:    "file",
				Bytes:     12,
				CreatedAt: 150,
				Filename:  "untracked.jsonl",
				Purpose:   "batch",
				Provider:  "openai",
			},
			"anthropic": {
				ID:        "file_untracked_anthropic",
				Object:    "file",
				Bytes:     12,
				CreatedAt: 140,
				Filename:  "untracked.pdf",
				Purpose:   "user_data",
				Provider:  "anthropic",
			},
		},
		fileListByProvider: map[string]*core.FileListResponse{
			"openai": {
				Object: "list",
				Data: []core.FileObject{
					{ID: "file_untracked_openai", Object: "file", CreatedAt: 150, Provider: "openai"},
				},
			},
			"anthropic": {
				Object: "list",
				Data: []core.FileObject{
					{ID: "file_untracked_anthropic", Object: "file", CreatedAt: 140, Provider: "anthropic"},
				},
			},
		},
	}
}

func multipartFileRequest(t *testing.T, target, token, purpose, filename, content string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if purpose != "" {
		require.NoError(t, writer.WriteField("purpose", purpose))
	}
	part, err := writer.CreateFormFile("file", filename)
	require.NoError(t, err)
	_, err = part.Write([]byte(content))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	req := httptest.NewRequest(http.MethodPost, target, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func doBearerRequest(t *testing.T, srv *Server, method, target, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestNativeFiles_AllowedModelsRejectsUnauthorizedProvider(t *testing.T) {
	vmSvc := newFilesTestModelAuthorizer(t, nil, []users.User{
		{UserPath: "/team/anthropic-only", AllowedModels: []string{"anthropic/claude-sonnet-4-6"}},
	})
	auth := mockAuthenticator{
		enabled: true,
		tokenToID: map[string]string{
			"sk_key_anthropic":  "id-1",
			"sk_path_anthropic": "id-2",
			"sk_key_groq_only":  "id-3",
		},
		tokenPath: map[string]string{
			"sk_path_anthropic": "/team/anthropic-only",
		},
		tokenAllowed: map[string][]string{
			"sk_key_anthropic": {"anthropic/claude-sonnet-4-6"},
			"sk_key_groq_only": {"groq/llama-3.3-70b"},
		},
	}

	for _, token := range []string{"sk_key_anthropic", "sk_path_anthropic"} {
		t.Run(token, func(t *testing.T) {
			provider := newFilesTestMockProvider()
			fileStore := filestore.NewMemoryStore()
			require.NoError(t, fileStore.Upsert(context.Background(), &filestore.StoredFile{
				ID:           "file_tracked_openai",
				ProviderType: "openai",
				Purpose:      "batch",
				Filename:     "tracked.jsonl",
				UserPath:     "/team/anthropic-only",
			}))

			srv := New(provider, &Config{
				MasterKey:          "master",
				Authenticator:      auth,
				ModelAuthorizer:    vmSvc,
				ExposedModelLister: vmSvc,
				FileStore:          fileStore,
			})

			uploadRec := httptest.NewRecorder()
			srv.ServeHTTP(uploadRec, multipartFileRequest(t, "/v1/files?provider=openai", token, "batch", "a.jsonl", "{}\n"))
			require.Equal(t, http.StatusBadRequest, uploadRec.Code, uploadRec.Body.String())
			assert.Contains(t, uploadRec.Body.String(), "model_access_denied")
			assert.Empty(t, provider.capturedFileCreateReqs)

			endpoints := []struct {
				method string
				target string
			}{
				{method: http.MethodGet, target: "/v1/files?provider=openai"},
				{method: http.MethodGet, target: "/v1/files/file_tracked_openai?provider=openai"},
				{method: http.MethodGet, target: "/v1/files/file_tracked_openai/content?provider=openai"},
				{method: http.MethodDelete, target: "/v1/files/file_tracked_openai?provider=openai"},
				{method: http.MethodGet, target: "/v1/files/file_tracked_openai"},
				{method: http.MethodGet, target: "/v1/files/file_tracked_openai/content"},
				{method: http.MethodDelete, target: "/v1/files/file_tracked_openai"},
			}
			for _, ep := range endpoints {
				rec := doBearerRequest(t, srv, ep.method, ep.target, token)
				require.Equal(t, http.StatusBadRequest, rec.Code, "%s %s: %s", ep.method, ep.target, rec.Body.String())
				assert.Contains(t, rec.Body.String(), "model_access_denied")
			}

			assert.Empty(t, provider.fileListCalls)
			assert.Empty(t, provider.capturedFileDeleteIDs)
		})
	}

	t.Run("key with no file-capable providers allowed", func(t *testing.T) {
		provider := newFilesTestMockProvider()
		srv := New(provider, &Config{
			MasterKey:          "master",
			Authenticator:      auth,
			ModelAuthorizer:    vmSvc,
			ExposedModelLister: vmSvc,
		})

		uploadRec := httptest.NewRecorder()
		srv.ServeHTTP(uploadRec, multipartFileRequest(t, "/v1/files", "sk_key_groq_only", "batch", "a.jsonl", "{}\n"))
		require.Equal(t, http.StatusBadRequest, uploadRec.Code, uploadRec.Body.String())
		assert.Contains(t, uploadRec.Body.String(), "model_access_denied")

		for _, ep := range []struct {
			method string
			target string
		}{
			{method: http.MethodGet, target: "/v1/files"},
			{method: http.MethodGet, target: "/v1/files/file_untracked_openai"},
			{method: http.MethodDelete, target: "/v1/files/file_untracked_openai"},
		} {
			rec := doBearerRequest(t, srv, ep.method, ep.target, "sk_key_groq_only")
			require.Equal(t, http.StatusBadRequest, rec.Code, "%s %s: %s", ep.method, ep.target, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "model_access_denied")
		}
	})
}

func TestNativeFiles_ModelScopedKeyTrackedLifecycleAndUntrackedIsolation(t *testing.T) {
	vmSvc := newFilesTestModelAuthorizer(t, nil, nil)
	auth := mockAuthenticator{
		enabled: true,
		tokenToID: map[string]string{
			"sk_openai_model":    "id-model",
			"sk_openai_provider": "id-provider",
		},
		tokenAllowed: map[string][]string{
			"sk_openai_model":    {"openai/gpt-4o-mini"},
			"sk_openai_provider": {"openai/"},
		},
	}

	provider := newFilesTestMockProvider()
	fileStore := filestore.NewMemoryStore()
	require.NoError(t, fileStore.Upsert(context.Background(), &filestore.StoredFile{
		ID:           "file_tracked_anthropic",
		ProviderType: "anthropic",
		Purpose:      "user_data",
		Filename:     "doc.pdf",
		CreatedAt:    180,
	}))

	srv := New(provider, &Config{
		MasterKey:          "master",
		Authenticator:      auth,
		ModelAuthorizer:    vmSvc,
		ExposedModelLister: vmSvc,
		FileStore:          fileStore,
	})

	// 1. Model-scoped key ("openai/gpt-4o-mini") can upload to openai (explicit or inferred single authorized provider).
	uploadRec := httptest.NewRecorder()
	srv.ServeHTTP(uploadRec, multipartFileRequest(t, "/v1/files?provider=openai", "sk_openai_model", "batch", "requests.jsonl", `{"custom_id":"1"}`+"\n"))
	require.Equal(t, http.StatusOK, uploadRec.Code, uploadRec.Body.String())
	require.Len(t, provider.capturedFileCreateReqs, 1)

	var uploaded core.FileObject
	require.NoError(t, json.Unmarshal(uploadRec.Body.Bytes(), &uploaded))
	require.Equal(t, "file_uploaded_openai", uploaded.ID)

	// Inferred provider without ?provider= also succeeds when only one file provider is authorized for the key.
	inferredRec := httptest.NewRecorder()
	srv.ServeHTTP(inferredRec, multipartFileRequest(t, "/v1/files", "sk_openai_model", "batch", "requests2.jsonl", `{"custom_id":"2"}`+"\n"))
	require.Equal(t, http.StatusOK, inferredRec.Code, inferredRec.Body.String())
	require.Len(t, provider.capturedFileCreateReqs, 2)

	// 2. Model-scoped key can retrieve metadata and content of its tracked openai file.
	provider.fileGetByProvider["openai"] = &core.FileObject{
		ID:        "file_uploaded_openai",
		Object:    "file",
		Bytes:     20,
		CreatedAt: 200,
		Filename:  "requests.jsonl",
		Purpose:   "batch",
		Provider:  "openai",
	}
	for _, target := range []string{
		"/v1/files/file_uploaded_openai",
		"/v1/files/file_uploaded_openai?provider=openai",
		"/v1/files/file_uploaded_openai/content",
		"/v1/files/file_uploaded_openai/content?provider=openai",
	} {
		rec := doBearerRequest(t, srv, http.MethodGet, target, "sk_openai_model")
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", target, rec.Body.String())
	}

	// 3. Listing files for model-scoped key returns only tracked openai files from fileStore (never sweeps upstream).
	for _, target := range []string{"/v1/files", "/v1/files?provider=openai"} {
		rec := doBearerRequest(t, srv, http.MethodGet, target, "sk_openai_model")
		require.Equal(t, http.StatusOK, rec.Code, "%s: %s", target, rec.Body.String())
		var list core.FileListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
		require.Len(t, list.Data, 1)
		assert.Equal(t, "file_uploaded_openai", list.Data[0].ID)
	}
	assert.Empty(t, provider.fileListCalls, "model-scoped key without openai/ must not sweep upstream ListFiles")

	// Cursor pointing to a tracked file on an unauthorized provider is hidden as not found.
	cursorRec := doBearerRequest(t, srv, http.MethodGet, "/v1/files?after=file_tracked_anthropic", "sk_openai_model")
	assert.Equal(t, http.StatusNotFound, cursorRec.Code, cursorRec.Body.String())

	// 4. Model-scoped key cannot touch anthropic (explicit provider or tracked anthropic file).
	uploadAnthropicRec := httptest.NewRecorder()
	srv.ServeHTTP(uploadAnthropicRec, multipartFileRequest(t, "/v1/files?provider=anthropic", "sk_openai_model", "user_data", "doc.pdf", "pdf"))
	require.Equal(t, http.StatusBadRequest, uploadAnthropicRec.Code, uploadAnthropicRec.Body.String())
	assert.Contains(t, uploadAnthropicRec.Body.String(), "model_access_denied")

	for _, ep := range []struct {
		method string
		target string
	}{
		{method: http.MethodGet, target: "/v1/files?provider=anthropic"},
		{method: http.MethodGet, target: "/v1/files/file_tracked_anthropic"},
		{method: http.MethodDelete, target: "/v1/files/file_tracked_anthropic"},
		{method: http.MethodGet, target: "/v1/files/file_untracked_anthropic?provider=anthropic"},
		{method: http.MethodDelete, target: "/v1/files/file_untracked_anthropic?provider=anthropic"},
	} {
		rec := doBearerRequest(t, srv, ep.method, ep.target, "sk_openai_model")
		require.Equal(t, http.StatusBadRequest, rec.Code, "%s %s: %s", ep.method, ep.target, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "model_access_denied")
	}

	// 5. Model-scoped key cannot sweep or address untracked files on openai without "openai/".
	provider.fileGetByProvider["openai"] = &core.FileObject{
		ID:       "file_untracked_openai",
		Object:   "file",
		Provider: "openai",
	}
	for _, ep := range []struct {
		method     string
		target     string
		wantStatus int
	}{
		{method: http.MethodGet, target: "/v1/files/file_untracked_openai?provider=openai", wantStatus: http.StatusBadRequest},
		{method: http.MethodGet, target: "/v1/files/file_untracked_openai/content?provider=openai", wantStatus: http.StatusBadRequest},
		{method: http.MethodDelete, target: "/v1/files/file_untracked_openai?provider=openai", wantStatus: http.StatusBadRequest},
		{method: http.MethodGet, target: "/v1/files/file_untracked_openai", wantStatus: http.StatusNotFound},
		{method: http.MethodDelete, target: "/v1/files/file_untracked_openai", wantStatus: http.StatusNotFound},
	} {
		rec := doBearerRequest(t, srv, ep.method, ep.target, "sk_openai_model")
		require.Equal(t, ep.wantStatus, rec.Code, "%s %s: %s", ep.method, ep.target, rec.Body.String())
		if ep.wantStatus == http.StatusBadRequest {
			assert.Contains(t, rec.Body.String(), "model_access_denied")
		}
	}
	assert.Empty(t, provider.capturedFileDeleteIDs, "untracked delete must not reach upstream")

	// 6. Model-scoped key can delete its own tracked file on openai.
	delRec := doBearerRequest(t, srv, http.MethodDelete, "/v1/files/file_uploaded_openai", "sk_openai_model")
	require.Equal(t, http.StatusOK, delRec.Code, delRec.Body.String())
	assert.Equal(t, []string{"file_uploaded_openai"}, provider.capturedFileDeleteIDs)
	_, err := fileStore.Get(context.Background(), "file_uploaded_openai")
	require.ErrorIs(t, err, filestore.ErrNotFound)

	// 7. Whole-provider key ("openai/") CAN list and retrieve untracked openai files without touching anthropic.
	listProviderRec := doBearerRequest(t, srv, http.MethodGet, "/v1/files", "sk_openai_provider")
	require.Equal(t, http.StatusOK, listProviderRec.Code, listProviderRec.Body.String())
	var upstreamList core.FileListResponse
	require.NoError(t, json.Unmarshal(listProviderRec.Body.Bytes(), &upstreamList))
	require.Len(t, upstreamList.Data, 1)
	assert.Equal(t, "file_untracked_openai", upstreamList.Data[0].ID)
	require.Len(t, provider.fileListCalls, 1)
	assert.Equal(t, "openai", provider.fileListCalls[0].provider)

	getUntrackedRec := doBearerRequest(t, srv, http.MethodGet, "/v1/files/file_untracked_openai", "sk_openai_provider")
	require.Equal(t, http.StatusOK, getUntrackedRec.Code, getUntrackedRec.Body.String())

	denyAnthropicRec := doBearerRequest(t, srv, http.MethodGet, "/v1/files?provider=anthropic", "sk_openai_provider")
	require.Equal(t, http.StatusBadRequest, denyAnthropicRec.Code, denyAnthropicRec.Body.String())
	assert.Contains(t, denyAnthropicRec.Body.String(), "model_access_denied")
}

func TestNativeFiles_VirtualModelAllowlistGrantsTargetProviderFiles(t *testing.T) {
	vmSvc := newFilesTestModelAuthorizer(t, []virtualmodels.VirtualModel{
		redirectVM("assistant-fast", "openai/gpt-4o-mini", "openai", true),
	}, nil)
	auth := mockAuthenticator{
		enabled:      true,
		tokenToID:    map[string]string{"sk_vm_only": "id-vm"},
		tokenAllowed: map[string][]string{"sk_vm_only": {"assistant-fast"}},
	}

	provider := newFilesTestMockProvider()
	srv := New(provider, &Config{
		MasterKey:          "master",
		Authenticator:      auth,
		ModelAuthorizer:    vmSvc,
		ExposedModelLister: vmSvc,
		FileStore:          filestore.NewMemoryStore(),
	})

	uploadRec := httptest.NewRecorder()
	srv.ServeHTTP(uploadRec, multipartFileRequest(t, "/v1/files?provider=openai", "sk_vm_only", "batch", "batch.jsonl", "{}\n"))
	require.Equal(t, http.StatusOK, uploadRec.Code, uploadRec.Body.String())

	denyRec := httptest.NewRecorder()
	srv.ServeHTTP(denyRec, multipartFileRequest(t, "/v1/files?provider=anthropic", "sk_vm_only", "user_data", "doc.pdf", "pdf"))
	require.Equal(t, http.StatusBadRequest, denyRec.Code, denyRec.Body.String())
	assert.Contains(t, denyRec.Body.String(), "model_access_denied")
}

func TestNativeFiles_BudgetExceededBlocksUploadButAllowsReadAndDeleteCleanup(t *testing.T) {
	for _, scope := range []budget.Scope{budget.ScopeUserPath, budget.ScopeProvider} {
		t.Run(string(scope), func(t *testing.T) {
			provider := newFilesTestMockProvider()
			fileStore := filestore.NewMemoryStore()
			require.NoError(t, fileStore.Upsert(context.Background(), &filestore.StoredFile{
				ID:           "file_existing",
				ProviderType: "openai",
				Purpose:      "batch",
				Filename:     "existing.jsonl",
				UserPath:     "/team/alpha",
			}))

			auth := mockAuthenticator{
				enabled:   true,
				tokenToID: map[string]string{"sk_alpha": "id-alpha"},
				tokenPath: map[string]string{"sk_alpha": "/team/alpha"},
			}
			srv := New(provider, &Config{
				MasterKey:     "master",
				Authenticator: auth,
				BudgetChecker: exceededBudgetChecker{scope: scope},
				FileStore:     fileStore,
			})

			// Upload is blocked when budget is exceeded.
			uploadRec := httptest.NewRecorder()
			srv.ServeHTTP(uploadRec, multipartFileRequest(t, "/v1/files?provider=openai", "sk_alpha", "batch", "new.jsonl", "{}\n"))
			require.Equal(t, http.StatusTooManyRequests, uploadRec.Code, uploadRec.Body.String())
			assert.Contains(t, uploadRec.Body.String(), "budget_exceeded")
			assert.Empty(t, provider.capturedFileCreateReqs)

			// Listing, retrieving, reading content, and deleting existing files remain permitted for cleanup.
			for _, ep := range []struct {
				method string
				target string
			}{
				{method: http.MethodGet, target: "/v1/files"},
				{method: http.MethodGet, target: "/v1/files/file_existing"},
				{method: http.MethodGet, target: "/v1/files/file_existing/content"},
				{method: http.MethodDelete, target: "/v1/files/file_existing"},
			} {
				rec := doBearerRequest(t, srv, ep.method, ep.target, "sk_alpha")
				require.Equal(t, http.StatusOK, rec.Code, "%s %s: %s", ep.method, ep.target, rec.Body.String())
			}
			assert.Equal(t, []string{"file_existing"}, provider.capturedFileDeleteIDs)
		})
	}
}

func TestNativeFiles_RateLimitBlocksAllEndpoints(t *testing.T) {
	newRateLimitedServer := func(t *testing.T, rule ratelimit.Rule) (*Server, *mockProvider) {
		t.Helper()
		provider := newFilesTestMockProvider()
		fileStore := filestore.NewMemoryStore()
		require.NoError(t, fileStore.Upsert(context.Background(), &filestore.StoredFile{
			ID:           "file_existing",
			ProviderType: "openai",
			Purpose:      "batch",
			Filename:     "existing.jsonl",
			UserPath:     "/team/alpha",
		}))
		auth := mockAuthenticator{
			enabled:   true,
			tokenToID: map[string]string{"sk_alpha": "id-alpha"},
			tokenPath: map[string]string{"sk_alpha": "/team/alpha"},
		}
		srv := New(provider, &Config{
			MasterKey:     "master",
			Authenticator: auth,
			RateLimiter:   newTestRateLimitService(t, rule),
			FileStore:     fileStore,
		})
		return srv, provider
	}

	t.Run("user-path request rate limit", func(t *testing.T) {
		srv, provider := newRateLimitedServer(t, rateLimitRuleWithRequests("/team/alpha", 1))

		// First request consumes the single slot in the 1-minute window.
		firstRec := doBearerRequest(t, srv, http.MethodGet, "/v1/files", "sk_alpha")
		require.Equal(t, http.StatusOK, firstRec.Code, firstRec.Body.String())
		assert.Equal(t, "1", firstRec.Header().Get("X-Ratelimit-Limit-Requests"))
		assert.Equal(t, "0", firstRec.Header().Get("X-Ratelimit-Remaining-Requests"))

		// Subsequent calls across every /v1/files endpoint are rejected with 429.
		uploadRec := httptest.NewRecorder()
		srv.ServeHTTP(uploadRec, multipartFileRequest(t, "/v1/files?provider=openai", "sk_alpha", "batch", "new.jsonl", "{}\n"))
		require.Equal(t, http.StatusTooManyRequests, uploadRec.Code, uploadRec.Body.String())
		assert.Contains(t, uploadRec.Body.String(), "rate_limit_exceeded")
		assert.NotEmpty(t, uploadRec.Header().Get("Retry-After"))
		assert.Empty(t, provider.capturedFileCreateReqs)

		for _, ep := range []struct {
			method string
			target string
		}{
			{method: http.MethodGet, target: "/v1/files"},
			{method: http.MethodGet, target: "/v1/files/file_existing"},
			{method: http.MethodGet, target: "/v1/files/file_existing/content"},
			{method: http.MethodDelete, target: "/v1/files/file_existing"},
			{method: http.MethodGet, target: "/v1/files/file_missing"},
		} {
			rec := doBearerRequest(t, srv, ep.method, ep.target, "sk_alpha")
			require.Equal(t, http.StatusTooManyRequests, rec.Code, "%s %s: %s", ep.method, ep.target, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "rate_limit_exceeded")
		}
		assert.Empty(t, provider.capturedFileDeleteIDs)
	})

	t.Run("provider-scoped request rate limit", func(t *testing.T) {
		maxReq := int64(1)
		srv, provider := newRateLimitedServer(t, ratelimit.Rule{
			Scope:         ratelimit.ScopeProvider,
			Subject:       "openai",
			PeriodSeconds: ratelimit.PeriodMinuteSeconds,
			MaxRequests:   &maxReq,
		})

		firstRec := doBearerRequest(t, srv, http.MethodGet, "/v1/files/file_existing", "sk_alpha")
		require.Equal(t, http.StatusOK, firstRec.Code, firstRec.Body.String())

		secondRec := httptest.NewRecorder()
		srv.ServeHTTP(secondRec, multipartFileRequest(t, "/v1/files?provider=openai", "sk_alpha", "batch", "new.jsonl", "{}\n"))
		require.Equal(t, http.StatusTooManyRequests, secondRec.Code, secondRec.Body.String())
		assert.Contains(t, secondRec.Body.String(), "rate_limit_exceeded")
		assert.Empty(t, provider.capturedFileCreateReqs)
	})
}
