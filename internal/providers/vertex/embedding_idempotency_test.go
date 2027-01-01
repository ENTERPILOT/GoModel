package vertex

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmbeddingBatchesDoNotReuseCallerIdempotencyKey(t *testing.T) {
	for _, size := range []int{maxEmbeddingInstances, maxEmbeddingInstances + 1, maxEmbeddingInstances * 2} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			// Model an upstream or proxy that replays the cached response for a
			// repeated Idempotency-Key rather than recomputing a different body.
			var mu sync.Mutex
			cache := map[string][]byte{}
			server, capture := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
				var body vertexEmbeddingPredictRequest
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				key := r.Header.Get(core.IdempotencyKeyHeader)
				mu.Lock()
				defer mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if cached := cache[key]; key != "" && cached != nil {
					_, _ = w.Write(cached)
					return
				}
				predictions := make([]map[string]any, 0, len(body.Instances))
				for _, instance := range body.Instances {
					n, err := strconv.Atoi(strings.TrimPrefix(instance.Content, "input-"))
					if err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
					predictions = append(predictions, map[string]any{
						"embeddings": map[string]any{
							"values":     []float64{float64(n)},
							"statistics": map[string]any{"token_count": 1},
						},
					})
				}
				payload, err := json.Marshal(map[string]any{"predictions": predictions})
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				if key != "" {
					cache[key] = payload
				}
				_, _ = w.Write(payload)
			})

			cfg := testConfig()
			cfg.BaseURL = server.URL + nativeBasePath
			provider := newProvider(cfg, providers.ProviderOptions{}, authedTestClient(server.Client()), true)

			inputs := make([]string, size)
			for i := range inputs {
				inputs[i] = "input-" + strconv.Itoa(i)
			}
			ctx := core.WithIdempotencyKey(t.Context(), "caller-embedding-key")
			resp, err := provider.Embeddings(ctx, &core.EmbeddingRequest{
				Model: "text-embedding-005",
				Input: inputs,
			})
			keys := make([]string, 0, len(capture.All()))
			for _, sent := range capture.All() {
				keys = append(keys, sent.Header.Get(core.IdempotencyKeyHeader))
			}
			if size <= maxEmbeddingInstances {
				assert.Equal(t, []string{"caller-embedding-key"}, keys)
			} else {
				assert.Equal(t, []string{"", ""}, keys)
			}
			require.NoError(t, err)
			require.Len(t, resp.Data, size)
			for i, data := range resp.Data {
				assert.Equal(t, i, data.Index)
				assert.Equal(t, "["+strconv.Itoa(i)+"]", string(data.Embedding))
			}
			assert.Equal(t, size, resp.Usage.PromptTokens)
			assert.Equal(t, size, resp.Usage.TotalTokens)
			assert.Equal(t, "caller-embedding-key", core.IdempotencyKey(ctx))
		})
	}
}
