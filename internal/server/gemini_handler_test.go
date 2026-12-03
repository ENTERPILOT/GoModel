package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/cache"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/responsecache"
	"github.com/enterpilot/gomodel/internal/usage"
	"github.com/enterpilot/gomodel/internal/users"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

type geminiUsersStoreStub struct{}

func (geminiUsersStoreStub) List(context.Context) ([]users.User, error) { return nil, nil }
func (geminiUsersStoreStub) Upsert(context.Context, users.User) error   { return nil }
func (geminiUsersStoreStub) Delete(context.Context, string) error       { return nil }
func (geminiUsersStoreStub) Close() error                               { return nil }

type geminiUsersCatalogStub struct {
	providers []string
}

func (c geminiUsersCatalogStub) ProviderNames() []string { return c.providers }

type geminiSafeRequestLogger struct {
	mu      sync.Mutex
	config  requestlog.Config
	entries []*requestlog.LogEntry
}

func (l *geminiSafeRequestLogger) Write(entry *requestlog.LogEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, entry)
}

func (l *geminiSafeRequestLogger) Config() requestlog.Config { return l.config }
func (l *geminiSafeRequestLogger) Close() error              { return nil }

func (l *geminiSafeRequestLogger) Entries() []*requestlog.LogEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]*requestlog.LogEntry, len(l.entries))
	copy(out, l.entries)
	return out
}

type geminiTestProvider struct {
	*failoverProvider
	models   []core.Model
	onStream func(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error)
}

func (p *geminiTestProvider) StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	if p.onStream != nil {
		return p.onStream(ctx, req)
	}
	return p.failoverProvider.StreamChatCompletion(ctx, req)
}

func (p *geminiTestProvider) ListModels(_ context.Context) (*core.ModelsResponse, error) {
	return &core.ModelsResponse{
		Object: "list",
		Data:   append([]core.Model(nil), p.models...),
	}, nil
}

type geminiTrackingCacheStore struct {
	*cache.MapStore
	writes atomic.Int32
}

func (s *geminiTrackingCacheStore) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	err := s.MapStore.Set(ctx, key, value, ttl)
	if err == nil {
		s.writes.Add(1)
	}
	return err
}

func newGeminiIntegrationHarness(t *testing.T, provider *geminiTestProvider) (*Server, *usageCaptureLogger, *geminiSafeRequestLogger, *geminiTrackingCacheStore) {
	t.Helper()

	catalog := &aliasesTestCatalog{
		supported: map[string]bool{
			"tokenharbor/deepseek-v4.1-flash-1017": true,
			"mistral/deepseek-v4-1-flash-1017":     true,
			"openai/gpt-4o":                        true,
			"openrouter/deepseek-v4.1-flash:free":  true,
		},
		providerTypes: map[string]string{
			"tokenharbor/deepseek-v4.1-flash-1017": "openai",
			"mistral/deepseek-v4-1-flash-1017":     "openai",
			"openai/gpt-4o":                        "openai",
			"openrouter/deepseek-v4.1-flash:free":  "openrouter",
		},
		models: map[string]core.Model{
			"tokenharbor/deepseek-v4.1-flash-1017": {ID: "tokenharbor/deepseek-v4.1-flash-1017", Object: "model", OwnedBy: "tokenharbor"},
			"mistral/deepseek-v4-1-flash-1017":     {ID: "mistral/deepseek-v4-1-flash-1017", Object: "model", OwnedBy: "mistral"},
			"openai/gpt-4o":                        {ID: "openai/gpt-4o", Object: "model", OwnedBy: "openai"},
			"openrouter/deepseek-v4.1-flash:free":  {ID: "openrouter/deepseek-v4.1-flash:free", Object: "model", OwnedBy: "openrouter"},
		},
	}

	vmService, err := virtualmodels.NewService(newAliasesTestStore(
		virtualmodels.VirtualModel{
			Source:   "deepseek-v4.1-flash-1017",
			Strategy: virtualmodels.StrategyFailover,
			Targets: []virtualmodels.Target{
				{Provider: "tokenharbor", Model: "deepseek-v4.1-flash-1017"},
				{Provider: "mistral", Model: "deepseek-v4-1-flash-1017"},
			},
			Enabled: true,
		},
		virtualmodels.VirtualModel{
			Source: "deepseek-v4.1-flash:free",
			Targets: []virtualmodels.Target{
				{Provider: "openrouter", Model: "deepseek-v4.1-flash:free"},
			},
			Enabled: true,
		},
	), catalog, true)
	require.NoError(t, err)

	userSvc, err := users.NewService(geminiUsersStoreStub{}, geminiUsersCatalogStub{
		providers: []string{"tokenharbor", "mistral", "openai", "openrouter"},
	})
	require.NoError(t, err)
	require.NoError(t, userSvc.Refresh(context.Background()))
	vmService.SetAccessPolicy(userSvc)
	require.NoError(t, vmService.Refresh(context.Background()))

	usageLog := &usageCaptureLogger{config: usage.Config{Enabled: true}}
	requestLog := &geminiSafeRequestLogger{config: requestlog.Config{Enabled: true, OnlyModelInteractions: true}}
	cacheStore := &geminiTrackingCacheStore{MapStore: cache.NewMapStore()}
	cacheMW := responsecache.NewResponseCacheMiddlewareWithStore(cacheStore, time.Hour)
	t.Cleanup(func() { _ = cacheMW.Close() })

	auth := mockAuthenticator{
		enabled: true,
		tokenToID: map[string]string{
			"sk_gom_scoped": "key-scoped",
			"sk_gom_all":    "key-all",
		},
		tokenPath: map[string]string{
			"sk_gom_scoped": "team/byom-fallback",
			"sk_gom_all":    "team/admin",
		},
		tokenAllowed: map[string][]string{
			"sk_gom_scoped": {"tokenharbor/deepseek-v4.1-flash-1017", "deepseek-v4-1-flash-1017"},
		},
	}

	srv := New(provider, &Config{
		Authenticator:            auth,
		RequestLogger:            requestLog,
		UsageLogger:              usageLog,
		ModelResolver:            vmService,
		ModelAuthorizer:          vmService,
		FailoverResolver:         vmService,
		ExposedModelLister:       vmService,
		ResponseCacheMiddleware:  cacheMW,
		LogOnlyModelInteractions: false,
	})
	return srv, usageLog, requestLog, cacheStore
}

func defaultGeminiTestProvider() *geminiTestProvider {
	return &geminiTestProvider{
		failoverProvider: &failoverProvider{
			supportedModels: map[string]string{
				"tokenharbor/deepseek-v4.1-flash-1017": "openai",
				"mistral/deepseek-v4-1-flash-1017":     "openai",
				"openai/gpt-4o":                        "openai",
				"openrouter/deepseek-v4.1-flash:free":  "openrouter",
			},
			chatResponses: map[string]*core.ChatResponse{
				"tokenharbor/deepseek-v4.1-flash-1017": {
					ID:       "chatcmpl-primary",
					Model:    "deepseek-v4.1-flash-1017",
					Provider: "tokenharbor",
					Choices: []core.Choice{{
						FinishReason: "stop",
						Message:      core.ResponseMessage{Role: "assistant", Content: "hello from primary"},
					}},
					Usage: core.Usage{PromptTokens: 11, CompletionTokens: 5, TotalTokens: 16},
				},
				"mistral/deepseek-v4-1-flash-1017": {
					ID:       "chatcmpl-mistral",
					Model:    "deepseek-v4-1-flash-1017",
					Provider: "mistral",
					Choices: []core.Choice{{
						FinishReason: "stop",
						Message:      core.ResponseMessage{Role: "assistant", Content: "hello from mistral failover"},
					}},
					Usage: core.Usage{PromptTokens: 12, CompletionTokens: 6, TotalTokens: 18},
				},
				"openrouter/deepseek-v4.1-flash:free": {
					ID:       "chatcmpl-colon",
					Model:    "deepseek-v4.1-flash:free",
					Provider: "openrouter",
					Choices: []core.Choice{{
						FinishReason: "stop",
						Message:      core.ResponseMessage{Role: "assistant", Content: "colon model ok"},
					}},
					Usage: core.Usage{PromptTokens: 8, CompletionTokens: 4, TotalTokens: 12},
				},
			},
			chatErrors: map[string]error{},
			chatStreams: map[string]string{
				"tokenharbor/deepseek-v4.1-flash-1017": strings.Join([]string{
					`data: {"id":"s1","model":"deepseek-v4.1-flash-1017","choices":[{"index":0,"delta":{"content":"hello "},"finish_reason":null}]}`,
					`data: {"id":"s1","model":"deepseek-v4.1-flash-1017","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":"}}]},"finish_reason":null}]}`,
					`data: {"id":"s1","model":"deepseek-v4.1-flash-1017","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ok\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":14,"completion_tokens":7,"total_tokens":21}}`,
					`data: [DONE]`,
					"",
				}, "\n\n"),
			},
		},
		models: []core.Model{
			{ID: "tokenharbor/deepseek-v4.1-flash-1017", Object: "model", OwnedBy: "tokenharbor"},
			{ID: "mistral/deepseek-v4-1-flash-1017", Object: "model", OwnedBy: "mistral"},
			{ID: "openai/gpt-4o", Object: "model", OwnedBy: "openai"},
			{ID: "openrouter/deepseek-v4.1-flash:free", Object: "model", OwnedBy: "openrouter"},
		},
	}
}

func TestGeminiIntegration_AuthHeaderOnlyAndQueryRejection(t *testing.T) {
	provider := defaultGeminiTestProvider()
	srv, _, _, _ := newGeminiIntegrationHarness(t, provider)
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`

	// 1. x-goog-api-key header succeeds
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:generateContent", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", "sk_gom_scoped")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "hello from primary")

	// 2. ?key= query param without header is rejected with Gemini 401 UNAUTHENTICATED
	req = httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:generateContent?key=sk_gom_scoped", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"UNAUTHENTICATED"`)

	// 3. Missing credentials rejected with Gemini 401 UNAUTHENTICATED
	req = httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:generateContent", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"UNAUTHENTICATED"`)
}

func TestGeminiIntegration_ScopedKeyFailoverCountTokensAndModelDiscovery(t *testing.T) {
	provider := defaultGeminiTestProvider()
	// Force primary failure so virtual model fails over to mistral/deepseek-v4-1-flash-1017.
	provider.chatErrors["tokenharbor/deepseek-v4.1-flash-1017"] = core.NewRateLimitError("tokenharbor", "busy")
	srv, _, _, _ := newGeminiIntegrationHarness(t, provider)

	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`

	// 1. Virtual alias fails over to mistral/deepseek-v4-1-flash-1017 allowed by leaf entry "deepseek-v4-1-flash-1017"
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:generateContent", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", "sk_gom_scoped")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "hello from mistral failover")
	assert.Equal(t, []string{"tokenharbor/deepseek-v4.1-flash-1017", "mistral/deepseek-v4-1-flash-1017"}, provider.chatCalls)

	// 2. Disallowed model openai/gpt-4o blocked across :generateContent, :streamGenerateContent, and :countTokens
	for _, target := range []string{
		"/v1beta/models/openai/gpt-4o:generateContent",
		"/v1beta/models/openai/gpt-4o:streamGenerateContent?alt=sse",
		"/v1beta/models/openai/gpt-4o:countTokens",
	} {
		req = httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", "sk_gom_scoped")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "target=%s body=%s", target, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"status":"INVALID_ARGUMENT"`)
		assert.Contains(t, rec.Body.String(), "not available for this API key")
	}

	// 3. Allowed model succeeds on :countTokens
	req = httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:countTokens", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", "sk_gom_scoped")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var countResp map[string]int
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &countResp))
	assert.Positive(t, countResp["totalTokens"])

	// 4. GET /v1beta/models and /v1beta/models/ filter out openai/gpt-4o for scoped key
	for _, listPath := range []string{"/v1beta/models", "/v1beta/models/"} {
		req = httptest.NewRequest(http.MethodGet, listPath, nil)
		req.Header.Set("x-goog-api-key", "sk_gom_scoped")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"models/tokenharbor/deepseek-v4.1-flash-1017"`)
		assert.Contains(t, rec.Body.String(), `"models/mistral/deepseek-v4-1-flash-1017"`)
		assert.NotContains(t, rec.Body.String(), "gpt-4o")
	}

	// 5. GET /v1beta/models/<authorized> succeeds; unauthorized/missing returns 404 NOT_FOUND
	req = httptest.NewRequest(http.MethodGet, "/v1beta/models/deepseek-v4.1-flash-1017", nil)
	req.Header.Set("x-goog-api-key", "sk_gom_scoped")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"name":"models/deepseek-v4.1-flash-1017"`)

	req = httptest.NewRequest(http.MethodGet, "/v1beta/models/openai/gpt-4o", nil)
	req.Header.Set("x-goog-api-key", "sk_gom_scoped")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"NOT_FOUND"`)
}

func TestGeminiIntegration_OversizedPayloadBypassesSnapshotLimit(t *testing.T) {
	provider := defaultGeminiTestProvider()
	srv, _, _, _ := newGeminiIntegrationHarness(t, provider)

	largeText := strings.Repeat("a", 110*1024)
	body := `{"contents":[{"role":"user","parts":[{"text":"` + largeText + `"}]}]}`

	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:generateContent", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", "sk_gom_scoped")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "hello from primary")
}

func TestGeminiIntegration_StreamingToolCallUsageAuditAndCacheBypass(t *testing.T) {
	provider := defaultGeminiTestProvider()
	srv, usageLog, auditLog, cacheStore := newGeminiIntegrationHarness(t, provider)
	body := `{"contents":[{"role":"user","parts":[{"text":"lookup something"}]}]}`

	// Run twice to confirm streaming bypasses response cache and calls provider both times.
	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:streamGenerateContent?alt=sse", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", "sk_gom_scoped")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
		assert.Empty(t, rec.Header().Get("X-Cache"))

		streamBody := rec.Body.String()
		assert.NotContains(t, streamBody, "[DONE]")
		assert.Contains(t, streamBody, `"text":"hello "`)
		assert.Contains(t, streamBody, `"functionCall":{"id":"call_1","name":"lookup","args":{"q":"ok"}}`)
		assert.Contains(t, streamBody, `"promptTokenCount":14`)
	}
	assert.Len(t, provider.chatCalls, 2)

	// Wait briefly for deferred stream observers if any, then assert usage and audit records.
	usageEntries := usageLog.Entries()
	require.GreaterOrEqual(t, len(usageEntries), 2)
	assert.Equal(t, 14, usageEntries[0].InputTokens)
	assert.Equal(t, 7, usageEntries[0].OutputTokens)

	auditEntries := auditLog.Entries()
	require.GreaterOrEqual(t, len(auditEntries), 2)
	assert.True(t, auditEntries[0].Stream)

	// Non-streaming :generateContent MUST still hit the exact response cache on replay.
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:generateContent", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", "sk_gom_scoped")
	rec1 := httptest.NewRecorder()
	srv.ServeHTTP(rec1, req)
	require.Equal(t, http.StatusOK, rec1.Code)
	assert.Empty(t, rec1.Header().Get("X-Cache"))

	require.Eventually(t, func() bool {
		return cacheStore.writes.Load() >= 1
	}, time.Second, 5*time.Millisecond)

	req2 := httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:generateContent", strings.NewReader(body))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("x-goog-api-key", "sk_gom_scoped")
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	require.Equal(t, http.StatusOK, rec2.Code)
	assert.Equal(t, "HIT (exact)", rec2.Header().Get("X-Cache"))
	assert.Len(t, provider.chatCalls, 3)
}

func TestGeminiIntegration_StreamMissingAltSSEAndPreCommitDispatchError(t *testing.T) {
	provider := defaultGeminiTestProvider()
	srv, _, _, _ := newGeminiIntegrationHarness(t, provider)
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`

	// 1. Missing alt=sse -> HTTP 400 INVALID_ARGUMENT (not 200 SSE)
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:streamGenerateContent", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", "sk_gom_scoped")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"INVALID_ARGUMENT"`)
	assert.Contains(t, rec.Body.String(), "alt=sse")

	// 2. Pre-commit dispatch failure renders HTTP 502 Gemini JSON envelope before streaming headers commit
	provider.chatErrors["tokenharbor/deepseek-v4.1-flash-1017"] = core.NewProviderError("tokenharbor", http.StatusBadGateway, "upstream failed", nil)
	provider.chatErrors["mistral/deepseek-v4-1-flash-1017"] = core.NewProviderError("mistral", http.StatusBadGateway, "mistral also down", nil)

	req = httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:streamGenerateContent?alt=sse", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", "sk_gom_scoped")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadGateway, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"UNAVAILABLE"`)
	assert.Contains(t, rec.Body.String(), `"code":502`)
	assert.NotContains(t, rec.Body.String(), "[DONE]")
}

func TestGeminiIntegration_ColonSuffixedModelRoutingAnd404_405Envelopes(t *testing.T) {
	provider := defaultGeminiTestProvider()
	srv, _, _, _ := newGeminiIntegrationHarness(t, provider)
	body := `{"contents":[{"role":"user","parts":[{"text":"colon test"}]}]}`

	for _, rawPath := range []string{
		"/v1beta/models/deepseek-v4.1-flash:free:generateContent",
		"/v1beta/models/deepseek-v4.1-flash%3Afree:generateContent",
	} {
		rec := geminiPost(srv, rawPath, "sk_gom_all", body)
		require.Equal(t, http.StatusOK, rec.Code, "path=%s body=%s", rawPath, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "colon model ok")
	}

	// A doubly encoded colon is a literal "%3A" in the model ID. The path is
	// decoded once, so it names an unknown model instead of ":free".
	calls := len(provider.chatCalls)
	rec := geminiPost(srv, "/v1beta/models/deepseek-v4.1-flash%253Afree:generateContent", "sk_gom_all", body)
	assert.NotEqual(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "deepseek-v4.1-flash%3Afree")
	assert.Len(t, provider.chatCalls, calls)

	// Unknown /v1beta/ route -> Gemini 404 NOT_FOUND
	rec = geminiPost(srv, "/v1beta/unknown", "sk_gom_all", body)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"NOT_FOUND"`)

	// GET on action path -> 405 Gemini envelope
	req := httptest.NewRequest(http.MethodGet, "/v1beta/models/deepseek-v4.1-flash-1017:generateContent", nil)
	req.Header.Set("x-goog-api-key", "sk_gom_all")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"code":405`)
}

func geminiPost(srv *Server, target, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("x-goog-api-key", key)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestGeminiIntegration_ModelTurnFunctionResponseRejected(t *testing.T) {
	provider := defaultGeminiTestProvider()
	srv, _, _, _ := newGeminiIntegrationHarness(t, provider)
	body := `{
		"contents": [
			{"role": "user", "parts": [{"text": "Read smoke.txt"}]},
			{"role": "model", "parts": [{"functionCall": {"id": "call_1", "name": "read_file", "args": {"Path": "/tmp/smoke.txt"}}}]},
			{"role": "model", "parts": [{"functionResponse": {"id": "call_1", "name": "read_file", "response": {"output": "FILE_READ_SMOKE_42"}}}]}
		]
	}`

	rec := geminiPost(srv, "/v1beta/models/deepseek-v4.1-flash-1017:generateContent", "sk_gom_all", body)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"INVALID_ARGUMENT"`)
	assert.Contains(t, rec.Body.String(), "contents[2].parts[0].functionResponse belongs in a user turn")
	assert.Empty(t, provider.chatCalls)
}

func TestGeminiIntegration_CountTokensWrappedRequest(t *testing.T) {
	srv, _, _, _ := newGeminiIntegrationHarness(t, defaultGeminiTestProvider())
	const target = "/v1beta/models/deepseek-v4.1-flash-1017:countTokens"
	count := func(body string) int {
		rec := geminiPost(srv, target, "sk_gom_scoped", body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp map[string]int
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp["totalTokens"]
	}

	contents := `"contents":[{"role":"user","parts":[{"text":"count these tokens please"}]}]`
	bare := count(`{` + contents + `}`)
	require.Positive(t, bare)

	// The SDKs wrap the request so the system instruction and tools count too.
	assert.Equal(t, bare, count(`{"generateContentRequest":{"model":"models/deepseek-v4.1-flash-1017",`+contents+`}}`))
	assert.Equal(t, bare, count(`{"generate_content_request":{`+contents+`}}`))
	assert.Greater(t, count(`{"generateContentRequest":{`+contents+`,"systemInstruction":{"parts":[{"text":"You are terse."}]}}}`), bare)

	rec := geminiPost(srv, target, "sk_gom_scoped", `{`+contents+`,"generateContentRequest":{`+contents+`}}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "mutually exclusive")
}

// The request path names the model, so the request log and usage record the
// route template, which is what operation filters match.
func TestGeminiIntegration_RecordsRouteTemplate(t *testing.T) {
	srv, usageLog, auditLog, _ := newGeminiIntegrationHarness(t, defaultGeminiTestProvider())
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`

	tests := []struct{ target, want string }{
		{"/v1beta/models/deepseek-v4.1-flash-1017:generateContent", "/v1beta/models/{model}:generateContent"},
		{"/v1beta/models/tokenharbor/deepseek-v4.1-flash-1017:streamGenerateContent?alt=sse", "/v1beta/models/{model}:streamGenerateContent"},
	}
	for i, tt := range tests {
		rec := geminiPost(srv, tt.target, "sk_gom_all", body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		audit := auditLog.Entries()
		require.Len(t, audit, i+1)
		assert.Equal(t, tt.want, audit[i].Path)
		assert.Equal(t, core.OperationChatCompletions, core.DescribeEndpointPath(audit[i].Path).Operation)

		usageEntries := usageLog.Entries()
		require.Len(t, usageEntries, i+1)
		assert.Equal(t, tt.want, usageEntries[i].Endpoint)
	}
}

func TestGeminiIntegration_TruncatedStreamEndsWithErrorEvent(t *testing.T) {
	provider := defaultGeminiTestProvider()
	provider.onStream = func(_ context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
		// The provider connection closes mid-answer: no finish reason, no [DONE].
		return io.NopCloser(strings.NewReader(
			"data: " + `{"id":"c1","model":"` + req.Model + `","choices":[{"index":0,"delta":{"content":"half an ans"}}]}` + "\n\n",
		)), nil
	}
	srv, _, auditLog, _ := newGeminiIntegrationHarness(t, provider)

	rec := geminiPost(srv, "/v1beta/models/deepseek-v4.1-flash-1017:streamGenerateContent?alt=sse", "sk_gom_all",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	out := rec.Body.String()
	assert.Contains(t, out, "half an ans")
	assert.Contains(t, out, `"status":"UNAVAILABLE"`)
	assert.Contains(t, out, "provider stream ended before completion")
	assert.NotContains(t, out, "finishReason", "a truncated answer must not be presented as finished")

	audit := auditLog.Entries()
	require.Len(t, audit, 1)
	assert.Equal(t, "stream_error", audit[0].ErrorType)
}

// As on /v1/models/{model}, an ID that works for inference retrieves the
// listed model it resolves to.
func TestGeminiGetModel_ResolvesBareID(t *testing.T) {
	provider := &resolvingProvider{
		mockProvider: &mockProvider{modelsResponse: retrieveModelCatalog()},
		resolved:     map[string]string{"gpt-4.1-mini": "openai/gpt-4.1-mini"},
	}
	srv := New(provider, &Config{})

	for _, target := range []string{"/v1beta/models/openai/gpt-4.1-mini", "/v1beta/models/gpt-4.1-mini"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		require.Equal(t, http.StatusOK, rec.Code, "target=%s body=%s", target, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"name":"models/openai/gpt-4.1-mini"`, target)
	}

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1beta/models/unknown-model", nil))
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"NOT_FOUND"`)
}

// x-goog-api-key is the gateway credential on the Gemini routes only: on any
// other route it neither authenticates nor switches the error envelope.
func TestGeminiIntegration_GoogAPIKeyHeaderScopedToGeminiRoutes(t *testing.T) {
	srv, _, _, _ := newGeminiIntegrationHarness(t, defaultGeminiTestProvider())

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("x-goog-api-key", "sk_gom_all")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"type":"authentication_error"`)
	assert.NotContains(t, rec.Body.String(), "UNAUTHENTICATED")

	req = httptest.NewRequest(http.MethodGet, "/v1beta/models", nil)
	req.Header.Set("x-goog-api-key", "sk_gom_all")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}
