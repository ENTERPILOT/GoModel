package chatgpt

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"strings"
	"unsafe"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
)

// passthroughFields are backend-accepted fields the gateway keeps in
// ResponsesRequest.ExtraFields. Each is one the Codex CLI itself sends.
var passthroughFields = []string{
	// prompt_cache_key partitions the backend prefix cache per conversation;
	// without it every turn lands on a cold cache.
	promptCacheKeyField,
}

const (
	promptCacheKeyField = "prompt_cache_key"
	// maxPromptCacheKeyLength is the Responses API limit on prompt_cache_key.
	// A longer gateway session id is not substituted for a missing key.
	maxPromptCacheKeyLength = 64
)

// newUpstreamRequest adapts a gateway Responses request to the Codex backend
// dialect, dropping unsupported parameters rather than failing the request.
//
// The backend validates against a strict allowlist and rejects any field
// outside it — including ones the public Responses API supports (temperature,
// top_p, max_output_tokens, previous_response_id, truncation, metadata, user,
// service_tier). Building the body from the allowed fields rather than
// filtering the incoming request keeps that contract explicit and stops new
// gateway fields from silently breaking every request. The allowlist spans
// both halves of a gateway request: typed fields are copied below, untyped
// ones from ExtraFields when named in passthroughFields.
//
// Stream and Store are pinned: the backend rejects `stream: false` and
// `store: true` outright.
func newUpstreamRequest(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesRequest, error) {
	input, err := normalizeInput(req.Input)
	if err != nil {
		return nil, err
	}
	store := false
	return &core.ResponsesRequest{
		Model:             req.Model,
		Input:             input,
		Instructions:      req.Instructions,
		Tools:             req.Tools,
		ToolChoice:        req.ToolChoice,
		ParallelToolCalls: req.ParallelToolCalls,
		Reasoning:         req.Reasoning,
		Text:              req.Text,
		Include:           req.Include,
		Stream:            true,
		Store:             &store,
		ExtraFields:       passthroughExtras(ctx, req.ExtraFields),
	}, nil
}

// passthroughExtras keeps the allowlisted untyped fields; an explicit null
// counts as absent. When the client sent no prompt_cache_key, the session
// GoModel detected stands in for it — the Codex CLI uses its session id as the
// key too — so clients that send none still get cache affinity.
func passthroughExtras(ctx context.Context, fields core.UnknownJSONFields) core.UnknownJSONFields {
	kept := make(map[string]json.RawMessage, len(passthroughFields))
	for _, name := range passthroughFields {
		if raw := fields.Lookup(name); !core.IsJSONNull(raw) {
			kept[name] = raw
		}
	}
	if _, ok := kept[promptCacheKeyField]; !ok {
		if id := core.SessionIDFromContext(ctx); id != "" && len(id) <= maxPromptCacheKeyLength {
			kept[promptCacheKeyField], _ = json.Marshal(id)
		}
	}
	return core.UnknownJSONFieldsFromMap(kept)
}

// normalizeInput wraps a bare string prompt in the message list the backend
// requires, and adapts replayed reasoning items to the backend dialect.
//
// The content part is a literal rather than a core.ContentPart: that type
// marshals to the Chat Completions shape, rewriting "input_text" to "text",
// which is not how the Responses API spells input content.
func normalizeInput(input any) (any, error) {
	switch v := input.(type) {
	case nil:
		return nil, core.NewInvalidRequestError("responses input is required", nil)
	case string:
		return []core.ResponsesInputElement{{
			Type:    "message",
			Role:    "user",
			Content: []map[string]string{{"type": "input_text", "text": v}},
		}}, nil
	case []core.ResponsesInputElement:
		return adaptInputSlice(input, v, adaptReasoningElement)
	case []any:
		return adaptInputSlice(input, v, adaptReasoningAny)
	case []map[string]any:
		return adaptInputSlice(input, v, adaptReasoningMap)
	default:
		return v, nil
	}
}

// adaptInputSlice rewrites or drops items lazily, returning the original boxed
// input without allocating when every item is kept as-is.
func adaptInputSlice[T any](original any, items []T, adapt func(T) (T, bool, bool, error)) (any, error) {
	var out []T
	for i, item := range items {
		adapted, changed, keep, err := adapt(item)
		if err != nil {
			return nil, err
		}
		if keep && !changed {
			if out != nil {
				out = append(out, item)
			}
			continue
		}
		if out == nil {
			out = make([]T, i, len(items))
			copy(out, items[:i])
		}
		if keep {
			out = append(out, adapted)
		}
	}
	if out == nil {
		return original, nil
	}
	return out, nil
}

// adaptReasoningElement sanitizes one decoded reasoning input item for the
// Codex backend without allocating when the item is already clean. An item
// without usable encrypted_content or summary replay state is dropped.
func adaptReasoningElement(el core.ResponsesInputElement) (core.ResponsesInputElement, bool, bool, error) {
	if el.Type != "reasoning" {
		return el, false, true, nil
	}
	raw := bytes.TrimSpace(el.Raw)
	if len(raw) == 0 {
		return el, false, false, nil
	}
	// Alias raw transiently for the read-only scan so native multi-turn turns
	// carrying large encrypted_content blobs do not copy them.
	rawStr := unsafe.String(unsafe.SliceData(raw), len(raw))
	if raw[0] != '{' || !gjson.Valid(rawStr) {
		var check map[string]json.RawMessage
		return el, false, false, json.Unmarshal(raw, &check)
	}
	var hasEncrypted, hasSummary, dirtyRaw bool
	gjson.Parse(rawStr).ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "encrypted_content":
			hasEncrypted = value.Type == gjson.String && len(value.Raw) > 2
		case "summary":
			hasSummary = value.IsArray() && strings.TrimSpace(value.Raw[1:len(value.Raw)-1]) != ""
		case "content", core.ExtraContentField:
			dirtyRaw = true
		}
		return true
	})
	if !hasEncrypted && !hasSummary {
		slog.Debug("dropping unusable replayed reasoning item", "provider", "chatgpt")
		return el, false, false, nil
	}
	dirtyExtra := el.ExtraFields.HasAny("content", core.ExtraContentField)
	if !dirtyRaw && !dirtyExtra {
		return el, false, true, nil
	}
	if dirtyRaw {
		el.Raw, _ = core.RewriteJSONObject(raw, stripReasoningField)
	}
	if dirtyExtra {
		el.ExtraFields = el.ExtraFields.Without("content", core.ExtraContentField)
	}
	return el, true, true, nil
}

func stripReasoningField(name string, value json.RawMessage) json.RawMessage {
	if name == "content" || name == core.ExtraContentField {
		return nil
	}
	return value
}

func adaptReasoningAny(item any) (any, bool, bool, error) {
	switch typed := item.(type) {
	case core.ResponsesInputElement:
		return adaptReasoningElement(typed)
	case map[string]any:
		return adaptReasoningMap(typed)
	default:
		return item, false, true, nil
	}
}

func adaptReasoningMap(item map[string]any) (map[string]any, bool, bool, error) {
	if itemType, _ := item["type"].(string); itemType != "reasoning" {
		return item, false, true, nil
	}
	if !reasoningMapUsable(item) {
		slog.Debug("dropping unusable replayed reasoning item", "provider", "chatgpt")
		return nil, false, false, nil
	}
	_, hasContent := item["content"]
	_, hasExtraContent := item[core.ExtraContentField]
	if !hasContent && !hasExtraContent {
		return item, false, true, nil
	}
	adapted := maps.Clone(item)
	delete(adapted, "content")
	delete(adapted, core.ExtraContentField)
	return adapted, true, true, nil
}

func reasoningMapUsable(item map[string]any) bool {
	if encrypted, ok := item["encrypted_content"].(string); ok && encrypted != "" {
		return true
	}
	switch summary := item["summary"].(type) {
	case []any:
		return len(summary) > 0
	case []map[string]any:
		return len(summary) > 0
	case []json.RawMessage:
		return len(summary) > 0
	default:
		return false
	}
}
