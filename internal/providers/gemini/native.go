package gemini

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"

	"github.com/google/uuid"

	"github.com/enterpilot/gomodel/internal/core"
)

type geminiGenerateContentRequest struct {
	SystemInstruction *geminiContent    `json:"system_instruction,omitempty"`
	Contents          []geminiContent   `json:"contents"`
	Tools             []geminiTool      `json:"tools,omitempty"`
	ToolConfig        *geminiToolConfig `json:"toolConfig,omitempty"`
	GenerationConfig  map[string]any    `json:"generationConfig,omitempty"`
	SafetySettings    []map[string]any  `json:"safetySettings,omitempty"`
	CachedContent     string            `json:"cachedContent,omitempty"`
	// Labels are Vertex AI request labels, for attributing billed usage.
	// Only the Vertex AI backend sets them (see Provider.vertexLabels).
	Labels map[string]string `json:"labels,omitempty"`
	// Store is the Gemini API's per-request opt-out of Google's request
	// storage, which is on by default for new paid-tier projects since
	// October 2026. Only the AI Studio backend sets it: Vertex has no such
	// member and rejects unknown fields.
	Store *bool `json:"store,omitempty"`
}

// chatStore reads the Chat Completions store flag, which has the same meaning
// as Gemini's: whether the provider may retain the request. A value that is
// not a boolean is an error rather than a dropped opt-out.
func chatStore(req *core.ChatRequest) (*bool, error) {
	raw := req.ExtraFields.Lookup("store")
	if core.IsJSONNull(bytes.TrimSpace(raw)) {
		return nil, nil
	}
	var store bool
	if err := json.Unmarshal(raw, &store); err != nil {
		return nil, core.NewInvalidRequestError("store must be a boolean", err)
	}
	return &store, nil
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text                string                  `json:"text,omitempty"`
	InlineData          *geminiBlob             `json:"inline_data,omitempty"`
	InlineDataAlt       *geminiBlob             `json:"inlineData,omitempty"`
	FileData            *geminiFileData         `json:"file_data,omitempty"`
	FunctionCall        *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionCallAlt     *geminiFunctionCall     `json:"function_call,omitempty"`
	FunctionResponse    *geminiFunctionResponse `json:"functionResponse,omitempty"`
	FunctionResponseAlt *geminiFunctionResponse `json:"function_response,omitempty"`
	Thought             bool                    `json:"thought,omitempty"`
	ThoughtSignature    string                  `json:"thoughtSignature,omitempty"`
}

// inlineData returns the inline blob under either spelling: requests are sent
// snake_case (inline_data), but Gemini REST responses come back camelCase
// (inlineData).
func (p geminiPart) inlineData() *geminiBlob {
	if p.InlineData != nil {
		return p.InlineData
	}
	return p.InlineDataAlt
}

func (p geminiPart) functionCall() *geminiFunctionCall {
	if p.FunctionCall != nil {
		return p.FunctionCall
	}
	return p.FunctionCallAlt
}

type geminiBlob struct {
	MimeType string `json:"mime_type,omitempty"`
	// MimeTypeAlt captures the camelCase spelling Gemini REST responses use;
	// requests populate MimeType only.
	MimeTypeAlt string `json:"mimeType,omitempty"`
	Data        string `json:"data,omitempty"`
}

type geminiFileData struct {
	MimeType string `json:"mime_type,omitempty"`
	FileURI  string `json:"file_uri,omitempty"`
}

// Thought signatures cross the OpenAI-compatible API the way Google's own
// OpenAI-compatible endpoint exposes them: a functionCall part's signature as
// tool_calls[].extra_content.google.thought_signature and a text part's as
// message.extra_content.google.thought_signature. A generated image's rides on
// image_url.extra_content.google.thought_signature. Gemini 3 rejects (HTTP 400)
// any functionCall in the history that comes back without its signature.
// skipThoughtSignatureValidator is the placeholder Google documents for
// function calls that never had a signature: a history transferred from
// another model or a call injected by the client.
const skipThoughtSignatureValidator = "skip_thought_signature_validator"

// googleExtraContent is the extra_content.google object.
type googleExtraContent struct {
	ThoughtSignature string `json:"thought_signature"`
}

func thoughtSignatureExtraFields(signature string) core.UnknownJSONFields {
	if signature == "" {
		return core.UnknownJSONFields{}
	}
	encoded, err := json.Marshal(googleExtraContent{ThoughtSignature: signature})
	if err != nil {
		return core.UnknownJSONFields{}
	}
	fields, err := core.UnknownJSONFields{}.WithExtraContent(core.ExtraContentVendorGoogle, encoded)
	if err != nil {
		return core.UnknownJSONFields{}
	}
	return fields
}

// thoughtSignatureFromExtraFields reads a replayed signature. The canonical
// spelling is extra_content.google.thought_signature; a flat thought_signature
// or thoughtSignature member is accepted too, because other gateways and SDKs
// emit the signature that way.
func thoughtSignatureFromExtraFields(fields core.UnknownJSONFields) string {
	if raw := fields.ExtraContent(core.ExtraContentVendorGoogle); len(raw) > 0 {
		var extra googleExtraContent
		if err := json.Unmarshal(raw, &extra); err == nil && extra.ThoughtSignature != "" {
			return extra.ThoughtSignature
		}
	}
	for _, key := range [...]string{"thought_signature", "thoughtSignature"} {
		raw := fields.Lookup(key)
		if len(raw) == 0 {
			continue
		}
		var signature string
		if err := json.Unmarshal(raw, &signature); err == nil && signature != "" {
			return signature
		}
	}
	return ""
}

// toolCallThoughtSignature reads the signature a client replayed with an
// assistant tool call, on the call itself or nested on its function object.
func toolCallThoughtSignature(call core.ToolCall) string {
	if signature := thoughtSignatureFromExtraFields(call.ExtraFields); signature != "" {
		return signature
	}
	return thoughtSignatureFromExtraFields(call.Function.ExtraFields)
}

// requiresThoughtSignature reports whether Gemini validates that every
// functionCall in the history carries a thought signature (Gemini 3 and later).
func requiresThoughtSignature(model string) bool {
	major, _, ok := geminiGeneration(model)
	return ok && major >= 3
}

type geminiFunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name,omitempty"`
	Args json.RawMessage `json:"args,omitempty"`
}

type geminiFunctionResponse struct {
	ID       string          `json:"id,omitempty"`
	Name     string          `json:"name,omitempty"`
	Response json.RawMessage `json:"response,omitempty"`
}

type geminiTool struct {
	FunctionDeclarations []geminiFunctionDeclaration `json:"functionDeclarations,omitempty"`
}

type geminiFunctionDeclaration struct {
	Name                 string          `json:"name,omitempty"`
	Description          string          `json:"description,omitempty"`
	Parameters           json.RawMessage `json:"parameters,omitempty"`
	ParametersJSONSchema json.RawMessage `json:"parametersJsonSchema,omitempty"`
}

type geminiToolConfig struct {
	FunctionCallingConfig geminiFunctionCallingConfig `json:"functionCallingConfig"`
}

type geminiFunctionCallingConfig struct {
	Mode                 string   `json:"mode,omitempty"`
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

type geminiGenerateContentResponse struct {
	Candidates     []geminiCandidate   `json:"candidates,omitempty"`
	PromptFeedback json.RawMessage     `json:"promptFeedback,omitempty"`
	UsageMetadata  geminiUsageMetadata `json:"usageMetadata"`
	ModelVersion   string              `json:"modelVersion,omitempty"`
	ResponseID     string              `json:"responseId,omitempty"`
	ModelStatus    json.RawMessage     `json:"modelStatus,omitempty"`
}

type geminiPromptFeedback struct {
	BlockReason        string `json:"blockReason,omitempty"`
	BlockReasonMessage string `json:"blockReasonMessage,omitempty"`
}

type geminiCandidate struct {
	Content      geminiContent `json:"content"`
	FinishReason string        `json:"finishReason,omitempty"`
	// FinishMessage explains a non-STOP finish in prose, such as why an image
	// model produced no image.
	FinishMessage string          `json:"finishMessage,omitempty"`
	Index         int             `json:"index,omitempty"`
	SafetyRatings json.RawMessage `json:"safetyRatings,omitempty"`
}

type geminiUsageMetadata struct {
	PromptTokenCount           int             `json:"promptTokenCount,omitempty"`
	CachedContentTokenCount    int             `json:"cachedContentTokenCount,omitempty"`
	CandidatesTokenCount       int             `json:"candidatesTokenCount,omitempty"`
	ToolUsePromptTokenCount    int             `json:"toolUsePromptTokenCount,omitempty"`
	ThoughtsTokenCount         int             `json:"thoughtsTokenCount,omitempty"`
	TotalTokenCount            int             `json:"totalTokenCount,omitempty"`
	PromptTokensDetails        json.RawMessage `json:"promptTokensDetails,omitempty"`
	CacheTokensDetails         json.RawMessage `json:"cacheTokensDetails,omitempty"`
	CandidatesTokensDetails    json.RawMessage `json:"candidatesTokensDetails,omitempty"`
	ToolUsePromptTokensDetails json.RawMessage `json:"toolUsePromptTokensDetails,omitempty"`
}

func convertChatRequestToGemini(req *core.ChatRequest) (*geminiGenerateContentRequest, error) {
	if req == nil {
		return nil, core.NewInvalidRequestError("chat request is required", nil)
	}

	out := &geminiGenerateContentRequest{
		Contents: make([]geminiContent, 0, len(req.Messages)),
	}

	systemParts := make([]geminiPart, 0)
	toolCallNames := make(map[string]string)
	signatureRequired := requiresThoughtSignature(req.Model)
	for _, msg := range req.Messages {
		var (
			parts []geminiPart
			err   error
		)
		if strings.TrimSpace(msg.Role) == "tool" {
			parts, err = geminiPartsFromToolMessage(msg, toolCallNames[msg.ToolCallID])
		} else {
			parts, err = geminiPartsFromMessage(msg, signatureRequired)
		}
		if err != nil {
			return nil, err
		}
		if len(parts) == 0 {
			continue
		}

		switch strings.TrimSpace(msg.Role) {
		case "system", "developer":
			systemParts = append(systemParts, parts...)
		case "assistant":
			out.Contents = append(out.Contents, geminiContent{Role: "model", Parts: parts})
			for _, call := range msg.ToolCalls {
				if call.ID != "" && call.Function.Name != "" {
					toolCallNames[call.ID] = call.Function.Name
				}
			}
		case "tool":
			// Gemini expects all responses to a parallel function call turn in
			// one content, so consecutive tool messages share it.
			if last := len(out.Contents) - 1; last >= 0 && isFunctionResponseContent(out.Contents[last]) {
				out.Contents[last].Parts = append(out.Contents[last].Parts, parts...)
				continue
			}
			out.Contents = append(out.Contents, geminiContent{Role: "user", Parts: parts})
		default:
			out.Contents = append(out.Contents, geminiContent{Role: "user", Parts: parts})
		}
	}
	if len(systemParts) > 0 {
		out.SystemInstruction = &geminiContent{Parts: systemParts}
	}

	tools, err := geminiToolsFromOpenAI(req.Tools)
	if err != nil {
		return nil, err
	}
	out.Tools = tools
	out.ToolConfig, err = geminiToolConfigFromOpenAI(req.ToolChoice, hasStrictTool(req.Tools))
	if err != nil {
		return nil, err
	}
	out.GenerationConfig = geminiGenerationConfig(req)
	out.SafetySettings = geminiSafetySettings(req)
	out.CachedContent = geminiCachedContent(req)
	return out, nil
}

// geminiPartsFromMessage converts a system, user or assistant message. With
// signatureRequired set, assistant function calls that carry no thought
// signature get Google's validator-skipping placeholder so a history that did
// not originate from this Gemini model (another provider, a client that
// dropped extra_content) is not rejected outright.
func geminiPartsFromMessage(msg core.Message, signatureRequired bool) ([]geminiPart, error) {
	if len(msg.ToolCalls) > 0 {
		return geminiPartsFromToolCallMessage(msg, signatureRequired), nil
	}
	parts, err := geminiPartsFromContent(msg.Content)
	if err != nil || strings.TrimSpace(msg.Role) != "assistant" {
		return parts, err
	}
	parts = withThoughtSignature(parts, thoughtSignatureFromExtraFields(msg.ExtraFields))
	images, err := core.ChatImages(msg.ExtraFields)
	if err != nil {
		return nil, core.NewInvalidRequestError("invalid assistant images", err)
	}
	imageParts, err := geminiPartsFromContentParts(images)
	if err != nil {
		return nil, err
	}
	return append(parts, imageParts...), nil
}

func geminiPartsFromToolCallMessage(msg core.Message, signatureRequired bool) []geminiPart {
	parts := make([]geminiPart, 0, len(msg.ToolCalls)+1)
	if text := strings.TrimSpace(core.ExtractTextContent(msg.Content)); text != "" {
		// A mixed turn keeps the text part's own signature (message-level
		// extra_content) next to the per-call ones.
		parts = append(parts, geminiPart{Text: text, ThoughtSignature: thoughtSignatureFromExtraFields(msg.ExtraFields)})
	}
	signed := false
	for _, call := range msg.ToolCalls {
		args := json.RawMessage(strings.TrimSpace(call.Function.Arguments))
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		}
		signature := toolCallThoughtSignature(call)
		signed = signed || signature != ""
		parts = append(parts, geminiPart{
			FunctionCall: &geminiFunctionCall{
				ID:   call.ID,
				Name: call.Function.Name,
				Args: args,
			},
			ThoughtSignature: signature,
		})
	}
	// Only the first call of a parallel batch carries a signature, so a turn
	// with at least one signed call is a genuine Gemini turn and is sent back
	// exactly as received.
	if signatureRequired && !signed {
		for i := range parts {
			if parts[i].FunctionCall != nil {
				parts[i].ThoughtSignature = skipThoughtSignatureValidator
			}
		}
	}
	return parts
}

// withThoughtSignature attaches a text turn's signature to its last text part,
// the position Gemini returned it in. Replayed images keep their own signature.
func withThoughtSignature(parts []geminiPart, signature string) []geminiPart {
	if signature == "" || len(parts) == 0 {
		return parts
	}
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i].Text != "" {
			parts[i].ThoughtSignature = signature
			return parts
		}
	}
	if last := &parts[len(parts)-1]; last.ThoughtSignature == "" {
		last.ThoughtSignature = signature
	}
	return parts
}

func geminiPartsFromContent(content core.MessageContent) ([]geminiPart, error) {
	switch content := content.(type) {
	case nil:
		return nil, nil
	case string:
		if content == "" {
			return nil, nil
		}
		return []geminiPart{{Text: content}}, nil
	default:
		parts, ok := core.NormalizeContentParts(content)
		if !ok {
			text := core.ExtractTextContent(content)
			if text == "" {
				return nil, nil
			}
			return []geminiPart{{Text: text}}, nil
		}
		return geminiPartsFromContentParts(parts)
	}
}

// toolCallIDs hands out tool call IDs. Gemini may omit function call IDs, and a
// client matches tool results to calls by ID, so a missing or repeated ID is
// replaced with a generated one. A toolCallIDs lives for one response, but the
// IDs must stay unique across the whole conversation: a client such as Claude
// Code keeps every earlier tool call in its history, and a counter restarting
// at call_0 on each response would collide with them.
type toolCallIDs struct {
	used map[string]struct{}
}

// assign returns id when it is unused, otherwise a generated ID that avoids
// both used IDs and the IDs supplied later in the same response.
func (g *toolCallIDs) assign(id string, supplied map[string]struct{}) string {
	if g.used == nil {
		g.used = make(map[string]struct{})
	}
	if _, taken := g.used[id]; id != "" && !taken {
		g.used[id] = struct{}{}
		return id
	}
	for {
		candidate := "call_" + uuid.New().String()
		_, taken := g.used[candidate]
		_, reserved := supplied[candidate]
		if !taken && !reserved {
			g.used[candidate] = struct{}{}
			return candidate
		}
	}
}

// suppliedToolCallIDs returns the tool call IDs Gemini gives in parts.
func suppliedToolCallIDs(parts []geminiPart) map[string]struct{} {
	supplied := make(map[string]struct{})
	for _, part := range parts {
		if call := part.functionCall(); call != nil && call.ID != "" {
			supplied[call.ID] = struct{}{}
		}
	}
	return supplied
}

// isFunctionResponseContent reports whether content holds tool results, which
// may sit next to the images those tools returned.
func isFunctionResponseContent(content geminiContent) bool {
	return content.Role == "user" && slices.ContainsFunc(content.Parts, func(part geminiPart) bool {
		return part.FunctionResponse != nil
	})
}

func geminiPartsFromToolMessage(msg core.Message, functionName string) ([]geminiPart, error) {
	if functionName == "" {
		functionName = msg.ToolCallID
	}
	response, err := geminiToolResponsePayload(core.ExtractTextContent(msg.Content))
	if err != nil {
		return nil, err
	}
	out := []geminiPart{{
		FunctionResponse: &geminiFunctionResponse{
			ID:       msg.ToolCallID,
			Name:     functionName,
			Response: response,
		},
	}}

	// A function response carries only JSON, so media and inline files follow it
	// as parts of the same turn; unsupported file references fail via
	// geminiPartsFromContentParts rather than being silently dropped.
	parts, _ := core.NormalizeContentParts(msg.Content)
	nonText := slices.DeleteFunc(slices.Clone(parts), func(part core.ContentPart) bool {
		return part.Type == "text" || part.Type == "input_text"
	})
	mediaParts, err := geminiPartsFromContentParts(nonText)
	if err != nil {
		return nil, err
	}
	return append(out, mediaParts...), nil
}

func geminiToolResponsePayload(content string) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return json.RawMessage(`{}`), nil
	}
	if json.Valid([]byte(trimmed)) {
		if strings.HasPrefix(trimmed, "{") {
			return json.RawMessage(trimmed), nil
		}
		encoded, err := json.Marshal(map[string]json.RawMessage{"result": json.RawMessage(trimmed)})
		return json.RawMessage(encoded), err
	}
	encoded, err := json.Marshal(map[string]string{"result": content})
	if err != nil {
		return nil, core.NewInvalidRequestError("failed to marshal Gemini tool response", err)
	}
	return json.RawMessage(encoded), nil
}

func geminiPartsFromContentParts(parts []core.ContentPart) ([]geminiPart, error) {
	out := make([]geminiPart, 0, len(parts))
	for _, part := range parts {
		switch part.Type {
		case "text", "input_text":
			if part.Text != "" {
				out = append(out, geminiPart{Text: part.Text})
			}
		case "image_url", "input_image":
			if part.ImageURL == nil || part.ImageURL.URL == "" {
				continue
			}
			geminiPart, err := geminiPartFromImageURL(part.ImageURL)
			if err != nil {
				return nil, err
			}
			// A replayed generated image keeps its own signature, emitted on
			// image_url so it also survives the Responses API.
			geminiPart.ThoughtSignature = thoughtSignatureFromExtraFields(part.ImageURL.ExtraFields)
			if geminiPart.ThoughtSignature == "" {
				geminiPart.ThoughtSignature = thoughtSignatureFromExtraFields(part.ExtraFields)
			}
			out = append(out, geminiPart)
		case "input_audio":
			if part.InputAudio == nil {
				continue
			}
			out = append(out, geminiPart{InlineData: &geminiBlob{
				MimeType: mimeTypeForAudioFormat(part.InputAudio.Format),
				Data:     part.InputAudio.Data,
			}})
		case "video_url":
			if part.VideoURL == nil || strings.TrimSpace(part.VideoURL.URL) == "" {
				return nil, core.NewInvalidRequestError("gemini native video content requires video_url.url", nil)
			}
			videoPart, err := geminiPartFromVideoURL(part.VideoURL)
			if err != nil {
				return nil, err
			}
			out = append(out, videoPart)
		case "file", "input_file":
			if part.File == nil {
				continue
			}
			rawURL := strings.TrimSpace(part.File.FileData)
			if !strings.HasPrefix(rawURL, "data:") || part.File.FileURL != "" || part.File.FileID != "" {
				return nil, core.NewInvalidRequestError(
					"gemini native file content supports only inline data: URLs in file_data; file_url and file_id are not supported",
					nil,
				)
			}
			mimeType, data, err := parseDataURL(rawURL, "file_data")
			if err != nil {
				return nil, err
			}
			out = append(out, geminiPart{InlineData: &geminiBlob{MimeType: mimeType, Data: data}})
		default:
			return nil, core.NewInvalidRequestError("unsupported gemini native content part type: "+part.Type, nil)
		}
	}
	return out, nil
}

// geminiPartFromVideoURL projects a video_url part onto a Gemini part: inline
// data: payloads become inline_data, while YouTube links and Gemini Files API
// URIs become file_data. Gemini does not fetch arbitrary remote URLs, so those
// are rejected rather than silently dropped.
func geminiPartFromVideoURL(video *core.VideoURLContent) (geminiPart, error) {
	rawURL := strings.TrimSpace(video.URL)
	if strings.HasPrefix(rawURL, "data:") {
		mimeType, data, err := parseDataURL(rawURL, "video_url")
		if err != nil {
			return geminiPart{}, err
		}
		if mimeType == "" {
			mimeType = "video/mp4"
		}
		return geminiPart{InlineData: &geminiBlob{MimeType: mimeType, Data: data}}, nil
	}

	if isGeminiFileURI(rawURL) {
		return geminiPart{FileData: &geminiFileData{FileURI: rawURL}}, nil
	}

	return geminiPart{}, core.NewInvalidRequestError(
		"gemini native video_url supports only data: URLs, YouTube links, and Gemini Files API URIs; other remote URLs must be uploaded via the Gemini Files API",
		nil,
	)
}

// isGeminiFileURI reports whether a URL is one Gemini resolves server-side: a
// YouTube video, a Files API resource, or a Cloud Storage object. The host is
// matched exactly after parsing so a lookalike such as
// https://example.com/generativelanguage.googleapis.com/v1beta/files/clip.mp4
// is rejected rather than forwarded as a file reference.
func isGeminiFileURI(rawURL string) bool {
	if strings.HasPrefix(strings.ToLower(rawURL), "gs://") {
		return true
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") {
		return false
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "generativelanguage.googleapis.com":
		return strings.Contains(parsed.EscapedPath(), "/files/")
	case "www.youtube.com", "youtube.com", "m.youtube.com", "youtu.be":
		return true
	default:
		return false
	}
}

func geminiPartFromImageURL(image *core.ImageURLContent) (geminiPart, error) {
	rawURL := strings.TrimSpace(image.URL)
	if strings.HasPrefix(rawURL, "data:") {
		mimeType, data, err := parseDataURL(rawURL, "image_url")
		if err != nil {
			return geminiPart{}, err
		}
		if mimeType == "" {
			mimeType = image.MediaType
		}
		if mimeType == "" {
			mimeType = "image/jpeg"
		}
		return geminiPart{InlineData: &geminiBlob{MimeType: mimeType, Data: data}}, nil
	}

	return geminiPart{}, core.NewInvalidRequestError(
		"gemini native image_url supports only data: URLs; remote URLs must be uploaded via the Gemini Files API or fetched by a future adapter path",
		nil,
	)
}

// parseDataURL splits a data: URL into media type and base64 payload; field
// names the request field reported in validation errors.
func parseDataURL(rawURL, field string) (string, string, error) {
	header, data, ok := strings.Cut(rawURL, ",")
	if !ok {
		return "", "", core.NewInvalidRequestError("invalid data URL in "+field, nil)
	}
	mediaType := strings.TrimPrefix(header, "data:")
	mediaType = strings.TrimSuffix(mediaType, ";base64")
	if parsed, _, err := mime.ParseMediaType(mediaType); err == nil {
		mediaType = parsed
	}
	if _, err := base64.StdEncoding.DecodeString(data); err != nil {
		return "", "", core.NewInvalidRequestError("invalid base64 data in "+field, err)
	}
	return mediaType, data, nil
}

func mimeTypeForAudioFormat(format string) string {
	format = strings.Trim(strings.ToLower(strings.TrimSpace(format)), ".")
	if format == "" {
		return "audio/mpeg"
	}
	if strings.Contains(format, "/") {
		return format
	}
	return "audio/" + format
}

func geminiToolsFromOpenAI(tools []map[string]any) ([]geminiTool, error) {
	if len(tools) == 0 {
		return nil, nil
	}
	declarations := make([]geminiFunctionDeclaration, 0, len(tools))
	for _, tool := range tools {
		toolType := strings.TrimSpace(fmt.Sprint(tool["type"]))
		if toolType != "function" {
			return nil, core.NewInvalidRequestError("unsupported tool type: "+toolType, nil)
		}
		fn, ok := tool["function"].(map[string]any)
		if !ok {
			return nil, core.NewInvalidRequestError("tool.function must be an object", nil)
		}
		name, _ := fn["name"].(string)
		if strings.TrimSpace(name) == "" {
			return nil, core.NewInvalidRequestError("tool.function.name is required", nil)
		}
		description, _ := fn["description"].(string)
		var parametersJSONSchema json.RawMessage
		if raw, ok := fn["parameters"]; ok {
			encoded, err := geminiParametersJSONSchema(raw)
			if err != nil {
				return nil, err
			}
			parametersJSONSchema = encoded
		}
		declarations = append(declarations, geminiFunctionDeclaration{
			Name:                 name,
			Description:          description,
			ParametersJSONSchema: parametersJSONSchema,
		})
	}
	if len(declarations) == 0 {
		return nil, nil
	}
	return []geminiTool{{FunctionDeclarations: declarations}}, nil
}

func geminiParametersJSONSchema(raw any) (json.RawMessage, error) {
	if raw == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, core.NewInvalidRequestError("failed to marshal Gemini tool parameters", err)
	}
	if bytes.Equal(encoded, []byte("null")) {
		return nil, nil
	}
	stripped, err := validateGeminiParametersJSONSchema(encoded)
	if err != nil {
		return nil, err
	}
	return stripped, nil
}

func validateGeminiParametersJSONSchema(encoded json.RawMessage) (json.RawMessage, error) {
	var schema map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &schema); err != nil {
		return nil, core.NewInvalidRequestError("tool.function.parameters must be an object", nil)
	}
	if schema == nil {
		return nil, core.NewInvalidRequestError("tool.function.parameters must be an object", nil)
	}
	addedType := false
	if rawType, ok := schema["type"]; ok {
		if bytes.Equal(rawType, []byte("null")) {
			return nil, core.NewInvalidRequestError("tool.function.parameters must define an object schema", nil)
		}
		var schemaType string
		if err := json.Unmarshal(rawType, &schemaType); err != nil {
			return nil, core.NewInvalidRequestError("tool.function.parameters must define an object schema", nil)
		}
		if schemaType == "" || schemaType != "object" {
			return nil, core.NewInvalidRequestError("tool.function.parameters must define an object schema", nil)
		}
	} else {
		schema["type"] = json.RawMessage(`"object"`)
		addedType = true
	}
	if _, ok := schema["$schema"]; !ok && !addedType {
		return encoded, nil
	}
	delete(schema, "$schema")
	stripped, err := json.Marshal(schema)
	if err != nil {
		return nil, core.NewInvalidRequestError("failed to marshal Gemini tool parameters", err)
	}
	return stripped, nil
}

// geminiToolConfigFromOpenAI maps tool_choice onto functionCallingConfig. With
// strict set (any tool declared strict: true), the free-choice mode becomes
// VALIDATED, Gemini's AUTO with schema-adherent function calls; ANY already
// guarantees schema adherence.
func geminiToolConfigFromOpenAI(choice any, strict bool) (*geminiToolConfig, error) {
	mode := ""
	var allowed []string

	switch value := choice.(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "none":
			mode = "NONE"
		case "required":
			mode = "ANY"
		case "auto":
			mode = "AUTO"
		}
	case map[string]any:
		choiceType, _ := value["type"].(string)
		switch strings.TrimSpace(choiceType) {
		case "function":
			mode = "ANY"
			if fn, ok := value["function"].(map[string]any); ok {
				if name, _ := fn["name"].(string); name != "" {
					allowed = []string{name}
				}
			}
		case "allowed_tools":
			var err error
			mode, allowed, err = geminiAllowedToolsConfig(value)
			if err != nil {
				return nil, err
			}
		}
	}

	if strict && (mode == "" || mode == "AUTO") {
		mode = "VALIDATED"
	}
	if mode == "" {
		return nil, nil
	}
	return &geminiToolConfig{FunctionCallingConfig: geminiFunctionCallingConfig{
		Mode:                 mode,
		AllowedFunctionNames: allowed,
	}}, nil
}

// geminiAllowedToolsConfig maps an allowed_tools choice onto a mode and the
// allowedFunctionNames subset. Gemini accepts allowedFunctionNames only with
// ANY or VALIDATED, so "auto" becomes VALIDATED: the model may still answer in
// text, but any call is limited to the subset. An empty subset is rejected, as
// OpenAI does, rather than widened to every declared tool.
func geminiAllowedToolsConfig(choice map[string]any) (string, []string, error) {
	names, required, _ := core.AllowedToolsChoice(choice)
	if len(names) == 0 {
		return "", nil, core.NewInvalidRequestError("tool_choice.allowed_tools.tools must list at least one function", nil)
	}
	if required {
		return "ANY", names, nil
	}
	return "VALIDATED", names, nil
}

// hasStrictTool reports whether any function tool asks for strict schema
// adherence.
func hasStrictTool(tools []map[string]any) bool {
	for _, tool := range tools {
		if fn, ok := tool["function"].(map[string]any); ok {
			if strict, _ := fn["strict"].(bool); strict {
				return true
			}
		}
	}
	return false
}

func geminiGenerationConfig(req *core.ChatRequest) map[string]any {
	cfg := make(map[string]any)
	if req.MaxTokens != nil {
		cfg["maxOutputTokens"] = *req.MaxTokens
	} else if raw := req.ExtraFields.Lookup("max_completion_tokens"); len(raw) > 0 {
		var maxTokens int
		if err := json.Unmarshal(raw, &maxTokens); err == nil && maxTokens > 0 {
			cfg["maxOutputTokens"] = maxTokens
		}
	}
	if !dropsSamplingParameters(req.Model) {
		if req.Temperature != nil {
			cfg["temperature"] = *req.Temperature
		}
		if req.TopP != nil {
			cfg["topP"] = *req.TopP
		} else {
			copyJSONNumber(req.ExtraFields.Lookup("top_p"), cfg, "topP")
		}
		copyJSONNumber(req.ExtraFields.Lookup("top_k"), cfg, "topK")
		copyJSONNumber(req.ExtraFields.Lookup("candidate_count"), cfg, "candidateCount")
	}
	copyGeminiSeed(req.ExtraFields.Lookup("seed"), cfg)
	// presence_penalty and frequency_penalty are never forwarded: every
	// current generateContent model (Gemini 2.5, 3.x, 4, Gemma 4, the image
	// models) answers HTTP 400 "Penalty is not enabled for this model", and
	// Google's Gemini 4 migration guide lists both among the parameters to
	// remove because they error.
	copyStopSequences(req.Model, req.ExtraFields.Lookup("stop"), cfg)
	copyResponseFormat(req.ExtraFields.Lookup("response_format"), cfg)
	copyGoogleThinkingConfig(req.ExtraFields.Lookup("extra_body"), cfg)
	if effort := nativeReasoningEffort(req); effort != "" {
		addEffortThinkingConfig(cfg, req.Model, effort)
	}
	if len(cfg) == 0 {
		return nil
	}
	return cfg
}

// nativeReasoningEffort returns the requested reasoning effort: the
// reasoning.effort object, or else the flat Chat Completions reasoning_effort
// string that rides in ExtraFields.
func nativeReasoningEffort(req *core.ChatRequest) string {
	if req.Reasoning != nil {
		if effort := strings.TrimSpace(req.Reasoning.Effort); effort != "" {
			return effort
		}
	}
	var effort string
	if raw := req.ExtraFields.Lookup("reasoning_effort"); len(raw) > 0 && json.Unmarshal(raw, &effort) == nil {
		return strings.TrimSpace(effort)
	}
	return ""
}

// dropsSamplingParameters reports whether temperature, topP, topK and
// candidateCount are left out of the generation config. Google's Gemini 3
// migration guides say to remove the sampling parameters from every request
// ("Gemini 3's reasoning capabilities are optimized for the default settings")
// and list candidate_count as unsupported on Gemini 3.x, so they are dropped
// for Gemini 3 and later while Gemini 2.5 keeps honoring them.
func dropsSamplingParameters(model string) bool {
	major, _, ok := geminiGeneration(model)
	return ok && major >= 3
}

// geminiGeneration parses the "<major>[.<minor>]" generation that follows the
// "gemini-" family prefix in a model ID such as "gemini-3.8-flash",
// "google/gemini-3-pro-preview" or "gemini-2.5-flash-image". It reports
// ok=false for IDs without that prefix (gemma, imagen, embeddings, tuned
// models), which then keep the pre-Gemini-3 behavior.
func geminiGeneration(model string) (major, minor int, ok bool) {
	model = strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(model, "/"); idx >= 0 {
		model = model[idx+1:]
	}
	rest, found := strings.CutPrefix(model, "gemini-")
	if !found {
		return 0, 0, false
	}
	version, _, _ := strings.Cut(rest, "-")
	majorText, minorText, hasMinor := strings.Cut(version, ".")
	major, err := strconv.Atoi(majorText)
	if err != nil || major < 0 {
		return 0, 0, false
	}
	if hasMinor {
		if minor, err = strconv.Atoi(minorText); err != nil || minor < 0 {
			return 0, 0, false
		}
	}
	return major, minor, true
}

func copyJSONNumber(raw json.RawMessage, cfg map[string]any, key string) {
	if len(raw) == 0 {
		return
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&value); err != nil {
		return
	}
	switch v := value.(type) {
	case float64:
		cfg[key] = v
	case json.Number:
		if parsed, err := v.Float64(); err == nil {
			cfg[key] = parsed
		}
	case string:
		if parsed, err := strconv.ParseFloat(v, 64); err == nil {
			cfg[key] = parsed
		}
	}
}

// copyGeminiSeed forwards seed as generationConfig.seed. Gemini declares it
// int32 and answers HTTP 400 for anything else, while OpenAI clients may send
// any integer, so a seed that is not a whole number in the int32 range is
// dropped rather than failing the request. Whole numbers written as 42.0 or
// 1e2 are accepted.
func copyGeminiSeed(raw json.RawMessage, cfg map[string]any) {
	text := strings.Trim(string(bytes.TrimSpace(raw)), `"`)
	seed, err := strconv.ParseFloat(text, 64)
	if err != nil || seed != math.Trunc(seed) || seed < math.MinInt32 || seed > math.MaxInt32 {
		return
	}
	cfg["seed"] = int32(seed)
}

// maxStopSequences is the longest stop list Gemini accepts, on the native
// generateContent API and the OpenAI-compatible endpoint alike: a sixth entry
// answers HTTP 400 "the number of stop_sequences must not exceed 5". A longer
// client list is truncated rather than failed upstream.
const maxStopSequences = 5

func copyStopSequences(model string, raw json.RawMessage, cfg map[string]any) {
	if len(raw) == 0 {
		return
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil && one != "" {
		cfg["stopSequences"] = []string{one}
		return
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil && len(many) > 0 {
		if len(many) > maxStopSequences {
			// Same message as providers.CapStopSequences, which caps the
			// OpenAI-compatible mode: the dropped stops stay visible to
			// operators, without logging the sequences themselves.
			slog.Warn("truncated stop sequences to the provider limit",
				"model", model, "limit", maxStopSequences, "requested", len(many))
			many = many[:maxStopSequences]
		}
		cfg["stopSequences"] = many
	}
}

func copyResponseFormat(raw json.RawMessage, cfg map[string]any) {
	if !json.Valid(raw) {
		return
	}
	switch gjson.GetBytes(raw, "type").String() {
	case "json_object":
		cfg["responseMimeType"] = "application/json"
	case "json_schema":
		cfg["responseMimeType"] = "application/json"
		// responseJsonSchema accepts standard JSON Schema (like the tools'
		// parametersJsonSchema), while responseSchema is an OpenAPI subset
		// that rejects common keywords such as additionalProperties, which
		// OpenAI strict schemas require.
		if schema := gjson.GetBytes(raw, "json_schema.schema"); schema.Exists() {
			cfg["responseJsonSchema"] = responseJSONSchema(schema)
		}
	}
}

// responseJSONSchema returns a response schema as the client wrote it, without
// the $schema keyword Gemini rejects. The schema is not decoded: Gemini writes
// the properties of its answer in the order the schema lists them, and a map
// would sort them and round integer bounds above 2^53.
func responseJSONSchema(schema gjson.Result) json.RawMessage {
	if !schema.IsObject() {
		return json.RawMessage(schema.Raw)
	}
	out := []byte{'{'}
	schema.ForEach(func(key, value gjson.Result) bool {
		if key.String() == "$schema" {
			return true
		}
		if len(out) > 1 {
			out = append(out, ',')
		}
		out = append(append(append(out, key.Raw...), ':'), value.Raw...)
		return true
	})
	return append(out, '}')
}

func copyGoogleThinkingConfig(raw json.RawMessage, cfg map[string]any) {
	if len(raw) == 0 {
		return
	}
	var extra struct {
		Google struct {
			ThinkingConfig map[string]any `json:"thinking_config"`
		} `json:"google"`
	}
	if err := json.Unmarshal(raw, &extra); err == nil && len(extra.Google.ThinkingConfig) > 0 {
		cfg["thinkingConfig"] = normalizeSnakeMapKeys(extra.Google.ThinkingConfig)
	}
}

// addEffortThinkingConfig maps effort onto cfg's thinkingConfig. A thinking
// budget or level the client set in extra_body wins; other client members,
// such as includeThoughts, are kept next to the effort's.
func addEffortThinkingConfig(cfg map[string]any, model, effort string) {
	thinkingConfig := thinkingConfigForEffort(model, effort)
	if len(thinkingConfig) == 0 {
		return
	}
	if existing, ok := cfg["thinkingConfig"].(map[string]any); ok {
		if _, hasBudget := existing["thinkingBudget"]; hasBudget {
			return
		}
		if _, hasLevel := existing["thinkingLevel"]; hasLevel {
			return
		}
		maps.Copy(thinkingConfig, existing)
	}
	cfg["thinkingConfig"] = thinkingConfig
}

func normalizeSnakeMapKeys(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for key, value := range src {
		switch key {
		case "thinking_budget":
			out["thinkingBudget"] = value
		case "thinking_level":
			out["thinkingLevel"] = value
		case "include_thoughts":
			out["includeThoughts"] = value
		default:
			out[key] = value
		}
	}
	return out
}

func thinkingConfigForEffort(model, effort string) map[string]any {
	if isGemmaModel(model) {
		return nil
	}
	effort = strings.ToLower(strings.TrimSpace(effort))
	if strings.Contains(strings.ToLower(model), "gemini-2.5") {
		switch effort {
		case "none":
			return map[string]any{"thinkingBudget": 0}
		case "minimal", "low":
			return map[string]any{"thinkingBudget": 1024}
		case "medium":
			return map[string]any{"thinkingBudget": 8192}
		case "high", "xhigh":
			return map[string]any{"thinkingBudget": 24576}
		default:
			return nil
		}
	}
	switch effort {
	case "none", "minimal":
		if supportsMinimalThinking(model) {
			effort = "minimal"
		} else {
			effort = "low"
		}
	case "xhigh":
		if !supportsXHighThinking(model) {
			effort = "high"
		}
	}
	return map[string]any{"thinkingLevel": effort}
}

// isGemmaModel reports whether model is one of the Gemma open models Google
// serves on the Gemini API. Gemma has no thinking knob: generateContent
// answers HTTP 400 "Thinking level is not supported for this model" to any
// thinkingLevel or thinkingBudget, so a requested reasoning effort is dropped
// rather than translated.
func isGemmaModel(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(model, "/"); idx >= 0 {
		model = model[idx+1:]
	}
	return strings.HasPrefix(model, "gemma-")
}

// supportsMinimalThinking reports whether the model accepts the "minimal"
// thinkingLevel. Gemini 3 Pro models never had it, Gemini 3.7 and 3.8 Flash
// dropped it, and Gemini 4 (Argon, and its successors per Google's Gemini 4
// guide) accepts only low, medium and high; Google answers HTTP 400 for those,
// so the lowest accepted level ("low") is sent instead. Thinking cannot be
// turned off on Gemini 3 or 4, so "none" is clamped the same way. A Gemini 3
// family matches only as a whole dash-delimited prefix of the model ID (after
// any "publisher/" prefix), so "gemini-3.8-flash-cyber" matches while
// "gemini-3.8-pro-preview" or "gemini-3.70-flash" do not.
func supportsMinimalThinking(model string) bool {
	if major, _, ok := geminiGeneration(model); ok && major >= 4 {
		return false
	}
	if isLatestAlias(model) {
		return false
	}
	model = strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(model, "/"); idx >= 0 {
		model = model[idx+1:]
	}
	for _, family := range [...]string{"gemini-3-pro", "gemini-3.1-pro", "gemini-3.7-flash", "gemini-3.8-flash"} {
		if rest, ok := strings.CutPrefix(model, family); ok && (rest == "" || rest[0] == '-') {
			return false
		}
	}
	return true
}

// isLatestAlias reports whether model is one of Google's moving aliases such
// as "gemini-pro-latest" or "gemini-flash-latest". They carry no generation to
// read a thinking-level set from and point at whatever is current, so they get
// the levels every thinking-level model accepts: both aliases answer HTTP 400
// to "minimal" and "xhigh" (verified November 2026).
func isLatestAlias(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(model, "/"); idx >= 0 {
		model = model[idx+1:]
	}
	return strings.HasPrefix(model, "gemini-") && strings.HasSuffix(model, "-latest")
}

// supportsXHighThinking reports whether the model accepts the "xhigh"
// thinkingLevel. Only Gemini 4 Hydrogen does: Gemini 4 Argon and Carbon, the
// Gemini 3 Pro and Flash models and gemini-pro-latest answer HTTP 400
// "Thinking level XHIGH is not supported for this model" (verified November
// 2026), so "high" is sent instead. A model not known to accept it is clamped
// too, because every thinking-level model accepts "high". The family matches
// only as a whole dash-delimited prefix of the model ID (after any
// "publisher/" prefix), so "gemini-4-hydrogen-preview" matches while
// "gemini-4-hydrogenx" does not.
func supportsXHighThinking(model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndex(model, "/"); idx >= 0 {
		model = model[idx+1:]
	}
	rest, ok := strings.CutPrefix(model, "gemini-4-hydrogen")
	return ok && (rest == "" || rest[0] == '-')
}

func geminiSafetySettings(req *core.ChatRequest) []map[string]any {
	raw := req.ExtraFields.Lookup("safety_settings")
	if len(raw) == 0 {
		return nil
	}
	var settings []map[string]any
	if err := json.Unmarshal(raw, &settings); err != nil {
		return nil
	}
	return settings
}

func geminiCachedContent(req *core.ChatRequest) string {
	raw := req.ExtraFields.Lookup("cached_content")
	if len(raw) == 0 {
		return ""
	}
	var cached string
	_ = json.Unmarshal(raw, &cached)
	return cached
}

func nativeChatResponse(req *core.ChatRequest, geminiResp *geminiGenerateContentResponse, providerName string) (*core.ChatResponse, error) {
	if providerName == "" {
		providerName = "gemini"
	}
	if err := geminiBlockedPromptError(geminiResp, providerName); err != nil {
		return nil, err
	}
	if err := unusableTurnError(geminiResp.turnEndings(), geminiResp.UsageMetadata.CandidatesTokenCount, providerName); err != nil {
		return nil, err
	}

	created := time.Now().Unix()
	respID := geminiResp.ResponseID
	if respID == "" {
		respID = "chatcmpl-gemini-" + strconv.FormatInt(created, 10)
	}
	resp := &core.ChatResponse{
		ID:       respID,
		Object:   "chat.completion",
		Created:  created,
		Model:    req.Model,
		Provider: providerName,
		Choices:  make([]core.Choice, 0, len(geminiResp.Candidates)),
		Usage:    usageFromGemini(geminiResp.UsageMetadata),
	}
	for i, candidate := range geminiResp.Candidates {
		index := candidate.Index
		if index == 0 && i > 0 {
			index = i
		}
		content, toolCalls, signature := openAIMessageFromGeminiParts(candidate.Content.Parts, &toolCallIDs{}, suppliedToolCallIDs(candidate.Content.Parts))
		// A tool-call-only turn carries content: null in OpenAI responses; an
		// empty string would surface as an empty Responses message item that
		// clients cannot echo back.
		var messageContent core.MessageContent = content
		if content == "" && len(toolCalls) > 0 {
			messageContent = nil
		}
		extraFields, err := withGeneratedImages(thoughtSignatureExtraFields(signature), candidate.Content.Parts)
		if err != nil {
			return nil, err
		}
		resp.Choices = append(resp.Choices, core.Choice{
			Index: index,
			Message: core.ResponseMessage{
				Role:        "assistant",
				Content:     messageContent,
				ToolCalls:   toolCalls,
				ExtraFields: extraFields,
			},
			FinishReason: finishReasonFromGemini(candidate.FinishReason, len(toolCalls) > 0),
		})
	}
	return resp, nil
}

// withGeneratedImages adds a candidate's generated images (inline image blobs)
// to the message as an OpenRouter-style "images" member, keeping content a
// string. Each image_url part carries a base64 data URL and the image's thought
// signature, which Gemini needs back to edit the image in a later turn.
func withGeneratedImages(fields core.UnknownJSONFields, parts []geminiPart) (core.UnknownJSONFields, error) {
	images := generatedImages(parts)
	if len(images) == 0 {
		return fields, nil
	}
	encoded, err := json.Marshal(images)
	if err != nil {
		return fields, core.NewProviderError("gemini", http.StatusBadGateway, "failed to encode generated images", err)
	}
	return core.MergeUnknownJSONFields(fields, map[string]json.RawMessage{core.ChatImagesField: encoded})
}

// generatedImages returns the image_url parts for a candidate's generated
// images (inline image blobs that are not thoughts).
func generatedImages(parts []geminiPart) []core.ContentPart {
	var images []core.ContentPart
	for _, part := range parts {
		if image, ok := generatedImage(part); ok {
			images = append(images, image)
		}
	}
	return images
}

// generatedImage returns the image_url part for a generated image: an inline
// image blob that is not a thought.
func generatedImage(part geminiPart) (core.ContentPart, bool) {
	blob := part.inlineData()
	if blob == nil || blob.Data == "" || part.Thought {
		return core.ContentPart{}, false
	}
	mimeType := blob.MimeType
	if mimeType == "" {
		mimeType = blob.MimeTypeAlt
	}
	if !strings.HasPrefix(mimeType, "image/") {
		return core.ContentPart{}, false
	}
	return core.ContentPart{
		Type: "image_url",
		ImageURL: &core.ImageURLContent{
			URL:         "data:" + mimeType + ";base64," + blob.Data,
			ExtraFields: thoughtSignatureExtraFields(part.ThoughtSignature),
		},
	}, true
}

func geminiBlockedPromptError(resp *geminiGenerateContentResponse, providerName string) *core.GatewayError {
	if resp == nil || len(resp.Candidates) > 0 {
		return nil
	}
	reason := geminiPromptBlockReason(resp.PromptFeedback)
	if reason == "" {
		return nil
	}
	return nativeProviderError(providerName, "Gemini blocked prompt: "+reason, nil)
}

func geminiPromptBlockReason(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var feedback geminiPromptFeedback
	if err := json.Unmarshal(raw, &feedback); err != nil {
		return ""
	}
	reason := strings.TrimSpace(feedback.BlockReason)
	message := strings.TrimSpace(feedback.BlockReasonMessage)
	switch {
	case reason != "" && message != "":
		return fmt.Sprintf("%s: %s", reason, message)
	case reason != "":
		return reason
	default:
		return message
	}
}

// openAIMessageFromGeminiParts flattens candidate parts into OpenAI text and
// tool calls. A functionCall part's thought signature rides on its tool call;
// the signature of a text turn (Gemini puts it on the last part) is returned
// separately for the message. ids keeps tool call IDs unique across calls, so a
// stream shares one per choice; supplied holds the IDs Gemini gives in the
// same response, which generated IDs avoid.
func openAIMessageFromGeminiParts(parts []geminiPart, ids *toolCallIDs, supplied map[string]struct{}) (string, []core.ToolCall, string) {
	var text strings.Builder
	var signature string
	toolCalls := make([]core.ToolCall, 0)
	for _, part := range parts {
		if part.Text != "" && !part.Thought {
			text.WriteString(part.Text)
		}
		call := part.functionCall()
		// Image signatures ride on their image_url part instead.
		if call == nil && part.inlineData() == nil && part.ThoughtSignature != "" {
			signature = part.ThoughtSignature
		}
		if call != nil {
			id := ids.assign(call.ID, supplied)
			args := strings.TrimSpace(string(call.Args))
			if args == "" {
				args = "{}"
			} else {
				var compact bytes.Buffer
				if err := json.Compact(&compact, []byte(args)); err == nil {
					args = compact.String()
				}
			}
			toolCalls = append(toolCalls, core.ToolCall{
				ID:   id,
				Type: "function",
				Function: core.FunctionCall{
					Name:      call.Name,
					Arguments: args,
				},
				ExtraFields: thoughtSignatureExtraFields(part.ThoughtSignature),
			})
		}
	}
	return text.String(), toolCalls, signature
}

func usageFromGemini(usage geminiUsageMetadata) core.Usage {
	completionTokens := usage.CandidatesTokenCount + usage.ThoughtsTokenCount
	out := core.Usage{
		// Tokens fed back by built-in tools (search, url_context, code
		// execution) are billed as input and counted in totalTokenCount, but
		// reported apart from promptTokenCount.
		PromptTokens:     usage.PromptTokenCount + usage.ToolUsePromptTokenCount,
		CompletionTokens: completionTokens,
		TotalTokens:      usage.TotalTokenCount,
	}
	minimumTotal := out.PromptTokens + out.CompletionTokens
	if out.TotalTokens < minimumTotal {
		out.TotalTokens = out.PromptTokens + out.CompletionTokens
	}

	raw := make(map[string]any)
	promptDetails := promptTokenDetailsFromGemini(usage.PromptTokensDetails)
	if usage.CachedContentTokenCount > 0 {
		raw["cached_content_token_count"] = usage.CachedContentTokenCount
		raw["prompt_cached_tokens"] = usage.CachedContentTokenCount
		if promptDetails == nil {
			promptDetails = &core.PromptTokensDetails{}
		}
		promptDetails.CachedTokens = usage.CachedContentTokenCount
	}
	if promptDetails != nil {
		out.PromptTokensDetails = promptDetails
	}

	if usage.ToolUsePromptTokenCount > 0 {
		raw["tool_use_prompt_token_count"] = usage.ToolUsePromptTokenCount
	}
	completionDetails := completionTokenDetailsFromGemini(usage.CandidatesTokensDetails)
	if usage.ThoughtsTokenCount > 0 {
		raw["thoughts_token_count"] = usage.ThoughtsTokenCount
		raw["completion_reasoning_tokens"] = usage.ThoughtsTokenCount
		if completionDetails == nil {
			completionDetails = &core.CompletionTokensDetails{}
		}
		completionDetails.ReasoningTokens = usage.ThoughtsTokenCount
	}
	if completionDetails != nil {
		out.CompletionTokensDetails = completionDetails
	}
	if len(raw) > 0 {
		out.RawUsage = raw
	}
	return out
}

func promptTokenDetailsFromGemini(raw json.RawMessage) *core.PromptTokensDetails {
	if len(raw) == 0 {
		return nil
	}
	var counts []geminiModalityTokenCount
	if err := json.Unmarshal(raw, &counts); err != nil {
		return nil
	}
	var out core.PromptTokensDetails
	for _, count := range counts {
		switch strings.ToUpper(strings.TrimSpace(count.Modality)) {
		case "AUDIO":
			out.AudioTokens += count.TokenCount
		case "IMAGE":
			out.ImageTokens += count.TokenCount
		case "TEXT":
			out.TextTokens += count.TokenCount
		}
	}
	if out == (core.PromptTokensDetails{}) {
		return nil
	}
	return &out
}

func completionTokenDetailsFromGemini(raw json.RawMessage) *core.CompletionTokensDetails {
	if len(raw) == 0 {
		return nil
	}
	var counts []geminiModalityTokenCount
	if err := json.Unmarshal(raw, &counts); err != nil {
		return nil
	}
	var out core.CompletionTokensDetails
	for _, count := range counts {
		if strings.EqualFold(strings.TrimSpace(count.Modality), "AUDIO") {
			out.AudioTokens += count.TokenCount
		}
	}
	if out == (core.CompletionTokensDetails{}) {
		return nil
	}
	return &out
}

type geminiModalityTokenCount struct {
	Modality   string `json:"modality"`
	TokenCount int    `json:"tokenCount"`
}

// finishReasonFromGemini maps a Gemini finish reason to an OpenAI finish_reason.
//
// MAX_TOKENS, CONTINUATION, and the safety reasons keep their mapping even when
// the candidate also produced tool calls. Those turns were cut off or filtered,
// so a tool call may hold incomplete arguments and must not look ready to run.
// Any other reason with tool calls is "tool_calls".
func finishReasonFromGemini(reason string, hasToolCalls bool) string {
	normalized := strings.ToUpper(strings.TrimSpace(reason))
	switch normalized {
	case "MAX_TOKENS", "CONTINUATION":
		// CONTINUATION is Gemini 4's long-decode cut: the per-request output
		// cap was hit and the candidate carries a continuationToken to resume
		// with. Chat Completions has no resume, so it is a length stop.
		return "length"
	case "SAFETY", "RECITATION", "LANGUAGE", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY", "IMAGE_PROHIBITED_CONTENT", "IMAGE_RECITATION":
		return "content_filter"
	}
	if hasToolCalls {
		return "tool_calls"
	}
	switch normalized {
	case "", "FINISH_REASON_UNSPECIFIED":
		return ""
	case "STOP":
		return "stop"
	default:
		return strings.ToLower(reason)
	}
}

func nativeGenerateEndpoint(model string) string {
	return "/models/" + url.PathEscape(normalizeGeminiModelID(model)) + ":generateContent"
}

func nativeStreamEndpoint(model string) string {
	return "/models/" + url.PathEscape(normalizeGeminiModelID(model)) + ":streamGenerateContent?alt=sse"
}

func normalizeGeminiModelID(model string) string {
	model = strings.TrimSpace(model)
	if idx := strings.LastIndex(model, "/models/"); idx >= 0 {
		model = model[idx+len("/models/"):]
	}
	model = strings.TrimPrefix(model, "models/")
	model = strings.TrimPrefix(model, "google/")
	return model
}

func vertexOpenAIModelID(model string) string {
	model = normalizeGeminiModelID(model)
	if model == "" {
		return ""
	}
	return "google/" + model
}

func displayModelIDFromGemini(model, backend string) string {
	model = normalizeGeminiModelID(model)
	if backend == geminiBackendVertex && model != "" {
		return "google/" + model
	}
	return model
}

// isGeminiExposedModel normalizes provider model names and exposes only the
// model families reachable through the Gemini generateContent and
// OpenAI-compatible endpoints, including the Gemma open models Google serves
// there. Families such as imagen-* use different upstream endpoints; veo-*
// video models are listed for their catalog metadata and pricing.
func isGeminiExposedModel(modelID string) bool {
	modelID = normalizeGeminiModelID(modelID)
	return strings.HasPrefix(modelID, "gemini-") || strings.HasPrefix(modelID, "gemma-") ||
		strings.HasPrefix(modelID, "text-embedding-") || strings.HasPrefix(modelID, "imagen-") ||
		strings.HasPrefix(modelID, "veo-")
}

func nativeProviderError(providerName, message string, err error) *core.GatewayError {
	if providerName == "" {
		providerName = "gemini"
	}
	return core.NewProviderError(providerName, http.StatusBadGateway, message, err)
}
