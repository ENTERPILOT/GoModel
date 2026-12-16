package chatgpt

import (
	"bytes"
	"context"
	"maps"
	"sort"

	"github.com/goccy/go-json"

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
		return sanitizeReasoningElements(v)
	case []any:
		return sanitizeReasoningAnyItems(v)
	case []map[string]any:
		return sanitizeReasoningMapItems(v)
	default:
		return v, nil
	}
}

// sanitizeReasoningElements adapts reasoning input items for the Codex
// backend. Reasoning items are preserved verbatim in Raw, so the decoding
// that produced them — a chat-backed provider's reasoning_text content on a
// previous turn, replayed through a failover — reaches the backend as-is
// unless it is adapted here.
func sanitizeReasoningElements(elements []core.ResponsesInputElement) ([]core.ResponsesInputElement, error) {
	out := make([]core.ResponsesInputElement, 0, len(elements))
	for _, element := range elements {
		if element.Type != "reasoning" {
			out = append(out, element)
			continue
		}
		keep, err := sanitizeReasoningElement(&element)
		if err != nil {
			return nil, err
		}
		if !keep {
			continue
		}
		out = append(out, element)
	}
	return out, nil
}

// sanitizeReasoningElement adapts one decoded reasoning input item in place.
// Reasoning items keep their full payload in Raw, so the decoding that
// produced them — a chat-backed provider's reasoning_text content on a
// previous turn, replayed through a failover — reaches the backend as-is
// unless it is adapted here. An item without replay state in Raw carries
// nothing the backend can use, so it is dropped.
func sanitizeReasoningElement(element *core.ResponsesInputElement) (bool, error) {
	raw := bytes.TrimSpace(element.Raw)
	if len(raw) == 0 {
		return false, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return false, err
	}
	if !reasoningItemUsable(fields) {
		return false, nil
	}
	_, hasContent := fields["content"]
	_, hasExtraContent := fields[core.ExtraContentField]
	if !hasContent && !hasExtraContent {
		return true, nil
	}
	delete(fields, "content")
	delete(fields, core.ExtraContentField)
	element.Raw = marshalReasoningFields(fields)
	element.ExtraFields = core.UnknownJSONFields{}
	return true, nil
}

func sanitizeReasoningAnyItems(items []any) ([]any, error) {
	out := make([]any, 0, len(items))
	for _, item := range items {
		switch typed := item.(type) {
		case core.ResponsesInputElement:
			if typed.Type != "reasoning" {
				out = append(out, item)
				continue
			}
			keep, err := sanitizeReasoningElement(&typed)
			if err != nil {
				return nil, err
			}
			if keep {
				out = append(out, typed)
			}
		case map[string]any:
			sanitized, keep := sanitizeReasoningMap(typed)
			if keep {
				out = append(out, sanitized)
			}
		default:
			out = append(out, item)
		}
	}
	return out, nil
}

func sanitizeReasoningMapItems(items []map[string]any) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		sanitized, keep := sanitizeReasoningMap(item)
		if keep {
			out = append(out, sanitized)
		}
	}
	return out, nil
}

// sanitizeReasoningMap returns the item unchanged unless it is a reasoning
// item the backend would reject or cannot use.
func sanitizeReasoningMap(item map[string]any) (map[string]any, bool) {
	if itemType, _ := item["type"].(string); itemType != "reasoning" {
		return item, true
	}
	if !reasoningMapUsable(item) {
		return nil, false
	}
	_, hasContent := item["content"]
	_, hasExtraContent := item[core.ExtraContentField]
	if !hasContent && !hasExtraContent {
		return item, true
	}
	adapted := maps.Clone(item)
	delete(adapted, "content")
	delete(adapted, core.ExtraContentField)
	return adapted, true
}

// reasoningItemUsable reports whether a serialized reasoning item carries
// replay state the backend can use: encrypted_content or a non-empty summary.
// An item with neither would be sent as an empty reasoning echo, so callers
// drop it entirely rather than risk an invalid request.
func reasoningItemUsable(fields map[string]json.RawMessage) bool {
	if raw, ok := fields["encrypted_content"]; ok && hasJSONValue(raw) {
		return true
	}
	summary, ok := fields["summary"]
	if !ok {
		return false
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(summary, &parts); err != nil {
		return hasJSONValue(summary)
	}
	return len(parts) > 0
}

func reasoningMapUsable(item map[string]any) bool {
	if encrypted, ok := item["encrypted_content"]; ok && reasoningValuePresent(encrypted) {
		return true
	}
	summary, ok := item["summary"]
	if !ok {
		return false
	}
	return reasoningValuePresent(summary)
}

func reasoningValuePresent(value any) bool {
	switch typed := value.(type) {
	case nil:
		return false
	case string:
		return typed != ""
	case []any:
		return len(typed) > 0
	case map[string]any:
		return len(typed) > 0
	default:
		return true
	}
}

// marshalReasoningFields re-encodes the sanitized reasoning item without the
// error path of a generic Marshal call: every value came from a decoded JSON
// object, so it is already valid JSON.
func marshalReasoningFields(fields map[string]json.RawMessage) json.RawMessage {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out bytes.Buffer
	out.WriteByte('{')
	for i, key := range keys {
		if i > 0 {
			out.WriteByte(',')
		}
		keyJSON, _ := json.Marshal(key)
		out.Write(keyJSON)
		out.WriteByte(':')
		out.Write(fields[key])
	}
	out.WriteByte('}')
	return out.Bytes()
}

// hasJSONValue reports whether raw is a present, non-null, non-empty value.
func hasJSONValue(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte(`""`))
}
