package core

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/goccy/go-json"
)

// ContentPart represents a single OpenAI-compatible multimodal chat content part.
type ContentPart struct {
	Type        string             `json:"type"`
	Text        string             `json:"text,omitempty"`
	VideoURL    *VideoURLContent   `json:"video_url,omitempty"`
	ImageURL    *ImageURLContent   `json:"image_url,omitempty"`
	InputAudio  *InputAudioContent `json:"input_audio,omitempty"`
	File        *FileContent       `json:"file,omitempty"`
	ExtraFields UnknownJSONFields  `json:"-" swaggerignore:"true"`
}

// FileContent carries a document attachment for file parts, mirroring the
// OpenAI Chat Completions file input. FileData is inline content as a data:
// URL (PDF or plain text); FileURL is a remote http(s) document (the Responses
// API input_file.file_url); FileID references a provider-side uploaded file.
// Anthropic document blocks translate to and from this part.
type FileContent struct {
	FileData    string            `json:"file_data,omitempty"`
	FileURL     string            `json:"file_url,omitempty"`
	FileID      string            `json:"file_id,omitempty"`
	Filename    string            `json:"filename,omitempty"`
	ExtraFields UnknownJSONFields `json:"-" swaggerignore:"true"`
}

// DefaultFilename names inline file data that arrived without a filename,
// which OpenAI requires alongside file_data: "document" with the extension of
// the data URL's media type when it is a known document type.
func DefaultFilename(fileData string) string {
	mediaType, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(fileData), "data:"), ";")
	switch strings.ToLower(mediaType) {
	case "application/pdf":
		return "document.pdf"
	case "text/plain":
		return "document.txt"
	default:
		return "document"
	}
}

// ValidFilePayload reports whether a file part carries an attachment: inline
// file_data, a remote file_url, or a provider file_id.
func ValidFilePayload(file *FileContent) bool {
	return file != nil && (strings.TrimSpace(file.FileData) != "" ||
		strings.TrimSpace(file.FileURL) != "" || strings.TrimSpace(file.FileID) != "")
}

// ImageURLContent contains an image reference for image_url parts.
type ImageURLContent struct {
	URL         string            `json:"url"`
	Detail      string            `json:"detail,omitempty"`
	MediaType   string            `json:"media_type,omitempty"`
	ExtraFields UnknownJSONFields `json:"-" swaggerignore:"true"`
}

// InputAudioContent contains inline audio payload metadata.
type InputAudioContent struct {
	Data        string            `json:"data"`
	Format      string            `json:"format,omitempty"`
	ExtraFields UnknownJSONFields `json:"-" swaggerignore:"true"`
}

// ValidInputAudioPayload reports whether an input_audio payload satisfies the
// contract: data is always required, and format may be omitted only when data
// is a data: URI that already carries an explicit media type (used by
// providers such as Xiaomi MiMo ASR).
func ValidInputAudioPayload(data, format string) bool {
	if data == "" {
		return false
	}
	if format != "" {
		return true
	}
	// With format omitted, data must be a data: URI declaring a "type/subtype"
	// media type (e.g. "data:audio/wav;base64,...") so the format can be
	// inferred; a bare or media-type-less data: URI is rejected.
	return dataURIHasMediaType(data)
}

// dataURIHasMediaType reports whether s is a data: URI whose header declares a
// "type/subtype" media type, e.g. "data:audio/wav;base64,....".
func dataURIHasMediaType(s string) bool {
	const scheme = "data:"
	if len(s) < len(scheme) || !strings.EqualFold(s[:len(scheme)], scheme) {
		return false
	}
	meta, _, ok := strings.Cut(s[len(scheme):], ",")
	if !ok {
		return false
	}
	mediaType, _, _ := strings.Cut(meta, ";")
	return strings.Contains(mediaType, "/")
}

func validateInputAudioFields(data, format string) error {
	if !ValidInputAudioPayload(data, format) {
		return fmt.Errorf("input_audio part is missing data or format")
	}
	return nil
}

func (p *ContentPart) UnmarshalJSON(data []byte) error {
	part, err := unmarshalContentPart(data)
	if err != nil {
		return err
	}
	*p = part
	return nil
}

func (p ContentPart) MarshalJSON() ([]byte, error) {
	switch p.Type {
	case "text", "input_text":
		if p.Text == "" {
			return nil, fmt.Errorf("text part is missing text")
		}
		return marshalWithUnknownJSONFields(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{
			Type: "text",
			Text: p.Text,
		}, p.ExtraFields)
	case "image_url", "input_image":
		if p.ImageURL == nil || p.ImageURL.URL == "" {
			return nil, fmt.Errorf("image_url part is missing image_url.url")
		}
		return marshalWithUnknownJSONFields(struct {
			Type     string           `json:"type"`
			ImageURL *ImageURLContent `json:"image_url"`
		}{
			Type:     "image_url",
			ImageURL: p.ImageURL,
		}, p.ExtraFields)
	case "video_url":
		if p.VideoURL == nil || strings.TrimSpace(p.VideoURL.URL) == "" {
			return nil, fmt.Errorf("video_url part is missing video_url.url")
		}
		return marshalWithUnknownJSONFields(struct {
			Type     string           `json:"type"`
			VideoURL *VideoURLContent `json:"video_url"`
		}{Type: "video_url", VideoURL: p.VideoURL}, p.ExtraFields)
	case "input_audio":
		if p.InputAudio == nil {
			return nil, fmt.Errorf("input_audio part is missing data or format")
		}
		if err := validateInputAudioFields(p.InputAudio.Data, p.InputAudio.Format); err != nil {
			return nil, err
		}
		return marshalWithUnknownJSONFields(struct {
			Type       string             `json:"type"`
			InputAudio *InputAudioContent `json:"input_audio"`
		}{
			Type:       "input_audio",
			InputAudio: p.InputAudio,
		}, p.ExtraFields)
	case "file", "input_file":
		if !ValidFilePayload(p.File) {
			return nil, fmt.Errorf("file part is missing file.file_data, file.file_url, or file.file_id")
		}
		return marshalWithUnknownJSONFields(struct {
			Type string       `json:"type"`
			File *FileContent `json:"file"`
		}{
			Type: "file",
			File: p.File,
		}, p.ExtraFields)
	default:
		return nil, fmt.Errorf("unsupported content part type %q", p.Type)
	}
}

func (c *FileContent) UnmarshalJSON(data []byte) error {
	type plain FileContent
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	extraFields, err := extractUnknownJSONFields(data, "file_data", "file_url", "file_id", "filename")
	if err != nil {
		return err
	}
	*c = FileContent(decoded)
	c.ExtraFields = extraFields
	return nil
}

func (c FileContent) MarshalJSON() ([]byte, error) {
	return marshalWithUnknownJSONFields(struct {
		FileData string `json:"file_data,omitempty"`
		FileURL  string `json:"file_url,omitempty"`
		FileID   string `json:"file_id,omitempty"`
		Filename string `json:"filename,omitempty"`
	}{
		FileData: c.FileData,
		FileURL:  c.FileURL,
		FileID:   c.FileID,
		Filename: c.Filename,
	}, c.ExtraFields)
}

func (c *ImageURLContent) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if IsJSONNull(trimmed) {
		return fmt.Errorf("image_url part is missing image_url.url")
	}

	if trimmed[0] == '"' {
		var url string
		if err := json.Unmarshal(trimmed, &url); err != nil {
			return err
		}
		if url == "" {
			return fmt.Errorf("image_url part is missing image_url.url")
		}
		c.URL = url
		c.Detail = ""
		c.MediaType = ""
		c.ExtraFields = UnknownJSONFields{}
		return nil
	}

	var raw struct {
		URL       string `json:"url"`
		Detail    string `json:"detail,omitempty"`
		MediaType string `json:"media_type,omitempty"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	if raw.URL == "" {
		return fmt.Errorf("image_url part is missing image_url.url")
	}
	extraFields, err := extractUnknownJSONFields(trimmed,
		"url",
		"detail",
		"media_type",
	)
	if err != nil {
		return err
	}

	c.URL = raw.URL
	c.Detail = raw.Detail
	c.MediaType = raw.MediaType
	c.ExtraFields = extraFields
	return nil
}

func (c ImageURLContent) MarshalJSON() ([]byte, error) {
	if c.URL == "" {
		return nil, fmt.Errorf("image_url part is missing image_url.url")
	}
	return marshalWithUnknownJSONFields(struct {
		URL       string `json:"url"`
		Detail    string `json:"detail,omitempty"`
		MediaType string `json:"media_type,omitempty"`
	}{
		URL:       c.URL,
		Detail:    c.Detail,
		MediaType: c.MediaType,
	}, c.ExtraFields)
}

func (a *InputAudioContent) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if IsJSONNull(trimmed) {
		return fmt.Errorf("input_audio part is missing data or format")
	}
	if trimmed[0] != '{' {
		return fmt.Errorf("input_audio must be an object")
	}

	var raw struct {
		Data   string `json:"data"`
		Format string `json:"format"`
	}
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return err
	}
	if err := validateInputAudioFields(raw.Data, raw.Format); err != nil {
		return err
	}
	extraFields, err := extractUnknownJSONFields(trimmed,
		"data",
		"format",
	)
	if err != nil {
		return err
	}

	a.Data = raw.Data
	a.Format = raw.Format
	a.ExtraFields = extraFields
	return nil
}

func (a InputAudioContent) MarshalJSON() ([]byte, error) {
	if err := validateInputAudioFields(a.Data, a.Format); err != nil {
		return nil, err
	}
	return marshalWithUnknownJSONFields(struct {
		Data   string `json:"data"`
		Format string `json:"format,omitempty"`
	}{
		Data:   a.Data,
		Format: a.Format,
	}, a.ExtraFields)
}

// UnmarshalMessageContent decodes supported chat message content payloads.
// Chat content accepts plain strings, null, or arrays of supported content parts.
func UnmarshalMessageContent(data []byte) (any, error) {
	trimmed := bytes.TrimSpace(data)
	if IsJSONNull(trimmed) {
		return nil, nil
	}

	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, err
		}
		return text, nil
	case '[':
		var rawParts []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawParts); err != nil {
			return nil, err
		}

		parts := make([]ContentPart, len(rawParts))
		for i, rawPart := range rawParts {
			part, err := unmarshalContentPart(rawPart)
			if err != nil {
				return nil, fmt.Errorf("part %d: %w", i, err)
			}
			parts[i] = part
		}
		return parts, nil
	default:
		return nil, fmt.Errorf("must be a string or array of content parts")
	}
}

// NormalizeMessageContent validates dynamic content and returns its canonical form.
func NormalizeMessageContent(content any) (any, error) {
	switch c := content.(type) {
	case nil:
		return "", nil
	case string:
		return c, nil
	case []ContentPart:
		parts := make([]ContentPart, len(c))
		for i, part := range c {
			normalized, err := normalizeTypedContentPart(part)
			if err != nil {
				return nil, fmt.Errorf("part %d: %w", i, err)
			}
			parts[i] = normalized
		}
		return parts, nil
	case []any:
		parts := make([]ContentPart, len(c))
		for i, part := range c {
			normalized, err := normalizeContentPartValue(part)
			if err != nil {
				return nil, fmt.Errorf("part %d: %w", i, err)
			}
			parts[i] = normalized
		}
		return parts, nil
	default:
		return nil, fmt.Errorf("must be a string or array of content parts")
	}
}

// messageContentForMarshal validates content and returns its canonical form
// for encoding. It is NormalizeMessageContent without the defensive copies:
// the value is handed straight to the JSON encoder and never retained, so it
// may share every ExtraFields container with the content it came from.
func messageContentForMarshal(content any) (any, error) {
	parts, ok := content.([]ContentPart)
	if !ok {
		return NormalizeMessageContent(content)
	}
	canonical := make([]ContentPart, len(parts))
	for i, part := range parts {
		normalized, err := canonicalTypedContentPart(part, false)
		if err != nil {
			return nil, fmt.Errorf("part %d: %w", i, err)
		}
		canonical[i] = normalized
	}
	return canonical, nil
}

// ExtractTextContent returns the textual portion of request content.
// Structured content parts are reduced to their text components only.
func ExtractTextContent(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []ContentPart:
		return joinTextParts(partsText(c))
	case []any:
		return joinTextParts(interfacePartsText(c))
	case []map[string]any:
		return joinTextParts(mapPartsText(c))
	default:
		return ""
	}
}

// HasStructuredContent reports whether the content uses the array form.
func HasStructuredContent(content any) bool {
	switch c := content.(type) {
	case []ContentPart:
		return len(c) > 0
	case []any:
		return len(c) > 0
	case []map[string]any:
		return len(c) > 0
	default:
		return false
	}
}

// NormalizeContentParts converts dynamic JSON-decoded content into typed parts.
func NormalizeContentParts(content any) ([]ContentPart, bool) {
	normalized, err := NormalizeMessageContent(content)
	if err != nil {
		return nil, false
	}
	parts, ok := normalized.([]ContentPart)
	if !ok || len(parts) == 0 {
		return nil, false
	}
	return parts, true
}

func joinTextParts(texts []string) string {
	if len(texts) == 0 {
		return ""
	}
	return strings.Join(texts, " ")
}

func partsText(parts []ContentPart) []string {
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part.Type {
		case "text", "input_text", "output_text":
			if part.Text != "" {
				texts = append(texts, part.Text)
			}
		}
	}
	return texts
}

func interfacePartsText(parts []any) []string {
	texts := make([]string, 0, len(parts))
	for _, part := range parts {
		partMap, ok := part.(map[string]any)
		if !ok {
			continue
		}
		if text := mapPartText(partMap); text != "" {
			texts = append(texts, text)
		}
	}
	return texts
}

func mapPartsText(parts []map[string]any) []string {
	texts := make([]string, 0, len(parts))
	for _, partMap := range parts {
		if text := mapPartText(partMap); text != "" {
			texts = append(texts, text)
		}
	}
	return texts
}

func mapPartText(partMap map[string]any) string {
	partType, _ := partMap["type"].(string)
	switch partType {
	case "text", "input_text", "output_text":
		if text, ok := partMap["text"].(string); ok {
			return text
		}
	}
	return ""
}

func unmarshalContentPart(data []byte) (ContentPart, error) {
	var raw struct {
		Type       string           `json:"type"`
		Text       *string          `json:"text,omitempty"`
		VideoURL   *VideoURLContent `json:"video_url,omitempty"`
		ImageURL   json.RawMessage  `json:"image_url,omitempty"`
		InputAudio json.RawMessage  `json:"input_audio,omitempty"`
		File       *FileContent     `json:"file,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return ContentPart{}, err
	}
	extraFields, err := extractUnknownJSONFields(data,
		"type",
		"text",
		"image_url",
		"video_url",
		"input_audio",
		"file",
	)
	if err != nil {
		return ContentPart{}, err
	}

	switch raw.Type {
	case "text", "input_text":
		if raw.Text == nil || *raw.Text == "" {
			return ContentPart{}, fmt.Errorf("text part is missing text")
		}
		return ContentPart{
			Type:        "text",
			Text:        *raw.Text,
			ExtraFields: extraFields,
		}, nil
	case "image_url", "input_image":
		imageURL, err := unmarshalImageURLContent(raw.ImageURL)
		if err != nil {
			return ContentPart{}, err
		}
		return ContentPart{
			Type:        "image_url",
			ImageURL:    imageURL,
			ExtraFields: extraFields,
		}, nil
	case "video_url":
		if raw.VideoURL == nil || strings.TrimSpace(raw.VideoURL.URL) == "" {
			return ContentPart{}, fmt.Errorf("video_url part is missing video_url.url")
		}
		return ContentPart{Type: "video_url", VideoURL: raw.VideoURL, ExtraFields: extraFields}, nil
	case "input_audio":
		audio, err := unmarshalInputAudioContent(raw.InputAudio)
		if err != nil {
			return ContentPart{}, err
		}
		return ContentPart{
			Type:        "input_audio",
			InputAudio:  audio,
			ExtraFields: extraFields,
		}, nil
	case "file", "input_file":
		if !ValidFilePayload(raw.File) {
			return ContentPart{}, fmt.Errorf("file part is missing file.file_data, file.file_url, or file.file_id")
		}
		return ContentPart{
			Type:        "file",
			File:        raw.File,
			ExtraFields: extraFields,
		}, nil
	default:
		return ContentPart{}, fmt.Errorf("unsupported content part type %q", raw.Type)
	}
}

func normalizeTypedContentPart(part ContentPart) (ContentPart, error) {
	return canonicalTypedContentPart(part, true)
}

// maybeCloneUnknownJSONFields copies fields only when the caller will retain
// them. It is a plain function rather than a closure so the hot marshal path
// does not allocate one per part.
func maybeCloneUnknownJSONFields(fields UnknownJSONFields, clone bool) UnknownJSONFields {
	if !clone {
		return fields
	}
	return CloneUnknownJSONFields(fields)
}

// canonicalTypedContentPart validates a typed content part and returns it in
// canonical form: the part types the gateway emits, with the fields foreign to
// each type dropped.
//
// With clone set the returned part owns a copy of every ExtraFields container,
// which is what callers that retain the result need. The marshal path clears
// it: the canonical part is encoded immediately and thrown away, so copying
// the raw JSON of every part of every message on every marshal is waste.
func canonicalTypedContentPart(part ContentPart, clone bool) (ContentPart, error) {
	switch part.Type {
	case "text", "input_text":
		if part.Text == "" {
			return ContentPart{}, fmt.Errorf("text part is missing text")
		}
		return ContentPart{
			Type:        "text",
			Text:        part.Text,
			ExtraFields: maybeCloneUnknownJSONFields(part.ExtraFields, clone),
		}, nil
	case "image_url", "input_image":
		if part.ImageURL == nil || part.ImageURL.URL == "" {
			return ContentPart{}, fmt.Errorf("image_url part is missing image_url.url")
		}
		return ContentPart{
			Type: "image_url",
			ImageURL: &ImageURLContent{
				URL:         part.ImageURL.URL,
				Detail:      part.ImageURL.Detail,
				MediaType:   part.ImageURL.MediaType,
				ExtraFields: maybeCloneUnknownJSONFields(part.ImageURL.ExtraFields, clone),
			},
			ExtraFields: maybeCloneUnknownJSONFields(part.ExtraFields, clone),
		}, nil
	case "video_url":
		if part.VideoURL == nil || strings.TrimSpace(part.VideoURL.URL) == "" {
			return ContentPart{}, fmt.Errorf("video_url part is missing video_url.url")
		}
		video := *part.VideoURL
		video.ExtraFields = maybeCloneUnknownJSONFields(part.VideoURL.ExtraFields, clone)
		return ContentPart{Type: "video_url", VideoURL: &video, ExtraFields: maybeCloneUnknownJSONFields(part.ExtraFields, clone)}, nil
	case "input_audio":
		if part.InputAudio == nil {
			return ContentPart{}, fmt.Errorf("input_audio part is missing data or format")
		}
		if err := validateInputAudioFields(part.InputAudio.Data, part.InputAudio.Format); err != nil {
			return ContentPart{}, err
		}
		return ContentPart{
			Type: "input_audio",
			InputAudio: &InputAudioContent{
				Data:        part.InputAudio.Data,
				Format:      part.InputAudio.Format,
				ExtraFields: maybeCloneUnknownJSONFields(part.InputAudio.ExtraFields, clone),
			},
			ExtraFields: maybeCloneUnknownJSONFields(part.ExtraFields, clone),
		}, nil
	case "file", "input_file":
		if !ValidFilePayload(part.File) {
			return ContentPart{}, fmt.Errorf("file part is missing file.file_data, file.file_url, or file.file_id")
		}
		file := *part.File
		file.ExtraFields = maybeCloneUnknownJSONFields(part.File.ExtraFields, clone)
		return ContentPart{
			Type:        "file",
			File:        &file,
			ExtraFields: maybeCloneUnknownJSONFields(part.ExtraFields, clone),
		}, nil
	default:
		return ContentPart{}, fmt.Errorf("unsupported content part type %q", part.Type)
	}
}

func normalizeContentPartValue(part any) (ContentPart, error) {
	switch v := part.(type) {
	case ContentPart:
		return normalizeTypedContentPart(v)
	case map[string]any:
		return normalizeContentPartMap(v)
	default:
		return ContentPart{}, fmt.Errorf("content part must be an object")
	}
}

func normalizeContentPartMap(partMap map[string]any) (ContentPart, error) {
	rawPart, err := json.Marshal(partMap)
	if err != nil {
		return ContentPart{}, fmt.Errorf("content part must be an object")
	}
	return unmarshalContentPart(rawPart)
}

func unmarshalImageURLContent(data []byte) (*ImageURLContent, error) {
	trimmed := bytes.TrimSpace(data)
	if IsJSONNull(trimmed) {
		return nil, fmt.Errorf("image_url part is missing image_url.url")
	}

	switch trimmed[0] {
	case '"':
		var url string
		if err := json.Unmarshal(trimmed, &url); err != nil {
			return nil, err
		}
		if url == "" {
			return nil, fmt.Errorf("image_url part is missing image_url.url")
		}
		return &ImageURLContent{URL: url}, nil
	case '{':
		var imageURL ImageURLContent
		if err := json.Unmarshal(trimmed, &imageURL); err != nil {
			return nil, err
		}
		if imageURL.URL == "" {
			return nil, fmt.Errorf("image_url part is missing image_url.url")
		}
		return &imageURL, nil
	default:
		return nil, fmt.Errorf("image_url must be a string or object")
	}
}

func unmarshalInputAudioContent(data []byte) (*InputAudioContent, error) {
	trimmed := bytes.TrimSpace(data)
	if IsJSONNull(trimmed) {
		return nil, fmt.Errorf("input_audio part is missing data or format")
	}

	if trimmed[0] != '{' {
		return nil, fmt.Errorf("input_audio must be an object")
	}

	var audio InputAudioContent
	if err := json.Unmarshal(trimmed, &audio); err != nil {
		return nil, err
	}
	return &audio, nil
}
