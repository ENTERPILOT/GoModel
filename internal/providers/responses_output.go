package providers

import (
	"strings"

	"github.com/goccy/go-json"

	"github.com/google/uuid"

	"github.com/enterpilot/gomodel/internal/core"
)

// MistralContentChunksField is the assistant message member the mistral
// provider fills with the content chunks that have no standard chat
// equivalent, such as the "reference" chunks that cite a tool result.
const MistralContentChunksField = "mistral_content_chunks"

// ResponsesFunctionCallCallID returns the call id if present or generates one.
func ResponsesFunctionCallCallID(callID string) string {
	if strings.TrimSpace(callID) != "" {
		return callID
	}
	return "call_" + uuid.New().String()
}

// ResponsesFunctionCallItemID returns a stable function-call item id.
func ResponsesFunctionCallItemID(callID string) string {
	normalizedCallID := strings.TrimSpace(callID)
	if normalizedCallID == "" {
		normalizedCallID = "call_" + uuid.New().String()
	}
	return "fc_" + normalizedCallID
}

func buildResponsesMessageContent(content any) []core.ResponsesContentItem {
	switch c := content.(type) {
	case string:
		// An empty string is no content: OpenAI never emits an empty text
		// part, and a tool-call turn must not gain a blank message item.
		if c == "" {
			return nil
		}
		return []core.ResponsesContentItem{
			{
				Type:        "output_text",
				Text:        c,
				Annotations: []json.RawMessage{},
			},
		}
	case []core.ContentPart:
		return buildResponsesContentItemsFromParts(c)
	case []any:
		parts, ok := core.NormalizeContentParts(c)
		if !ok {
			return nil
		}
		return buildResponsesContentItemsFromParts(parts)
	default:
		text := core.ExtractTextContent(content)
		if text == "" {
			return nil
		}
		return []core.ResponsesContentItem{
			{
				Type:        "output_text",
				Text:        text,
				Annotations: []json.RawMessage{},
			},
		}
	}
}

func buildResponsesContentItemsFromParts(parts []core.ContentPart) []core.ResponsesContentItem {
	items := make([]core.ResponsesContentItem, 0, len(parts))
	for _, part := range parts {
		switch part.Type {
		case "text":
			items = append(items, core.ResponsesContentItem{
				Type:        "output_text",
				Text:        part.Text,
				Annotations: []json.RawMessage{},
			})
		case "image_url":
			if part.ImageURL == nil {
				continue
			}
			url := strings.TrimSpace(part.ImageURL.URL)
			if url == "" {
				continue
			}
			items = append(items, core.ResponsesContentItem{
				Type: "input_image",
				ImageURL: &core.ImageURLContent{
					URL:         url,
					Detail:      strings.TrimSpace(part.ImageURL.Detail),
					MediaType:   strings.TrimSpace(part.ImageURL.MediaType),
					ExtraFields: core.CloneUnknownJSONFields(part.ImageURL.ExtraFields),
				},
			})
		case "input_audio":
			if part.InputAudio == nil {
				continue
			}
			data := strings.TrimSpace(part.InputAudio.Data)
			format := strings.TrimSpace(part.InputAudio.Format)
			if data == "" || format == "" {
				continue
			}
			items = append(items, core.ResponsesContentItem{
				Type: "input_audio",
				InputAudio: &core.InputAudioContent{
					Data:        data,
					Format:      format,
					ExtraFields: core.CloneUnknownJSONFields(part.InputAudio.ExtraFields),
				},
			})
		case "file":
			if !core.ValidFilePayload(part.File) {
				continue
			}
			items = append(items, core.ResponsesContentItem{
				Type:     "input_file",
				FileData: strings.TrimSpace(part.File.FileData),
				FileURL:  strings.TrimSpace(part.File.FileURL),
				FileID:   strings.TrimSpace(part.File.FileID),
				Filename: strings.TrimSpace(part.File.Filename),
			})
		}
	}
	return items
}

// BuildResponsesOutputItems converts a response message into Responses API output items.
// An optional per-request tool-name map restores namespaced function calls.
func BuildResponsesOutputItems(msg core.ResponseMessage, toolNames ...*ResponsesToolNameMap) []core.ResponsesOutputItem {
	var names *ResponsesToolNameMap
	for _, candidate := range toolNames {
		if candidate != nil {
			names = candidate
			break
		}
	}
	reasoningContent := core.ChatReasoningText(msg.ExtraFields)
	// Replay state on the assistant message belongs to its reasoning, not to
	// its text: Anthropic thinking signatures ride here. It is emitted even
	// when there is no readable reasoning text, because a redacted thinking
	// block has none and still has to reach the client.
	reasoningExtra := msg.ExtraFields.Lookup(core.ExtraContentField)
	output := make([]core.ResponsesOutputItem, 0, len(msg.ToolCalls)+2)
	if reasoningContent != "" || len(reasoningExtra) > 0 {
		extra := map[string]json.RawMessage{"summary": json.RawMessage(`[]`)}
		if len(reasoningExtra) > 0 {
			extra[core.ExtraContentField] = reasoningExtra
		}
		content := []core.ResponsesContentItem{}
		if reasoningContent != "" {
			content = append(content, core.ResponsesContentItem{Type: "reasoning_text", Text: reasoningContent})
		}
		output = append(output, core.ResponsesOutputItem{
			ID:          "rs_" + uuid.New().String(),
			Type:        "reasoning",
			Status:      "completed",
			Content:     content,
			ExtraFields: core.UnknownJSONFieldsFromMap(extra),
		})
	}
	contentItems := buildResponsesMessageContent(msg.Content)
	images := imageGenerationCallItems(msg.ExtraFields)
	// Content chunks need a message item to ride on, even in a turn that has
	// no text next to its tool calls.
	messageExtra := messageItemExtraFields(msg.ExtraFields)
	if len(contentItems) > 0 || !messageExtra.IsEmpty() || (len(msg.ToolCalls) == 0 && len(images) == 0) {
		if len(contentItems) == 0 {
			contentItems = []core.ResponsesContentItem{
				{
					Type:        "output_text",
					Text:        "",
					Annotations: []json.RawMessage{},
				},
			}
		}
		output = append(output, core.ResponsesOutputItem{
			ID:          "msg_" + uuid.New().String(),
			Type:        "message",
			Role:        "assistant",
			Status:      "completed",
			Content:     contentItems,
			ExtraFields: messageExtra,
		})
	}
	output = append(output, images...)
	for _, toolCall := range msg.ToolCalls {
		callID := ResponsesFunctionCallCallID(toolCall.ID)
		name, namespace := responsesToolCallName(toolCall.Function.Name, names)
		item := core.ResponsesOutputItem{
			ID:          ResponsesFunctionCallItemID(callID),
			Type:        "function_call",
			Status:      "completed",
			CallID:      callID,
			Name:        name,
			Arguments:   toolCall.Function.Arguments,
			ExtraFields: toolCallExtraContent(toolCall.ExtraFields),
		}
		setResponsesOutputItemNamespace(&item, namespace)
		output = append(output, item)
	}
	return output
}

// imageGenerationCallItems turns the generated images on a chat message into
// image_generation_call items, the shape OpenAI returns them in: the base64
// image in result, its format in output_format. An image's extra_content (a
// Gemini thought signature) rides on the item so clients replay it. A
// malformed entry is skipped, not every image of the message.
func imageGenerationCallItems(fields core.UnknownJSONFields) []core.ResponsesOutputItem {
	images := core.ChatImageParts(fields.Lookup(core.ChatImagesField))
	items := make([]core.ResponsesOutputItem, 0, len(images))
	for _, image := range images {
		extra, ok := imageGenerationCallFields(image)
		if !ok {
			continue
		}
		items = append(items, core.ResponsesOutputItem{
			ID:          "ig_" + uuid.New().String(),
			Type:        "image_generation_call",
			Status:      "completed",
			ExtraFields: core.UnknownJSONFieldsFromMap(extra),
		})
	}
	return items
}

// imageGenerationCallFields returns the result, output_format and
// extra_content members of the image_generation_call item for one generated
// image. Only base64 data URLs carry an image the item can hold.
func imageGenerationCallFields(image core.ContentPart) (map[string]json.RawMessage, bool) {
	if image.ImageURL == nil {
		return nil, false
	}
	dataURL, isDataURL := strings.CutPrefix(image.ImageURL.URL, "data:")
	mediaType, data, ok := strings.Cut(dataURL, ";base64,")
	if !isDataURL || !ok || data == "" {
		return nil, false
	}
	result, _ := json.Marshal(data)
	format, _ := json.Marshal(strings.TrimPrefix(mediaType, "image/"))
	fields := map[string]json.RawMessage{"result": result, "output_format": format}
	if raw := image.ImageURL.ExtraFields.Lookup(core.ExtraContentField); len(raw) > 0 {
		fields[core.ExtraContentField] = raw
	}
	return fields, true
}

// messageItemExtraFields returns the extra fields of a Responses message item:
// the MistralContentChunksField member of the chat message, moved to
// extra_content.mistral. The other unknown message members stay off the item.
func messageItemExtraFields(fields core.UnknownJSONFields) core.UnknownJSONFields {
	chunks := fields.Lookup(MistralContentChunksField)
	if core.IsJSONNull(chunks) {
		return core.UnknownJSONFields{}
	}
	return core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
		core.ExtraContentField: withMistralContentChunks(nil, chunks),
	})
}

// withMistralContentChunks returns extraContent with chunks set at
// mistral.content_chunks, keeping every other vendor.
//
// Responses has no standard member for these chunks: an annotation needs a
// URL or a file id, and a reference chunk carries only the caller's own
// reference ids. They go in extra_content rather than in a member of their
// own because clients replay output items as they came and OpenAI rejects an
// item with an unknown member; the router already drops extra_content
// vendors before a request reaches a provider that does not own them. The
// chunks are copied as the mistral adapter left them, never interpreted.
func withMistralContentChunks(extraContent, chunks json.RawMessage) json.RawMessage {
	value, err := json.Marshal(map[string]json.RawMessage{core.ContentChunksField: chunks})
	if err != nil {
		return extraContent
	}
	var fields core.UnknownJSONFields
	if len(extraContent) > 0 {
		fields = core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{core.ExtraContentField: extraContent})
	}
	merged, err := fields.WithExtraContent(core.ExtraContentVendorMistral, value)
	if err != nil {
		return extraContent
	}
	return merged.Lookup(core.ExtraContentField)
}

// toolCallExtraContent isolates the extra_content member of a chat tool call
// so it survives on the Responses function_call item that clients replay. The
// other unknown tool-call members are provider metadata, not replay state, so
// only extra_content is forwarded.
func toolCallExtraContent(fields core.UnknownJSONFields) core.UnknownJSONFields {
	raw := fields.Lookup(core.ExtraContentField)
	if len(raw) == 0 {
		return core.UnknownJSONFields{}
	}
	return core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{core.ExtraContentField: raw})
}

// ResponsesIncompleteReason maps a Chat Completions finish reason onto the
// OpenAI Responses incomplete_details reason, or returns "" when the turn
// finished normally. OpenAI reports a truncated or filtered turn as status
// "incomplete" with a reason, so translated providers must do the same
// instead of claiming completion.
func ResponsesIncompleteReason(finishReason string) string {
	switch strings.TrimSpace(finishReason) {
	case "length":
		return "max_output_tokens"
	case "content_filter":
		return "content_filter"
	default:
		return ""
	}
}

// ApplyResponsesFinishReason stamps a translated response with the status and
// incomplete_details implied by the provider's finish reason. The message item
// carries the same status, mirroring what OpenAI emits for a truncated turn.
func ApplyResponsesFinishReason(resp *core.ResponsesResponse, finishReason string) {
	if resp == nil {
		return
	}
	reason := ResponsesIncompleteReason(finishReason)
	if reason == "" {
		return
	}
	resp.Status = "incomplete"
	resp.IncompleteDetails = &core.ResponsesIncompleteDetails{Reason: reason}
	for i := range resp.Output {
		if resp.Output[i].Type == "message" {
			resp.Output[i].Status = "incomplete"
		}
	}
}

// responsesToolCallName maps a flattened Chat Completions tool name back to the
// Responses name and namespace when the current request's map created it.
func responsesToolCallName(flat string, toolNames *ResponsesToolNameMap) (name, namespace string) {
	if decoded, ok := toolNames.Decode(flat); ok {
		return decoded.Name, decoded.Namespace
	}
	return flat, ""
}

func setResponsesOutputItemNamespace(item *core.ResponsesOutputItem, namespace string) {
	if item == nil || strings.TrimSpace(namespace) == "" {
		return
	}
	item.Namespace = namespace
}

// ConvertChatResponseToResponses converts a ChatResponse to a ResponsesResponse.
// An optional per-request tool-name map restores namespaced function calls.
func ConvertChatResponseToResponses(resp *core.ChatResponse, toolNames ...*ResponsesToolNameMap) *core.ResponsesResponse {
	var output []core.ResponsesOutputItem
	if len(resp.Choices) > 0 {
		output = BuildResponsesOutputItems(resp.Choices[0].Message, toolNames...)
	} else {
		output = []core.ResponsesOutputItem{
			{
				ID:     "msg_" + uuid.New().String(),
				Type:   "message",
				Role:   "assistant",
				Status: "completed",
				Content: []core.ResponsesContentItem{
					{
						Type:        "output_text",
						Text:        "",
						Annotations: []json.RawMessage{},
					},
				},
			},
		}
	}

	converted := &core.ResponsesResponse{
		ID:        resp.ID,
		Object:    "response",
		CreatedAt: resp.Created,
		Model:     resp.Model,
		Provider:  resp.Provider,
		Status:    "completed",
		Output:    output,
		Usage: &core.ResponsesUsage{
			InputTokens:             resp.Usage.PromptTokens,
			OutputTokens:            resp.Usage.CompletionTokens,
			TotalTokens:             resp.Usage.TotalTokens,
			PromptTokensDetails:     resp.Usage.PromptTokensDetails,
			CompletionTokensDetails: resp.Usage.CompletionTokensDetails,
			RawUsage:                resp.Usage.RawUsage,
		},
	}
	if len(resp.Choices) > 0 {
		ApplyResponsesFinishReason(converted, resp.Choices[0].FinishReason)
	}
	return converted
}
