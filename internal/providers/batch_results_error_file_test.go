package providers_test

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/enterpilot/gomodel/internal/anthropicapi"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
			server, capture := providertest.RouteServer(t, routes)
			client := llmclient.NewWithHTTPClient(server.Client(), llmclient.DefaultConfig("openai", server.URL), nil)
			result, err := providers.FetchBatchResultsFromOutputFile(context.Background(), client, "openai", "batch_1")
			var actualPaths []string
			for _, req := range capture.All() {
				actualPaths = append(actualPaths, req.Path)
				assert.Equal(t, http.MethodGet, req.Method)
			}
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

// A successful HTTP status is not sufficient if the advertised body is truncated.
// Exercise the actual HTTP client and scanner rather than a successful download mock.
func TestFetchBatchResultsTruncatedFile(t *testing.T) {
	const success = `{"custom_id":"ok","response":{"status_code":200,"body":{"model":"gpt-4o-mini"}}}` + "\n"
	const failure = `{"custom_id":"bad","error":{"code":"batch_expired","message":"request expired"}}` + "\n"
	for _, broken := range []string{"output", "errors"} {
		t.Run(broken, func(t *testing.T) {
			file := func(id, body string) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/jsonl")
					if id == broken {
						w.Header().Set("Content-Length", strconv.Itoa(len(body)+100))
					}
					_, _ = io.WriteString(w, body)
				}
			}
			server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
				"/batches/batch_1": func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"status":"completed","output_file_id":"output","error_file_id":"errors","endpoint":"/v1/chat/completions"}`)
				},
				"/files/output/content": file("output", success),
				"/files/errors/content": file("errors", failure),
			})
			client := llmclient.NewWithHTTPClient(server.Client(), llmclient.DefaultConfig("openai", server.URL), nil)
			result, err := providers.FetchBatchResultsFromOutputFile(context.Background(), client, "openai", "batch_1")
			require.Error(t, err)
			require.Nil(t, result)
			var gwErr *core.GatewayError
			require.ErrorAs(t, err, &gwErr)
			require.Equal(t, http.StatusBadGateway, gwErr.HTTPStatusCode())
			require.ErrorContains(t, err, "failed to parse batch output file")
			require.Equal(t, "/files/"+broken+"/content", capture.Last(t).Path)
		})
	}
}

// OpenAI uses batch_expired for an item that did not run before expiration.
// The OpenAI-compatible response retains that native code, but the Messages
// renderer must emit its dedicated expired outcome.
func TestSeparateBatchErrorFileAnthropicExpiration(t *testing.T) {
	server, _ := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/batches/batch_1": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"expired","error_file_id":"errors","endpoint":"/v1/chat/completions"}`)
		},
		"/files/errors/content": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"custom_id":"late","error":{"code":"batch_expired","message":"expired"}}`)
		},
	})
	client := llmclient.NewWithHTTPClient(server.Client(), llmclient.DefaultConfig("openai", server.URL), nil)
	result, err := providers.FetchBatchResultsFromOutputFile(context.Background(), client, "openai", "batch_1")
	require.NoError(t, err)
	require.Len(t, result.Data, 1)
	require.Equal(t, "batch_expired", result.Data[0].Error.Type)
	payload, err := anthropicapi.EncodeBatchResults(result)
	require.NoError(t, err)
	assert.JSONEq(t, `{"custom_id":"late","result":{"type":"expired"}}`, string(payload))
}
