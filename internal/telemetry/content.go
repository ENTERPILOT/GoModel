package telemetry

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"

	"github.com/enterpilot/gomodel/internal/core"
)

const (
	// maxContentBytes caps each captured text part so one huge prompt or
	// completion cannot blow up a span. Longer text is cut at a rune
	// boundary and marked.
	maxContentBytes = core.GenerationContentLimit
	// maxAttributeContentBytes caps the text of one content attribute, so
	// many parts within their own limit cannot add up to an oversized span.
	maxAttributeContentBytes = 512 << 10
	truncatedMarker          = "… [truncated]"
)

// genAIMessage and genAIPart follow the OpenTelemetry GenAI message schema
// used by gen_ai.input.messages and gen_ai.output.messages. Message media and
// file parts keep only their type, and tool_call_response records only text:
// captured content never carries binary payloads or data URLs.
type genAIMessage struct {
	Role         string      `json:"role"`
	Parts        []genAIPart `json:"parts"`
	FinishReason string      `json:"finish_reason,omitempty"`
}

type genAIPart struct {
	Type      string `json:"type"`
	Content   string `json:"content,omitempty"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments any    `json:"arguments,omitempty"`
	Response  string `json:"response,omitempty"`
}

// contentAttributes renders the outcome's request and response messages.
func contentAttributes(outcome core.GenerationOutcome) []attribute.KeyValue {
	var system []genAIPart
	var input, output []genAIMessage
	switch req := outcome.Request.(type) {
	case *core.ChatRequest:
		if req != nil {
			input = chatInputMessages(req.Messages)
		}
	case *core.ResponsesRequest:
		if req != nil {
			system = appendText(nil, req.Instructions)
			input = responsesInputMessages(req.Input)
		}
	}
	switch resp := outcome.Response.(type) {
	case *core.ChatResponse:
		if resp != nil {
			output = chatOutputMessages(resp.Choices)
		}
	case *core.ResponsesResponse:
		if resp != nil {
			output = responsesOutputMessages(resp)
		}
	}

	limitParts(system, maxAttributeContentBytes)
	limitMessages(input)
	limitMessages(output)

	var attrs []attribute.KeyValue
	attrs = appendJSONAttribute(attrs, "gen_ai.system_instructions", system)
	attrs = appendJSONAttribute(attrs, "gen_ai.input.messages", input)
	return appendJSONAttribute(attrs, "gen_ai.output.messages", output)
}

// limitMessages spends the attribute's text budget from the newest message
// backwards, so a long conversation keeps its latest turns intact and loses
// the oldest text first.
func limitMessages(messages []genAIMessage) {
	remaining := maxAttributeContentBytes
	for _, message := range slices.Backward(messages) {
		remaining = limitParts(message.Parts, remaining)
	}
}

// limitParts cuts the parts' text to the remaining budget and returns what
// is left of it.
func limitParts(parts []genAIPart, remaining int) int {
	for i := range parts {
		part := &parts[i]
		part.Content, remaining = spendText(part.Content, remaining)
		part.Response, remaining = spendText(part.Response, remaining)
		switch arguments := part.Arguments.(type) {
		case string:
			part.Arguments, remaining = spendText(arguments, remaining)
		case json.RawMessage:
			if len(arguments) > remaining {
				part.Arguments, remaining = spendText(truncatedMarker, remaining)
				if part.Arguments == "" {
					part.Arguments = nil
				}
			} else {
				remaining -= len(arguments)
			}
		}
	}
	return remaining
}

func spendText(text string, remaining int) (string, int) {
	if len(text) <= remaining {
		return text, remaining - len(text)
	}
	return cutText(text, remaining), 0
}

func appendJSONAttribute[T any](attrs []attribute.KeyValue, key string, value []T) []attribute.KeyValue {
	if len(value) == 0 {
		return attrs
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return attrs
	}
	return append(attrs, attribute.String(key, string(encoded)))
}

func chatInputMessages(messages []core.Message) []genAIMessage {
	out := make([]genAIMessage, 0, len(messages))
	for _, message := range messages {
		if message.Role == "tool" {
			out = append(out, toolResponseMessage(message.ToolCallID, message.Content))
			continue
		}
		parts := appendContentParts(nil, message.Content)
		parts = appendToolCalls(parts, message.ToolCalls)
		out = append(out, genAIMessage{Role: message.Role, Parts: parts})
	}
	return out
}

func toolResponseMessage(callID string, content any) genAIMessage {
	return genAIMessage{Role: "tool", Parts: []genAIPart{{
		Type:     "tool_call_response",
		ID:       callID,
		Response: truncateContent(toolResponseText(content)),
	}}}
}

func toolResponseText(content any) string {
	switch typed := content.(type) {
	case nil:
		return ""
	case string:
		return scrubToolResponseString(typed)
	case []core.ContentPart:
		return extractScrubbedTypedPartsText(typed)
	case []map[string]any:
		if isTelemetryContentPartMaps(typed) {
			return extractScrubbedMapPartsText(typed)
		}
		if text := extractScrubbedMapPartsText(typed); text != "" {
			return text
		}
	case []any:
		if isTelemetryContentParts(typed) {
			return extractScrubbedInterfacePartsText(typed)
		}
		if text := extractScrubbedInterfacePartsText(typed); text != "" {
			return text
		}
	}
	encoded, err := json.Marshal(content)
	if err != nil {
		return ""
	}
	return scrubToolResponseString(string(encoded))
}

func extractScrubbedTypedPartsText(parts []core.ContentPart) string {
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part.Type {
		case "text", "input_text", "output_text":
			if part.Text != "" {
				texts = append(texts, scrubToolResponseString(part.Text))
			}
		}
	}
	return strings.Join(texts, " ")
}

func extractScrubbedMapPartsText(parts []map[string]any) string {
	texts := make([]string, 0, len(parts))
	for _, m := range parts {
		if text := telemetryMapPartText(m); text != "" {
			texts = append(texts, scrubToolResponseString(text))
		}
	}
	return strings.Join(texts, " ")
}

func extractScrubbedInterfacePartsText(parts []any) string {
	texts := make([]string, 0, len(parts))
	for _, raw := range parts {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if text := telemetryMapPartText(m); text != "" {
			texts = append(texts, scrubToolResponseString(text))
		}
	}
	return strings.Join(texts, " ")
}

func telemetryMapPartText(m map[string]any) string {
	t, _ := m["type"].(string)
	switch t {
	case "text", "input_text", "output_text":
		text, _ := m["text"].(string)
		return text
	default:
		return ""
	}
}

const maxJSONScrubDepth = 4

func scrubToolResponseString(s string) string {
	return scrubToolResponseStringDepth(s, 0)
}

func scrubToolResponseStringDepth(s string, depth int) string {
	if isDataURI(s) {
		return "[redacted]"
	}
	if !hasDataSchemeOrUnicodeEscape(s) {
		return s
	}
	if depth >= maxJSONScrubDepth {
		return scrubPlainDataURIs(s)
	}
	var b strings.Builder
	written := 0
	for pos := 0; pos < len(s); {
		if s[pos] != '"' {
			nextQuote := strings.IndexByte(s[pos:], '"')
			end := len(s)
			if nextQuote >= 0 {
				end = pos + nextQuote
			}
			plain := s[pos:end]
			if scrubbed := scrubPlainDataURIs(plain); scrubbed != plain {
				b.WriteString(s[written:pos])
				b.WriteString(scrubbed)
				written = end
			}
			pos = end
			continue
		}

		end, hasEscape, ok := scanJSONStringLiteral(s, pos)
		if !ok {
			plain := s[pos:end]
			if scrubbed := scrubPlainDataURIs(plain); scrubbed != plain {
				b.WriteString(s[written:pos])
				b.WriteString(scrubbed)
				written = end
			}
			pos = end
			continue
		}

		if !hasEscape {
			inner := s[pos+1 : end-1]
			if scrubbed := scrubPlainDataURIs(inner); scrubbed != inner {
				b.WriteString(s[written : pos+1])
				b.WriteString(scrubbed)
				b.WriteByte('"')
				written = end
			}
			pos = end
			continue
		}

		var unescaped string
		if err := json.Unmarshal([]byte(s[pos:end]), &unescaped); err != nil {
			inner := s[pos+1 : end-1]
			if scrubbed := scrubPlainDataURIs(inner); scrubbed != inner {
				b.WriteString(s[written : pos+1])
				b.WriteString(scrubbed)
				b.WriteByte('"')
				written = end
			}
			pos = end
			continue
		}
		if scrubbed := scrubToolResponseStringDepth(unescaped, depth+1); scrubbed != unescaped {
			if reencoded, ok := marshalJSONString(scrubbed); ok {
				b.WriteString(s[written:pos])
				b.Write(reencoded)
				written = end
			}
		}
		pos = end
	}
	if written == 0 {
		return s
	}
	b.WriteString(s[written:])
	return b.String()
}

func marshalJSONString(s string) ([]byte, bool) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, false
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), true
}

// scanJSONStringLiteral scans an RFC 8259 string literal starting at
// s[start] == '"', returning the index after its closing quote and whether any
// backslash escape was seen. Control bytes (< 0x20) or EOF before a closing
// quote return the index stopped at and ok = false.
func scanJSONStringLiteral(s string, start int) (end int, hasEscape bool, ok bool) {
	for i := start + 1; i < len(s); i++ {
		c := s[i]
		if c < 0x20 {
			return i, hasEscape, false
		}
		if c == '\\' {
			hasEscape = true
			i++
			if i >= len(s) {
				return len(s), hasEscape, false
			}
			if s[i] < 0x20 {
				return i, hasEscape, false
			}
			continue
		}
		if c == '"' {
			return i + 1, hasEscape, true
		}
	}
	return len(s), hasEscape, false
}

func isTelemetryContentParts(parts []any) bool {
	if len(parts) == 0 {
		return false
	}
	for _, raw := range parts {
		m, ok := raw.(map[string]any)
		if !ok || !isTelemetryContentPartType(m["type"]) {
			return false
		}
	}
	return true
}

func isTelemetryContentPartMaps(parts []map[string]any) bool {
	if len(parts) == 0 {
		return false
	}
	for _, m := range parts {
		if !isTelemetryContentPartType(m["type"]) {
			return false
		}
	}
	return true
}

func isTelemetryContentPartType(v any) bool {
	t, _ := v.(string)
	switch t {
	case "text", "input_text", "output_text", "refusal",
		"image_url", "input_image", "file", "input_file",
		"input_audio", "video_url":
		return true
	default:
		return false
	}
}

func hasDataSchemeOrUnicodeEscape(s string) bool {
	for i := range len(s) {
		if s[i] == '\\' && i+1 < len(s) && (s[i+1]|0x20) == 'u' {
			return true
		}
		if i+len("data:") <= len(s) &&
			(s[i]|0x20) == 'd' &&
			(s[i+1]|0x20) == 'a' &&
			(s[i+2]|0x20) == 't' &&
			(s[i+3]|0x20) == 'a' &&
			s[i+4] == ':' {
			return true
		}
	}
	return false
}

func isDataURI(s string) bool {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) < len("data:,") || !strings.EqualFold(trimmed[:len("data:")], "data:") {
		return false
	}
	if strings.ContainsAny(trimmed, " \t\r\n\"'\\") {
		return false
	}
	return strings.Contains(trimmed[len("data:"):], ",")
}

func scrubPlainDataURIs(s string) string {
	if isDataURI(s) {
		return "[redacted]"
	}
	var b strings.Builder
	written := 0
	for i := 0; i+len("data:,") <= len(s); i++ {
		if i > 0 && isASCIIAlphaNum(s[i-1]) {
			continue
		}
		if (s[i]|0x20) != 'd' ||
			(s[i+1]|0x20) != 'a' ||
			(s[i+2]|0x20) != 't' ||
			(s[i+3]|0x20) != 'a' ||
			s[i+4] != ':' {
			continue
		}
		end := i + len("data:")
		comma := -1
		for end < len(s) && !isDataURIDelimiter(s[end]) {
			if s[end] == ',' && comma < 0 {
				comma = end
			}
			end++
		}
		if comma < 0 {
			i = end - 1
			continue
		}
		b.WriteString(s[written:i])
		b.WriteString("[redacted]")
		written = end
		i = end - 1
	}
	if written == 0 {
		return s
	}
	b.WriteString(s[written:])
	return b.String()
}

func isASCIIAlphaNum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func isDataURIDelimiter(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', '"', '\'', '\\':
		return true
	default:
		return false
	}
}

func chatOutputMessages(choices []core.Choice) []genAIMessage {
	out := make([]genAIMessage, 0, len(choices))
	for _, choice := range choices {
		role := choice.Message.Role
		if role == "" {
			role = "assistant"
		}
		parts := appendContentParts(nil, choice.Message.Content)
		parts = appendToolCalls(parts, choice.Message.ToolCalls)
		out = append(out, genAIMessage{Role: role, Parts: parts, FinishReason: choice.FinishReason})
	}
	return out
}

// responsesInputMessages accepts every input form a Responses request
// carries: a plain string, decoded input items, or generic JSON items built
// in code.
func responsesInputMessages(input any) []genAIMessage {
	switch typed := input.(type) {
	case string:
		if parts := appendText(nil, typed); len(parts) > 0 {
			return []genAIMessage{{Role: "user", Parts: parts}}
		}
		return nil
	case []core.ResponsesInputElement:
		return responsesItemMessages(typed)
	case []any:
		encoded, err := json.Marshal(typed)
		if err != nil {
			return nil
		}
		var items []core.ResponsesInputElement
		if json.Unmarshal(encoded, &items) != nil {
			return nil
		}
		return responsesItemMessages(items)
	default:
		return nil
	}
}

func responsesItemMessages(items []core.ResponsesInputElement) []genAIMessage {
	out := make([]genAIMessage, 0, len(items))
	for _, item := range items {
		switch item.Type {
		case "", "message":
			role := item.Role
			if role == "" {
				role = "user"
			}
			out = append(out, genAIMessage{Role: role, Parts: appendContentParts(nil, item.Content)})
		case "function_call":
			out = append(out, genAIMessage{Role: "assistant", Parts: []genAIPart{toolCallPart(item.CallID, item.Name, item.Arguments)}})
		case "function_call_output":
			out = append(out, toolResponseMessage(item.CallID, item.Output))
		}
	}
	return out
}

// responsesOutputMessages folds a response's output items into one
// assistant message, the Responses counterpart of a single chat choice.
func responsesOutputMessages(resp *core.ResponsesResponse) []genAIMessage {
	var parts []genAIPart
	for _, item := range resp.Output {
		switch item.Type {
		case "message":
			for _, content := range item.Content {
				switch {
				case content.Text != "":
					parts = appendText(parts, content.Text)
				case content.Refusal != "":
					parts = appendText(parts, content.Refusal)
				}
			}
		case "function_call":
			parts = append(parts, toolCallPart(item.CallID, item.Name, item.Arguments))
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return []genAIMessage{{Role: "assistant", Parts: parts, FinishReason: responsesFinishReason(resp)}}
}

// appendContentParts converts chat or Responses message content: a string,
// typed content parts, or generic JSON parts.
func appendContentParts(parts []genAIPart, content any) []genAIPart {
	switch typed := content.(type) {
	case string:
		return appendText(parts, typed)
	case []core.ContentPart:
		for _, part := range typed {
			parts = appendTypedPart(parts, part.Type, part.Text)
		}
	case []any:
		for _, raw := range typed {
			part, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			partType, _ := part["type"].(string)
			text, _ := part["text"].(string)
			if text == "" {
				text, _ = part["refusal"].(string)
			}
			parts = appendTypedPart(parts, partType, text)
		}
	}
	return parts
}

// appendTypedPart keeps text and reduces any other part to its type.
func appendTypedPart(parts []genAIPart, partType, text string) []genAIPart {
	switch partType {
	case "text", "input_text", "output_text", "refusal":
		return appendText(parts, text)
	case "":
		return parts
	default:
		return append(parts, genAIPart{Type: partType})
	}
}

func appendText(parts []genAIPart, text string) []genAIPart {
	if text == "" {
		return parts
	}
	return append(parts, genAIPart{Type: "text", Content: truncateContent(text)})
}

func appendToolCalls(parts []genAIPart, calls []core.ToolCall) []genAIPart {
	for _, call := range calls {
		parts = append(parts, toolCallPart(call.ID, call.Function.Name, call.Function.Arguments))
	}
	return parts
}

// toolCallPart exports arguments as JSON when they parse, so backends render
// them as an object, and as text otherwise.
func toolCallPart(id, name, arguments string) genAIPart {
	part := genAIPart{Type: "tool_call", ID: id, Name: name}
	if arguments = strings.TrimSpace(arguments); arguments != "" {
		if len(arguments) <= maxContentBytes && json.Valid([]byte(arguments)) {
			part.Arguments = json.RawMessage(arguments)
		} else {
			part.Arguments = truncateContent(arguments)
		}
	}
	return part
}

func truncateContent(text string) string {
	return cutText(text, maxContentBytes)
}

// cutText keeps text within limit bytes, the truncation marker included:
// longer text is cut at a rune boundary and marked, and dropped entirely
// when not even the marker fits.
func cutText(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	if limit < len(truncatedMarker) {
		return ""
	}
	cut := limit - len(truncatedMarker)
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + truncatedMarker
}
