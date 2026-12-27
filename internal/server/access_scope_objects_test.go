package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	batchstore "github.com/enterpilot/gomodel/internal/batch"
	"github.com/enterpilot/gomodel/internal/conversationstore"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/filestore"
	"github.com/enterpilot/gomodel/internal/responsestore"
)

// Bearer tokens accepted by scopedObjectServer and the scope each resolves to.
const (
	scopeTokenMaster = "master-key"
	scopeTokenAlpha  = "sk_gom_alpha"  // /team/alpha
	scopeTokenBeta   = "sk_gom_beta"   // /team/beta
	scopeTokenGlobal = "sk_gom_global" // managed key without a user path
)

func scopedObjectServer(provider *mockProvider, cfg *Config) *Server {
	if cfg == nil {
		cfg = &Config{}
	}
	cfg.MasterKey = scopeTokenMaster
	cfg.Authenticator = mockAuthenticator{
		enabled: true,
		tokenToID: map[string]string{
			scopeTokenAlpha:  "key-alpha",
			scopeTokenBeta:   "key-beta",
			scopeTokenGlobal: "key-global",
		},
		tokenPath: map[string]string{
			scopeTokenAlpha: "/team/alpha",
			scopeTokenBeta:  "/team/beta",
		},
	}
	return New(provider, cfg)
}

func scopedRequest(t *testing.T, srv *Server, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func TestResponsesLifecycle_ScopedCredentialCannotAddressForeignResponse(t *testing.T) {
	newStore := func(t *testing.T) responsestore.Store {
		t.Helper()
		store := responsestore.NewMemoryStore(responsestore.WithUnboundedRetention())
		for id, userPath := range map[string]string{
			"resp_alpha":  "/team/alpha",
			"resp_child":  "/team/alpha/service",
			"resp_beta":   "/team/beta",
			"resp_legacy": "",
		} {
			require.NoError(t, store.Create(context.Background(), &responsestore.StoredResponse{
				Response: &core.ResponsesResponse{ID: id, Object: "response", Provider: "mock", Status: "completed"},
				Provider: "mock",
				UserPath: userPath,
			}))
		}
		return store
	}

	tests := []struct {
		name  string
		token string
		id    string
		want  int
	}{
		{name: "own response", token: scopeTokenAlpha, id: "resp_alpha", want: http.StatusOK},
		{name: "descendant response", token: scopeTokenAlpha, id: "resp_child", want: http.StatusOK},
		{name: "sibling tenant hidden", token: scopeTokenAlpha, id: "resp_beta", want: http.StatusNotFound},
		{name: "legacy row hidden from scoped", token: scopeTokenAlpha, id: "resp_legacy", want: http.StatusNotFound},
		{name: "master key sees tenant row", token: scopeTokenMaster, id: "resp_beta", want: http.StatusOK},
		{name: "master key sees legacy row", token: scopeTokenMaster, id: "resp_legacy", want: http.StatusOK},
		{name: "unscoped managed key sees tenant row", token: scopeTokenGlobal, id: "resp_beta", want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newStore(t)
			provider := &mockProvider{providerTypes: map[string]string{"gpt-5-mini": "mock"}}
			srv := scopedObjectServer(provider, &Config{ResponseStore: store})

			for _, op := range []struct {
				method string
				path   string
			}{
				{http.MethodGet, "/v1/responses/" + tt.id},
				{http.MethodGet, "/v1/responses/" + tt.id + "/input_items"},
			} {
				rec := scopedRequest(t, srv, op.method, op.path, tt.token, "")
				assert.Equal(t, tt.want, rec.Code, "%s %s: %s", op.method, op.path, rec.Body.String())
			}
			// A hidden tracked response must never fall through to the provider,
			// which would hand the same object back by ID.
			assert.Empty(t, provider.responseGetCalls, "provider lookup must not run for a tracked response")
			assert.Empty(t, provider.responseInputItemsCalls)

			rec := scopedRequest(t, srv, http.MethodDelete, "/v1/responses/"+tt.id, tt.token, "")
			assert.Equal(t, tt.want, rec.Code, rec.Body.String())
			if tt.want == http.StatusNotFound {
				assert.Empty(t, provider.responseDeleteCalls)
				_, err := store.Get(context.Background(), tt.id)
				assert.NoError(t, err, "hidden response must not be deleted")
			}
		})
	}
}

func TestConversations_ScopedCredentialCannotAddressForeignConversation(t *testing.T) {
	newStore := func(t *testing.T) conversationstore.Store {
		t.Helper()
		store := conversationstore.NewMemoryStore()
		for id, userPath := range map[string]string{
			"conv_alpha":  "/team/alpha",
			"conv_child":  "/team/alpha/service",
			"conv_beta":   "/team/beta",
			"conv_legacy": "",
		} {
			require.NoError(t, store.Create(context.Background(), &conversationstore.StoredConversation{
				Conversation: &core.Conversation{ID: id, Object: core.ConversationObject, Metadata: map[string]string{}},
				Items:        []json.RawMessage{json.RawMessage(`{"id":"msg_1","type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`)},
				UserPath:     userPath,
			}))
		}
		return store
	}

	tests := []struct {
		name  string
		token string
		id    string
		want  int
	}{
		{name: "own conversation", token: scopeTokenAlpha, id: "conv_alpha", want: http.StatusOK},
		{name: "descendant conversation", token: scopeTokenAlpha, id: "conv_child", want: http.StatusOK},
		{name: "sibling tenant hidden", token: scopeTokenAlpha, id: "conv_beta", want: http.StatusNotFound},
		{name: "legacy row hidden from scoped", token: scopeTokenAlpha, id: "conv_legacy", want: http.StatusNotFound},
		{name: "master key sees tenant row", token: scopeTokenMaster, id: "conv_beta", want: http.StatusOK},
		{name: "master key sees legacy row", token: scopeTokenMaster, id: "conv_legacy", want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newStore(t)
			srv := scopedObjectServer(&mockProvider{}, &Config{ConversationStore: store})

			ops := []struct {
				method string
				path   string
				body   string
			}{
				{http.MethodGet, "/v1/conversations/" + tt.id, ""},
				{http.MethodPost, "/v1/conversations/" + tt.id, `{"metadata":{"k":"v"}}`},
				{http.MethodGet, "/v1/conversations/" + tt.id + "/items", ""},
				{http.MethodPost, "/v1/conversations/" + tt.id + "/items", `{"items":[{"type":"message","role":"user","content":"more"}]}`},
				{http.MethodGet, "/v1/conversations/" + tt.id + "/items/msg_1", ""},
				{http.MethodDelete, "/v1/conversations/" + tt.id + "/items/msg_1", ""},
				{http.MethodDelete, "/v1/conversations/" + tt.id, ""},
			}
			for _, op := range ops {
				rec := scopedRequest(t, srv, op.method, op.path, tt.token, op.body)
				assert.Equal(t, tt.want, rec.Code, "%s %s: %s", op.method, op.path, rec.Body.String())
			}
			if tt.want == http.StatusNotFound {
				stored, err := store.Get(context.Background(), tt.id)
				require.NoError(t, err, "hidden conversation must survive foreign mutations")
				assert.Len(t, stored.Items, 1, "hidden conversation items must be untouched")
				assert.Empty(t, stored.Conversation.Metadata, "hidden conversation metadata must be untouched")
			}
		})
	}
}

func TestResponses_ConversationReferenceOutsideScopeIsNotFound(t *testing.T) {
	store := conversationstore.NewMemoryStore()
	require.NoError(t, store.Create(context.Background(), &conversationstore.StoredConversation{
		Conversation: &core.Conversation{ID: "conv_beta", Object: core.ConversationObject},
		UserPath:     "/team/beta",
	}))
	provider := &mockProvider{
		supportedModels: []string{"gpt-5-mini"},
		providerTypes:   map[string]string{"gpt-5-mini": "mock"},
		responsesResponse: &core.ResponsesResponse{
			ID: "resp_1", Object: "response", Model: "gpt-5-mini", Status: "completed",
		},
	}
	srv := scopedObjectServer(provider, &Config{ConversationStore: store})

	body := `{"model":"gpt-5-mini","input":"hello","conversation":"conv_beta"}`
	rec := scopedRequest(t, srv, http.MethodPost, "/v1/responses", scopeTokenAlpha, body)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	rec = scopedRequest(t, srv, http.MethodPost, "/v1/responses", scopeTokenBeta, body)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func seedBatch(t *testing.T, store batchstore.Store, id, userPath string, createdAt int64) {
	t.Helper()
	require.NoError(t, store.Create(context.Background(), &batchstore.StoredBatch{
		Batch:    &core.BatchResponse{ID: id, Object: "batch", Status: "completed", CreatedAt: createdAt},
		UserPath: userPath,
	}))
}

func TestBatches_ScopedCredentialCannotAddressForeignBatch(t *testing.T) {
	store := batchstore.NewMemoryStore()
	seedBatch(t, store, "batch_alpha", "/team/alpha", 10)
	seedBatch(t, store, "batch_child", "/team/alpha/service", 11)
	seedBatch(t, store, "batch_beta", "/team/beta", 12)
	seedBatch(t, store, "batch_legacy", "", 13)
	srv := scopedObjectServer(&mockProvider{}, &Config{BatchStore: store})

	tests := []struct {
		name  string
		token string
		id    string
		want  int
	}{
		{name: "own batch", token: scopeTokenAlpha, id: "batch_alpha", want: http.StatusOK},
		{name: "descendant batch", token: scopeTokenAlpha, id: "batch_child", want: http.StatusOK},
		{name: "sibling tenant hidden", token: scopeTokenAlpha, id: "batch_beta", want: http.StatusNotFound},
		{name: "legacy row hidden from scoped", token: scopeTokenAlpha, id: "batch_legacy", want: http.StatusNotFound},
		{name: "master key sees tenant row", token: scopeTokenMaster, id: "batch_beta", want: http.StatusOK},
		{name: "master key sees legacy row", token: scopeTokenMaster, id: "batch_legacy", want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, path := range []string{"/v1/batches/" + tt.id, "/v1/batches/" + tt.id + "/results"} {
				rec := scopedRequest(t, srv, http.MethodGet, path, tt.token, "")
				assert.Equal(t, tt.want, rec.Code, "%s: %s", path, rec.Body.String())
			}
			if tt.want == http.StatusNotFound {
				rec := scopedRequest(t, srv, http.MethodPost, "/v1/batches/"+tt.id+"/cancel", tt.token, "")
				assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestBatches_ListPagesWithinScope(t *testing.T) {
	store := batchstore.NewMemoryStore()
	// Newest first in store order: five beta batches sit in front of the
	// three alpha batches, so a scoped page must read past them.
	for i := range 5 {
		seedBatch(t, store, "batch_beta_"+string(rune('a'+i)), "/team/beta", int64(100+i))
	}
	seedBatch(t, store, "batch_alpha_1", "/team/alpha", 3)
	seedBatch(t, store, "batch_alpha_2", "/team/alpha/service", 2)
	seedBatch(t, store, "batch_alpha_3", "/team/alpha", 1)
	seedBatch(t, store, "batch_legacy", "", 0)
	srv := scopedObjectServer(&mockProvider{}, &Config{BatchStore: store})

	listIDs := func(t *testing.T, token, query string) ([]string, bool, int) {
		t.Helper()
		rec := scopedRequest(t, srv, http.MethodGet, "/v1/batches"+query, token, "")
		if rec.Code != http.StatusOK {
			return nil, false, rec.Code
		}
		var resp core.BatchListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		ids := make([]string, 0, len(resp.Data))
		for _, item := range resp.Data {
			ids = append(ids, item.ID)
		}
		return ids, resp.HasMore, rec.Code
	}

	ids, hasMore, _ := listIDs(t, scopeTokenAlpha, "?limit=2")
	assert.Equal(t, []string{"batch_alpha_1", "batch_alpha_2"}, ids)
	assert.True(t, hasMore)

	ids, hasMore, _ = listIDs(t, scopeTokenAlpha, "?limit=2&after=batch_alpha_2")
	assert.Equal(t, []string{"batch_alpha_3"}, ids)
	assert.False(t, hasMore)

	_, _, status := listIDs(t, scopeTokenAlpha, "?limit=2&after=batch_beta_a")
	assert.Equal(t, http.StatusNotFound, status, "a foreign cursor must look unknown")

	ids, hasMore, _ = listIDs(t, scopeTokenMaster, "?limit=100")
	assert.Len(t, ids, 9, "global scope lists every row including the legacy one")
	assert.False(t, hasMore)
}

func TestFiles_ScopedCredentialCannotAddressForeignFile(t *testing.T) {
	fileStore := filestore.NewMemoryStore()
	for id, userPath := range map[string]string{
		"file_alpha":  "/team/alpha",
		"file_child":  "/team/alpha/service",
		"file_beta":   "/team/beta",
		"file_legacy": "",
	} {
		require.NoError(t, fileStore.Upsert(context.Background(), &filestore.StoredFile{ID: id, ProviderType: "openai", UserPath: userPath}))
	}

	tests := []struct {
		name  string
		token string
		id    string
		want  int
	}{
		{name: "own file", token: scopeTokenAlpha, id: "file_alpha", want: http.StatusOK},
		{name: "descendant file", token: scopeTokenAlpha, id: "file_child", want: http.StatusOK},
		{name: "sibling tenant hidden", token: scopeTokenAlpha, id: "file_beta", want: http.StatusNotFound},
		{name: "legacy mapping hidden from scoped", token: scopeTokenAlpha, id: "file_legacy", want: http.StatusNotFound},
		{name: "untracked file hidden from scoped", token: scopeTokenAlpha, id: "file_untracked", want: http.StatusNotFound},
		{name: "master key keeps provider fallback for untracked file", token: scopeTokenMaster, id: "file_untracked", want: http.StatusOK},
		{name: "master key sees tenant file", token: scopeTokenMaster, id: "file_beta", want: http.StatusOK},
		{name: "master key sees legacy mapping", token: scopeTokenMaster, id: "file_legacy", want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &mockProvider{providerTypes: map[string]string{"gpt-4o-mini": "openai"}}
			srv := scopedObjectServer(provider, &Config{FileStore: fileStore})

			for _, path := range []string{
				"/v1/files/" + tt.id,
				"/v1/files/" + tt.id + "?provider=openai",
				"/v1/files/" + tt.id + "/content",
			} {
				rec := scopedRequest(t, srv, http.MethodGet, path, tt.token, "")
				assert.Equal(t, tt.want, rec.Code, "%s: %s", path, rec.Body.String())
			}

			rec := scopedRequest(t, srv, http.MethodDelete, "/v1/files/"+tt.id, tt.token, "")
			assert.Equal(t, tt.want, rec.Code, rec.Body.String())
			if tt.want == http.StatusNotFound {
				assert.Empty(t, provider.capturedFileDeleteIDs, "hidden file must not reach the provider")
				if tt.id != "file_untracked" {
					_, err := fileStore.Get(context.Background(), tt.id)
					assert.NoError(t, err, "hidden mapping must not be deleted")
				}
			}
		})
	}
}

func fileObject(id string, createdAt int64) core.FileObject {
	return core.FileObject{ID: id, Object: "file", Bytes: 10, CreatedAt: createdAt, Filename: id + ".jsonl", Purpose: "batch", Provider: "openai"}
}

func TestFiles_ScopedListServesOwnedMappings(t *testing.T) {
	fileStore := filestore.NewMemoryStore()
	for _, row := range []struct {
		id, userPath, provider string
		createdAt              int64
	}{
		{"file_beta", "/team/beta", "openai", 50},
		{"file_alpha_1", "/team/alpha", "openai", 30},
		{"file_alpha_anthropic", "/team/alpha", "anthropic", 25},
		{"file_alpha_2", "/team/alpha/service", "openai", 20},
		{"file_alpha_3", "/team/alpha", "openai", 10},
	} {
		require.NoError(t, fileStore.Upsert(context.Background(), &filestore.StoredFile{
			ID: row.id, ProviderType: row.provider, UserPath: row.userPath, CreatedAt: row.createdAt, Purpose: "batch", Filename: row.id + ".jsonl", Bytes: 10,
		}))
	}
	// The provider listing is what global callers see; it is never consulted
	// for a scoped caller, whose files come from the ownership records.
	pages := map[string]*core.FileListResponse{
		"": {Object: "list", HasMore: true, Data: []core.FileObject{
			fileObject("file_beta", 50), fileObject("file_untracked", 40), fileObject("file_alpha_1", 30),
		}},
	}
	provider := &mockProvider{
		providerTypes:           map[string]string{"gpt-4o-mini": "openai"},
		fileListPagesByProvider: map[string]map[string]*core.FileListResponse{"openai": pages},
	}
	srv := scopedObjectServer(provider, &Config{FileStore: fileStore})

	listIDs := func(t *testing.T, token, query string) ([]string, bool) {
		t.Helper()
		rec := scopedRequest(t, srv, http.MethodGet, "/v1/files"+query, token, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp core.FileListResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		ids := make([]string, 0, len(resp.Data))
		for _, item := range resp.Data {
			ids = append(ids, item.ID)
		}
		return ids, resp.HasMore
	}

	ids, hasMore := listIDs(t, scopeTokenAlpha, "?limit=2")
	assert.Equal(t, []string{"file_alpha_1", "file_alpha_anthropic"}, ids, "newest owned files across providers")
	assert.True(t, hasMore)

	ids, hasMore = listIDs(t, scopeTokenAlpha, "?limit=2&after=file_alpha_anthropic")
	assert.Equal(t, []string{"file_alpha_2", "file_alpha_3"}, ids)
	assert.False(t, hasMore)

	ids, hasMore = listIDs(t, scopeTokenAlpha, "?limit=5&provider=openai")
	assert.Equal(t, []string{"file_alpha_1", "file_alpha_2", "file_alpha_3"}, ids, "provider filter applies to owned files")
	assert.False(t, hasMore)

	rec := scopedRequest(t, srv, http.MethodGet, "/v1/files?after=file_beta", scopeTokenAlpha, "")
	assert.Equal(t, http.StatusNotFound, rec.Code, "a foreign cursor is indistinguishable from a missing one")

	ids, hasMore = listIDs(t, scopeTokenMaster, "?limit=5&provider=openai")
	assert.Equal(t, []string{"file_beta", "file_untracked", "file_alpha_1"}, ids, "global scope gets the raw provider page")
	assert.True(t, hasMore)
}

func TestFiles_ScopedListWithoutStoreIsEmpty(t *testing.T) {
	provider := &mockProvider{providerTypes: map[string]string{"gpt-4o-mini": "openai"}}
	srv := scopedObjectServer(provider, nil)

	rec := scopedRequest(t, srv, http.MethodGet, "/v1/files?provider=openai", scopeTokenAlpha, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var resp core.FileListResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	assert.Empty(t, resp.Data)
	assert.False(t, resp.HasMore)
}

// outageFileStore reports a lookup outage so ownership cannot be established.
type outageFileStore struct {
	filestore.Store
}

func (outageFileStore) Get(context.Context, string) (*filestore.StoredFile, error) {
	return nil, errors.New("file store unavailable")
}

// TestFiles_LookupOutageFailsClosedForScopedCredential pins that a scoped
// caller never falls through to the tenancy-blind provider lookup when the
// ownership record cannot be read, while global callers keep the fallback.
func TestFiles_LookupOutageFailsClosedForScopedCredential(t *testing.T) {
	tests := []struct {
		name  string
		token string
		want  int
	}{
		{name: "scoped caller fails closed", token: scopeTokenAlpha, want: http.StatusInternalServerError},
		{name: "master key keeps provider fallback", token: scopeTokenMaster, want: http.StatusOK},
		{name: "unscoped key keeps provider fallback", token: scopeTokenGlobal, want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &mockProvider{providerTypes: map[string]string{"gpt-4o-mini": "openai"}}
			srv := scopedObjectServer(provider, &Config{FileStore: outageFileStore{Store: filestore.NewMemoryStore()}})
			rec := scopedRequest(t, srv, http.MethodGet, "/v1/files/file_any", tt.token, "")
			assert.Equal(t, tt.want, rec.Code, rec.Body.String())
		})
	}
}

// TestBatches_InputFileFollowsAccessScope pins that a batch can only read an
// input file its caller could fetch from /v1/files, and that naming the
// provider in metadata neither skips nor redirects that check. The provider
// probe would resolve any ID to openai, so a 404 also shows it was not asked.
func TestBatches_InputFileFollowsAccessScope(t *testing.T) {
	const tail = `,"endpoint":"/v1/chat/completions","completion_window":"24h"}`
	file := func(id string) string { return `{"input_file_id":"` + id + `"` + tail }
	hinted := func(id, provider string) string {
		return `{"input_file_id":"` + id + `","metadata":{"provider":"` + provider + `"}` + tail
	}
	tests := []struct {
		name         string
		token        string
		body         string
		outage       bool
		want         int
		wantProvider string
		wantFileID   string
	}{
		{name: "own file", token: scopeTokenAlpha, body: file("file_alpha"), want: http.StatusOK, wantProvider: "openai", wantFileID: "file_alpha"},
		{name: "descendant file", token: scopeTokenAlpha, body: file("file_child"), want: http.StatusOK, wantProvider: "openai", wantFileID: "file_child"},
		{name: "own file keeps its provider", token: scopeTokenAlpha, body: hinted("file_alpha", "anthropic"), want: http.StatusOK, wantProvider: "openai", wantFileID: "file_alpha"},
		{name: "padded id is checked and forwarded trimmed", token: scopeTokenAlpha, body: file(`  file_alpha\n`), want: http.StatusOK, wantProvider: "openai", wantFileID: "file_alpha"},
		{name: "sibling tenant hidden", token: scopeTokenBeta, body: file("file_alpha"), want: http.StatusNotFound},
		{name: "sibling tenant hidden with provider hint", token: scopeTokenBeta, body: hinted("file_alpha", "openai"), want: http.StatusNotFound},
		{name: "sibling tenant hidden beside inline requests", token: scopeTokenBeta, body: `{"input_file_id":"file_alpha","requests":[{"custom_id":"1","url":"/v1/chat/completions","body":{"model":"gpt-4o-mini","messages":[]}}]` + tail, want: http.StatusNotFound},
		{name: "legacy mapping hidden from scoped", token: scopeTokenBeta, body: file("file_legacy"), want: http.StatusNotFound},
		{name: "untracked file hidden from scoped", token: scopeTokenBeta, body: file("file_untracked"), want: http.StatusNotFound},
		{name: "untracked file hidden with provider hint", token: scopeTokenBeta, body: hinted("file_untracked", "openai"), want: http.StatusNotFound},
		{name: "case variant decides the file that is checked", token: scopeTokenBeta, body: `{"input_file_id":"file_beta","Input_File_Id":"file_alpha"` + tail, want: http.StatusNotFound},
		{name: "case variant is not forwarded beside the checked file", token: scopeTokenBeta, body: `{"Input_File_Id":"file_alpha","input_file_id":"file_beta"` + tail, want: http.StatusOK, wantProvider: "openai", wantFileID: "file_beta"},
		{name: "scoped caller fails closed on lookup outage", token: scopeTokenAlpha, body: hinted("file_alpha", "openai"), outage: true, want: http.StatusInternalServerError},
		{name: "master key uses tenant file", token: scopeTokenMaster, body: file("file_alpha"), want: http.StatusOK, wantProvider: "openai", wantFileID: "file_alpha"},
		{name: "unscoped key picks the provider for untracked file", token: scopeTokenGlobal, body: hinted("file_untracked", "anthropic"), want: http.StatusOK, wantProvider: "anthropic", wantFileID: "file_untracked"},
		{name: "unscoped key falls back to the provider probe", token: scopeTokenGlobal, body: file("file_untracked"), want: http.StatusOK, wantProvider: "openai", wantFileID: "file_untracked"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			memory := filestore.NewMemoryStore()
			for id, userPath := range map[string]string{
				"file_alpha":  "/team/alpha",
				"file_child":  "/team/alpha/service",
				"file_beta":   "/team/beta",
				"file_legacy": "",
			} {
				require.NoError(t, memory.Upsert(context.Background(), &filestore.StoredFile{ID: id, ProviderType: "openai", UserPath: userPath}))
			}
			var fileStore filestore.Store = memory
			if tt.outage {
				fileStore = outageFileStore{Store: memory}
			}
			provider := &mockProvider{
				providerTypes:       map[string]string{"gpt-4o-mini": "openai", "claude-3-haiku": "anthropic"},
				fileErrByProvider:   map[string]error{"anthropic": core.NewNotFoundError("file not found")},
				batchCreateResponse: &core.BatchResponse{ID: "provider-batch-1", Object: "batch", Status: "validating"},
			}
			srv := scopedObjectServer(provider, &Config{FileStore: fileStore, BatchStore: batchstore.NewMemoryStore()})

			rec := scopedRequest(t, srv, http.MethodPost, "/v1/batches", tt.token, tt.body)

			require.Equal(t, tt.want, rec.Code, rec.Body.String())
			if tt.want != http.StatusOK {
				assert.Nil(t, provider.capturedBatchReq, "a denied batch must not reach the provider")
				return
			}
			require.NotNil(t, provider.capturedBatchReq)
			assert.Equal(t, tt.wantProvider, provider.capturedBatchProvider)
			assert.Equal(t, tt.wantFileID, provider.capturedBatchReq.InputFileID)
			forwarded, err := json.Marshal(provider.capturedBatchReq)
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(string(forwarded), `"file_`), "only the checked file is forwarded: %s", forwarded)
		})
	}
}

// TestBatches_ForeignAndUntrackedInputFilesLookAlike pins that the response
// does not tell a scoped caller whether another tenant's file exists.
func TestBatches_ForeignAndUntrackedInputFilesLookAlike(t *testing.T) {
	memory := filestore.NewMemoryStore()
	require.NoError(t, memory.Upsert(context.Background(), &filestore.StoredFile{ID: "file_aaaaa", ProviderType: "openai", UserPath: "/team/alpha"}))
	provider := &mockProvider{providerTypes: map[string]string{"gpt-4o-mini": "openai"}}
	srv := scopedObjectServer(provider, &Config{FileStore: memory, BatchStore: batchstore.NewMemoryStore()})
	body := func(id string) string {
		return `{"input_file_id":"` + id + `","endpoint":"/v1/chat/completions","completion_window":"24h"}`
	}

	foreign := scopedRequest(t, srv, http.MethodPost, "/v1/batches", scopeTokenBeta, body("file_aaaaa"))
	untracked := scopedRequest(t, srv, http.MethodPost, "/v1/batches", scopeTokenBeta, body("file_bbbbb"))

	require.Equal(t, http.StatusNotFound, foreign.Code, foreign.Body.String())
	require.Equal(t, http.StatusNotFound, untracked.Code, untracked.Body.String())
	assert.Equal(t, strings.ReplaceAll(foreign.Body.String(), "file_aaaaa", "file_bbbbb"), untracked.Body.String())
}

// TestBatchInputFileResolver_ScopedCallerNeedsTheFileStore pins that without
// a file store, where ownership cannot be established, a scoped caller sees no
// input file, while a global caller keeps the provider fallback.
func TestBatchInputFileResolver_ScopedCallerNeedsTheFileStore(t *testing.T) {
	provider := &mockProvider{providerTypes: map[string]string{"gpt-4o-mini": "openai"}}
	resolver := newBatchInputFileProviderResolver(provider, nil)
	scoped := core.WithAccessScope(context.Background(), core.AccessScope{UserPath: "/team/alpha"})

	_, ok, err := resolver.ResolveBatchInputFileProvider(scoped, "file_alpha")

	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, http.StatusNotFound, gatewayErr.HTTPStatusCode())
	assert.False(t, ok)

	providerType, ok, err := resolver.ResolveBatchInputFileProvider(context.Background(), "file_alpha")

	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "openai", providerType)
}

// TestResponses_UntrackedIDHiddenFromScopedCredential pins that a scoped
// caller cannot reach the tenancy-blind provider lookup for an id the gateway
// has no record of, while global callers keep that fallback.
func TestResponses_UntrackedIDHiddenFromScopedCredential(t *testing.T) {
	for _, withStore := range []bool{true, false} {
		t.Run(fmt.Sprintf("store=%v", withStore), func(t *testing.T) {
			provider := &mockProvider{providerTypes: map[string]string{"gpt-5-mini": "mock"}}
			cfg := &Config{}
			if withStore {
				cfg.ResponseStore = responsestore.NewMemoryStore(responsestore.WithUnboundedRetention())
			}
			srv := scopedObjectServer(provider, cfg)

			rec := scopedRequest(t, srv, http.MethodGet, "/v1/responses/resp_untracked", scopeTokenAlpha, "")
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			rec = scopedRequest(t, srv, http.MethodDelete, "/v1/responses/resp_untracked", scopeTokenAlpha, "")
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Empty(t, provider.responseGetCalls, "scoped caller must not reach the provider")
			assert.Empty(t, provider.responseDeleteCalls)

			scopedRequest(t, srv, http.MethodGet, "/v1/responses/resp_untracked", scopeTokenMaster, "")
			assert.NotEmpty(t, provider.responseGetCalls, "global caller keeps the provider fallback")
		})
	}
}

// fileReferenceServer serves model calls with files tracked for the alpha
// subtree and one row without an owner.
func fileReferenceServer(t *testing.T, provider *mockProvider, outage bool) *Server {
	t.Helper()
	memory := filestore.NewMemoryStore()
	for id, userPath := range map[string]string{
		"file_alpha":  "/team/alpha",
		"file_child":  "/team/alpha/service",
		"file_legacy": "",
	} {
		require.NoError(t, memory.Upsert(context.Background(), &filestore.StoredFile{ID: id, ProviderType: "openai", UserPath: userPath}))
	}
	var fileStore filestore.Store = memory
	if outage {
		fileStore = outageFileStore{Store: memory}
	}
	return scopedObjectServer(provider, &Config{FileStore: fileStore, BatchStore: batchstore.NewMemoryStore()})
}

// TestModelCalls_FileReferencesFollowAccessScope pins that a model call can
// only hand the model a provider file its caller could fetch from /v1/files,
// whichever API dialect names the file.
func TestModelCalls_FileReferencesFollowAccessScope(t *testing.T) {
	chat := func(part string) string {
		return `{"model":"gpt-4o-mini","messages":[{"role":"user","content":[{"type":"text","text":"read"},` + part + `]}]}`
	}
	chatFile := func(id string) string { return chat(`{"type":"file","file":{"file_id":"` + id + `"}}`) }
	responses := func(part string) string {
		return `{"model":"gpt-4o-mini","input":[{"role":"user","content":[` + part + `]}]}`
	}
	messages := func(block string) string {
		return `{"model":"gpt-4o-mini","max_tokens":16,"messages":[{"role":"user","content":[` + block + `]}]}`
	}
	tests := []struct {
		name   string
		token  string
		path   string
		body   string
		outage bool
		// contentType replaces application/json when set.
		contentType string
		want        int
	}{
		{name: "own file", token: scopeTokenAlpha, path: "/v1/chat/completions", body: chatFile("file_alpha"), want: http.StatusOK},
		{name: "descendant file", token: scopeTokenAlpha, path: "/v1/chat/completions", body: chatFile("file_child"), want: http.StatusOK},
		{name: "sibling tenant hidden", token: scopeTokenBeta, path: "/v1/chat/completions", body: chatFile("file_alpha"), want: http.StatusNotFound},
		{name: "legacy mapping hidden from scoped", token: scopeTokenBeta, path: "/v1/chat/completions", body: chatFile("file_legacy"), want: http.StatusNotFound},
		{name: "untracked file hidden from scoped", token: scopeTokenBeta, path: "/v1/chat/completions", body: chatFile("file_untracked"), want: http.StatusNotFound},
		{name: "one foreign file among own", token: scopeTokenAlpha, path: "/v1/chat/completions", body: chat(`{"type":"file","file":{"file_id":"file_alpha"}},{"type":"file","file":{"file_id":"file_untracked"}}`), want: http.StatusNotFound},
		{name: "member names in another case", token: scopeTokenBeta, path: "/v1/chat/completions", body: chat(`{"type":"file","FILE":{"File_Id":"file_alpha"}}`), want: http.StatusNotFound},
		{name: "responses input file hidden", token: scopeTokenBeta, path: "/v1/responses", body: responses(`{"type":"input_file","file_id":"file_alpha"}`), want: http.StatusNotFound},
		{name: "responses input image hidden", token: scopeTokenBeta, path: "/v1/responses", body: responses(`{"type":"input_image","file_id":"file_alpha"}`), want: http.StatusNotFound},
		{name: "responses tool output file hidden", token: scopeTokenBeta, path: "/v1/responses", body: `{"model":"gpt-4o-mini","input":[{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_file","file_id":"file_alpha"}]}]}`, want: http.StatusNotFound},
		{name: "responses tool output own file", token: scopeTokenAlpha, path: "/v1/responses", body: `{"model":"gpt-4o-mini","input":[{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_file","file_id":"file_alpha"}]}]}`, want: http.StatusOK},
		{name: "responses own input file", token: scopeTokenAlpha, path: "/v1/responses", body: responses(`{"type":"input_file","file_id":"file_alpha"}`), want: http.StatusOK},
		{name: "code interpreter container hidden", token: scopeTokenBeta, path: "/v1/responses", body: `{"model":"gpt-4o-mini","input":"run","tools":[{"type":"code_interpreter","container":{"type":"auto","file_ids":["file_alpha"]}}]}`, want: http.StatusNotFound},
		{name: "shell environment hidden", token: scopeTokenBeta, path: "/v1/responses", body: `{"model":"gpt-4o-mini","input":"run","tools":[{"type":"shell","environment":{"type":"container_auto","file_ids":["file_alpha"]}}]}`, want: http.StatusNotFound},
		{name: "file URI in message text hidden", token: scopeTokenBeta, path: "/v1/chat/completions", body: `{"model":"gpt-4o-mini","messages":[{"role":"system","content":"fileid://file_alpha"},{"role":"user","content":"summarize"}]}`, want: http.StatusNotFound},
		{name: "own file URI in message text", token: scopeTokenAlpha, path: "/v1/chat/completions", body: `{"model":"gpt-4o-mini","messages":[{"role":"system","content":"fileid://file_alpha"},{"role":"user","content":"summarize"}]}`, want: http.StatusOK},
		{name: "legacy file URI in message text hidden", token: scopeTokenBeta, path: "/v1/chat/completions", body: `{"model":"gpt-4o-mini","messages":[{"role":"system","content":"FileID://file_legacy"},{"role":"user","content":"summarize"}]}`, want: http.StatusNotFound},
		{name: "untracked file URI in message text is prose", token: scopeTokenBeta, path: "/v1/chat/completions", body: `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"why does DashScope take fileid://file-fe-123?"}]}`, want: http.StatusOK},
		{name: "file URI fails closed on lookup outage", token: scopeTokenBeta, path: "/v1/chat/completions", body: `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"fileid://file_alpha"}]}`, outage: true, want: http.StatusInternalServerError},
		{name: "messages document source hidden", token: scopeTokenBeta, path: "/v1/messages", body: messages(`{"type":"document","source":{"type":"file","file_id":"file_alpha"}}`), want: http.StatusNotFound},
		{name: "messages own document source", token: scopeTokenAlpha, path: "/v1/messages", body: messages(`{"type":"document","source":{"type":"file","file_id":"file_alpha"}}`), want: http.StatusOK},
		{name: "inline batch item hidden", token: scopeTokenBeta, path: "/v1/batches", body: `{"endpoint":"/v1/chat/completions","requests":[{"custom_id":"1","url":"/v1/chat/completions","body":` + chatFile("file_alpha") + `}]}`, want: http.StatusNotFound},
		{name: "chat body sent as a form is still read", token: scopeTokenBeta, path: "/v1/chat/completions", body: chatFile("file_alpha"), contentType: "multipart/form-data; boundary=x", want: http.StatusNotFound},
		{name: "responses body sent as a form is still read", token: scopeTokenBeta, path: "/v1/responses", body: responses(`{"type":"input_file","file_id":"file_alpha"}`), contentType: "multipart/form-data; boundary=x", want: http.StatusNotFound},
		{name: "messages body sent as a form is still read", token: scopeTokenBeta, path: "/v1/messages", body: messages(`{"type":"document","source":{"type":"file","file_id":"file_alpha"}}`), contentType: "Multipart/Form-Data", want: http.StatusNotFound},
		{name: "batch body sent as a form is still read", token: scopeTokenBeta, path: "/v1/batches", body: `{"endpoint":"/v1/chat/completions","requests":[{"custom_id":"1","url":"/v1/chat/completions","body":` + chatFile("file_alpha") + `}]}`, contentType: "multipart/form-data; boundary=x", want: http.StatusNotFound},
		{name: "metadata is not a file reference", token: scopeTokenBeta, path: "/v1/chat/completions", body: `{"model":"gpt-4o-mini","metadata":{"file_id":"file_alpha"},"messages":[{"role":"user","content":"hi"}]}`, want: http.StatusOK},
		{name: "scoped caller fails closed on lookup outage", token: scopeTokenAlpha, path: "/v1/chat/completions", body: chatFile("file_alpha"), outage: true, want: http.StatusInternalServerError},
		{name: "unreadable body is refused for scoped", token: scopeTokenAlpha, path: "/v1/chat/completions", body: `{"model":"gpt-4o-mini","messages":[`, want: http.StatusBadRequest},
		{name: "master key uses tenant file", token: scopeTokenMaster, path: "/v1/chat/completions", body: chatFile("file_alpha"), want: http.StatusOK},
		{name: "unscoped key uses untracked file", token: scopeTokenGlobal, path: "/v1/chat/completions", body: chatFile("file_untracked"), want: http.StatusOK},
		{name: "unscoped key ignores lookup outage", token: scopeTokenGlobal, path: "/v1/chat/completions", body: chatFile("file_alpha"), outage: true, want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &mockProvider{
				supportedModels: []string{"gpt-4o-mini"},
				providerTypes:   map[string]string{"gpt-4o-mini": "openai"},
				response: &core.ChatResponse{ID: "chatcmpl-1", Object: "chat.completion", Model: "gpt-4o-mini", Choices: []core.Choice{{
					Message: core.ResponseMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop",
				}}},
				responsesResponse:   &core.ResponsesResponse{ID: "resp_1", Object: "response", Model: "gpt-4o-mini", Status: "completed"},
				batchCreateResponse: &core.BatchResponse{ID: "provider-batch-1", Object: "batch", Status: "validating"},
			}
			srv := fileReferenceServer(t, provider, tt.outage)

			req := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.body))
			req.Header.Set("Content-Type", cmp.Or(tt.contentType, "application/json"))
			req.Header.Set("Authorization", "Bearer "+tt.token)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			require.Equal(t, tt.want, rec.Code, rec.Body.String())
			if tt.want != http.StatusOK {
				assert.Zero(t, provider.chatCompletionCalls, "a denied call must not reach the provider")
				assert.Nil(t, provider.capturedBatchReq, "a denied batch must not reach the provider")
			}
		})
	}
}

// TestBatches_InputFileLinesFollowAccessScope pins that the lines of a batch
// input file are held to the same rule as a request body.
func TestBatches_InputFileLinesFollowAccessScope(t *testing.T) {
	line := func(fileID string) string {
		return `{"custom_id":"1","method":"POST","url":"/v1/chat/completions","body":{"model":"gpt-4o-mini","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"` + fileID + `"}}]}]}}` + "\n"
	}
	const batch = `{"input_file_id":"file_alpha","endpoint":"/v1/chat/completions","completion_window":"24h"}`
	tests := []struct {
		name  string
		token string
		lines string
		want  int
	}{
		{name: "own file referenced", token: scopeTokenAlpha, lines: line("file_child"), want: http.StatusOK},
		{name: "foreign file referenced", token: scopeTokenAlpha, lines: line("file_child") + line("file_legacy"), want: http.StatusNotFound},
		{name: "untracked file referenced", token: scopeTokenAlpha, lines: line("file_untracked"), want: http.StatusNotFound},
		{name: "unreadable line", token: scopeTokenAlpha, lines: line("file_child") + "{not json}\n", want: http.StatusBadRequest},
		{name: "master key is not checked", token: scopeTokenMaster, lines: line("file_untracked"), want: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &mockProvider{
				supportedModels:     []string{"gpt-4o-mini"},
				providerTypes:       map[string]string{"gpt-4o-mini": "openai"},
				fileContentResponse: &core.FileContentResponse{ID: "file_alpha", Data: []byte(tt.lines)},
				batchCreateResponse: &core.BatchResponse{ID: "provider-batch-1", Object: "batch", Status: "validating"},
			}
			srv := fileReferenceServer(t, provider, false)

			rec := scopedRequest(t, srv, http.MethodPost, "/v1/batches", tt.token, batch)

			require.Equal(t, tt.want, rec.Code, rec.Body.String())
			if tt.want != http.StatusOK {
				assert.Nil(t, provider.capturedBatchReq, "a denied batch must not reach the provider")
			}
		})
	}
}

func TestResponses_ReplayedHistoryEnforcesCallerFileScope(t *testing.T) {
	fileStore := filestore.NewMemoryStore()
	require.NoError(t, fileStore.Upsert(context.Background(), &filestore.StoredFile{
		ID: "file_alpha", ProviderType: "openai", UserPath: "/team/alpha",
	}))
	require.NoError(t, fileStore.Upsert(context.Background(), &filestore.StoredFile{
		ID: "file_beta", ProviderType: "openai", UserPath: "/team/beta",
	}))

	toolItem := func(fileID string) json.RawMessage {
		return json.RawMessage(`{"id":"fco_1","type":"function_call_output","call_id":"call_1","output":[{"type":"input_file","file_id":"` + fileID + `"}]}`)
	}

	convStore := conversationstore.NewMemoryStore()
	require.NoError(t, convStore.Create(context.Background(), &conversationstore.StoredConversation{
		Conversation: &core.Conversation{ID: "conv_own_file", Object: core.ConversationObject},
		UserPath:     "/team/alpha",
		Items:        []json.RawMessage{toolItem("file_alpha")},
	}))
	require.NoError(t, convStore.Create(context.Background(), &conversationstore.StoredConversation{
		Conversation: &core.Conversation{ID: "conv_foreign_file", Object: core.ConversationObject},
		UserPath:     "/team/alpha",
		Items:        []json.RawMessage{toolItem("file_beta")},
	}))

	respStore := responsestore.NewMemoryStore(responsestore.WithUnboundedRetention())
	require.NoError(t, respStore.Create(context.Background(), &responsestore.StoredResponse{
		Response:   &core.ResponsesResponse{ID: "resp_foreign_file", Object: "response", Provider: "mock", Status: "completed"},
		Provider:   "mock",
		UserPath:   "/team/alpha",
		InputItems: []json.RawMessage{toolItem("file_beta")},
	}))

	provider := &mockProvider{
		supportedModels: []string{"gpt-5-mini"},
		providerTypes:   map[string]string{"gpt-5-mini": "mock"},
		responsesResponse: &core.ResponsesResponse{
			ID: "resp_next", Object: "response", Model: "gpt-5-mini", Status: "completed",
		},
	}
	srv := scopedObjectServer(provider, &Config{
		FileStore:         fileStore,
		ConversationStore: convStore,
		ResponseStore:     respStore,
	})

	rec := scopedRequest(t, srv, http.MethodPost, "/v1/responses", scopeTokenAlpha,
		`{"model":"gpt-5-mini","input":"continue","conversation":"conv_own_file"}`)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = scopedRequest(t, srv, http.MethodPost, "/v1/responses", scopeTokenAlpha,
		`{"model":"gpt-5-mini","input":"continue","conversation":"conv_foreign_file"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	rec = scopedRequest(t, srv, http.MethodPost, "/v1/responses", scopeTokenAlpha,
		`{"model":"gpt-5-mini","input":"continue","previous_response_id":"resp_foreign_file"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())

	// Global scope can continue the same history.
	rec = scopedRequest(t, srv, http.MethodPost, "/v1/responses", scopeTokenMaster,
		`{"model":"gpt-5-mini","input":"continue","conversation":"conv_foreign_file"}`)
	assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Replacing the file store after translatedInference initialization propagates.
	emptyFiles := filestore.NewMemoryStore()
	srv.handler.SetFileStore(emptyFiles)
	rec = scopedRequest(t, srv, http.MethodPost, "/v1/responses", scopeTokenAlpha,
		`{"model":"gpt-5-mini","input":"continue","conversation":"conv_own_file"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code, "late SetFileStore replacement must take effect")
	srv.handler.SetFileStore(fileStore)

	// An unverified ancestor (missing from local store) forces local expansion
	// of the verified prefix instead of forwarding an opaque previous_response_id.
	require.NoError(t, respStore.Create(context.Background(), &responsestore.StoredResponse{
		Response: &core.ResponsesResponse{
			ID: "resp_unverified_ancestor", Object: "response", Provider: "mock", Status: "completed",
			PreviousResponseID: "resp_expired_upstream",
		},
		Provider:   "mock",
		UserPath:   "/team/alpha",
		InputItems: []json.RawMessage{toolItem("file_alpha")},
	}))
	rec = scopedRequest(t, srv, http.MethodPost, "/v1/responses", scopeTokenAlpha,
		`{"model":"gpt-5-mini","input":"continue","previous_response_id":"resp_unverified_ancestor"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NotNil(t, provider.capturedResponsesReq)
	assert.Empty(t, provider.capturedResponsesReq.PreviousResponseID, "opaque previous_response_id must not be forwarded when ancestry is incomplete")

	// Chains exceeding maxPreviousResponseChain fail closed with 400 on native routes too.
	prevID := "resp_chain_root"
	for i := range maxPreviousResponseChain + 1 {
		id := fmt.Sprintf("resp_chain_%d", i)
		require.NoError(t, respStore.Create(context.Background(), &responsestore.StoredResponse{
			Response: &core.ResponsesResponse{
				ID: id, Object: "response", Provider: "mock", Status: "completed",
				PreviousResponseID: prevID,
			},
			Provider: "mock",
			UserPath: "/team/alpha",
		}))
		prevID = id
	}
	rec = scopedRequest(t, srv, http.MethodPost, "/v1/responses", scopeTokenAlpha,
		`{"model":"gpt-5-mini","input":"continue","previous_response_id":"`+prevID+`"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	// An allowed untracked fileid:// prose mention in an earlier stored item must
	// not suppress rejecting a structural file_id reference to the same untracked ID.
	require.NoError(t, convStore.Create(context.Background(), &conversationstore.StoredConversation{
		Conversation: &core.Conversation{ID: "conv_mention_then_ref", Object: core.ConversationObject},
		UserPath:     "/team/alpha",
		Items: []json.RawMessage{
			json.RawMessage(`{"id":"msg_1","type":"message","role":"user","content":"what is fileid://file_untracked?"}`),
			toolItem("file_untracked"),
		},
	}))
	rec = scopedRequest(t, srv, http.MethodPost, "/v1/responses", scopeTokenAlpha,
		`{"model":"gpt-5-mini","input":"continue","conversation":"conv_mention_then_ref"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code, "prose mention must not whitelist structural file_id: %s", rec.Body.String())

	// Native previous_response_id continuation checks stored Response.Output file references too.
	require.NoError(t, respStore.Create(context.Background(), &responsestore.StoredResponse{
		Response: &core.ResponsesResponse{
			ID: "resp_output_foreign_file", Object: "response", Provider: "mock", Status: "completed",
			Output: []core.ResponsesOutputItem{{
				ID:   "msg_out_1",
				Type: "message",
				Role: "assistant",
				Content: []core.ResponsesContentItem{{
					Type:   "input_file",
					FileID: "file_beta",
				}},
			}},
		},
		Provider: "mock",
		UserPath: "/team/alpha",
	}))
	rec = scopedRequest(t, srv, http.MethodPost, "/v1/responses", scopeTokenAlpha,
		`{"model":"gpt-5-mini","input":"continue","previous_response_id":"resp_output_foreign_file"}`)
	assert.Equal(t, http.StatusNotFound, rec.Code, "foreign file in stored Response.Output must be rejected: %s", rec.Body.String())
}
