package cohere

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

func TestEmbeddings_IdempotencyKeyBatchBehavior(t *testing.T) {
	newServer := func(t *testing.T) (*httptest.Server, *providertest.Capture) {
		t.Helper()
		return providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Texts []string `json:"texts"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			floats := make([][]float64, len(body.Texts))
			for i := range body.Texts {
				floats[i] = []float64{float64(i)}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"embeddings": map[string]any{"float": floats},
				"meta":       map[string]any{"billed_units": map[string]any{"input_tokens": len(body.Texts)}},
			})
		})
	}

	t.Run("preserves key on single batch", func(t *testing.T) {
		server, capture := newServer(t)
		p := newTestProvider("test-key", server.URL, nil, llmclient.Hooks{})
		ctx := core.WithIdempotencyKey(context.Background(), "idem-single")
		_, err := p.Embeddings(ctx, &core.EmbeddingRequest{
			Model: "embed-v4.0",
			Input: []any{"a", "b"},
		})
		require.NoError(t, err)
		require.Len(t, capture.All(), 1)
		assert.Equal(t, "idem-single", capture.All()[0].Header.Get(core.IdempotencyKeyHeader))
	})

	t.Run("clears key across split batches", func(t *testing.T) {
		server, capture := newServer(t)
		p := newTestProvider("test-key", server.URL, nil, llmclient.Hooks{})
		inputs := make([]any, maxEmbedBatchSize+1)
		for i := range inputs {
			inputs[i] = fmt.Sprintf("text-%d", i)
		}
		ctx := core.WithIdempotencyKey(context.Background(), "idem-multi")
		_, err := p.Embeddings(ctx, &core.EmbeddingRequest{
			Model: "embed-v4.0",
			Input: inputs,
		})
		require.NoError(t, err)
		require.Len(t, capture.All(), 2)
		for i, sent := range capture.All() {
			assert.Empty(t, sent.Header.Get(core.IdempotencyKeyHeader), "batch %d must not reuse caller Idempotency-Key", i)
		}
	})
}
