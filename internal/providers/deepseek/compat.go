package deepseek

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// jsonSchemaModeEnvVar selects how a json_schema response_format is handled
// for DeepSeek models, which document only json_object output.
const jsonSchemaModeEnvVar = "DEEPSEEK_JSON_SCHEMA_MODE"

// JSONSchemaMode is the handling applied to response_format type json_schema.
type JSONSchemaMode string

const (
	// JSONSchemaDowngrade sends json_object and adds the schema as a system
	// instruction. The output is JSON but no longer schema-enforced upstream.
	JSONSchemaDowngrade JSONSchemaMode = "downgrade"
	// JSONSchemaError rejects the request with an invalid_request_error.
	JSONSchemaError JSONSchemaMode = "error"
)

// LoadJSONSchemaMode resolves DEEPSEEK_JSON_SCHEMA_MODE, defaulting to
// downgrade so clients routed to DeepSeek through a virtual model keep working.
func LoadJSONSchemaMode() JSONSchemaMode {
	value := JSONSchemaMode(strings.ToLower(strings.TrimSpace(os.Getenv(jsonSchemaModeEnvVar))))
	switch value {
	case "":
		return JSONSchemaDowngrade
	case JSONSchemaDowngrade, JSONSchemaError:
		return value
	}
	slog.Warn("invalid "+jsonSchemaModeEnvVar+"; using downgrade", "value", value)
	return JSONSchemaDowngrade
}

// IsModel reports whether a model ID names a DeepSeek model, tolerating a
// vendor or provider prefix such as "deepseek/" or "opencode_go/".
func IsModel(model string) bool {
	return IsModelWithContext(context.Background(), "", model)
}

// IsModelWithContext reports whether a model belongs to the DeepSeek family
// using resolved ModelRuntimeTraits (with ID fallback when metadata is absent).
func IsModelWithContext(ctx context.Context, providerType, model string) bool {
	traits := core.ResolveModelTraits(ctx, providerType, model)
	return traits.Family == "deepseek" || traits.OwnedBy == "deepseek"
}

// AdaptCompatibility applies DeepSeek's request requirements that do not
// depend on the serving provider's reasoning-effort dialect. Providers that
// route to DeepSeek models (deepseek, opencode_go, commandcode) call it from
// their chat request hook, which runs after virtual-model routing has resolved
// the target.
func AdaptCompatibility(req *core.ChatRequest, providerName string, mode JSONSchemaMode) (*core.ChatRequest, error) {
	return AdaptCompatibilityWithContext(context.Background(), req, providerName, mode)
}

// AdaptCompatibilityWithContext applies DeepSeek adaptations gated on model
// capabilities: tool-turn reasoning_content padding for DeepSeek models, file
// part adaptation when pdf_input is unsupported, and json_schema downgrade when
// structured_output is unsupported.
func AdaptCompatibilityWithContext(ctx context.Context, req *core.ChatRequest, providerName string, mode JSONSchemaMode) (*core.ChatRequest, error) {
	if req == nil {
		return req, nil
	}
	traits := core.ResolveModelTraits(ctx, providerName, req.Model)
	adapted, err := padMissingReasoningContent(req)
	if err != nil {
		return nil, err
	}
	if !traits.Has(core.TraitSupportsPDFInput) {
		adapted = adaptFileParts(adapted, providerName)
	}
	if traits.Has(core.TraitSupportsStructuredOutput) {
		return adapted, nil
	}
	return adaptJSONSchemaResponseFormat(adapted, providerName, mode)
}

// inlineFilePlaceholder names an attachment DeepSeek cannot take. A short
// stand-in keeps the turn deliverable: the whole tool result, including any
// text beside the file, would otherwise be rejected upstream.
const inlineFilePlaceholder = "[Attached file not passed to the model: DeepSeek accepts only image attachments]"

// adaptFileParts rewrites file content parts into something DeepSeek accepts.
//
// DeepSeek's file input is images only (webp, png, jpeg, gif; its Files API
// rejects anything else), and it takes an image as an image_url part. A file
// part carrying an image becomes one, so the model still sees it. An inline
// plain-text file becomes a text part carrying its contents, which is all
// DeepSeek would have read from it. Anything else becomes a text note naming
// the file: a PDF read by a Claude Code tool arrives this way, and there is no
// form of it DeepSeek would read, so the note keeps the model aware of the
// attachment instead of failing the turn.
func adaptFileParts(req *core.ChatRequest, providerName string) *core.ChatRequest {
	var adapted *core.ChatRequest
	for i, message := range req.Messages {
		parts, ok := message.Content.([]core.ContentPart)
		if !ok || !slices.ContainsFunc(parts, isFilePart) {
			continue
		}
		rewritten := slices.Clone(parts)
		for j, part := range rewritten {
			if isFilePart(part) {
				// The caller's cache_control breakpoints keep their place, so
				// the replacement inherits the file part's framing.
				rewritten[j] = adaptedFilePart(part, message.Role, providerName, req.Model)
			}
		}
		if adapted == nil {
			clone := *req
			clone.Messages = slices.Clone(req.Messages)
			adapted = &clone
		}
		adapted.Messages[i].Content = rewritten
	}
	if adapted == nil {
		return req
	}
	return adapted
}

// isFilePart reports whether a content part carries an attachment.
func isFilePart(part core.ContentPart) bool {
	return part.Type == "file" && part.File != nil
}

// adaptedFilePart maps one file part onto the image_url DeepSeek reads images
// with, onto a text part for an inline text file, or onto a text note for an
// attachment it cannot take. DeepSeek takes content parts only in user and
// tool messages, so an attachment on any other role becomes the note, which
// keeps the message acceptable upstream.
func adaptedFilePart(part core.ContentPart, role, providerName, model string) core.ContentPart {
	if role == "user" || role == "tool" {
		if url, ok := imageFileURL(part.File); ok {
			return core.ContentPart{
				Type:        "image_url",
				ImageURL:    &core.ImageURLContent{URL: url},
				ExtraFields: part.ExtraFields,
			}
		}
		if text, ok := textFileContent(part.File); ok {
			return core.ContentPart{
				Type:        "text",
				Text:        text,
				ExtraFields: part.ExtraFields,
			}
		}
	}
	// The contents are dropped here, so leave a trace of why a later answer
	// ignored the attachment. The file contents are never logged.
	slog.Debug("dropped attachment DeepSeek cannot read",
		"provider", providerName, "model", model, "filename", strings.TrimSpace(part.File.Filename))
	return core.ContentPart{
		Type:        "text",
		Text:        inlineFilePlaceholderText(part.File),
		ExtraFields: part.ExtraFields,
	}
}

// imageFileURL returns the URL of a file part whose payload is an image
// DeepSeek supports: inline image data, or an http(s) URL whose path names one
// of the four formats its vision input accepts. An uploaded file_id is not a
// URL DeepSeek can resolve from a chat request, so it takes the note path.
func imageFileURL(file *core.FileContent) (string, bool) {
	if data := strings.TrimSpace(file.FileData); data != "" {
		if isSupportedImageDataURL(data) {
			return data, true
		}
		return "", false
	}
	rawURL := strings.TrimSpace(file.FileURL)
	if isSupportedImageURL(rawURL) {
		return rawURL, true
	}
	return "", false
}

// isSupportedImageDataURL reports whether data is a base64 data URL of one of
// the image formats DeepSeek's vision input accepts. image/jpg is not a
// registered media type, but clients send it for JPEG images, so it counts.
func isSupportedImageDataURL(data string) bool {
	meta, payload, ok := strings.Cut(strings.TrimPrefix(strings.ToLower(data), "data:"), ",")
	if !ok || payload == "" || !strings.HasSuffix(meta, ";base64") {
		return false
	}
	mediaType, _, _ := strings.Cut(meta, ";")
	switch mediaType {
	case "image/webp", "image/png", "image/jpeg", "image/jpg", "image/gif":
		return true
	}
	return false
}

// isSupportedImageURL reports whether rawURL is an http(s) URL naming an image
// in one of the formats DeepSeek's vision input accepts. A URL document block
// is almost always a PDF, and DeepSeek rejects a PDF sent as an image_url, so
// only URLs that name a supported image are sent as one.
func isSupportedImageURL(rawURL string) bool {
	lower := strings.ToLower(rawURL)
	if !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") {
		return false
	}
	parsed, err := url.Parse(lower)
	if err != nil || parsed.Host == "" {
		return false
	}
	switch {
	case strings.HasSuffix(parsed.Path, ".png"),
		strings.HasSuffix(parsed.Path, ".jpg"),
		strings.HasSuffix(parsed.Path, ".jpeg"),
		strings.HasSuffix(parsed.Path, ".gif"),
		strings.HasSuffix(parsed.Path, ".webp"):
		return true
	}
	return false
}

// textFileContent returns the contents of an inline plain-text file, headed by
// its filename when the caller supplied one, as the OpenAI adapter does. The
// text is all DeepSeek would have read from the file, so it is sent as text
// rather than dropped.
func textFileContent(file *core.FileContent) (string, bool) {
	text, ok := core.DecodeInlineTextDataURL(file.FileData)
	if !ok {
		return "", false
	}
	if name := strings.TrimSpace(file.Filename); name != "" {
		return name + "\n\n" + text, true
	}
	return text, true
}

// inlineFilePlaceholderText heads the placeholder with the file's name when
// the caller supplied one, so the model still learns what was attached.
func inlineFilePlaceholderText(file *core.FileContent) string {
	if name := strings.TrimSpace(file.Filename); name != "" {
		return inlineFilePlaceholder + " (" + name + ")"
	}
	return inlineFilePlaceholder
}

// padMissingReasoningContent satisfies DeepSeek's thinking-mode rule that a
// request carrying tools replays reasoning_content on every earlier assistant
// turn, including turns without tool calls. Clients may not know DeepSeek
// serves the request, so a non-empty neutral value is added when missing.
func padMissingReasoningContent(req *core.ChatRequest) (*core.ChatRequest, error) {
	if len(req.Tools) == 0 {
		return req, nil
	}

	var adapted *core.ChatRequest
	for i, message := range req.Messages {
		if message.Role != "assistant" || message.ExtraFields.Lookup("reasoning_content") != nil {
			continue
		}

		extra, err := core.MergeUnknownJSONFields(message.ExtraFields, map[string]json.RawMessage{
			"reasoning_content": json.RawMessage(`" "`),
		})
		if err != nil {
			return nil, core.NewInvalidRequestError("failed to adapt DeepSeek assistant message: "+err.Error(), err)
		}
		if adapted == nil {
			copy := *req
			copy.Messages = append([]core.Message(nil), req.Messages...)
			adapted = &copy
		}
		adapted.Messages[i].ExtraFields = extra
	}

	if adapted == nil {
		return req, nil
	}
	return adapted, nil
}

// adaptJSONSchemaResponseFormat handles response_format type json_schema,
// which DeepSeek rejects ("This response_format type is unavailable now").
// Other formats, and malformed ones, are left for the upstream to judge.
func adaptJSONSchemaResponseFormat(req *core.ChatRequest, providerName string, mode JSONSchemaMode) (*core.ChatRequest, error) {
	raw := req.ExtraFields.Lookup("response_format")
	if raw == nil {
		return req, nil
	}
	var format struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Schema      json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if err := json.Unmarshal(raw, &format); err != nil || !strings.EqualFold(strings.TrimSpace(format.Type), "json_schema") {
		return req, nil
	}

	if mode == JSONSchemaError {
		return nil, core.NewInvalidRequestError(fmt.Sprintf(
			"response_format type json_schema is not supported by %s model %q; use json_object", providerName, req.Model), nil)
	}

	extra, err := core.MergeUnknownJSONFields(req.ExtraFields, map[string]json.RawMessage{
		"response_format": json.RawMessage(`{"type":"json_object"}`),
	})
	if err != nil {
		return nil, core.NewInvalidRequestError("failed to adapt DeepSeek response_format: "+err.Error(), err)
	}

	var name, description string
	var schema json.RawMessage
	if format.JSONSchema != nil {
		name, description, schema = format.JSONSchema.Name, format.JSONSchema.Description, format.JSONSchema.Schema
	}
	adapted := *req
	adapted.ExtraFields = extra
	adapted.Messages = withSystemInstruction(req.Messages, jsonSchemaInstruction(name, description, schema))
	slog.Debug("downgraded response_format json_schema to json_object", "provider", providerName, "model", req.Model)
	return &adapted, nil
}

// jsonSchemaInstruction describes the requested schema. DeepSeek's JSON mode
// needs the prompt to ask for JSON and show the expected shape.
func jsonSchemaInstruction(name, description string, schema json.RawMessage) string {
	var b strings.Builder
	b.WriteString("Respond only with a valid JSON object")
	if core.IsJSONNull(bytes.TrimSpace(schema)) {
		b.WriteString(".")
		return b.String()
	}
	b.WriteString(" that conforms to the JSON schema below")
	if name != "" {
		fmt.Fprintf(&b, " (%s)", name)
	}
	b.WriteString(".")
	if description != "" {
		b.WriteString("\nSchema description: ")
		b.WriteString(description)
	}
	b.WriteString("\nJSON schema:\n")
	var compact bytes.Buffer
	if err := json.Compact(&compact, schema); err == nil {
		b.Write(compact.Bytes())
	} else {
		b.Write(bytes.TrimSpace(schema))
	}
	return b.String()
}

// withSystemInstruction returns a copy of messages with a system message
// inserted after any leading system or developer messages.
func withSystemInstruction(messages []core.Message, instruction string) []core.Message {
	i := 0
	for i < len(messages) && (messages[i].Role == "system" || messages[i].Role == "developer") {
		i++
	}
	out := make([]core.Message, 0, len(messages)+1)
	out = append(out, messages[:i]...)
	out = append(out, core.Message{Role: "system", Content: instruction})
	return append(out, messages[i:]...)
}
