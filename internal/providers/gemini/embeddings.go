package gemini

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

// Native Gemini embeddings (models/{model}:batchEmbedContents). One batch call
// covers single- and multi-input OpenAI requests alike; larger inputs are split
// across calls because the endpoint rejects more than
// maxNativeEmbedBatchSize requests per batch.
const maxNativeEmbedBatchSize = 100

type geminiEmbedContentRequest struct {
	Model   string        `json:"model"`
	Content geminiContent `json:"content"`
	// The REST reference marks this field deprecated in favor of a nested
	// EmbedContentConfig, but the live batchEmbedContents endpoint silently
	// ignores the nested spelling (verified: dimensions come back at the
	// model default) and honors the top-level field, so this stays.
	OutputDimensionality *int `json:"outputDimensionality,omitempty"`
}

type geminiBatchEmbedContentsRequest struct {
	Requests []geminiEmbedContentRequest `json:"requests"`
}

// UsageMetadata is reported by newer models (gemini-embedding-2) and omitted
// by older ones (gemini-embedding-001), which leaves the usage block zeroed.
type geminiBatchEmbedContentsResponse struct {
	Embeddings    []geminiEmbeddingValues `json:"embeddings"`
	UsageMetadata geminiUsageMetadata     `json:"usageMetadata"`
}

type geminiEmbeddingValues struct {
	Values []float64 `json:"values"`
}

func nativeBatchEmbedEndpoint(model string) string {
	return "/models/" + url.PathEscape(normalizeGeminiModelID(model)) + ":batchEmbedContents"
}

// nativeEmbeddings serves an OpenAI embeddings request through Gemini's native
// batchEmbedContents API, mapping usageMetadata onto the OpenAI usage block.
func (p *Provider) nativeEmbeddings(ctx context.Context, req *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	inputs, err := providers.EmbeddingInputs(req.Input)
	if err != nil {
		return nil, err
	}
	model := "models/" + normalizeGeminiModelID(req.Model)
	body := geminiBatchEmbedContentsRequest{
		Requests: make([]geminiEmbedContentRequest, 0, len(inputs)),
	}
	for _, input := range inputs {
		request := geminiEmbedContentRequest{
			Model:   model,
			Content: geminiContent{Parts: []geminiPart{{Text: input}}},
		}
		if req.Dimensions != nil && *req.Dimensions > 0 {
			request.OutputDimensionality = req.Dimensions
		}
		body.Requests = append(body.Requests, request)
	}

	if len(body.Requests) > maxNativeEmbedBatchSize {
		// Each batch has a different body and must not reuse the caller's Idempotency-Key.
		ctx = core.WithIdempotencyKey(ctx, "")
	}

	var embeddings []geminiEmbeddingValues
	var usage geminiUsageMetadata
	for start := 0; start < len(body.Requests); start += maxNativeEmbedBatchSize {
		end := min(start+maxNativeEmbedBatchSize, len(body.Requests))
		batch := geminiBatchEmbedContentsRequest{Requests: body.Requests[start:end]}
		var resp geminiBatchEmbedContentsResponse
		err = p.nativeClient.Do(ctx, llmclient.Request{
			Method:    http.MethodPost,
			Endpoint:  nativeBatchEmbedEndpoint(req.Model),
			Operation: llmclient.OperationEmbeddings,
			Model:     req.Model,
			Body:      &batch,
		}, &resp)
		if err != nil {
			return nil, err
		}
		// A mismatched count would silently misalign indexes with inputs.
		if len(resp.Embeddings) != len(batch.Requests) {
			return nil, core.NewProviderError(p.responseProviderName(), http.StatusBadGateway,
				fmt.Sprintf("Gemini returned %d embeddings for %d inputs", len(resp.Embeddings), len(batch.Requests)), nil)
		}
		embeddings = append(embeddings, resp.Embeddings...)
		usage.PromptTokenCount += resp.UsageMetadata.PromptTokenCount
		usage.TotalTokenCount += resp.UsageMetadata.TotalTokenCount
	}

	out := &core.EmbeddingResponse{
		Object:   "list",
		Data:     make([]core.EmbeddingData, 0, len(embeddings)),
		Model:    req.Model,
		Provider: p.responseProviderName(),
		Usage:    embeddingUsage(usage),
	}
	for i, embedding := range embeddings {
		encoded, err := providers.EncodeEmbeddingValues(embedding.Values, req.EncodingFormat)
		if err != nil {
			return nil, core.NewProviderError(p.responseProviderName(), http.StatusBadGateway, "failed to encode Gemini embedding response", err)
		}
		out.Data = append(out.Data, core.EmbeddingData{
			Object:    "embedding",
			Embedding: encoded,
			Index:     i,
		})
	}
	return out, nil
}

func embeddingUsage(meta geminiUsageMetadata) core.EmbeddingUsage {
	total := meta.TotalTokenCount
	if total == 0 {
		total = meta.PromptTokenCount
	}
	return core.EmbeddingUsage{PromptTokens: meta.PromptTokenCount, TotalTokens: total}
}
