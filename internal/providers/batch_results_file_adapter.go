package providers

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
)

type openAICompatibleBatchLine struct {
	CustomID string `json:"custom_id"`
	Response *struct {
		StatusCode int             `json:"status_code"`
		Body       json.RawMessage `json:"body"`
		URL        string          `json:"url"`
	} `json:"response"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

type openAICompatibleRawRequester func(context.Context, llmclient.Request) (*llmclient.Response, error)
type openAICompatiblePassthroughRequester func(context.Context, llmclient.Request) (*http.Response, error)

// FetchBatchResultsFromOutputFile adapts OpenAI-compatible batch output files to gateway batch results.
func FetchBatchResultsFromOutputFile(ctx context.Context, client *llmclient.Client, providerName, batchID string) (*core.BatchResultsResponse, error) {
	return FetchBatchResultsFromOutputFileWithPreparer(ctx, client, providerName, batchID, nil)
}

func FetchBatchResultsFromOutputFileWithPreparer(ctx context.Context, client *llmclient.Client, providerName, batchID string, prepare openAICompatibleRequestPreparer) (*core.BatchResultsResponse, error) {
	return fetchBatchResultsFromOpenAICompatibleEndpoints(
		ctx,
		providerName,
		batchID,
		"",
		func(ctx context.Context, req llmclient.Request) (*llmclient.Response, error) {
			return client.DoRaw(ctx, prepareOpenAICompatibleRequest(prepare, req))
		},
		func(ctx context.Context, req llmclient.Request) (*http.Response, error) {
			return client.DoPassthrough(ctx, prepareOpenAICompatibleRequest(prepare, req))
		},
	)
}

func fetchBatchResultsFromOpenAICompatibleEndpoints(ctx context.Context, providerName, batchID, endpointPrefix string, doRaw openAICompatibleRawRequester, doPassthrough openAICompatiblePassthroughRequester) (*core.BatchResultsResponse, error) {
	if strings.TrimSpace(batchID) == "" {
		return nil, core.NewInvalidRequestError("batch id is required", nil)
	}
	if doRaw == nil || doPassthrough == nil {
		return nil, core.NewInvalidRequestError("provider client is not configured", nil)
	}

	endpointPrefix = normalizeOpenAICompatibleEndpointPrefix(endpointPrefix)

	batchRaw, err := doRaw(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: endpointPrefix + "/batches/" + url.PathEscape(batchID),
	})
	if err != nil {
		return nil, err
	}
	if batchRaw == nil || batchRaw.Body == nil {
		return nil, core.NewProviderError(providerName, http.StatusBadGateway, "provider returned empty batch response", fmt.Errorf("nil response"))
	}

	outputFileID, errorFileID, status, endpoint := parseBatchFileMetadata(batchRaw.Body)
	if outputFileID == "" {
		if isPendingBatchStatus(status) {
			return nil, core.NewInvalidRequestErrorWithStatus(
				http.StatusConflict,
				fmt.Sprintf("batch results are not ready yet (status: %s)", status),
				nil,
			)
		}
		if errorFileID == "" {
			return nil, core.NewProviderError(providerName, http.StatusBadGateway, "provider batch response missing output file id", nil)
		}
	}

	// Successful and failed requests can be stored in separate JSONL files.
	// Read successes first to preserve their existing indexes and avoid
	// double-reading a provider that uses one file for both.
	fileIDs := []string{outputFileID}
	if errorFileID != outputFileID {
		fileIDs = append(fileIDs, errorFileID)
	}
	items := make([]core.BatchResultItem, 0)
	for _, fileID := range fileIDs {
		if fileID == "" {
			continue
		}
		rows, err := fetchBatchResultFile(ctx, providerName, fileID, endpoint, endpointPrefix, doPassthrough)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			rows[i].Index += len(items)
		}
		items = append(items, rows...)
	}

	return &core.BatchResultsResponse{
		Object:  "list",
		BatchID: batchID,
		Data:    items,
	}, nil
}

func fetchBatchResultFile(ctx context.Context, providerName, fileID, endpoint, endpointPrefix string, doPassthrough openAICompatiblePassthroughRequester) ([]core.BatchResultItem, error) {
	fileResp, err := doPassthrough(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: endpointPrefix + "/files/" + url.PathEscape(fileID) + "/content",
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = fileResp.Body.Close() }()

	if fileResp.StatusCode != http.StatusOK {
		body, readErr := io.ReadAll(fileResp.Body)
		if readErr != nil {
			body = []byte("failed to read error response")
		}
		return nil, core.ParseProviderError(providerName, fileResp.StatusCode, body, nil)
	}

	items, err := parseBatchOutputFile(fileResp.Body, endpoint, providerName)
	if err != nil {
		return nil, core.NewProviderError(providerName, http.StatusBadGateway, "failed to parse batch output file", err)
	}

	return items, nil
}

func normalizeOpenAICompatibleEndpointPrefix(prefix string) string {
	trimmed := strings.TrimSpace(prefix)
	if trimmed == "" {
		return ""
	}
	return "/" + strings.Trim(strings.TrimPrefix(trimmed, "/"), "/")
}

func parseBatchFileMetadata(raw []byte) (outputFileID, errorFileID, status, endpoint string) {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", "", "", ""
	}

	outputFileID = firstString(payload["output_file_id"], payload["output_file"], payload["result_file_id"])
	errorFileID = firstString(payload["error_file_id"])
	status = strings.TrimSpace(strings.ToLower(firstString(payload["status"])))
	endpoint = strings.TrimSpace(firstString(payload["endpoint"]))
	return outputFileID, errorFileID, status, endpoint
}

func isPendingBatchStatus(status string) bool {
	switch strings.TrimSpace(strings.ToLower(status)) {
	case "validating", "in_progress", "finalizing", "cancelling", "queued":
		return true
	default:
		return false
	}
}

func parseBatchOutputFile(raw io.Reader, fallbackURL, providerName string) ([]core.BatchResultItem, error) {
	scanner := bufio.NewScanner(raw)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	results := make([]core.BatchResultItem, 0)
	index := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		var row openAICompatibleBatchLine
		if err := json.Unmarshal(line, &row); err != nil {
			continue
		}

		item := core.BatchResultItem{
			Index:    index,
			CustomID: row.CustomID,
			URL:      firstString(row.ResponseURL(), fallbackURL),
			Provider: providerName,
		}
		if item.URL == "" {
			item.URL = "/v1/chat/completions"
		}

		if row.Response != nil {
			item.StatusCode = row.Response.StatusCode
			if item.StatusCode == 0 {
				item.StatusCode = http.StatusOK
			}
			if len(row.Response.Body) > 0 {
				var parsed map[string]any
				if err := json.Unmarshal(row.Response.Body, &parsed); err == nil {
					item.Response = parsed
					if model, ok := parsed["model"].(string); ok {
						item.Model = model
					}
				} else {
					item.Response = string(row.Response.Body)
				}
			}
		}

		if row.Error != nil {
			if item.StatusCode == 0 {
				item.StatusCode = http.StatusBadRequest
			}
			errType := firstString(row.Error.Type, row.Error.Code, "batch_item_error")
			errMessage := firstString(row.Error.Message, "batch item failed")
			item.Error = &core.BatchError{
				Type:    errType,
				Message: errMessage,
			}
		}

		if item.StatusCode == 0 {
			item.StatusCode = http.StatusBadRequest
		}
		results = append(results, item)
		index++
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	return results, nil
}

func (l *openAICompatibleBatchLine) ResponseURL() string {
	if l == nil || l.Response == nil {
		return ""
	}
	return strings.TrimSpace(l.Response.URL)
}

func firstString(values ...any) string {
	for _, value := range values {
		switch v := value.(type) {
		case string:
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}
