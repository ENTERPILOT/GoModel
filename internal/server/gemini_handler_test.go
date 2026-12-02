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
	assert.Greater(t, countResp["totalTokens"], 0)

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
	for attempt := 0; attempt < 2; attempt++ {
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
		req := httptest.NewRequest(http.MethodPost, rawPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-goog-api-key", "sk_gom_all")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "path=%s body=%s", rawPath, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "colon model ok")
	}

	// Unknown /v1beta/ route -> Gemini 404 NOT_FOUND
	req := httptest.NewRequest(http.MethodPost, "/v1beta/unknown", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", "sk_gom_all")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"NOT_FOUND"`)

	// GET on action path -> 405 Gemini envelope
	req = httptest.NewRequest(http.MethodGet, "/v1beta/models/deepseek-v4.1-flash-1017:generateContent", nil)
	req.Header.Set("x-goog-api-key", "sk_gom_all")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	require.Equal(t, http.StatusMethodNotAllowed, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"code":405`)
}

func TestGeminiIntegration_MultiTurnModelRoleFunctionResponse(t *testing.T) {
	provider := defaultGeminiTestProvider()
	var seenMessages []core.Message
	provider.onStream = func(_ context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
		seenMessages = append([]core.Message(nil), req.Messages...)
		return io.NopCloser(strings.NewReader(
			"data: " + `{"id":"chatcmpl_turn2","model":"` + req.Model + `","choices":[{"index":0,"delta":{"role":"assistant","content":"FILE_READ_SMOKE_42"},"finish_reason":"stop"}]}` + "\n\n" +
				"data: [DONE]\n\n",
		)), nil
	}

	srv, _, _, _ := newGeminiIntegrationHarness(t, provider)
	body := `{
		"contents": [
			{"role": "user", "parts": [{"text": "Read smoke.txt"}]},
			{"role": "model", "parts": [{"functionCall": {"id": "call_00_c0vh1wgn2m4o9word6hfj01e", "name": "read_file", "args": {"Path": "/tmp/smoke.txt"}}, "thoughtSignature": "c2tpcF90aG91Z2h0X3NpZ25hdHVyZV92YWxpZGF0b3I="}]},
			{"role": "model", "parts": [{"functionResponse": {"id": "call_00_c0vh1wgn2m4o9word6hfj01e", "name": "read_file", "response": {"output": "FILE_READ_SMOKE_42"}}}]}
		]
	}`

	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:streamGenerateContent?alt=sse", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", "sk_gom_all")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "FILE_READ_SMOKE_42")
	assert.NotContains(t, rec.Body.String(), "[DONE]")
	require.Len(t, seenMessages, 3)
	assert.Equal(t, "tool", seenMessages[2].Role)
	assert.Equal(t, "call_00_c0vh1wgn2m4o9word6hfj01e", seenMessages[2].ToolCallID)
}
