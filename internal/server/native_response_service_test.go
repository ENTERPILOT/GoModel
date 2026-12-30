package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/enterpilot/gomodel/internal/responsestore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponsesUtilityRoutesRejectNullBody(t *testing.T) {
	provider := &mockProvider{
		supportedModels: []string{"gpt-5-mini"},
		providerTypes: map[string]string{
			"gpt-5-mini": "mock",
		},
	}
	srv := New(provider, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses/input_tokens", strings.NewReader("null"))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Empty(t, provider.capturedResponseUtilityReqs)
}

func TestCancelResponseNormalizesNativeResponse(t *testing.T) {
	provider := &mockProvider{
		providerTypes: map[string]string{
			"gpt-5-mini": "mock",
		},
		responseCancelResponse: &core.ResponsesResponse{
			ID:       "provider_resp",
			Provider: "upstream",
			Status:   "cancelled",
		},
	}
	srv := New(provider, nil)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses/resp_gateway/cancel?provider=mock", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	resp := echotest.Decode[core.ResponsesResponse](t, rec)
	require.Equal(t, "resp_gateway", resp.ID)
	require.Equal(t, "response", resp.Object)
	require.Equal(t, "mock", resp.Provider)
}

func TestCancelStoredResponseNormalizesPersistedResponse(t *testing.T) {
	store := responsestore.NewMemoryStore(responsestore.WithUnboundedRetention())
	err := store.Create(context.Background(), &responsestore.StoredResponse{
		Response:           &core.ResponsesResponse{ID: "resp_gateway", Object: "response", Provider: "mock"},
		Provider:           "mock",
		ProviderResponseID: "provider_resp",
	})
	require.NoError(t, err)

	provider := &mockProvider{
		responseCancelResponse: &core.ResponsesResponse{
			ID:       "provider_resp",
			Provider: "upstream",
			Status:   "cancelled",
		},
	}
	srv := New(provider, &Config{ResponseStore: store})

	req := httptest.NewRequest(http.MethodPost, "/v1/responses/resp_gateway/cancel", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	resp := echotest.Decode[core.ResponsesResponse](t, rec)
	require.Equal(t, "resp_gateway", resp.ID)
	require.Equal(t, "response", resp.Object)
	require.Equal(t, "mock", resp.Provider)

	stored, err := store.Get(context.Background(), "resp_gateway")
	require.NoError(t, err)
	require.Equal(t, "resp_gateway", stored.Response.ID)
	require.Equal(t, "response", stored.Response.Object)
	require.Equal(t, "mock", stored.Response.Provider)
}

func TestGetStoredResponseRefreshesNonTerminalSnapshot(t *testing.T) {
	store := responsestore.NewMemoryStore(responsestore.WithUnboundedRetention())
	err := store.Create(context.Background(), &responsestore.StoredResponse{
		Response:           &core.ResponsesResponse{ID: "resp_gateway", Object: "response", Provider: "mock", Status: "queued"},
		Provider:           "mock",
		ProviderResponseID: "provider_resp",
	})
	require.NoError(t, err)

	provider := &mockProvider{
		responseGetResponse: &core.ResponsesResponse{
			ID:       "provider_resp",
			Object:   "response",
			Provider: "upstream",
			Status:   "completed",
			Output: []core.ResponsesOutputItem{
				{ID: "msg_1", Type: "message", Role: "assistant"},
			},
		},
	}
	srv := New(provider, &Config{ResponseStore: store})

	req := httptest.NewRequest(http.MethodGet, "/v1/responses/resp_gateway", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	resp := echotest.Decode[core.ResponsesResponse](t, rec)
	require.Equal(t, "completed", resp.Status)
	require.Equal(t, "resp_gateway", resp.ID)
	require.Equal(t, "response", resp.Object)
	require.Equal(t, "mock", resp.Provider)
	require.Len(t, provider.responseGetCalls, 1)
	require.Equal(t, "provider_resp", provider.responseGetCalls[0].id)

	stored, err := store.Get(context.Background(), "resp_gateway")
	require.NoError(t, err)
	require.Equal(t, "completed", stored.Response.Status)
	require.Equal(t, "resp_gateway", stored.Response.ID)
}

func TestGetStoredResponseKeepsTerminalSnapshot(t *testing.T) {
	store := responsestore.NewMemoryStore(responsestore.WithUnboundedRetention())
	err := store.Create(context.Background(), &responsestore.StoredResponse{
		Response:           &core.ResponsesResponse{ID: "resp_gateway", Object: "response", Provider: "mock", Status: "completed"},
		Provider:           "mock",
		ProviderResponseID: "provider_resp",
	})
	require.NoError(t, err)

	provider := &mockProvider{}
	srv := New(provider, &Config{ResponseStore: store})

	req := httptest.NewRequest(http.MethodGet, "/v1/responses/resp_gateway", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Empty(t, provider.responseGetCalls)
}

func TestGetStoredResponseKeepsConcurrentCancellation(t *testing.T) {
	store := responsestore.NewMemoryStore(responsestore.WithUnboundedRetention())
	err := store.Create(context.Background(), &responsestore.StoredResponse{
		Response:           &core.ResponsesResponse{ID: "resp_gateway", Object: "response", Provider: "mock", Status: "queued"},
		Provider:           "mock",
		ProviderResponseID: "provider_resp",
	})
	require.NoError(t, err)

	provider := &mockProvider{
		responseGetResponse: &core.ResponsesResponse{ID: "provider_resp", Object: "response", Status: "completed"},
	}
	// A cancel lands while the provider lookup is in flight.
	provider.responseGetHook = func() {
		updateErr := store.Update(context.Background(), &responsestore.StoredResponse{
			Response:           &core.ResponsesResponse{ID: "resp_gateway", Object: "response", Provider: "mock", Status: "cancelled"},
			Provider:           "mock",
			ProviderResponseID: "provider_resp",
		})
		assert.NoError(t, updateErr)
	}
	srv := New(provider, &Config{ResponseStore: store})

	req := httptest.NewRequest(http.MethodGet, "/v1/responses/resp_gateway", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	resp := echotest.Decode[core.ResponsesResponse](t, rec)
	require.Equal(t, "cancelled", resp.Status)

	stored, err := store.Get(context.Background(), "resp_gateway")
	require.NoError(t, err)
	require.Equal(t, "cancelled", stored.Response.Status)
}

func TestGetStoredResponseServesSnapshotWhenRefreshFails(t *testing.T) {
	tests := []struct {
		name         string
		lifecycleErr error
	}{
		{name: "unsupported operation", lifecycleErr: unsupportedResponseOperation("native response retrieval is not available for this provider")},
		{name: "not found upstream", lifecycleErr: core.NewNotFoundError("response not found")},
		{name: "unexpected provider error", lifecycleErr: errors.New("refresh failed")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := responsestore.NewMemoryStore(responsestore.WithUnboundedRetention())
			err := store.Create(context.Background(), &responsestore.StoredResponse{
				Response:           &core.ResponsesResponse{ID: "resp_gateway", Object: "response", Provider: "mock", Status: "in_progress"},
				Provider:           "mock",
				ProviderResponseID: "provider_resp",
			})
			require.NoError(t, err)

			provider := &mockProvider{responseLifecycleErr: tt.lifecycleErr}
			srv := New(provider, &Config{ResponseStore: store})

			req := httptest.NewRequest(http.MethodGet, "/v1/responses/resp_gateway", nil)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			resp := echotest.Decode[core.ResponsesResponse](t, rec)
			require.Equal(t, "in_progress", resp.Status)
			require.Equal(t, "resp_gateway", resp.ID)

			stored, err := store.Get(context.Background(), "resp_gateway")
			require.NoError(t, err)
			require.Equal(t, "in_progress", stored.Response.Status)
		})
	}
}

func TestResponseLifecycleRoutesIgnoreJSONBody(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		body   string
		want   int
	}{
		{name: "cancel empty object", method: http.MethodPost, path: "/v1/responses/resp_gateway/cancel?provider=mock", body: `{}`, want: http.StatusOK},
		{name: "cancel unrelated field", method: http.MethodPost, path: "/v1/responses/resp_gateway/cancel?provider=mock", body: `{"foo":1}`, want: http.StatusOK},
		{name: "retrieve with body", method: http.MethodGet, path: "/v1/responses/resp_gateway?provider=mock", body: `{}`, want: http.StatusOK},
		{name: "input items with body", method: http.MethodGet, path: "/v1/responses/resp_gateway/input_items?provider=mock", body: `{}`, want: http.StatusOK},
		{name: "delete with body", method: http.MethodDelete, path: "/v1/responses/resp_gateway?provider=mock", body: `{}`, want: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &mockProvider{}
			srv := New(provider, nil)

			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			require.Equal(t, tt.want, rec.Code, rec.Body.String())
		})
	}
}

func TestNativeResponseByProviderWrapsContextCancellation(t *testing.T) {
	provider := &mockProvider{
		providerTypes: map[string]string{
			"gpt-5-mini": "mock",
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := nativeResponseByProvider[*core.ResponsesResponse](ctx, provider, "", func(context.Context, core.NativeResponseLifecycleRoutableProvider, string) (*core.ResponsesResponse, error) {
		t.Fatal("provider call should not run after context cancellation")
		return nil, nil
	})

	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	require.Equal(t, http.StatusRequestTimeout, gatewayErr.HTTPStatusCode())
}

func TestIsUnsupportedNativeResponseErrorUsesCode(t *testing.T) {
	require.True(t, isUnsupportedNativeResponseError(unsupportedResponseOperation("response compaction is not supported")))

	messageOnly := core.NewInvalidRequestErrorWithStatus(http.StatusNotImplemented, "response compaction is not supported", nil)
	require.False(t, isUnsupportedNativeResponseError(messageOnly))
}

func TestPaginateStoredResponseInputItemsSelectsOrderedWindow(t *testing.T) {
	items := []json.RawMessage{
		json.RawMessage(`{"id":"item_1"}`),
		json.RawMessage(`{"id":"item_2"}`),
		json.RawMessage(`{"id":"item_3"}`),
		json.RawMessage(`{"id":"item_4"}`),
		json.RawMessage(`{"id":"item_5"}`),
	}

	resp := paginateStoredResponseInputItems(items, core.ResponseInputItemsParams{
		Order: "desc",
		After: "item_4",
		Limit: 2,
	})

	require.True(t, resp.HasMore)
	require.Equal(t, "item_3", resp.FirstID)
	require.Equal(t, "item_2", resp.LastID)
	require.Equal(t, "item_3", responseInputItemID(resp.Data[0]))
	require.Equal(t, "item_2", responseInputItemID(resp.Data[1]))

	items[2][len(`{"id":"item_`)] = 'x'
	require.Len(t, resp.Data, 2)
	require.Equal(t, "item_3", responseInputItemID(resp.Data[0]))
}

func TestGetStoredResponseWaitsForPendingSnapshotInScope(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := responsestore.NewMemoryStore(responsestore.WithUnboundedRetention())
		provider := &mockProvider{}
		srv := New(provider, &Config{ResponseStore: store})

		done := srv.handler.translatedInference().trackPendingSnapshot("resp_pending", "/tenant-b")

		// Foreign tenant must not block on /tenant-b's pending snapshot write.
		foreignReq := httptest.NewRequest(http.MethodGet, "/v1/responses/resp_pending", nil)
		foreignReq = foreignReq.WithContext(core.WithAccessScope(foreignReq.Context(), core.AccessScope{UserPath: "/tenant-a"}))
		foreignRec := httptest.NewRecorder()
		srv.ServeHTTP(foreignRec, foreignReq)
		assert.Equal(t, http.StatusNotFound, foreignRec.Code)

		// Owning tenant waits for the background snapshot write to finish.
		ownerReq := httptest.NewRequest(http.MethodGet, "/v1/responses/resp_pending", nil)
		ownerReq = ownerReq.WithContext(core.WithAccessScope(ownerReq.Context(), core.AccessScope{UserPath: "/tenant-b"}))
		ownerRec := httptest.NewRecorder()
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			srv.ServeHTTP(ownerRec, ownerReq)
		}()

		synctest.Wait()
		select {
		case <-finished:
			require.FailNow(t, "owning tenant returned before pending snapshot landed")
		default:
		}

		require.NoError(t, store.Create(context.Background(), &responsestore.StoredResponse{
			Response:     &core.ResponsesResponse{ID: "resp_pending", Object: "response", Provider: "openai-eu", Status: "completed"},
			Provider:     "openai",
			ProviderName: "openai-eu",
			UserPath:     "/tenant-b",
		}))
		srv.handler.translatedInference().finishPendingSnapshot("resp_pending", done)

		<-finished
		require.Equal(t, http.StatusOK, ownerRec.Code, ownerRec.Body.String())
		got := echotest.Decode[core.ResponsesResponse](t, ownerRec)
		assert.Equal(t, "resp_pending", got.ID)
		assert.Equal(t, "openai-eu", got.Provider)
	})
}

func TestLifecyclePreservesConfiguredProviderInstanceName(t *testing.T) {
	store := responsestore.NewMemoryStore(responsestore.WithUnboundedRetention())
	require.NoError(t, store.Create(context.Background(), &responsestore.StoredResponse{
		Response:           &core.ResponsesResponse{ID: "resp_bg", Object: "response", Provider: "openai-eu", Status: "queued"},
		Provider:           "openai",
		ProviderName:       "openai-eu",
		ProviderResponseID: "provider_resp",
	}))

	provider := &mockProvider{
		responseGetResponse: &core.ResponsesResponse{
			ID:       "provider_resp",
			Object:   "response",
			Provider: "openai",
			Status:   "completed",
		},
		responseCancelResponse: &core.ResponsesResponse{
			ID:       "provider_resp",
			Object:   "response",
			Provider: "openai",
			Status:   "cancelled",
		},
	}
	srv := New(provider, &Config{ResponseStore: store})

	getRec := httptest.NewRecorder()
	srv.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/v1/responses/resp_bg", nil))
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	refreshed := echotest.Decode[core.ResponsesResponse](t, getRec)
	assert.Equal(t, "openai-eu", refreshed.Provider)
	require.Len(t, provider.responseGetCalls, 1)
	assert.Equal(t, "openai-eu", provider.responseGetCalls[0].provider)

	cancelRec := httptest.NewRecorder()
	srv.ServeHTTP(cancelRec, httptest.NewRequest(http.MethodPost, "/v1/responses/resp_bg/cancel", nil))
	require.Equal(t, http.StatusOK, cancelRec.Code, cancelRec.Body.String())
	cancelled := echotest.Decode[core.ResponsesResponse](t, cancelRec)
	assert.Equal(t, "openai-eu", cancelled.Provider)
	require.Len(t, provider.responseCancelCalls, 1)
	assert.Equal(t, "openai-eu", provider.responseCancelCalls[0].provider)
}

func TestLifecycleLegacyTypeOnlyRecordRoutesToTypeAccountWhenShadowedByInstanceName(t *testing.T) {
	newAccount := func(t *testing.T) (string, *providertest.Capture) {
		t.Helper()
		srv, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
			"/models": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"gpt-5-mini","object":"model"}]}`))
			},
			"/responses/up_legacy": func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodDelete {
					_, _ = w.Write([]byte(`{"id":"up_legacy","object":"response","deleted":true}`))
					return
				}
				_, _ = w.Write([]byte(`{"id":"up_legacy","object":"response","status":"completed","output":[]}`))
			},
			"/responses/up_legacy/cancel": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"up_legacy","object":"response","status":"cancelled","output":[]}`))
			},
			"/responses/up_named": func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodDelete {
					_, _ = w.Write([]byte(`{"id":"up_named","object":"response","deleted":true}`))
					return
				}
				_, _ = w.Write([]byte(`{"id":"up_named","object":"response","status":"completed","output":[]}`))
			},
		})
		return srv.URL, capture
	}

	typeAccountURL, typeAccountCapture := newAccount(t)
	shadowAccountURL, shadowAccountCapture := newAccount(t)
	opts := providertest.Options(llmclient.Hooks{})

	reg := providers.NewModelRegistry()
	// Account 1 owns provider type "openai" under instance name "openai_primary".
	reg.RegisterProviderWithNameAndType(
		openai.New(providers.ProviderConfig{APIKey: "k-type", BaseURL: typeAccountURL}, opts),
		"openai_primary",
		"openai",
	)
	// Account 2 has instance name "openai" (shadowing the "openai" provider type)
	// under a distinct provider type "custom_openai".
	reg.RegisterProviderWithNameAndType(
		openai.New(providers.ProviderConfig{APIKey: "k-shadow", BaseURL: shadowAccountURL}, opts),
		"openai",
		"custom_openai",
	)
	require.NoError(t, reg.Initialize(context.Background()))
	router, err := providers.NewRouter(reg)
	require.NoError(t, err)

	store := responsestore.NewMemoryStore(responsestore.WithUnboundedRetention())
	// Legacy stored record: ProviderName is empty, Provider carries type "openai".
	require.NoError(t, store.Create(context.Background(), &responsestore.StoredResponse{
		Response:           &core.ResponsesResponse{ID: "resp_legacy", Object: "response", Provider: "openai", Status: "queued"},
		Provider:           "openai",
		ProviderResponseID: "up_legacy",
	}))
	// Modern stored record: ProviderName explicitly names the "openai" instance.
	require.NoError(t, store.Create(context.Background(), &responsestore.StoredResponse{
		Response:           &core.ResponsesResponse{ID: "resp_named", Object: "response", Provider: "openai", Status: "queued"},
		Provider:           "custom_openai",
		ProviderName:       "openai",
		ProviderResponseID: "up_named",
	}))

	srv := New(router, &Config{ResponseStore: store})

	// Refresh, cancel, and delete on the legacy record must all hit Account 1 (type "openai"),
	// never Account 2 (instance named "openai").
	for _, call := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/responses/resp_legacy"},
		{http.MethodPost, "/v1/responses/resp_legacy/cancel"},
		{http.MethodDelete, "/v1/responses/resp_legacy"},
	} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(call.method, call.path, nil))
		require.Equal(t, http.StatusOK, rec.Code, "%s %s: %s", call.method, call.path, rec.Body.String())
	}
	// 1 /models init + 3 lifecycle calls on Account 1; only 1 /models init on Account 2.
	assert.Len(t, typeAccountCapture.All(), 4)
	assert.Len(t, shadowAccountCapture.All(), 1, "legacy type-only record must never dispatch to shadowing instance account")

	// Tracked record with ProviderName="openai" must dispatch to Account 2.
	namedRec := httptest.NewRecorder()
	srv.ServeHTTP(namedRec, httptest.NewRequest(http.MethodGet, "/v1/responses/resp_named", nil))
	require.Equal(t, http.StatusOK, namedRec.Code, namedRec.Body.String())
	assert.Len(t, shadowAccountCapture.All(), 2)
}
