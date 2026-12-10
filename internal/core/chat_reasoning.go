package core

import "github.com/goccy/go-json"

// ChatReasoningMembers returns the chat message members that carry reasoning
// text, in precedence order: the "reasoning_content" extension most providers
// use, then the vendor "reasoning" member (vLLM, Groq, OpenRouter). It returns
// an array, so callers cannot change the order for everyone.
func ChatReasoningMembers() [2]string {
	return [2]string{"reasoning_content", "reasoning"}
}

// ChatReasoningText returns the reasoning text of a chat message's extra
// fields: the first of ChatReasoningMembers() holding a non-empty string.
func ChatReasoningText(fields UnknownJSONFields) string {
	for _, member := range ChatReasoningMembers() {
		raw := fields.Lookup(member)
		if len(raw) == 0 {
			continue
		}
		var text string
		if err := json.Unmarshal(raw, &text); err == nil && text != "" {
			return text
		}
	}
	return ""
}
