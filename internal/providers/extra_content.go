package providers

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"unsafe"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
)

// extraContentVendorFor returns the extra_content vendor a provider type owns,
// or "" for providers that carry no replay state of their own.
func extraContentVendorFor(providerType string) string {
	switch normalizedProviderType(providerType) {
	case "gemini", "vertex":
		return core.ExtraContentVendorGoogle
	case "anthropic", "bedrock":
		// Bedrock serves Claude, whose thinking signatures are valid on every
		// platform that serves the model.
		return core.ExtraContentVendorAnthropic
	}
	return ""
}

// routeExtraContentVendor returns the extra_content vendor a resolved route owns:
// the selected provider when it implements ModelExtraContentVendorContextResolver
// or ModelExtraContentVendorResolver, else the provider-type default.
func routeExtraContentVendor(route resolvedRoute) string {
	if ctxResolver, ok := route.provider.(core.ModelExtraContentVendorContextResolver); ok {
		return ctxResolver.ExtraContentVendorWithContext(routeContext(context.Background(), route), route.selector.Model)
	}
	if resolver, ok := route.provider.(core.ModelExtraContentVendorResolver); ok {
		return resolver.ExtraContentVendor(route.selector.Model)
	}
	return extraContentVendorFor(route.providerType)
}

// adaptExtraContent removes the extra_content vendors the selected provider
// does not own from every message and tool call, after the route is known.
// Providers reject or misread another vendor's replay state: OpenAI refuses
// unknown members and Gemini 3 validates its signatures. The caller's request
// remains unchanged and is returned as-is when nothing has to be removed.
func adaptExtraContent(req *core.ChatRequest, providerType string) *core.ChatRequest {
	return keepChatExtraContent(req, extraContentVendorFor(providerType))
}

// keepChatExtraContent drops every extra_content vendor except vendor.
func keepChatExtraContent(req *core.ChatRequest, vendor string) *core.ChatRequest {
	if req == nil {
		return req
	}
	if !slices.ContainsFunc(req.Messages, func(message core.Message) bool {
		return messageHasForeignExtraContent(message, vendor)
	}) {
		return req
	}
	adapted := *req
	adapted.Messages = make([]core.Message, len(req.Messages))
	for i, message := range req.Messages {
		message.ExtraFields = message.ExtraFields.WithoutForeignExtraContent(vendor)
		if message.ToolCalls != nil {
			message.ToolCalls = append([]core.ToolCall(nil), message.ToolCalls...)
			for j := range message.ToolCalls {
				call := &message.ToolCalls[j]
				call.ExtraFields = call.ExtraFields.WithoutForeignExtraContent(vendor)
				call.Function.ExtraFields = call.Function.ExtraFields.WithoutForeignExtraContent(vendor)
			}
		}
		adapted.Messages[i] = message
	}
	return &adapted
}

// AdaptResponsesExtraContent is adaptExtraContent for a Responses request:
// the foreign vendors are removed from every input item's extra_content
// before the provider (native or chat-backed) sees the items, covering both
// typed message/tool items (ExtraFields) and raw-backed items such as
// reasoning and image_generation_call (Raw). The caller's request and its
// items remain unchanged, with zero allocations when nothing is removed.
func AdaptResponsesExtraContent(req *core.ResponsesRequest, providerType string) *core.ResponsesRequest {
	return adaptResponsesExtraContent(req, providerType)
}

func adaptResponsesExtraContent(req *core.ResponsesRequest, providerType string) *core.ResponsesRequest {
	return keepResponsesExtraContent(req, extraContentVendorFor(providerType))
}

// keepResponsesExtraContent drops every extra_content vendor except vendor.
func keepResponsesExtraContent(req *core.ResponsesRequest, vendor string) *core.ResponsesRequest {
	if req == nil {
		return req
	}
	var (
		adaptedInput any
		changed      bool
	)
	switch in := req.Input.(type) {
	case []core.ResponsesInputElement:
		adaptedInput, changed, _ = adaptInputSlice(req.Input, in, func(item core.ResponsesInputElement) (core.ResponsesInputElement, bool, bool, error) {
			next, itemChanged := adaptElementExtraContent(item, vendor)
			return next, itemChanged, true, nil
		})
	case []any:
		adaptedInput, changed, _ = adaptInputSlice(req.Input, in, func(item any) (any, bool, bool, error) {
			switch typed := item.(type) {
			case core.ResponsesInputElement:
				next, itemChanged := adaptElementExtraContent(typed, vendor)
				return next, itemChanged, true, nil
			case map[string]any:
				next, itemChanged := adaptMapExtraContent(typed, vendor)
				return next, itemChanged, true, nil
			default:
				return item, false, true, nil
			}
		})
	case []map[string]any:
		adaptedInput, changed, _ = adaptInputSlice(req.Input, in, func(item map[string]any) (map[string]any, bool, bool, error) {
			next, itemChanged := adaptMapExtraContent(item, vendor)
			return next, itemChanged, true, nil
		})
	default:
		return req
	}
	if !changed {
		return req
	}
	adapted := *req
	adapted.Input = adaptedInput
	return &adapted
}

func adaptElementExtraContent(item core.ResponsesInputElement, vendor string) (core.ResponsesInputElement, bool) {
	changed := false
	if item.ExtraFields.HasForeignExtraContent(vendor) {
		item.ExtraFields = item.ExtraFields.WithoutForeignExtraContent(vendor)
		changed = true
	}
	if rawHasForeignExtraContent(item.Raw, vendor) {
		total := countRawExtraContentMembers(item.Raw)
		seen := 0
		rewritten, rawChanged := core.RewriteJSONObject(item.Raw, func(name string, value json.RawMessage) json.RawMessage {
			if name != core.ExtraContentField {
				return value
			}
			seen++
			if seen < total {
				return nil
			}
			return core.KeepExtraContentVendor(value, vendor)
		})
		if rawChanged {
			item.Raw = rewritten
			changed = true
		}
	}
	return item, changed
}

func adaptMapExtraContent(object map[string]any, vendor string) (map[string]any, bool) {
	raw, ok := object[core.ExtraContentField]
	if !ok {
		return object, false
	}
	if vendor == "" {
		cloned := maps.Clone(object)
		delete(cloned, core.ExtraContentField)
		return cloned, true
	}
	encoded, err := json.Marshal(raw)
	if err != nil || !extraContentValueHasForeignVendor(encoded, vendor) {
		return object, false
	}
	cloned := maps.Clone(object)
	if kept := core.KeepExtraContentVendor(encoded, vendor); kept != nil {
		cloned[core.ExtraContentField] = kept
	} else {
		delete(cloned, core.ExtraContentField)
	}
	return cloned, true
}

// rawHasForeignExtraContent checks a raw JSON object item (such as reasoning
// or image_generation_call) for foreign extra_content without allocating.
func rawHasForeignExtraContent(raw json.RawMessage, vendor string) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	rawStr := unsafe.String(unsafe.SliceData(trimmed), len(trimmed))
	foreign := false
	seen := 0
	gjson.Parse(rawStr).ForEach(func(key, value gjson.Result) bool {
		if key.Str != core.ExtraContentField {
			return true
		}
		seen++
		if seen > 1 || vendor == "" || !value.IsObject() {
			foreign = true
			return false
		}
		hasOwn := false
		hasOther := false
		value.ForEach(func(vKey, _ gjson.Result) bool {
			if vKey.Str == vendor {
				hasOwn = true
			} else {
				hasOther = true
			}
			return !hasOther
		})
		if !hasOwn || hasOther {
			foreign = true
			return false
		}
		return true
	})
	return foreign
}

func countRawExtraContentMembers(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return 0
	}
	count := 0
	gjson.Parse(unsafe.String(unsafe.SliceData(trimmed), len(trimmed))).ForEach(func(key, _ gjson.Result) bool {
		if key.Str == core.ExtraContentField {
			count++
		}
		return true
	})
	return count
}

func extraContentValueHasForeignVendor(encoded []byte, vendor string) bool {
	trimmed := bytes.TrimSpace(encoded)
	if len(trimmed) == 0 || vendor == "" || trimmed[0] != '{' {
		return true
	}
	rawStr := unsafe.String(unsafe.SliceData(trimmed), len(trimmed))
	hasOwn := false
	hasOther := false
	gjson.Parse(rawStr).ForEach(func(vKey, _ gjson.Result) bool {
		if vKey.Str == vendor {
			hasOwn = true
		} else {
			hasOther = true
		}
		return !hasOther
	})
	return !hasOwn || hasOther
}

func messageHasForeignExtraContent(message core.Message, vendor string) bool {
	if message.ExtraFields.HasForeignExtraContent(vendor) {
		return true
	}
	return slices.ContainsFunc(message.ToolCalls, func(call core.ToolCall) bool {
		return call.ExtraFields.HasForeignExtraContent(vendor) ||
			call.Function.ExtraFields.HasForeignExtraContent(vendor)
	})
}
