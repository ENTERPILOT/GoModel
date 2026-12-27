package core

import (
	"bytes"
	"fmt"

	"github.com/goccy/go-json"
)

// Known-field lists are derived from the struct definitions (json tags) at
// package init, so adding a typed field automatically stops it from being
// captured as an unknown extra field. ContentSchema swagger phantoms share
// tags with real fields, which is harmless here (duplicates in the list).
var (
	responsesRequestFields        = jsonFieldSetOf(ResponsesRequest{})
	responsesUtilityRequestFields = jsonFieldSetOf(ResponseInputTokensRequest{})
	responsesOutputItemFields     = jsonFieldSetOf(ResponsesOutputItem{})
)

// responsesExtrasAndInput finishes a responses-shaped decode: it captures
// unknown members and decodes the raw input union.
func responsesExtrasAndInput(data []byte, rawInput json.RawMessage, knownFields jsonFieldSet) (any, UnknownJSONFields, error) {
	extraFields, err := extractUnknownJSONFieldsSet(data, knownFields)
	if err != nil {
		return nil, UnknownJSONFields{}, err
	}
	input, err := decodeResponsesInput(rawInput)
	if err != nil {
		// The input union is decoded from its own fragment, so the failure
		// carries no position within the request body: name the member here.
		return nil, UnknownJSONFields{}, wrapJSONMemberDecodeError("input", err)
	}
	return input, extraFields, nil
}

// UnmarshalJSON preserves dynamic input payloads while supporting Swagger-only schema fields.
// Array inputs are deserialized as []ResponsesInputElement for type-safe downstream handling.
// The body decodes through an alias embedding so every typed field (present and
// future) is populated by the JSON package directly — only Input (a raw union)
// and ExtraFields need explicit handling.
func (r *ResponsesRequest) UnmarshalJSON(data []byte) error {
	type alias ResponsesRequest
	var raw struct {
		alias
		Input json.RawMessage `json:"input"`
		// Shadows alias.Provider, which reads a string only.
		Provider providerMember `json:"provider"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return wrapJSONDecodeError(err)
	}
	input, extraFields, err := responsesExtrasAndInput(data, raw.Input, responsesRequestFields)
	if err != nil {
		return err
	}
	if extraFields, err = raw.Provider.withProviderRouting(extraFields); err != nil {
		return err
	}

	*r = ResponsesRequest(raw.alias)
	r.Provider = raw.Provider.name
	r.Input = input
	r.ExtraFields = extraFields
	return nil
}

func decodeResponsesInput(raw json.RawMessage) (any, error) {
	trimmed := bytes.TrimSpace(raw)
	if IsJSONNull(trimmed) {
		return nil, nil
	}
	if trimmed[0] == '[' {
		var elements []ResponsesInputElement
		if err := json.Unmarshal(trimmed, &elements); err != nil {
			return nil, err
		}
		return elements, nil
	}

	var input any
	if err := json.Unmarshal(trimmed, &input); err != nil {
		return nil, err
	}
	return input, nil
}

// UnmarshalJSON accepts the documented Responses conversation union: a string
// ID or an object with an id field.
func (c *ResponsesConversationRef) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if IsJSONNull(trimmed) {
		*c = ResponsesConversationRef{}
		return nil
	}

	c.Raw = cloneRawMessage(trimmed)
	switch trimmed[0] {
	case '"':
		return json.Unmarshal(trimmed, &c.ID)
	case '{':
		var ref struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(trimmed, &ref); err != nil {
			return err
		}
		c.ID = ref.ID
		return nil
	default:
		return fmt.Errorf("conversation must be a string or object")
	}
}

// MarshalJSON preserves whether the conversation was originally supplied as a
// string or object. The ID field is authoritative so callers can update or
// clear a decoded reference without leaking the original raw value.
func (c ResponsesConversationRef) MarshalJSON() ([]byte, error) {
	trimmed := bytes.TrimSpace(c.Raw)
	if c.ID == "" {
		return []byte("null"), nil
	}
	if len(trimmed) > 0 {
		switch trimmed[0] {
		case '"':
			return json.Marshal(c.ID)
		case '{':
			var obj map[string]any
			if err := json.Unmarshal(trimmed, &obj); err != nil {
				return nil, err
			}
			obj["id"] = c.ID
			return json.Marshal(obj)
		default:
			return nil, fmt.Errorf("conversation raw must be a string or object")
		}
	}
	return json.Marshal(c.ID)
}

// MarshalJSON preserves dynamic input payloads while supporting Swagger-only schema fields.
// alias inherits every field and json tag from ResponsesRequest but drops the
// MarshalJSON method (so json.Marshal does not recurse); ExtraFields is json:"-"
// and merged in separately. New typed fields round-trip automatically.
func (r ResponsesRequest) MarshalJSON() ([]byte, error) {
	type alias ResponsesRequest
	return marshalWithUnknownJSONFields(alias(r), r.ExtraFields)
}

// UnmarshalJSON preserves the dynamic input payload for gateway utility requests.
func (r *ResponseInputTokensRequest) UnmarshalJSON(data []byte) error {
	type alias ResponseInputTokensRequest
	var raw struct {
		alias
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	input, extraFields, err := responsesExtrasAndInput(data, raw.Input, responsesUtilityRequestFields)
	if err != nil {
		return err
	}

	*r = ResponseInputTokensRequest(raw.alias)
	r.Input = input
	r.ExtraFields = extraFields
	return nil
}

// MarshalJSON preserves the dynamic input payload while omitting Swagger-only schema fields.
func (r ResponseInputTokensRequest) MarshalJSON() ([]byte, error) {
	type alias ResponseInputTokensRequest
	return marshalWithUnknownJSONFields(alias(r), r.ExtraFields)
}

// UnmarshalJSON preserves the dynamic input payload for gateway utility requests.
func (r *ResponseCompactRequest) UnmarshalJSON(data []byte) error {
	var utility ResponseInputTokensRequest
	if err := utility.UnmarshalJSON(data); err != nil {
		return err
	}
	*r = ResponseCompactRequest(utility)
	return nil
}

// MarshalJSON preserves the dynamic input payload while omitting Swagger-only schema fields.
func (r ResponseCompactRequest) MarshalJSON() ([]byte, error) {
	return ResponseInputTokensRequest(r).MarshalJSON()
}

// UnmarshalJSON deserializes a ResponsesInputElement, switching on the "type"
// field to populate variant-specific fields.
func (e *ResponsesInputElement) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*e = ResponsesInputElement{}

	if v, ok := raw["type"]; ok {
		_ = json.Unmarshal(v, &e.Type)
	}

	switch e.Type {
	case "function_call":
		if v, ok := raw["name"]; ok {
			_ = json.Unmarshal(v, &e.Name)
		}
		if v, ok := raw["namespace"]; ok {
			_ = json.Unmarshal(v, &e.Namespace)
		}
		// Accept both call_id and id for compatibility.
		if v, ok := raw["call_id"]; ok {
			_ = json.Unmarshal(v, &e.CallID)
		} else if v, ok := raw["id"]; ok {
			_ = json.Unmarshal(v, &e.CallID)
		}
		if v, ok := raw["status"]; ok {
			_ = json.Unmarshal(v, &e.Status)
		}
		if v, ok := raw["arguments"]; ok {
			e.Arguments = stringifyRawValue(v)
		}
	case "function_call_output":
		if v, ok := raw["call_id"]; ok {
			_ = json.Unmarshal(v, &e.CallID)
		}
		if v, ok := raw["status"]; ok {
			_ = json.Unmarshal(v, &e.Status)
		}
		if v, ok := raw["output"]; ok {
			e.Output = decodeResponsesToolOutput(v)
		}
	case "", "message":
		if v, ok := raw["role"]; ok {
			_ = json.Unmarshal(v, &e.Role)
		}
		if v, ok := raw["status"]; ok {
			_ = json.Unmarshal(v, &e.Status)
		}
		if v, ok := raw["content"]; ok {
			e.Content = decodeResponsesMessageContent(v)
		}
	default:
		// Unknown item types are preserved verbatim in Raw, which already holds
		// every field. Skip ExtraFields extraction here so a round trip emits Raw
		// once; ExtraFields stays reserved for metadata added after decoding.
		e.Raw = cloneRawMessage(data)
		return nil
	}

	knownFields := []string{"type"}
	switch e.Type {
	case "function_call":
		knownFields = append(knownFields, "call_id", "id", "name", "namespace", "arguments", "status")
	case "function_call_output":
		knownFields = append(knownFields, "call_id", "status", "output")
	case "", "message":
		knownFields = append(knownFields, "role", "status", "content")
	}

	extraFields, err := extractUnknownJSONFields(data, knownFields...)
	if err != nil {
		return err
	}
	e.ExtraFields = extraFields
	return nil
}

// MarshalJSON serializes a ResponsesInputElement, emitting only the fields
// relevant to its Type variant.
func (e ResponsesInputElement) MarshalJSON() ([]byte, error) {
	switch e.Type {
	case "function_call":
		return marshalWithUnknownJSONFields(struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id,omitempty"`
			Name      string `json:"name,omitempty"`
			Namespace string `json:"namespace,omitempty"`
			Arguments string `json:"arguments,omitempty"`
			Status    string `json:"status,omitempty"`
		}{
			Type:      "function_call",
			CallID:    e.CallID,
			Name:      e.Name,
			Namespace: e.Namespace,
			Arguments: e.Arguments,
			Status:    e.Status,
		}, e.ExtraFields)
	case "function_call_output":
		output := e.Output
		if output == nil {
			output = ""
		} else if parts, ok := output.([]ContentPart); ok {
			if blocks := responsesToolOutputBlocksFromContentParts(parts); blocks != nil {
				output = blocks
			}
		}
		return marshalWithUnknownJSONFields(struct {
			Type   string `json:"type"`
			CallID string `json:"call_id,omitempty"`
			Output any    `json:"output"`
			Status string `json:"status,omitempty"`
		}{
			Type:   "function_call_output",
			CallID: e.CallID,
			Output: output,
			Status: e.Status,
		}, e.ExtraFields)
	case "", "message":
		type msg struct {
			Type    string `json:"type,omitempty"`
			Role    string `json:"role"`
			Content any    `json:"content"`
			Status  string `json:"status,omitempty"`
		}
		return marshalWithUnknownJSONFields(msg{
			Type:    e.Type,
			Role:    e.Role,
			Content: e.Content,
			Status:  e.Status,
		}, e.ExtraFields)
	default:
		if len(bytes.TrimSpace(e.Raw)) > 0 {
			if e.ExtraFields.IsEmpty() {
				return cloneRawMessage(e.Raw), nil
			}
			return mergeUnknownJSONObject(e.Raw, e.ExtraFields.raw)
		}
		return marshalWithUnknownJSONFields(struct {
			Type string `json:"type"`
		}{
			Type: e.Type,
		}, e.ExtraFields)
	}
}

// UnmarshalJSON preserves variant-specific Responses output item fields. This
// is required for lossless Responses passthrough and for replaying reasoning
// and hosted-tool items from a gateway-managed conversation.
func (i *ResponsesOutputItem) UnmarshalJSON(data []byte) error {
	type alias ResponsesOutputItem
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	extraFields, err := extractUnknownJSONFieldsSet(data, responsesOutputItemFields)
	if err != nil {
		return err
	}
	*i = ResponsesOutputItem(decoded)
	i.ExtraFields = extraFields
	return nil
}

// MarshalJSON emits typed output fields together with every unknown field
// retained during decoding.
func (i ResponsesOutputItem) MarshalJSON() ([]byte, error) {
	type alias ResponsesOutputItem
	return marshalWithUnknownJSONFields(alias(i), i.ExtraFields)
}

// MarshalJSON keeps `text` and `annotations` on the wire for output_text
// parts. Both are required by the OpenAI schema: OpenAI always returns
// `annotations: []` there and OpenAI SDK consumers (for example LangChain's
// Responses converter) index into it without a nil check, and an empty
// assistant answer must still serialize `text: ""` rather than drop the
// member. Input parts keep both fields only when a caller supplied them.
func (c ResponsesContentItem) MarshalJSON() ([]byte, error) {
	type alias ResponsesContentItem
	if c.Type != "output_text" {
		return json.Marshal(alias(c))
	}
	if c.Annotations == nil {
		c.Annotations = []json.RawMessage{}
	}
	return json.Marshal(struct {
		alias
		Text        string            `json:"text"`
		Annotations []json.RawMessage `json:"annotations"`
	}{alias(c), c.Text, c.Annotations})
}

// ResponsesBlocksFromContentParts converts typed parts into generic content
// blocks with their type kept verbatim, or returns nil when a part cannot be
// encoded. ContentPart is the Chat content type: its MarshalJSON rewrites
// "input_text" to "text", which the Responses API rejects, so code that
// places typed parts into Responses input must convert them with this helper
// instead of serializing them directly.
func ResponsesBlocksFromContentParts(parts []ContentPart) []any {
	blocks := make([]any, 0, len(parts))
	for _, part := range parts {
		encoded, err := json.Marshal(part)
		if err != nil {
			return nil
		}
		// UseNumber keeps integer extras above 2^53 exact through re-encoding.
		decoder := json.NewDecoder(bytes.NewReader(encoded))
		decoder.UseNumber()
		var block map[string]any
		if err := decoder.Decode(&block); err != nil {
			return nil
		}
		block["type"] = part.Type
		blocks = append(blocks, block)
	}
	return blocks
}

// responsesToolOutputBlocksFromContentParts converts canonical or Responses-named
// typed ContentParts into flat OpenAI Responses tool-output blocks (input_text,
// input_image with a string image_url and flat detail, input_file with flat
// file_* fields), preserving any unknown extra fields on the part or payload.
func responsesToolOutputBlocksFromContentParts(parts []ContentPart) []any {
	if len(parts) == 0 {
		return nil
	}
	blocks := make([]any, 0, len(parts))
	for _, part := range parts {
		block, ok := responsesToolOutputBlockFromPart(part)
		if !ok {
			return nil
		}
		blocks = append(blocks, block)
	}
	return blocks
}

func responsesToolOutputBlockFromPart(part ContentPart) (map[string]any, bool) {
	block := make(map[string]any)
	mergeUnknownFieldsIntoMap(block, part.ExtraFields)
	switch part.Type {
	case "text", "input_text":
		block["type"] = "input_text"
		block["text"] = part.Text
		return block, true
	case "image_url", "input_image":
		if part.ImageURL == nil || part.ImageURL.URL == "" {
			return nil, false
		}
		mergeUnknownFieldsIntoMap(block, part.ImageURL.ExtraFields)
		block["type"] = "input_image"
		block["image_url"] = part.ImageURL.URL
		if part.ImageURL.Detail != "" {
			block["detail"] = part.ImageURL.Detail
		}
		return block, true
	case "file", "input_file":
		if !ValidFilePayload(part.File) {
			return nil, false
		}
		mergeUnknownFieldsIntoMap(block, part.File.ExtraFields)
		block["type"] = "input_file"
		if part.File.FileData != "" {
			block["file_data"] = part.File.FileData
		}
		if part.File.FileURL != "" {
			block["file_url"] = part.File.FileURL
		}
		if part.File.FileID != "" {
			block["file_id"] = part.File.FileID
		}
		if part.File.Filename != "" {
			block["filename"] = part.File.Filename
		}
		return block, true
	default:
		return nil, false
	}
}

func mergeUnknownFieldsIntoMap(dst map[string]any, fields UnknownJSONFields) {
	if fields.IsEmpty() {
		return
	}
	if decoded, err := decodeJSONValueUseNumber(fields.raw); err == nil {
		if m, ok := decoded.(map[string]any); ok {
			for k, v := range m {
				dst[k] = v
			}
		}
	}
}

// IsResponsesToolOutputParts reports whether parts is a non-empty Responses
// function_call_output content array (input_text, input_image, input_file).
// Arbitrary JSON arrays returned as raw tool data (numbers, empty arrays, or
// domain objects) return false so Postel's Law normalizes them to JSON text.
func IsResponsesToolOutputParts(parts []any) bool {
	if len(parts) == 0 {
		return false
	}
	for _, part := range parts {
		partMap, ok := part.(map[string]any)
		if !ok {
			return false
		}
		partType, _ := partMap["type"].(string)
		switch partType {
		case "input_text", "input_image", "input_file":
		default:
			return false
		}
	}
	return true
}

func decodeResponsesMessageContent(raw json.RawMessage) any {
	trimmed := bytes.TrimSpace(raw)
	if IsJSONNull(trimmed) {
		return nil
	}
	content, err := decodeJSONValueUseNumber(trimmed)
	if err != nil {
		return nil
	}
	return content
}

// decodeResponsesToolOutput decodes function_call_output.output: strings stay
// strings, Responses content-part arrays stay structured slices, and any other
// JSON value (objects, scalars, or non-part arrays) is stringified so native
// Responses upstreams and chat translators receive valid tool output.
func decodeResponsesToolOutput(raw json.RawMessage) any {
	trimmed := bytes.TrimSpace(raw)
	if IsJSONNull(trimmed) {
		return ""
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	case '[':
		if decoded, err := decodeJSONValueUseNumber(trimmed); err == nil {
			if parts, ok := decoded.([]any); ok && IsResponsesToolOutputParts(parts) {
				return parts
			}
		}
	}
	return string(trimmed)
}

func decodeJSONValueUseNumber(trimmed []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// cloneRawMessage returns a detached, whitespace-trimmed copy of a raw JSON
// value so stored Raw fields stay independent of the decoder's backing buffer.
func cloneRawMessage(data []byte) json.RawMessage {
	return CloneRawJSON(bytes.TrimSpace(data))
}

// stringifyRawValue converts a json.RawMessage to a string.
// JSON strings are unwrapped; objects/arrays are returned as-is.
func stringifyRawValue(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if IsJSONNull(trimmed) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err == nil {
			return s
		}
	}
	return string(trimmed)
}
