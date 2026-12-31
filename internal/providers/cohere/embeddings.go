package cohere

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
)

// maxEmbedBatchSize is the most texts Cohere's /v2/embed accepts per call;
// larger OpenAI inputs are split across calls.
const maxEmbedBatchSize = 96

// Embeddings translates OpenAI-compatible embedding requests to Cohere v2.
func (p *Provider) Embeddings(ctx context.Context, req *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	upstreamReq, err := toCohereEmbedRequest(req)
	if err != nil {
		return nil, err
	}
	base64Format := strings.EqualFold(strings.TrimSpace(req.EncodingFormat), "base64")
	var merged embedResponse
	texts := upstreamReq.Texts
	if len(texts) > maxEmbedBatchSize {
		// Each batch has a different body and must not reuse the caller's Idempotency-Key.
		ctx = core.WithIdempotencyKey(ctx, "")
	}
	for start := 0; ; start += maxEmbedBatchSize {
		end := min(start+maxEmbedBatchSize, len(texts))
		batch := *upstreamReq
		batch.Texts = texts[start:end]
		var upstream embedResponse
		if err := p.client.Do(ctx, llmclient.Request{
			Method:    http.MethodPost,
			Endpoint:  "/v2/embed",
			Operation: llmclient.OperationEmbeddings,
			Model:     req.Model,
			Body:      &batch,
		}, &upstream); err != nil {
			return nil, err
		}
		// A mismatched count would silently misalign indexes with inputs.
		if err := checkEmbedCount(&upstream, base64Format, len(batch.Texts), p.providerName); err != nil {
			return nil, err
		}
		merged.Embeddings.Float = append(merged.Embeddings.Float, upstream.Embeddings.Float...)
		merged.Embeddings.Base64 = append(merged.Embeddings.Base64, upstream.Embeddings.Base64...)
		merged.Meta.BilledUnits.InputTokens += upstream.Meta.BilledUnits.InputTokens
		if end == len(texts) {
			break
		}
	}
	return fromCohereEmbedResponse(&merged, req, len(texts), p.providerName)
}

func toCohereEmbedRequest(req *core.EmbeddingRequest) (*embedRequest, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("embedding request is required", nil)
	}
	texts, err := embeddingTexts(req.Input)
	if err != nil {
		return nil, err
	}
	encoding := strings.ToLower(strings.TrimSpace(req.EncodingFormat))
	if encoding == "" {
		encoding = "float"
	}
	if encoding != "float" && encoding != "base64" {
		return nil, core.NewInvalidRequestError("encoding_format must be float or base64", nil)
	}
	inputType := rawString(req.ExtraFields.Lookup("input_type"))
	if inputType == "" {
		inputType = "search_document"
	}
	out := &embedRequest{
		Texts:           texts,
		Model:           req.Model,
		InputType:       inputType,
		EmbeddingTypes:  []string{encoding},
		OutputDimension: req.Dimensions,
		MaxTokens:       req.ExtraFields.Lookup("max_tokens"),
		Truncate:        req.ExtraFields.Lookup("truncate"),
		Priority:        req.ExtraFields.Lookup("priority"),
	}
	return out, nil
}

func embeddingTexts(input any) ([]string, error) {
	switch value := input.(type) {
	case string:
		return []string{value}, nil
	case []string:
		return append([]string(nil), value...), nil
	case []any:
		texts := make([]string, len(value))
		for i, item := range value {
			text, ok := item.(string)
			if !ok {
				return nil, core.NewInvalidRequestError(fmt.Sprintf("input[%d] must be a string for Cohere embeddings", i), nil)
			}
			texts[i] = text
		}
		return texts, nil
	default:
		return nil, core.NewInvalidRequestError("input must be a string or array of strings for Cohere embeddings", nil)
	}
}

func checkEmbedCount(resp *embedResponse, base64Format bool, inputCount int, providerName string) error {
	count := len(resp.Embeddings.Float)
	if base64Format {
		count = len(resp.Embeddings.Base64)
	}
	if count != inputCount {
		return core.NewProviderError(providerName, http.StatusBadGateway,
			fmt.Sprintf("Cohere returned %d embeddings for %d inputs", count, inputCount), nil)
	}
	return nil
}

func fromCohereEmbedResponse(resp *embedResponse, req *core.EmbeddingRequest, inputCount int, providerName string) (*core.EmbeddingResponse, error) {
	base64Format := strings.EqualFold(strings.TrimSpace(req.EncodingFormat), "base64")
	if err := checkEmbedCount(resp, base64Format, inputCount, providerName); err != nil {
		return nil, err
	}
	count := inputCount
	data := make([]core.EmbeddingData, 0, count)
	for i := range count {
		var encoded json.RawMessage
		if base64Format {
			encoded, _ = json.Marshal(resp.Embeddings.Base64[i])
		} else {
			encoded, _ = json.Marshal(resp.Embeddings.Float[i])
		}
		data = append(data, core.EmbeddingData{
			Object:    "embedding",
			Embedding: encoded,
			Index:     i,
		})
	}
	inputTokens := int(resp.Meta.BilledUnits.InputTokens)
	return &core.EmbeddingResponse{
		Object:   "list",
		Data:     data,
		Model:    req.Model,
		Provider: "cohere",
		Usage: core.EmbeddingUsage{
			PromptTokens: inputTokens,
			TotalTokens:  inputTokens,
		},
	}, nil
}
