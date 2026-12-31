package sidehop

import (
	"context"
	"fmt"
	"net/http"

	"github.com/enterpilot/gomodel/internal/core"
)

// CreateBatch creates a native batch. Sidehop batches take chat completions
// only, so other endpoints are rejected before anything is uploaded. Inline
// items may leave out the URL and method, which Sidehop's input file needs.
func (p *Provider) CreateBatch(ctx context.Context, req *core.BatchRequest) (*core.BatchResponse, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("batch request is required", nil)
	}
	batch := *req
	batch.Endpoint = core.ResolveBatchItemEndpoint(chatEndpoint, req.Endpoint)
	if !isChatEndpoint(batch.Endpoint) {
		return nil, unsupportedBatchEndpoint("endpoint", batch.Endpoint)
	}
	batch.Endpoint = chatEndpoint
	if len(req.Requests) > 0 {
		batch.Requests = make([]core.BatchRequestItem, len(req.Requests))
	}
	for i, item := range req.Requests {
		item.URL = core.ResolveBatchItemEndpoint(chatEndpoint, item.URL)
		if !isChatEndpoint(item.URL) {
			return nil, unsupportedBatchEndpoint(fmt.Sprintf("requests[%d].url", i), item.URL)
		}
		item.URL = chatEndpoint
		if item.Method == "" {
			item.Method = http.MethodPost
		}
		batch.Requests[i] = item
	}
	return p.BatchSurface.CreateBatch(ctx, &batch)
}

func isChatEndpoint(endpoint string) bool {
	return core.DescribeEndpointPath(core.NormalizeOperationPath(endpoint)).Operation == core.OperationChatCompletions
}

func unsupportedBatchEndpoint(field, endpoint string) error {
	return core.NewInvalidRequestError(fmt.Sprintf("%s: sidehop batches only support %s, got %q", field, chatEndpoint, endpoint), nil)
}
