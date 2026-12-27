package bailian

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmbeddingBatchesDoNotReuseCallerIdempotencyKey(t *testing.T) {
	for _, size := range []int{10, 11, 20} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			// Model a local upstream that replays the response for a repeated
			// idempotency key rather than recomputing a different request body.
			var mu sync.Mutex
			cache := map[string][]byte{}
			server, capture := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Input []string `json:"input"`
				}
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
				data := make([]map[string]any, len(body.Input))
				for i, input := range body.Input {
					// Distinct input text lengths give distinct embeddings.
					data[i] = map[string]any{"object": "embedding", "index": i, "embedding": []float64{float64(len(input))}}
				}
				payload, err := json.Marshal(map[string]any{
					"object": "list", "model": "text-embedding-v4", "data": data,
					"usage": map[string]int{"prompt_tokens": len(data), "total_tokens": len(data)},
				})
				if err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				if key != "" {
					cache[key] = payload
				}
				_, _ = w.Write(payload)
			})

			inputs := make([]any, size)
			for i := range inputs {
				inputs[i] = fmt.Sprintf("%0*d", i+1, 1)
			}
			request := &core.EmbeddingRequest{Model: "text-embedding-v4", Input: inputs}
			ctx := core.WithIdempotencyKey(t.Context(), "caller-embedding-key")
			response, err := newTestProvider(server.URL).Embeddings(ctx, request)
			keys := make([]string, 0, len(capture.All()))
			for _, sent := range capture.All() {
				keys = append(keys, sent.Header.Get(core.IdempotencyKeyHeader))
			}
			if size <= maxEmbedBatchSize {
				assert.Equal(t, []string{"caller-embedding-key"}, keys)
			} else {
				assert.Equal(t, []string{"", ""}, keys)
			}
			require.NoError(t, err)
			require.Len(t, response.Data, size)
			for i, data := range response.Data {
				assert.Equal(t, i, data.Index)
				assert.JSONEq(t, fmt.Sprintf("[%d]", i+1), string(data.Embedding))
			}
			assert.Equal(t, size, response.Usage.TotalTokens)
			assert.Equal(t, "caller-embedding-key", core.IdempotencyKey(ctx))
		})
	}
}
