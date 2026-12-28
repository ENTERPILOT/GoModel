package core

import (
	"bytes"
	stdjson "encoding/json"
	"fmt"
	"maps"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"
)

// Known-field lists are derived from the struct definitions (json tags) at
// package init, so adding a typed field automatically stops it from being
// captured as an unknown extra field. ContentSchema swagger phantoms share
// tags with real fields, which is harmless here (duplicates in the list).
var (
	responsesRequestFields        = jsonFieldSetOf(ResponsesRequest{})
	responsesUtilityRequestFields = jsonFieldSetOf(ResponseInputTokensRequest{})
	responsesOutputItemFields     = jsonFieldSetOf(ResponsesOutputItem{})

	responsesInputFunctionCallFields       = []string{"type", "call_id", "id", "name", "namespace", "arguments", "status"}
	responsesInputFunctionCallOutputFields = []string{"type", "call_id", "status", "output"}
	responsesInputMessageFields            = []string{"type", "role", "status", "content"}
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
// The body decodes in place first so large multimodal input arrays are not copied
// per nesting level; anything that path rejects falls back to the reference decode.
func (r *ResponsesRequest) UnmarshalJSON(data []byte) error {
	if r.unmarshalJSONInPlace(data) != nil {
		return r.unmarshalJSONReference(data)
	}
	return nil
}

func (r *ResponsesRequest) unmarshalJSONInPlace(data []byte) error {
	type alias ResponsesRequest
	rawInput := bytes.TrimSpace(lastMatchingJSONMember(data, "input"))
	switch {
	case len(rawInput) == 0 || rawInput[0] == '[' || bytes.Equal(rawInput, []byte("null")):
		var raw struct {
			alias
			// Shadows alias.Input so the decoder checks array/null shape
			// without copying the input payload.
			Input    []struct{}     `json:"input"`
			Provider providerMember `json:"provider"`
		}
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		var input any
		if len(rawInput) > 0 && rawInput[0] == '[' {
			items, err := decodeJSONObjectSliceMember[ResponsesInputElement](data, "input")
			if err != nil {
				return err
			}
			input = items
		}
		extraFields, err := extractUnknownJSONFieldsSet(data, responsesRequestFields)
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
	case rawInput[0] == '"':
		var raw struct {
			alias
			Input    string         `json:"input"`
			Provider providerMember `json:"provider"`
		}
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		extraFields, err := extractUnknownJSONFieldsSet(data, responsesRequestFields)
		if err != nil {
			return err
		}
		if extraFields, err = raw.Provider.withProviderRouting(extraFields); err != nil {
			return err
		}
		*r = ResponsesRequest(raw.alias)
		r.Provider = raw.Provider.name
		r.Input = raw.Input
		r.ExtraFields = extraFields
		return nil
	default:
		return errUnexpectedJSONKind
	}
}

func (r *ResponsesRequest) unmarshalJSONReference(data []byte) error {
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
		if elements, err := decodeJSONObjectSlice[ResponsesInputElement](trimmed); err == nil {
			return elements, nil
		}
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
// field to populate variant-specific fields without copying nested content or
// tool-output payloads into an intermediate map.
func (e *ResponsesInputElement) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		return fmt.Errorf("expected JSON object")
	}

	var (
		rawType, rawName, rawNamespace       []byte
		rawCallID, rawID, rawStatus          []byte
		rawArguments, rawOutput              []byte
		rawRole, rawContent                  []byte
		hasCallID, hasID, hasArgs, hasOutput bool
		hasContent                           bool
	)
	parseJSONInPlace(trimmed).ForEach(func(key, value gjson.Result) bool {
		v := jsonResultBytes(value)
		switch key.Str {
		case "type":
			rawType = v
		case "name":
			rawName = v
		case "namespace":
			rawNamespace = v
		case "call_id":
			rawCallID = v
			hasCallID = true
		case "id":
			rawID = v
			hasID = true
		case "status":
			rawStatus = v
		case "arguments":
			rawArguments = v
			hasArgs = true
		case "output":
			rawOutput = v
			hasOutput = true
		case "role":
			rawRole = v
		case "content":
			rawContent = v
			hasContent = true
		}
		return true
	})

	*e = ResponsesInputElement{}
	if rawType != nil {
		_ = json.Unmarshal(rawType, &e.Type)
	}

	var knownFields []string
	switch e.Type {
	case "function_call":
		if rawName != nil {
			_ = json.Unmarshal(rawName, &e.Name)
		}
		if rawNamespace != nil {
			_ = json.Unmarshal(rawNamespace, &e.Namespace)
		}
		// Accept both call_id and id for compatibility.
		if hasCallID {
			_ = json.Unmarshal(rawCallID, &e.CallID)
		} else if hasID {
			_ = json.Unmarshal(rawID, &e.CallID)
		}
		if rawStatus != nil {
			_ = json.Unmarshal(rawStatus, &e.Status)
		}
		if hasArgs {
			e.Arguments = stringifyRawValue(rawArguments)
		}
		knownFields = responsesInputFunctionCallFields
	case "function_call_output":
		if hasCallID {
			_ = json.Unmarshal(rawCallID, &e.CallID)
		}
		if rawStatus != nil {
			_ = json.Unmarshal(rawStatus, &e.Status)
		}
		if hasOutput {
			e.Output = decodeResponsesToolOutput(rawOutput)
		}
		knownFields = responsesInputFunctionCallOutputFields
	case "", "message":
		if rawRole != nil {
			_ = json.Unmarshal(rawRole, &e.Role)
		}
		if rawStatus != nil {
			_ = json.Unmarshal(rawStatus, &e.Status)
		}
		if hasContent {
			e.Content = decodeResponsesMessageContent(rawContent)
		}
		knownFields = responsesInputMessageFields
	default:
		// Unknown item types are preserved verbatim in Raw, which already holds
		// every field. Skip ExtraFields extraction here so a round trip emits Raw
		// once; ExtraFields stays reserved for metadata added after decoding.
		e.Raw = cloneRawMessage(trimmed)
		return nil
	}

	extraFields, err := extractUnknownJSONFields(trimmed, knownFields...)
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
		decoded, err := decodeJSONValue(encoded)
		if err != nil {
			return nil
		}
		block, ok := decoded.(map[string]any)
		if !ok {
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
		filename := part.File.Filename
		if part.File.FileData != "" && filename == "" {
			filename = DefaultFilename(part.File.FileData)
		}
		if filename != "" {
			block["filename"] = filename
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
	if decoded, err := decodeJSONValue(fields.raw); err == nil {
		if m, ok := decoded.(map[string]any); ok {
			maps.Copy(dst, m)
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
	content, err := decodeJSONValue(trimmed)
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
		if mayContainResponsesToolOutputParts(trimmed) {
			if decoded, err := decodeJSONValue(trimmed); err == nil {
				if parts, ok := decoded.([]any); ok && IsResponsesToolOutputParts(parts) {
					return parts
				}
			}
		}
	}
	return string(trimmed)
}

// mayContainResponsesToolOutputParts rejects non-part JSON arrays (such as [],
// [1,2,3], or domain object arrays without "input_*" types) before allocating
// maps for full decoding, while allowing unicode-escaped JSON strings through.
func mayContainResponsesToolOutputParts(trimmed []byte) bool {
	return bytes.Contains(trimmed, []byte("input_")) || bytes.Contains(trimmed, []byte(`\u`))
}

// decodeJSONValue decodes trimmed JSON into its Go representation while
// keeping arbitrary-precision numbers exact on re-encoding. Strings and
// payloads without float64-lossy numbers take the direct byte-slice decoder;
// only payloads carrying 16+ digit integers, decimals, exponents, or -0 fall
// back to stdlib UseNumber.
func decodeJSONValue(trimmed []byte) (any, error) {
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("unexpected end of JSON input")
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, err
		}
		return s, nil
	}
	if !hasNumberNeedingUseNumber(trimmed) {
		var value any
		if err := json.Unmarshal(trimmed, &value); err != nil {
			return nil, err
		}
		return value, nil
	}
	return decodeJSONValueUseNumber(trimmed)
}

func decodeJSONValueUseNumber(trimmed []byte) (any, error) {
	decoder := stdjson.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

func hasNumberNeedingUseNumber(data []byte) bool {
	inString := false
	for i := 0; i < len(data); i++ {
		b := data[i]
		if inString {
			if b == '\\' {
				i++
				continue
			}
			if b == '"' {
				inString = false
			}
			continue
		}
		if b == '"' {
			inString = true
			continue
		}
		if b == '-' || (b >= '0' && b <= '9') {
			neg := b == '-'
			if neg {
				i++
				if i >= len(data) {
					return true
				}
				b = data[i]
			}
			if neg && b == '0' {
				return true
			}
			digits := 0
			for ; i < len(data); i++ {
				c := data[i]
				switch {
				case c >= '0' && c <= '9':
					digits++
					if digits >= 16 {
						return true
					}
				case c == '.', c == 'e', c == 'E', c == '+', c == '-':
					return true
				default:
					i--
					goto nextToken
				}
			}
		}
	nextToken:
	}
	return false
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
