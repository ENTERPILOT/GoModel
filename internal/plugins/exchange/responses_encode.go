package exchange

import (
	"fmt"
	"maps"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/pluginapi"
)

// patchResponsesElement rewrites the edited parts of m inside the original
// input element, keeping its extra fields and content container.
func patchResponsesElement(original core.ResponsesInputElement, m pluginapi.Message) (core.ResponsesInputElement, error) {
	out := original
	out.ExtraFields = core.CloneUnknownJSONFields(original.ExtraFields)
	content, calls := splitParts(m)
	switch original.Type {
	case "function_call":
		if len(calls) > 0 {
			out.Name = calls[0].Name
			out.Arguments = argumentsToString(calls[0].Arguments)
		}
	case "function_call_output":
		rewritten, err := rewriteResponsesContent(original.Output, pluginapi.RoleTool, content)
		if err != nil {
			return core.ResponsesInputElement{}, err
		}
		out.Output = rewritten
	case "", "message":
		rewritten, err := rewriteResponsesContent(original.Content, m.Role, content)
		if err != nil {
			return core.ResponsesInputElement{}, err
		}
		out.Content = rewritten
	}
	return out, nil
}

// rewriteResponsesContent rewrites the text blocks of original message content
// in place when the block layout is unchanged, and re-encodes from the
// unified parts otherwise. A string stays a string while the message is a
// single text part.
func rewriteResponsesContent(original any, role pluginapi.Role, parts []pluginapi.Part) (any, error) {
	if len(parts) == 0 {
		return "", nil
	}
	switch orig := original.(type) {
	case nil, string:
		if len(parts) == 1 && parts[0].Kind == pluginapi.PartText {
			return parts[0].Text, nil
		}
		return blocksFromParts(role, parts)
	case []core.ContentPart:
		blocks := core.ResponsesBlocksFromContentParts(orig)
		if blocks == nil {
			return nil, fmt.Errorf("exchange: unsupported responses content part")
		}
		return rewriteBlocks(blocks, role, parts)
	case []any:
		return rewriteBlocks(orig, role, parts)
	case []map[string]any:
		items := make([]any, len(orig))
		for i, m := range orig {
			items[i] = m
		}
		rewritten, err := rewriteBlocks(items, role, parts)
		if err != nil {
			return nil, err
		}
		out := make([]map[string]any, len(rewritten))
		for i, block := range rewritten {
			m, ok := block.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("exchange: content block %d is not an object", i)
			}
			out[i] = m
		}
		return out, nil
	default:
		return nil, fmt.Errorf("exchange: unsupported responses content type %T", original)
	}
}

func rewriteBlocks(blocks []any, role pluginapi.Role, parts []pluginapi.Part) ([]any, error) {
	if len(blocks) != len(parts) {
		return blocksFromParts(role, parts)
	}
	out := cloneAnySlice(blocks)
	for i, part := range parts {
		rewritten, err := rewriteBlock(out[i], role, part, i)
		if err != nil {
			return nil, err
		}
		out[i] = rewritten
	}
	return out, nil
}

func rewriteBlock(orig any, role pluginapi.Role, part pluginapi.Part, index int) (any, error) {
	if len(part.Raw) > 0 && part.Kind != pluginapi.PartText {
		return orig, nil
	}
	m, isMap := orig.(map[string]any)
	switch part.Kind {
	case pluginapi.PartText:
		if isMap {
			switch m["type"] {
			case "input_text", "output_text", "text":
				m["text"] = part.Text
				return m, nil
			}
		}
	case pluginapi.PartImage:
		url := imagePartURL(part)
		if isMap && m["type"] == "input_image" && url != "" {
			delete(m, "file_id")
			if image, nested := m["image_url"].(map[string]any); nested {
				image = maps.Clone(image)
				image["url"] = url
				m["image_url"] = image
			} else {
				m["image_url"] = url
			}
			return m, nil
		}
	case pluginapi.PartFile:
		if isMap && m["type"] == "input_file" && (part.URL != "" || len(part.Data) > 0) {
			delete(m, "file_id")
			delete(m, "file_url")
			delete(m, "file_data")
			if part.URL != "" {
				m["file_url"] = part.URL
			}
			if len(part.Data) > 0 {
				m["file_data"] = string(part.Data)
			}
			return m, nil
		}
	}
	return blockFromPart(role, part, index)
}

// blocksFromParts encodes unified parts as Responses content blocks. Parts
// that carry their original JSON (Raw) are emitted from it.
func blocksFromParts(role pluginapi.Role, parts []pluginapi.Part) ([]any, error) {
	out := make([]any, 0, len(parts))
	for i, part := range parts {
		block, err := blockFromPart(role, part, i)
		if err != nil {
			return nil, err
		}
		out = append(out, block)
	}
	return out, nil
}

func blockFromPart(role pluginapi.Role, part pluginapi.Part, index int) (any, error) {
	textType := "input_text"
	if role == pluginapi.RoleAssistant {
		textType = "output_text"
	}
	if len(part.Raw) > 0 && part.Kind != pluginapi.PartText {
		var block any
		if err := json.Unmarshal(part.Raw, &block); err != nil {
			return nil, fmt.Errorf("exchange: part %d has invalid raw JSON: %w", index, err)
		}
		return block, nil
	}
	switch part.Kind {
	case pluginapi.PartText:
		return map[string]any{"type": textType, "text": part.Text}, nil
	case pluginapi.PartRefusal:
		return map[string]any{"type": "refusal", "refusal": part.Text}, nil
	case pluginapi.PartImage:
		return map[string]any{"type": "input_image", "image_url": imagePartURL(part)}, nil
	case pluginapi.PartFile:
		block := map[string]any{"type": "input_file"}
		if part.URL != "" {
			block["file_url"] = part.URL
		}
		if len(part.Data) > 0 {
			block["file_data"] = string(part.Data)
		}
		return block, nil
	default:
		return nil, fmt.Errorf("exchange: part kind %q is not supported in responses content", part.Kind)
	}
}

// encodeResponsesElements encodes a message a plugin inserted. A message
// with tool-call parts becomes a message item followed by one function_call
// item per call; a tool message becomes a function_call_output item.
func encodeResponsesElements(m pluginapi.Message) []core.ResponsesInputElement {
	content, calls := splitParts(m)
	if m.Role == pluginapi.RoleTool {
		callID := m.ToolCallID
		if callID == "" {
			callID = toolResultCallID(m)
		}
		return []core.ResponsesInputElement{{
			Type:   "function_call_output",
			CallID: callID,
			Output: encodeResponsesContent(m.Role, content),
		}}
	}
	var out []core.ResponsesInputElement
	if len(content) > 0 || len(calls) == 0 {
		out = append(out, core.ResponsesInputElement{
			Type:    "message",
			Role:    string(m.Role),
			Content: encodeResponsesContent(m.Role, content),
		})
	}
	for _, call := range calls {
		out = append(out, core.ResponsesInputElement{
			Type:      "function_call",
			CallID:    call.ID,
			Name:      call.Name,
			Arguments: argumentsToString(call.Arguments),
		})
	}
	return out
}

func encodeResponsesContent(role pluginapi.Role, content []pluginapi.Part) any {
	if len(content) == 0 {
		return ""
	}
	if len(content) == 1 && content[0].Kind == pluginapi.PartText {
		return content[0].Text
	}
	if blocks, err := blocksFromParts(role, content); err == nil {
		return blocks
	}
	return joinText(content)
}
