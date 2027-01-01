package openai

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"maps"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/requestparams"
)

// OpenAI Chat Completions rejects or silently degrades some requests that the
// Responses API serves fully. For those, the provider sends the chat request to
// /v1/responses and renders the result back as a chat completion. Everything
// else stays on Chat Completions, and a request whose fields the translation
// cannot carry exactly stays there too, so routing never loses data.

// Responses adapts OpenAI reasoning effort against ModelRuntimeTraits before
// forwarding to /v1/responses.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	return p.CompatibleProvider.Responses(ctx, adaptResponsesRequestWithContext(ctx, req))
}

// StreamResponses adapts OpenAI reasoning effort against ModelRuntimeTraits
// before streaming from /v1/responses.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	return p.CompatibleProvider.StreamResponses(ctx, adaptResponsesRequestWithContext(ctx, req))
}

func adaptResponsesRequestWithContext(ctx context.Context, req *core.ResponsesRequest) *core.ResponsesRequest {
	return AdaptResponsesRequestWithContext(ctx, "openai", req)
}

// AdaptResponsesRequestWithContext adapts a Responses API request using the
// target model's traits and any active effort ceiling (including optional
// cap_default_reasoning_effort). Shared by OpenAI, GitHub Copilot, and Bedrock
// Mantle native Responses paths.
func AdaptResponsesRequestWithContext(ctx context.Context, providerType string, req *core.ResponsesRequest) *core.ResponsesRequest {
	if req == nil {
		return nil
	}
	traits := core.ResolveModelTraits(ctx, providerType, req.Model)
	if traits.ThinkingMode == core.ThinkingUnsupported {
		if req.Reasoning == nil {
			return req
		}
		adapted := *req
		adapted.Reasoning = nil
		return &adapted
	}
	ceilings := core.RequestCeilingsFromContext(ctx)
	if req.Reasoning != nil {
		if effort := strings.TrimSpace(req.Reasoning.Effort); effort != "" {
			mapped, keep := clampOpenAIResponsesEffort(traits, effort, ceilings.ReasoningEffort)
			if !keep {
				adapted := *req
				if traits.ThinkingMode != core.ThinkingOnDemand && strings.TrimSpace(req.Reasoning.Summary) != "" {
					adapted.Reasoning = &core.Reasoning{Summary: req.Reasoning.Summary}
				} else {
					adapted.Reasoning = nil
				}
				return &adapted
			}
			if mapped == effort {
				return req
			}
			adapted := *req
			reasoning := *req.Reasoning
			reasoning.Effort = mapped
			adapted.Reasoning = &reasoning
			return &adapted
		}
	}
	if ceilings.CapDefaultReasoningEffort && ceilings.ReasoningEffort != "" &&
		(traits.ThinkingMode == core.ThinkingDefaultOn || traits.ThinkingMode == core.ThinkingAlwaysOn) {
		ceilingRank := requestparams.EffortRank(ceilings.ReasoningEffort)
		if ceilingRank >= 0 && (traits.DefaultEffortRank < 0 || int(traits.DefaultEffortRank) > ceilingRank) {
			mapped, keep := clampOpenAIResponsesEffort(traits, ceilings.ReasoningEffort, ceilings.ReasoningEffort)
			if !keep {
				return req
			}
			adapted := *req
			var reasoning core.Reasoning
			if req.Reasoning != nil {
				reasoning = *req.Reasoning
			}
			reasoning.Effort = mapped
			adapted.Reasoning = &reasoning
			return &adapted
		}
	}
	return req
}

func clampOpenAIResponsesEffort(traits core.ModelRuntimeTraits, effort, ceiling string) (string, bool) {
	if traits.ThinkingMode == core.ThinkingOnDemand &&
		(strings.EqualFold(effort, "none") || strings.EqualFold(effort, "off")) {
		return "", false
	}
	return traits.ClampEffortWithinCeiling(effort, ceiling)
}

// ChatCompletion serves the request through Chat Completions, or through the
// Responses API when Chat Completions cannot serve it (see needsResponses).
// Stop sequences the model rejects are emulated (see takeStopSequences).
func (p *Provider) ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	req, stops, err := takeStopSequencesWithContext(ctx, req)
	if err != nil {
		return nil, err
	}
	req = providers.ChatWithinEffortCeiling(ctx, req, func(candidate *core.ChatRequest) string {
		return sentEffortWithContext(ctx, candidate)
	})
	var resp *core.ChatResponse
	if responsesReq, ok := responsesRouteWithContext(ctx, req); ok {
		routed, err := p.Responses(ctx, responsesReq)
		if err != nil {
			return nil, err
		}
		resp, err = chatResponseFromResponses(routed, p.providerName)
		if err != nil {
			return nil, err
		}
	} else if resp, err = p.CompatibleProvider.ChatCompletion(ctx, req); err != nil {
		return nil, err
	}
	applyStopSequences(resp, stops)
	return resp, nil
}

// StreamChatCompletion is ChatCompletion for streaming requests; a request
// served through the Responses API is streamed back as chat completion chunks.
func (p *Provider) StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	req, stops, err := takeStopSequencesWithContext(ctx, req)
	if err != nil {
		return nil, err
	}
	req = providers.ChatWithinEffortCeiling(ctx, req, func(candidate *core.ChatRequest) string {
		return sentEffortWithContext(ctx, candidate)
	})
	var stream io.ReadCloser
	if responsesReq, ok := responsesRouteWithContext(ctx, req); ok {
		routed, err := p.StreamResponses(ctx, responsesReq)
		if err != nil {
			return nil, err
		}
		includeUsage := req.StreamOptions != nil && req.StreamOptions.IncludeUsage
		stream = newResponsesChatStream(routed, p.providerName, req.Model, includeUsage)
	} else if stream, err = p.CompatibleProvider.StreamChatCompletion(ctx, req); err != nil {
		return nil, err
	}
	if len(stops) > 0 {
		stream = newStopSequenceStream(stream, stops)
	}
	return stream, nil
}

// responsesRouteWithContext returns the Responses request for a chat request
// that must be served through the Responses API and can be translated exactly.
func responsesRouteWithContext(ctx context.Context, req *core.ChatRequest) (*core.ResponsesRequest, bool) {
	if !needsResponsesWithContext(ctx, req) {
		return nil, false
	}
	responsesReq, err := chatToResponsesRequestWithContext(ctx, req)
	if err != nil {
		slog.Debug("chat request stays on Chat Completions", "model", req.Model, "reason", err)
		return nil, false
	}
	return responsesReq, true
}

// errNotTranslatable marks a chat request the Responses translation cannot
// represent exactly; such a request is sent to Chat Completions unchanged.
var errNotTranslatable = errors.New("chat request not translatable to the Responses API")

// chatPassthroughFields are chat request members the Responses API accepts
// under the same name and meaning.
var chatPassthroughFields = []string{"prompt_cache_key", "prompt_cache_retention", "safety_identifier", "store", "metadata"}

// chatMappedFields are chat request members the translation maps onto
// Responses fields.
var chatMappedFields = []string{"max_completion_tokens", "reasoning_effort", "verbosity", "response_format"}

// needsResponsesWithContext reports whether a chat request must be served
// through the Responses API according to ModelRuntimeTraits:
//   - function tools with reasoning on models where Chat Completions requires
//     reasoning_effort "none" (or models that always think);
//   - tool results carrying images or files, or file parts given by URL, on
//     models that support the Responses API.
func needsResponsesWithContext(ctx context.Context, req *core.ChatRequest) bool {
	if req == nil {
		return false
	}
	traits := core.ResolveModelTraits(ctx, "openai", req.Model)
	if len(req.Tools) > 0 && traits.Has(core.TraitSupportsResponses) && traits.Has(core.TraitChatToolsRequireNoReasoning) {
		effort := providers.EffectiveChatEffort(ctx, req, traits)
		if traits.ThinkingMode == core.ThinkingAlwaysOn {
			return true
		}
		if effort != "" {
			if mapped, keep := supportedEffortWithKeep(traits, effort); keep && !reasoningOff(mapped) {
				return true
			}
		}
	}
	return traits.Has(core.TraitSupportsResponses) && hasContentChatCannotCarry(req.Messages)
}

// carriesChatOnlyFields reports whether a message, part or tool call has
// members beyond the ones the translation maps (for example a speaker name).
// Other providers' replay state (extra_content) is removed by the router
// before the request reaches this provider.
func carriesChatOnlyFields(fields core.UnknownJSONFields, assistantMessage bool) bool {
	// reasoning_content is exempt only for assistant messages: it is this
	// converter's own output, so a client echoing it back must not become
	// untranslatable. User and content-part fields remain unsupported.
	if assistantMessage {
		fields = fields.Without("reasoning_content")
	}
	// Replay state belongs in extra_content; Codex pins store: false, so
	// reasoning itself is dropped rather than replayed upstream.
	return !fields.Without(core.ExtraContentField).IsEmpty()
}

// sentEffortWithContext returns the reasoning effort OpenAI is sent for req on
// either route: the requested one as the model takes it, or "" when req names
// no effort.
func sentEffortWithContext(ctx context.Context, req *core.ChatRequest) string {
	traits := core.ResolveModelTraits(ctx, "openai", req.Model)
	effort := providers.EffectiveChatEffort(ctx, req, traits)
	mapped, keep := supportedEffortWithKeep(traits, effort)
	if !keep {
		if traits.ThinkingMode == core.ThinkingOnDemand && reasoningOff(effort) {
			return "none"
		}
		return ""
	}
	return mapped
}

// hasContentChatCannotCarry reports whether any message holds content Chat
// Completions rejects or hides from the model: non-text tool results, or files
// given by URL.
func hasContentChatCannotCarry(messages []core.Message) bool {
	for _, msg := range messages {
		content, err := core.NormalizeMessageContent(msg.Content)
		if err != nil {
			continue
		}
		parts, _ := content.([]core.ContentPart)
		for _, part := range parts {
			if msg.Role == "tool" && part.Type != "text" {
				return true
			}
			if part.Type == "file" && part.File != nil && strings.TrimSpace(part.File.FileURL) != "" {
				return true
			}
		}
	}
	return false
}

// chatToResponsesRequest translates a chat request into a Responses request.
// It returns errNotTranslatable for anything it cannot carry exactly.
// The request is not stored on OpenAI's side (store: false), matching Chat
// Completions, unless the caller set store.
func chatToResponsesRequest(req *core.ChatRequest) (*core.ResponsesRequest, error) {
	return chatToResponsesRequestWithContext(context.Background(), req)
}

func chatToResponsesRequestWithContext(ctx context.Context, req *core.ChatRequest) (*core.ResponsesRequest, error) {
	if !req.ExtraFields.Without(append(chatPassthroughFields, chatMappedFields...)...).IsEmpty() {
		return nil, errNotTranslatable
	}
	input, err := responsesInput(req.Messages)
	if err != nil {
		return nil, err
	}
	tools, err := responsesTools(req.Tools)
	if err != nil {
		return nil, err
	}
	toolChoice, err := responsesToolChoice(req.ToolChoice)
	if err != nil {
		return nil, err
	}
	traits := core.ResolveModelTraits(ctx, "openai", req.Model)
	out := &core.ResponsesRequest{
		Model:             req.Model,
		Input:             input,
		Tools:             tools,
		ToolChoice:        toolChoice,
		ParallelToolCalls: req.ParallelToolCalls,
		Temperature:       samplingForResponsesTraits(ctx, traits, req, req.Temperature),
		TopP:              samplingForResponsesTraits(ctx, traits, req, req.TopP),
		MaxOutputTokens:   req.MaxTokens,
		Stream:            req.Stream,
		User:              req.User,
		ServiceTier:       req.ServiceTier,
		Store:             new(false),
	}
	if traits.Sampling == core.SamplingExclusiveTempTopP && out.Temperature != nil {
		out.TopP = nil
	}
	if err := applyMappedChatFields(ctx, traits, out, req); err != nil {
		return nil, err
	}
	passthrough := map[string]json.RawMessage{}
	for _, name := range chatPassthroughFields {
		if raw := req.ExtraFields.Lookup(name); len(raw) > 0 {
			passthrough[name] = raw
		}
	}
	if store, ok := passthrough["store"]; ok {
		var stored bool
		if err := json.Unmarshal(store, &stored); err != nil {
			return nil, errNotTranslatable
		}
		out.Store = &stored
		delete(passthrough, "store")
	}
	if len(passthrough) > 0 {
		out.ExtraFields = core.UnknownJSONFieldsFromMap(passthrough)
	}
	return out, nil
}

// samplingForResponses keeps a temperature or top_p value only where the
// model accepts it, as the chat path does: always for non-reasoning models,
// and for reasoning models only with reasoning turned off.
func samplingForResponses(req *core.ChatRequest, value *float64) *float64 {
	traits := core.CompileModelRuntimeTraits("openai", req.Model, nil)
	return samplingForResponsesTraits(context.Background(), traits, req, value)
}

func samplingForResponsesTraits(ctx context.Context, traits core.ModelRuntimeTraits, req *core.ChatRequest, value *float64) *float64 {
	switch traits.Sampling {
	case core.SamplingNone:
		return nil
	case core.SamplingWhenReasoningOff:
		effort := providers.EffectiveChatEffort(ctx, req, traits)
		if effort == "" && traits.ThinkingMode == core.ThinkingOnDemand {
			return value
		}
		mapped, keep := supportedEffortWithKeep(traits, effort)
		if !keep {
			if traits.ThinkingMode == core.ThinkingOnDemand {
				return value
			}
			return nil
		}
		if !reasoningOff(mapped) {
			return nil
		}
	}
	return value
}

// applyMappedChatFields sets the Responses fields that chat members map onto:
// the token limit, reasoning effort, and text verbosity and format.
func applyMappedChatFields(ctx context.Context, traits core.ModelRuntimeTraits, out *core.ResponsesRequest, req *core.ChatRequest) error {
	if raw := req.ExtraFields.Lookup("max_completion_tokens"); len(raw) > 0 {
		var limit int
		if err := json.Unmarshal(raw, &limit); err != nil {
			return errNotTranslatable
		}
		out.MaxOutputTokens = &limit
	}
	var summary string
	if req.Reasoning != nil {
		summary = strings.TrimSpace(req.Reasoning.Summary)
	}
	if effort := providers.EffectiveChatEffort(ctx, req, traits); effort != "" {
		if mapped, keep := supportedEffortWithKeep(traits, effort); keep {
			reasoning := &core.Reasoning{Effort: mapped}
			// The Responses API emits reasoning summaries only on request; without
			// one the chat rendering has no reasoning text to surface. A summary
			// the client asked for is kept.
			if !reasoningOff(reasoning.Effort) {
				reasoning.Summary = "auto"
				if summary != "" {
					reasoning.Summary = summary
				}
			}
			out.Reasoning = reasoning
		} else if summary != "" && isReasoningChatTraits(traits) && traits.ThinkingMode != core.ThinkingOnDemand {
			out.Reasoning = &core.Reasoning{Summary: summary}
		}
	} else if summary != "" && isReasoningChatTraits(traits) {
		// A summary alone runs at the model's default effort.
		out.Reasoning = &core.Reasoning{Summary: summary}
	}
	text := map[string]any{}
	if raw := req.ExtraFields.Lookup("verbosity"); len(raw) > 0 {
		var verbosity string
		if err := json.Unmarshal(raw, &verbosity); err != nil {
			return errNotTranslatable
		}
		text["verbosity"] = verbosity
	}
	if raw := req.ExtraFields.Lookup("response_format"); len(raw) > 0 {
		format, err := core.ResponsesTextFormat(raw)
		if err != nil {
			return errNotTranslatable
		}
		text["format"] = format
	}
	if len(text) > 0 {
		out.Text = text
	}
	return nil
}

// responsesInput translates chat messages into Responses input items. An
// assistant message becomes its text plus one function_call item per tool
// call; a tool message becomes a function_call_output item.
func responsesInput(messages []core.Message) ([]any, error) {
	input := make([]any, 0, len(messages))
	for _, msg := range messages {
		content, err := core.NormalizeMessageContent(msg.Content)
		if err != nil || carriesChatOnlyFields(msg.ExtraFields, msg.Role == "assistant") {
			return nil, errNotTranslatable
		}
		switch msg.Role {
		case "system", "developer", "user":
			parts, err := responsesInputContent(content)
			if err != nil {
				return nil, err
			}
			input = append(input, map[string]any{"role": msg.Role, "content": parts})
		case "assistant":
			if !textOnly(content) {
				return nil, errNotTranslatable
			}
			if text := core.ExtractTextContent(content); text != "" {
				input = append(input, map[string]any{
					"role":    "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": text}},
				})
			}
			for _, call := range msg.ToolCalls {
				if (call.Type != "" && call.Type != "function") ||
					carriesChatOnlyFields(call.ExtraFields, false) || carriesChatOnlyFields(call.Function.ExtraFields, false) {
					return nil, errNotTranslatable
				}
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   call.ID,
					"name":      call.Function.Name,
					"arguments": call.Function.Arguments,
				})
			}
		case "tool":
			output, err := functionCallOutput(content)
			if err != nil {
				return nil, err
			}
			input = append(input, map[string]any{"type": "function_call_output", "call_id": msg.ToolCallID, "output": output})
		default:
			return nil, errNotTranslatable
		}
	}
	return input, nil
}

// textOnly reports whether content is a string or text parts with no members
// the translation does not carry.
func textOnly(content any) bool {
	parts, ok := content.([]core.ContentPart)
	if !ok {
		return true
	}
	for _, part := range parts {
		if part.Type != "text" || carriesChatOnlyFields(part.ExtraFields, false) {
			return false
		}
	}
	return true
}

// functionCallOutput renders a tool result: a string stays a string, while a
// list of parts (text, images, files) stays a list, so attachments are visible
// to the model and part boundaries are kept.
func functionCallOutput(content any) (any, error) {
	if text, ok := content.(string); ok {
		return text, nil
	}
	return responsesInputContent(content)
}

// responsesInputContent translates message content into Responses input
// content parts.
func responsesInputContent(content any) ([]any, error) {
	if text, ok := content.(string); ok {
		return []any{map[string]any{"type": "input_text", "text": text}}, nil
	}
	parts, _ := content.([]core.ContentPart)
	out := make([]any, 0, len(parts))
	for _, part := range parts {
		if carriesChatOnlyFields(part.ExtraFields, false) {
			return nil, errNotTranslatable
		}
		switch part.Type {
		case "text":
			out = append(out, map[string]any{"type": "input_text", "text": part.Text})
		case "image_url":
			if part.ImageURL == nil || carriesChatOnlyFields(part.ImageURL.ExtraFields, false) {
				return nil, errNotTranslatable
			}
			detail := part.ImageURL.Detail
			if detail == "" {
				detail = "auto"
			}
			out = append(out, map[string]any{"type": "input_image", "image_url": part.ImageURL.URL, "detail": detail})
		case "file":
			if !core.ValidFilePayload(part.File) || carriesChatOnlyFields(part.File.ExtraFields, false) {
				return nil, errNotTranslatable
			}
			file := map[string]any{"type": "input_file"}
			if part.File.FileData != "" && part.File.Filename == "" {
				// OpenAI rejects inline file data without a filename.
				file["filename"] = core.DefaultFilename(part.File.FileData)
			}
			for key, value := range map[string]string{
				"file_data": part.File.FileData,
				"file_url":  part.File.FileURL,
				"file_id":   part.File.FileID,
				"filename":  part.File.Filename,
			} {
				if value != "" {
					file[key] = value
				}
			}
			out = append(out, file)
		default:
			return nil, errNotTranslatable
		}
	}
	return out, nil
}

// responsesTools translates chat function tools into the flat Responses
// shape. Responses treats a function tool as strict unless told otherwise,
// while Chat Completions does not, so strict is always set explicitly.
func responsesTools(tools []map[string]any) ([]map[string]any, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	out := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		function, ok := tool["function"].(map[string]any)
		if tool["type"] != "function" || !ok {
			return nil, errNotTranslatable
		}
		converted := map[string]any{"type": "function", "strict": false}
		maps.Copy(converted, function)
		out = append(out, converted)
	}
	return out, nil
}

// responsesToolChoice translates a chat tool_choice. Mode strings carry over;
// a named function choice loses its nested function object.
func responsesToolChoice(choice any) (any, error) {
	switch c := choice.(type) {
	case nil:
		return nil, nil
	case string:
		return c, nil
	case map[string]any:
		function, ok := c["function"].(map[string]any)
		if c["type"] != "function" || !ok {
			return nil, errNotTranslatable
		}
		return map[string]any{"type": "function", "name": function["name"]}, nil
	default:
		// A typed choice from an internal caller: decode it into the map form.
		raw, err := json.Marshal(choice)
		var decoded map[string]any
		if err != nil || json.Unmarshal(raw, &decoded) != nil || decoded == nil {
			return nil, errNotTranslatable
		}
		return responsesToolChoice(decoded)
	}
}
