package providers

import (
	"bytes"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"strings"
	"unsafe"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
)

// SanitizeResponsesReasoningInput adapts replayed `type: "reasoning"` input
// items for native `/v1/responses` upstreams.
//
// Chat-translated providers synthesize `content: [{"type": "reasoning_text"}]`
// on reasoning output items (to carry readable chain-of-thought across tool
// turns on DeepSeek, Kimi, and NVIDIA NIM), while Gemini and Anthropic attach
// `extra_content` signatures. Native Responses upstreams (OpenAI, ChatGPT
// Codex, Azure, GitHub Copilot, xAI, OpenRouter, Kimi Code, vLLM, SGLang)
// reject `content` (output-only / maxLength 0) and unknown `extra_content`
// members on replayed reasoning input items, and reject empty reasoning items
// that carry neither usable `encrypted_content` nor a non-empty `summary`.
//
// When stripEncrypted is true (cross-provider failover, or a self-healing
// retry after HTTP 400 `invalid_encrypted_content`), `encrypted_content` bound
// to another provider or organization key is also removed; items left with no
// `summary` are dropped.
//
// The caller's input is never mutated. When every item is already clean,
// original input is returned with changed == false and zero allocations.
func SanitizeResponsesReasoningInput(input any, stripEncrypted bool, provider string) (any, bool, error) {
	switch v := input.(type) {
	case []core.ResponsesInputElement:
		return adaptInputSlice(input, v, func(el core.ResponsesInputElement) (core.ResponsesInputElement, bool, bool, error) {
			return adaptReasoningElement(el, stripEncrypted, provider)
		})
	case []any:
		return adaptInputSlice(input, v, func(item any) (any, bool, bool, error) {
			return adaptReasoningAny(item, stripEncrypted, provider)
		})
	case []map[string]any:
		return adaptInputSlice(input, v, func(item map[string]any) (map[string]any, bool, bool, error) {
			return adaptReasoningMap(item, stripEncrypted, provider)
		})
	default:
		return input, false, nil
	}
}

// adaptInputSlice rewrites or drops slice elements lazily on copy-on-write,
// returning original untouched with zero allocations when nothing changes.
func adaptInputSlice[T any](original any, items []T, adapt func(T) (T, bool, bool, error)) (any, bool, error) {
	var out []T
	for i, item := range items {
		adapted, changed, keep, err := adapt(item)
		if err != nil {
			return nil, false, err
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
		return original, false, nil
	}
	return out, true, nil
}

func adaptReasoningElement(el core.ResponsesInputElement, stripEncrypted bool, provider string) (core.ResponsesInputElement, bool, bool, error) {
	if el.Type != "reasoning" {
		return el, false, true, nil
	}
	raw := bytes.TrimSpace(el.Raw)
	if len(raw) == 0 && el.ExtraFields.IsEmpty() {
		return el, false, false, nil
	}
	var hasEncrypted, hasSummary, dirtyRaw bool
	if len(raw) > 0 {
		rawStr := unsafe.String(unsafe.SliceData(raw), len(raw))
		if raw[0] != '{' || !gjson.Valid(rawStr) {
			var check map[string]json.RawMessage
			return el, false, false, json.Unmarshal(raw, &check)
		}
		gjson.Parse(rawStr).ForEach(func(key, value gjson.Result) bool {
			switch key.Str {
			case "encrypted_content":
				if stripEncrypted {
					dirtyRaw = true
				} else {
					hasEncrypted = value.Type == gjson.String && len(value.Raw) > 2
				}
			case "summary":
				hasSummary = value.IsArray() && strings.TrimSpace(value.Raw[1:len(value.Raw)-1]) != ""
			case "content", core.ExtraContentField:
				dirtyRaw = true
			}
			return true
		})
	}
	if !el.ExtraFields.IsEmpty() {
		if !stripEncrypted && !hasEncrypted {
			if enc := bytes.TrimSpace(el.ExtraFields.Lookup("encrypted_content")); len(enc) > 2 && enc[0] == '"' {
				hasEncrypted = true
			}
		}
		if !hasSummary {
			if sum := bytes.TrimSpace(el.ExtraFields.Lookup("summary")); len(sum) > 2 && sum[0] == '[' && len(bytes.TrimSpace(sum[1:len(sum)-1])) > 0 {
				hasSummary = true
			}
		}
	}
	if !hasEncrypted && !hasSummary {
		slog.Debug("dropping unusable replayed reasoning item", "provider", provider, "strip_encrypted", stripEncrypted)
		return el, false, false, nil
	}
	dirtyExtra := el.ExtraFields.HasAny("content", core.ExtraContentField) ||
		(stripEncrypted && el.ExtraFields.HasAny("encrypted_content"))
	if !dirtyRaw && !dirtyExtra {
		return el, false, true, nil
	}
	if dirtyRaw {
		el.Raw, _ = core.RewriteJSONObject(raw, func(name string, value json.RawMessage) json.RawMessage {
			if shouldStripReasoningMember(name, stripEncrypted) {
				return nil
			}
			return value
		})
	}
	if dirtyExtra {
		if stripEncrypted {
			el.ExtraFields = el.ExtraFields.Without("content", core.ExtraContentField, "encrypted_content")
		} else {
			el.ExtraFields = el.ExtraFields.Without("content", core.ExtraContentField)
		}
	}
	return el, true, true, nil
}

func shouldStripReasoningMember(name string, stripEncrypted bool) bool {
	switch name {
	case "content", core.ExtraContentField:
		return true
	case "encrypted_content":
		return stripEncrypted
	default:
		return false
	}
}

func adaptReasoningAny(item any, stripEncrypted bool, provider string) (any, bool, bool, error) {
	switch typed := item.(type) {
	case core.ResponsesInputElement:
		return adaptReasoningElement(typed, stripEncrypted, provider)
	case map[string]any:
		return adaptReasoningMap(typed, stripEncrypted, provider)
	default:
		return item, false, true, nil
	}
}

func adaptReasoningMap(item map[string]any, stripEncrypted bool, provider string) (map[string]any, bool, bool, error) {
	if itemType, _ := item["type"].(string); itemType != "reasoning" {
		return item, false, true, nil
	}
	if !reasoningMapUsable(item, stripEncrypted) {
		slog.Debug("dropping unusable replayed reasoning item", "provider", provider, "strip_encrypted", stripEncrypted)
		return nil, false, false, nil
	}
	_, hasContent := item["content"]
	_, hasExtraContent := item[core.ExtraContentField]
	_, hasEncrypted := item["encrypted_content"]
	if !hasContent && !hasExtraContent && (!stripEncrypted || !hasEncrypted) {
		return item, false, true, nil
	}
	adapted := maps.Clone(item)
	delete(adapted, "content")
	delete(adapted, core.ExtraContentField)
	if stripEncrypted {
		delete(adapted, "encrypted_content")
	}
	return adapted, true, true, nil
}

func reasoningMapUsable(item map[string]any, stripEncrypted bool) bool {
	if !stripEncrypted {
		if encrypted, ok := item["encrypted_content"].(string); ok && encrypted != "" {
			return true
		}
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

// InputHasEncryptedReasoning reports whether input carries at least one
// reasoning item with an `encrypted_content` field. Used on the HTTP 400 error
// path to gate a one-shot retry when an upstream rejects foreign or rotated-key
// `encrypted_content`.
func InputHasEncryptedReasoning(input any) bool {
	switch v := input.(type) {
	case []core.ResponsesInputElement:
		for _, el := range v {
			if elementHasEncryptedReasoning(el) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			switch typed := item.(type) {
			case core.ResponsesInputElement:
				if elementHasEncryptedReasoning(typed) {
					return true
				}
			case map[string]any:
				if mapHasEncryptedReasoning(typed) {
					return true
				}
			}
		}
	case []map[string]any:
		for _, item := range v {
			if mapHasEncryptedReasoning(item) {
				return true
			}
		}
	}
	return false
}

func elementHasEncryptedReasoning(el core.ResponsesInputElement) bool {
	if el.Type != "reasoning" {
		return false
	}
	if el.ExtraFields.HasAny("encrypted_content") {
		return true
	}
	raw := bytes.TrimSpace(el.Raw)
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	rawStr := unsafe.String(unsafe.SliceData(raw), len(raw))
	return gjson.Get(rawStr, "encrypted_content").Exists()
}

func mapHasEncryptedReasoning(item map[string]any) bool {
	if itemType, _ := item["type"].(string); itemType != "reasoning" {
		return false
	}
	enc, ok := item["encrypted_content"].(string)
	return ok && enc != ""
}

// IsInvalidEncryptedContentError reports whether err is an upstream HTTP 400
// rejection caused by an `encrypted_content` blob that could not be verified
// or decrypted under the target provider's key/organization (for example on a
// sticky post-failover turn or after key rotation).
func IsInvalidEncryptedContentError(err error) bool {
	gatewayErr, ok := errors.AsType[*core.GatewayError](err)
	if !ok || gatewayErr.HTTPStatusCode() != http.StatusBadRequest {
		return false
	}
	if gatewayErr.Code != nil && strings.EqualFold(strings.TrimSpace(*gatewayErr.Code), "invalid_encrypted_content") {
		return true
	}
	msg := strings.ToLower(gatewayErr.Message)
	if strings.Contains(msg, "invalid_encrypted_content") {
		return true
	}
	hasEncryptedRef := strings.Contains(msg, "encrypted_content") || strings.Contains(msg, "encrypted content")
	if !hasEncryptedRef {
		return false
	}
	return strings.Contains(msg, "verif") ||
		strings.Contains(msg, "decrypt") ||
		strings.Contains(msg, "organization")
}
