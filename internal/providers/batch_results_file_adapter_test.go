package providers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchBatchResultsFromOutputFile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/batches/batch_1":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"batch_1","status":"completed","output_file_id":"file_1","endpoint":"/v1/chat/completions"}`))
		case "/files/file_1/content":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(
				`{"custom_id":"ok-1","response":{"status_code":200,"url":"/v1/chat/completions","body":{"id":"resp-1","model":"gpt-4o-mini","usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}}}` + "\n" +
					`{"custom_id":"err-1","error":{"type":"invalid_request_error","message":"bad request"}}`,
			))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := llmclient.NewWithHTTPClient(server.Client(), llmclient.DefaultConfig("openai", server.URL), nil)
	resp, err := FetchBatchResultsFromOutputFile(context.Background(), client, "openai", "batch_1")
	require.NoError(t, err)
	require.Equal(t, "batch_1", resp.BatchID)
	require.Len(t, resp.Data, 2)
	require.Equal(t, 200, resp.Data[0].StatusCode)
	require.Equal(t, "gpt-4o-mini", resp.Data[0].Model, "unexpected first row: %+v", resp.Data[0])
	require.NotNil(t, resp.Data[1].Error)
	require.Equal(t, "invalid_request_error", resp.Data[1].Error.Type, "unexpected error row: %+v", resp.Data[1])
}

func TestFetchBatchResultsFromOutputFilePending(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/batches/batch_2" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"batch_2","status":"in_progress"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client := llmclient.NewWithHTTPClient(server.Client(), llmclient.DefaultConfig("openai", server.URL), nil)
	_, err := FetchBatchResultsFromOutputFile(context.Background(), client, "openai", "batch_2")
	require.Error(t, err)

	var gwErr *core.GatewayError
	require.ErrorAs(t, err, &gwErr)
	require.Equal(t, http.StatusConflict, gwErr.HTTPStatusCode())
}

func TestFetchBatchResultsFromOpenAICompatibleEndpoints_ReturnsProviderErrorOnNilBatchResponse(t *testing.T) {
	tests := []struct {
		name      string
		response  *llmclient.Response
		wantError string
	}{
		{
			name:      "nil response",
			response:  nil,
			wantError: "provider returned empty batch response",
		},
		{
			name:      "nil body",
			response:  &llmclient.Response{StatusCode: http.StatusOK, Body: nil},
			wantError: "provider returned empty batch response",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := fetchBatchResultsFromOpenAICompatibleEndpoints(
				context.Background(),
				"openai",
				"batch_1",
				"",
				func(context.Context, llmclient.Request) (*llmclient.Response, error) {
					return tt.response, nil
				},
				func(context.Context, llmclient.Request) (*http.Response, error) {
					t.Fatal("unexpected passthrough call")
					return nil, nil
				},
			)
			require.Error(t, err)

			var gwErr *core.GatewayError
			require.ErrorAs(t, err, &gwErr)
			require.Equal(t, core.ErrorTypeProvider, gwErr.Type)
			require.Contains(t, gwErr.Message, tt.wantError)
		})
	}
}

func TestFetchBatchResultsFromSeparateErrorFile(t *testing.T) {
	const success = `{"custom_id":"ok","response":{"status_code":200,"body":{"id":"resp-1","model":"gpt-4o-mini","usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}},"error":null}`
	const failure = `{"custom_id":"bad","response":null,"error":{"code":"batch_expired","message":"request expired"}}`
	tests := []struct {
		name        string
		metadata    string
		outputBody  string
		errorStatus int
		errorBody   string
		wantIDs     []string
		wantPaths   []string
		wantStatus  int
	}{
		{"separate files", `{"status":"completed","output_file_id":"output","error_file_id":"errors","endpoint":"/v1/responses"}`, success, 200, failure, []string{"ok", "bad"}, []string{"/batches/batch_1", "/files/output/content", "/files/errors/content"}, 0},
		{"failed items only", `{"status":"completed","output_file_id":null,"error_file_id":"errors","endpoint":"/v1/responses"}`, "", 200, failure, []string{"bad"}, []string{"/batches/batch_1", "/files/errors/content"}, 0},
		{"expired batch", `{"status":"expired","output_file_id":"output","error_file_id":"errors","endpoint":"/v1/responses"}`, success, 200, failure, []string{"ok", "bad"}, []string{"/batches/batch_1", "/files/output/content", "/files/errors/content"}, 0},
		{"same file reference", `{"status":"completed","output_file_id":"output","error_file_id":"output","endpoint":"/v1/responses"}`, success + "\n" + failure, 200, "", []string{"ok", "bad"}, []string{"/batches/batch_1", "/files/output/content"}, 0},
		{"output only", `{"status":"completed","output_file_id":"output","error_file_id":null,"endpoint":"/v1/responses"}`, success, 200, "", []string{"ok"}, []string{"/batches/batch_1", "/files/output/content"}, 0},
		{"pending error file", `{"status":"in_progress","error_file_id":"errors","endpoint":"/v1/responses"}`, "", 200, failure, nil, []string{"/batches/batch_1"}, http.StatusConflict},
		{"missing both", `{"status":"completed"}`, "", 200, "", nil, []string{"/batches/batch_1"}, http.StatusBadGateway},
		{"error file download failure", `{"status":"completed","output_file_id":"output","error_file_id":"errors","endpoint":"/v1/responses"}`, success, 404, `{"error":{"message":"not found"}}`, nil, []string{"/batches/batch_1", "/files/output/content", "/files/errors/content"}, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			paths := []string{}
			routes := map[string]http.HandlerFunc{
				"/batches/batch_1": func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tt.metadata)
				},
				"/files/output/content": func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/jsonl")
					_, _ = io.WriteString(w, tt.outputBody)
				},
				"/files/errors/content": func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/jsonl")
					w.WriteHeader(tt.errorStatus)
					_, _ = io.WriteString(w, tt.errorBody)
				},
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				paths = append(paths, r.URL.Path)
				mu.Unlock()
				if handle := routes[r.URL.Path]; handle != nil {
					handle(w, r)
				} else {
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			client := llmclient.NewWithHTTPClient(server.Client(), llmclient.DefaultConfig("openai", server.URL), nil)
			result, err := FetchBatchResultsFromOutputFile(context.Background(), client, "openai", "batch_1")
			mu.Lock()
			actualPaths := append([]string(nil), paths...)
			mu.Unlock()
			assert.Equal(t, tt.wantPaths, actualPaths)
			if tt.wantStatus != 0 {
				require.Error(t, err)
				require.Nil(t, result)
				var gwErr *core.GatewayError
				require.ErrorAs(t, err, &gwErr)
				require.Equal(t, tt.wantStatus, gwErr.HTTPStatusCode())
				return
			}
			require.NoError(t, err)
			require.Equal(t, "batch_1", result.BatchID)
			require.Len(t, result.Data, len(tt.wantIDs))
			for i, id := range tt.wantIDs {
				item := result.Data[i]
				require.Equal(t, id, item.CustomID)
				require.Equal(t, i, item.Index)
				require.Equal(t, "/v1/responses", item.URL)
				require.Equal(t, "openai", item.Provider)
				if id == "bad" {
					require.NotNil(t, item.Error)
					require.Equal(t, "batch_expired", item.Error.Type)
					require.Equal(t, "request expired", item.Error.Message)
					require.Equal(t, http.StatusBadRequest, item.StatusCode)
				} else {
					require.Equal(t, "gpt-4o-mini", item.Model)
					require.Equal(t, http.StatusOK, item.StatusCode)
					require.Nil(t, item.Error)
					require.NotNil(t, item.Response)
				}
			}
		})
	}
}
