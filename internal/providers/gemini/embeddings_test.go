package gemini

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newNativeTestProvider builds an AI Studio provider in native mode pointed at
// the test server; the native base derives from the /openai suffix.
func newNativeTestProvider(t *testing.T, server *httptest.Server) *Provider {
	t.Helper()
	t.Setenv(useNativeAPIEnvVar, "true")
	p := newTestProvider("test-api-key", server.Client(), llmclient.Hooks{})
	p.SetBaseURL(server.URL + "/v1beta/openai")
	return p
}

func newCompatTestProvider(t *testing.T, server *httptest.Server) *Provider {
	t.Helper()
	t.Setenv(useNativeAPIEnvVar, "false")
	p := newTestProvider("test-api-key", server.Client(), llmclient.Hooks{})
	p.SetBaseURL(server.URL + "/v1beta/openai")
	return p
}

func TestNativeEmbeddings_BatchEmbedContents(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{"embeddings": [{"values": [0.1, 0.2]}, {"values": [0.3, 0.4]}]}`)

	p := newNativeTestProvider(t, server)
	dims := 128
	resp, err := p.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model:      "gemini-embedding-001",
		Input:      []any{"first", "second"},
		Dimensions: &dims,
	})
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, "/v1beta/models/gemini-embedding-001:batchEmbedContents", sent.Path)
	assert.Equal(t, "test-api-key", sent.Header.Get("x-goog-api-key"))

	requests, ok := sent.JSON(t)["requests"].([]any)
	require.True(t, ok, "requests missing from batch body")
	require.Len(t, requests, 2)

	first, _ := requests[0].(map[string]any)
	assert.Equal(t, "models/gemini-embedding-001", first["model"])
	assert.Equal(t, float64(128), first["outputDimensionality"])

	content, _ := first["content"].(map[string]any)
	parts, _ := content["parts"].([]any)
	require.Len(t, parts, 1)
	assert.Equal(t, "first", parts[0].(map[string]any)["text"])

	assert.Equal(t, "list", resp.Object)
	assert.Equal(t, "gemini-embedding-001", resp.Model)
	assert.Equal(t, "gemini", resp.Provider)
	require.Len(t, resp.Data, 2)

	var values []float64
	require.NoError(t, json.Unmarshal(resp.Data[1].Embedding, &values))
	assert.Equal(t, []float64{0.3, 0.4}, values)
	assert.Equal(t, 1, resp.Data[1].Index)
	assert.Equal(t, "embedding", resp.Data[1].Object)
	assert.Equal(t, 0, resp.Usage.TotalTokens, "gemini-embedding-001 reports no usage")
}

func TestNativeEmbeddings_MapsUsageMetadata(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{
		"embeddings": [{"values": [0.1]}, {"values": [0.2]}],
		"usageMetadata": {"promptTokenCount": 9, "promptTokenDetails": [{"modality": "TEXT", "tokenCount": 9}]}
	}`)

	p := newNativeTestProvider(t, server)
	resp, err := p.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model: "gemini-embedding-2",
		Input: []any{"first", "second"},
	})
	require.NoError(t, err)

	assert.Equal(t, core.EmbeddingUsage{PromptTokens: 9, TotalTokens: 9}, resp.Usage)
}

func TestNativeEmbeddings_Base64EncodingFormat(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"embeddings": [{"values": [1.5, -2.0]}]}`)

	p := newNativeTestProvider(t, server)
	resp, err := p.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model:          "gemini-embedding-001",
		Input:          "hello",
		EncodingFormat: "base64",
	})
	require.NoError(t, err)

	var encoded string
	require.NoError(t, json.Unmarshal(resp.Data[0].Embedding, &encoded), "embedding is not a base64 string: %s", resp.Data[0].Embedding)

	raw, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	require.Len(t, raw, 8)
	assert.Equal(t, float32(1.5), math.Float32frombits(binary.LittleEndian.Uint32(raw[0:])))
	assert.Equal(t, float32(-2.0), math.Float32frombits(binary.LittleEndian.Uint32(raw[4:])))
}

func TestNativeEmbeddings_RejectsNonStringInput(t *testing.T) {
	server, capture := providertest.Server(t, nil)

	p := newNativeTestProvider(t, server)
	_, err := p.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model: "gemini-embedding-001",
		Input: []any{float64(1), float64(2)},
	})
	require.Error(t, err)
	assert.Zero(t, capture.Count(), "no upstream call expected for invalid input")
}

func TestEmbeddings_CompatModeUsesOpenAIEndpoint(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{"object": "list", "data": [{"object": "embedding", "embedding": [0.5], "index": 0}], "model": "gemini-embedding-001", "usage": {"prompt_tokens": 3, "total_tokens": 3}}`)

	p := newCompatTestProvider(t, server)
	resp, err := p.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model: "gemini-embedding-001",
		Input: "hello",
	})
	require.NoError(t, err)
	assert.Equal(t, "/v1beta/openai/embeddings", capture.Last(t).Path)
	assert.Len(t, resp.Data, 1)
	assert.Equal(t, 3, resp.Usage.TotalTokens, "compat mode passes usage through")
}

func TestNativeEmbeddings_RejectsMismatchedCount(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "short", body: `{"embeddings": [{"values": [0.1]}]}`},
		{name: "surplus", body: `{"embeddings": [{"values": [0.1]}, {"values": [0.2]}, {"values": [0.3]}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server, _ := providertest.JSONServer(t, http.StatusOK, tt.body)

			p := newNativeTestProvider(t, server)
			_, err := p.Embeddings(context.Background(), &core.EmbeddingRequest{
				Model: "gemini-embedding-001",
				Input: []any{"first", "second"},
			})
			require.Error(t, err)
			require.Contains(t, err.Error(), "embeddings for 2 inputs")
		})
	}
}

func TestNativeEmbeddings_SplitsInputsIntoBatchesOf100(t *testing.T) {
	server, capture := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Requests []struct {
				Content struct {
					Parts []struct {
						Text string `json:"text"`
					} `json:"parts"`
				} `json:"content"`
			} `json:"requests"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(body.Requests) > 100 {
			http.Error(w, `{"error": {"code": 400, "message": "* BatchEmbedContentsRequest.requests: at most 100 requests can be in one batch", "status": "INVALID_ARGUMENT"}}`, http.StatusBadRequest)
			return
		}
		type values struct {
			Values []float64 `json:"values"`
		}
		embeddings := make([]values, 0, len(body.Requests))
		for _, req := range body.Requests {
			var n float64
			_, _ = fmt.Sscanf(req.Content.Parts[0].Text, "input-%v", &n)
			embeddings = append(embeddings, values{Values: []float64{n}})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"embeddings":    embeddings,
			"usageMetadata": map[string]int{"promptTokenCount": len(body.Requests)},
		})
	})

	inputs := make([]any, 150)
	for i := range inputs {
		inputs[i] = fmt.Sprintf("input-%d", i)
	}

	p := newNativeTestProvider(t, server)
	resp, err := p.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model: "gemini-embedding-2",
		Input: inputs,
	})
	require.NoError(t, err)

	var batchSizes []int
	for _, sent := range capture.All() {
		requests, ok := sent.JSON(t)["requests"].([]any)
		require.True(t, ok, "requests must be an array")
		batchSizes = append(batchSizes, len(requests))
	}
	assert.Equal(t, []int{100, 50}, batchSizes)
	require.Len(t, resp.Data, 150)
	for i, data := range resp.Data {
		var got []float64
		require.NoError(t, json.Unmarshal(data.Embedding, &got))
		assert.Equal(t, i, data.Index)
		assert.Equal(t, []float64{float64(i)}, got)
	}
	assert.Equal(t, core.EmbeddingUsage{PromptTokens: 150, TotalTokens: 150}, resp.Usage)
}

func TestNativeEmbeddings_IdempotencyKeyBatchBehavior(t *testing.T) {
	newServer := func(t *testing.T) (*httptest.Server, *providertest.Capture) {
		t.Helper()
		return providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Requests []any `json:"requests"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			type values struct {
				Values []float64 `json:"values"`
			}
			embeddings := make([]values, len(body.Requests))
			for i := range body.Requests {
				embeddings[i] = values{Values: []float64{float64(i)}}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"embeddings":    embeddings,
				"usageMetadata": map[string]int{"promptTokenCount": len(body.Requests)},
			})
		})
	}

	t.Run("preserves key on single batch", func(t *testing.T) {
		server, capture := newServer(t)
		p := newNativeTestProvider(t, server)
		ctx := core.WithIdempotencyKey(context.Background(), "idem-single")
		_, err := p.Embeddings(ctx, &core.EmbeddingRequest{
			Model: "gemini-embedding-001",
			Input: []any{"a", "b"},
		})
		require.NoError(t, err)
		require.Len(t, capture.All(), 1)
		assert.Equal(t, "idem-single", capture.All()[0].Header.Get(core.IdempotencyKeyHeader))
	})

	t.Run("clears key across split batches", func(t *testing.T) {
		server, capture := newServer(t)
		p := newNativeTestProvider(t, server)
		inputs := make([]any, maxNativeEmbedBatchSize+1)
		for i := range inputs {
			inputs[i] = fmt.Sprintf("input-%d", i)
		}
		ctx := core.WithIdempotencyKey(context.Background(), "idem-multi")
		_, err := p.Embeddings(ctx, &core.EmbeddingRequest{
			Model: "gemini-embedding-001",
			Input: inputs,
		})
		require.NoError(t, err)
		require.Len(t, capture.All(), 2)
		for i, sent := range capture.All() {
			assert.Empty(t, sent.Header.Get(core.IdempotencyKeyHeader), "batch %d must not reuse caller Idempotency-Key", i)
		}
	})
}
