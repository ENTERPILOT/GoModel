package anthropicapi

import (
	"bytes"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// FromChatResponse renders a canonical chat response in the Anthropic Messages
// response shape.
func FromChatResponse(resp *core.ChatResponse) *MessagesResponse {
	out := &MessagesResponse{
		Type:    "message",
		Role:    "assistant",
		Content: []ResponseContentBlock{},
		Usage:   Usage{},
	}
	if resp == nil {
		return out
	}

	out.ID = normalizeMessageID(resp.ID)
	out.Model = resp.Model
	out.Usage = usageFromCore(resp.Usage)

	if len(resp.Choices) > 0 {
		choice := resp.Choices[0]
		if blocks, ok := thinkingBlocks(choice.Message.ExtraFields); ok {
			out.Content = append(out.Content, blocks...)
		} else if thinking := core.ChatReasoningText(choice.Message.ExtraFields); thinking != "" {
			out.Content = append(out.Content, unsignedThinkingBlock(thinking))
		}
		if text := core.ExtractTextContent(choice.Message.Content); text != "" {
			out.Content = append(out.Content, ResponseContentBlock{Type: "text", Text: text})
		}
		refusal := refusalText(choice.Message.ExtraFields)
		if refusal != "" {
			out.Content = append(out.Content, ResponseContentBlock{Type: "text", Text: refusal})
		}
		for _, call := range choice.Message.ToolCalls {
			out.Content = append(out.Content, ResponseContentBlock{
				Type:         "tool_use",
				ID:           call.ID,
				Name:         call.Function.Name,
				Input:        argumentsToRaw(call.Function.Arguments),
				ExtraContent: call.ExtraFields.Lookup(core.ExtraContentField),
			})
		}
		out.StopReason = stopReasonFromFinish(choice.FinishReason, len(choice.Message.ToolCalls) > 0)
		// Providers that report the matched stop sequence natively carry it as
		// a choice extension; surface it per the Anthropic contract. OpenAI's
		// finish_reason "stop" conflates natural and stop-parameter stops, so
		// OpenAI-family providers keep reporting "end_turn".
		if choice.StopSequence != "" && out.StopReason == "end_turn" {
			out.StopReason = "stop_sequence"
			sequence := choice.StopSequence
			out.StopSequence = &sequence
		}
		if refusal != "" && (out.StopReason == "" || out.StopReason == "end_turn") {
			out.StopReason = "refusal"
		}
	}
	if out.StopReason == "" {
		out.StopReason = "end_turn"
	}
	return out
}

// usageFromCore renders a canonical chat response's usage in the Anthropic
// shape (see anthropicUsage).
func usageFromCore(usage core.Usage) Usage {
	return anthropicUsage(
		usage.PromptTokens,
		usage.CompletionTokens,
		intFromRaw(usage.RawUsage["cache_read_input_tokens"]),
		intFromRaw(usage.RawUsage["cache_creation_input_tokens"]),
		usage.PromptTokensDetails,
	)
}

// anthropicUsage renders token counts in the Anthropic shape, where
// input_tokens excludes cached tokens: input_tokens + cache_read_input_tokens +
// cache_creation_input_tokens is the whole prompt. A provider reporting in that
// shape names its cache counts cache_read_input_tokens and
// cache_creation_input_tokens (nativeRead, nativeWrite), which pass through.
// OpenAI-family providers instead report a prompt_tokens total that includes
// cached_tokens and cache_write_tokens, so those are taken out of it. Both the
// response and the stream converter render through here so the two agree.
func anthropicUsage(promptTokens, outputTokens, nativeRead, nativeWrite int, details *core.PromptTokensDetails) Usage {
	if nativeRead > 0 || nativeWrite > 0 || details == nil {
		return Usage{
			InputTokens:              promptTokens,
			OutputTokens:             outputTokens,
			CacheReadInputTokens:     nativeRead,
			CacheCreationInputTokens: nativeWrite,
		}
	}
	read, write := details.CachedTokens, details.CacheWriteTokens
	return Usage{
		InputTokens:              max(promptTokens-read-write, 0),
		OutputTokens:             outputTokens,
		CacheReadInputTokens:     read,
		CacheCreationInputTokens: write,
	}
}

// normalizeMessageID ensures the response carries an Anthropic-style msg_ id.
func normalizeMessageID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if strings.HasPrefix(id, "msg_") {
		return id
	}
	return "msg_" + id
}

// thinkingBlocks renders the thinking blocks a provider preserved as replay
// state (extra_content.anthropic.thinking_blocks). Anthropic clients echo the
// content array back verbatim, and Anthropic rejects a thinking block whose
// signature is missing, so the signature belongs on the block itself rather
// than in the gateway's own member. ok is false when there is no usable replay
// state, which is when the caller falls back to reasoning_content text.
func thinkingBlocks(fields core.UnknownJSONFields) ([]ResponseContentBlock, bool) {
	raw := fields.ExtraContent(core.ExtraContentVendorAnthropic)
	if len(raw) == 0 {
		return nil, false
	}
	var extra struct {
		ThinkingBlocks []ResponseContentBlock `json:"thinking_blocks"`
	}
	if err := json.Unmarshal(raw, &extra); err != nil || len(extra.ThinkingBlocks) == 0 {
		return nil, false
	}
	for i, block := range extra.ThinkingBlocks {
		if block.Type == "thinking" && block.Signature == nil {
			extra.ThinkingBlocks[i].Signature = emptySignature()
		}
	}
	return extra.ThinkingBlocks, true
}

// unsignedThinkingBlock renders reasoning text a provider produced without a
// signature. The Anthropic schema marks signature required on a thinking
// block, so a strictly typed client rejects a block that omits it; the empty
// string says "this reasoning is not signed" without pretending otherwise.
// Anthropic refuses any signature it did not mint, so the gateway drops such a
// block again on its way back in rather than forwarding it to Claude.
func unsignedThinkingBlock(thinking string) ResponseContentBlock {
	return ResponseContentBlock{Type: "thinking", Thinking: thinking, Signature: emptySignature()}
}

func emptySignature() *string {
	empty := ""
	return &empty
}

// refusalText returns the refusal string from a chat message's extra fields,
// or "" if absent, null, or empty.
func refusalText(fields core.UnknownJSONFields) string {
	raw := fields.Lookup("refusal")
	if len(raw) == 0 {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return ""
	}
	return text
}

// argumentsToRaw renders a tool-call arguments string as a JSON object value.
func argumentsToRaw(arguments string) json.RawMessage {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" {
		return json.RawMessage("{}")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(trimmed)); err != nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(compact.Bytes())
}

// stopReasonFromFinish maps an OpenAI finish_reason to an Anthropic stop_reason.
//
// "length" and "content_filter" always keep their own reason, with or without
// tool calls: the reply was cut off, so a tool_use block may hold incomplete
// input that the client must not run.
//
// Otherwise a response carrying tool calls reports "tool_use": OpenAI-family
// providers report finish_reason "stop" alongside tool calls when a tool is
// forced via tool_choice.
func stopReasonFromFinish(finish string, hasToolCalls bool) string {
	if hasToolCalls && finish != "length" && finish != "content_filter" {
		return "tool_use"
	}
	switch finish {
	case "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	case "tool_calls":
		return "tool_use"
	case "content_filter":
		// The model declined or was stopped by the provider's safety
		// system; Anthropic reports that as a refusal.
		return "refusal"
	case "":
		return ""
	default:
		return finish
	}
}

// intFromRaw coerces a value decoded from a raw usage map into an int.
func intFromRaw(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0
		}
		return int(n)
	default:
		return 0
	}
}
