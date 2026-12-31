package sidehop

import (
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatCompatibleContract(t *testing.T) {
	providertest.AssertChatCompatible(t, providertest.ChatCompatible{
		Registration:   Registration,
		Type:           "sidehop",
		DefaultBaseURL: "https://api.sidehop.com/v1",
		New: func(apiKey, baseURL string, client *http.Client, hooks llmclient.Hooks) core.Provider {
			opts := providertest.Options(hooks)
			opts.HTTPClient = client
			return New(providers.ProviderConfig{APIKey: apiKey, BaseURL: baseURL}, opts)
		},
	})
}

func TestFilesUseOpenAIRoutes(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK,
		`{"id":"file-1","object":"file","purpose":"batch","filename":"requests.jsonl","bytes":2,"deleted":true}`)
	provider := newTestProvider(server.URL + "/v1")
	ctx := t.Context()

	file, err := provider.CreateFile(ctx, &core.FileCreateRequest{Purpose: "batch", Filename: "requests.jsonl", Content: []byte("{}")})
	require.NoError(t, err)
	assert.Equal(t, "file-1", file.ID)
	assert.Equal(t, "sidehop", file.Provider)
	assertSent(t, capture.Last(t), http.MethodPost, "/v1/files")

	_, err = provider.ListFiles(ctx, "batch", 0, "")
	require.NoError(t, err)
	assertSent(t, capture.Last(t), http.MethodGet, "/v1/files")

	_, err = provider.GetFile(ctx, "file-1")
	require.NoError(t, err)
	assertSent(t, capture.Last(t), http.MethodGet, "/v1/files/file-1")

	_, err = provider.GetFileContent(ctx, "file-1")
	require.NoError(t, err)
	assertSent(t, capture.Last(t), http.MethodGet, "/v1/files/file-1/content")

	deleted, err := provider.DeleteFile(ctx, "file-1")
	require.NoError(t, err)
	assert.True(t, deleted.Deleted)
	assertSent(t, capture.Last(t), http.MethodDelete, "/v1/files/file-1")
}

func TestBatchesUseOpenAIRoutes(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK,
		`{"id":"batch_1","object":"batch","endpoint":"/v1/chat/completions","status":"in_progress","input_file_id":"file-1","completion_window":"24h","created_at":1798000000,"request_counts":{"total":2,"completed":1,"failed":0}}`)
	provider := newTestProvider(server.URL + "/v1")
	ctx := t.Context()

	created, err := provider.CreateBatch(ctx, &core.BatchRequest{
		InputFileID:      "file-1",
		Endpoint:         "/v1/chat/completions",
		CompletionWindow: "24h",
	})
	require.NoError(t, err)
	assert.Equal(t, "batch_1", created.ProviderBatchID)
	sent := capture.Last(t)
	assertSent(t, sent, http.MethodPost, "/v1/batches")
	assert.Equal(t, "file-1", sent.JSON(t)["input_file_id"])

	got, err := provider.GetBatch(ctx, "batch_1")
	require.NoError(t, err)
	assert.Equal(t, "in_progress", got.Status)
	assert.Equal(t, core.BatchRequestCounts{Total: 2, Completed: 1}, got.RequestCounts)
	assertSent(t, capture.Last(t), http.MethodGet, "/v1/batches/batch_1")

	_, err = provider.ListBatches(ctx, 0, "")
	require.NoError(t, err)
	assertSent(t, capture.Last(t), http.MethodGet, "/v1/batches")

	_, err = provider.CancelBatch(ctx, "batch_1")
	require.NoError(t, err)
	assertSent(t, capture.Last(t), http.MethodPost, "/v1/batches/batch_1/cancel")
}

func TestCreateBatchReturnsUpstreamError(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusBadRequest, `{"error":{"message":"invalid batch"}}`)
	_, err := newTestProvider(server.URL).CreateBatch(t.Context(), &core.BatchRequest{InputFileID: "file-1"})
	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, http.StatusBadRequest, gatewayErr.StatusCode)
}

func TestDoesNotAdvertiseAudio(t *testing.T) {
	provider := any(newTestProvider(""))
	assert.NotImplements(t, (*core.AudioProvider)(nil), provider)
	assert.NotImplements(t, (*core.AudioVoicesProvider)(nil), provider)
}

func assertSent(t *testing.T, sent providertest.Recorded, method, path string) {
	t.Helper()
	assert.Equal(t, method, sent.Method)
	assert.Equal(t, path, sent.Path)
	assert.Equal(t, "Bearer test-key", sent.Header.Get("Authorization"))
}

func newTestProvider(baseURL string) *Provider {
	return New(providers.ProviderConfig{APIKey: "test-key", BaseURL: baseURL}, providertest.Options(llmclient.Hooks{})).(*Provider)
}

func TestListModelsKeepsCatalogDetails(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{"object":"list","data":[
		{"id":"deepseek-v4.1-flash-1214-uncensored","object":"model","created":1797206400,"owned_by":"DeepSeek",
		 "context_length":1000000,"pricing":{"input":0.12,"cached_input":0.009,"output":0.51,"unit":"USD per 1M tokens"},
		 "batch":{"pricing":{"input":0.06,"output":0.255,"unit":"USD per 1M tokens"}},
		 "endpoint":"/v1/chat/completions","capabilities":{"tool_calls":true,"streaming":true}},
		{"id":"venice-uncensored-1.2","object":"model","owned_by":"Venice",
		 "endpoint":"/v1/chat/completions","capabilities":{"tool_calls":false,"streaming":true}},
		{"id":"jev-1.14","endpoint":"/v1/decisions","pricing":{"input":0.04,"output":0}},
		{"id":" ","endpoint":"/v1/chat/completions"},
		{"id":"plain"}
	]}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL + "/v1"}, providers.ProviderOptions{})
	list, err := provider.ListModels(t.Context())
	require.NoError(t, err)
	sent := capture.Last(t)
	assert.Equal(t, "/v1/models", sent.Path)
	assert.Equal(t, "Bearer test-key", sent.Header.Get("Authorization"))

	require.Len(t, list.Data, 3)
	full := list.Data[0]
	assert.Equal(t, "deepseek-v4.1-flash-1214-uncensored", full.ID)
	assert.Equal(t, "DeepSeek", full.OwnedBy)
	assert.Equal(t, int64(1797206400), full.Created)
	require.NotNil(t, full.Metadata)
	assert.Equal(t, []string{"chat"}, full.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, full.Metadata.Categories)
	assert.Equal(t, new(1000000), full.Metadata.ContextWindow)
	assert.Equal(t, map[string]bool{"function_calling": true, "streaming": true}, full.Metadata.Capabilities)
	assert.Equal(t, &core.ModelPricing{
		Currency:           "USD",
		InputPerMtok:       new(0.12),
		CachedInputPerMtok: new(0.009),
		OutputPerMtok:      new(0.51),
		BatchInputPerMtok:  new(0.06),
		BatchOutputPerMtok: new(0.255),
	}, full.Metadata.Pricing)

	noTools := list.Data[1]
	assert.Equal(t, "venice-uncensored-1.2", noTools.ID)
	require.NotNil(t, noTools.Metadata)
	assert.Equal(t, map[string]bool{"function_calling": false, "streaming": true}, noTools.Metadata.Capabilities)
	assert.Nil(t, noTools.Metadata.Pricing)

	plain := list.Data[2]
	assert.Equal(t, "plain", plain.ID)
	assert.Equal(t, "model", plain.Object)
	require.NotNil(t, plain.Metadata)
	assert.Nil(t, plain.Metadata.ContextWindow)
	assert.Nil(t, plain.Metadata.Capabilities)
}

func TestListModelsReturnsUpstreamError(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusUnauthorized, `{"error":{"message":"invalid key"}}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providertest.Options(llmclient.Hooks{}))
	_, err := provider.ListModels(t.Context())
	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, http.StatusUnauthorized, gatewayErr.StatusCode)
}

func TestListModelsMarksMissingEndpoint(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusNotFound, `{"error":{"message":"not found"}}`)
	provider := New(providers.ProviderConfig{APIKey: "test-key", BaseURL: server.URL}, providertest.Options(llmclient.Hooks{}))
	_, err := provider.ListModels(t.Context())
	assert.ErrorIs(t, err, core.ErrModelListingUnsupported)
}
