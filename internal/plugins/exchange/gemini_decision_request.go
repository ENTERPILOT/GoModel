package exchange

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/pluginapi"
)

// GeminiDecisionInputMessageID is the ID of the user message built from a
// Gemini Decisions request's input.
const GeminiDecisionInputMessageID = "input"

// FromGeminiDecisionRequest builds the unified prompt for a Gemini Decisions
// request. The input is the only content a caller supplies per request, so
// it becomes the prompt's single user message, with one part per content
// block in order: text, image, and audio blocks as parts of those kinds, and
// video and document blocks as opaque parts. A string input is one text
// part. The questions are the application's fixed schema and are not
// exposed.
func FromGeminiDecisionRequest(req *core.GeminiDecisionRequest) (*pluginapi.Prompt, error) {
	if req == nil {
		return nil, fmt.Errorf("exchange: nil Gemini decision request")
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("exchange: encode Gemini decision request: %w", err)
	}
	blocks, _, err := geminiDecisionBlocks(req.Input)
	if err != nil {
		return nil, err
	}
	message := pluginapi.Message{ID: GeminiDecisionInputMessageID, Role: pluginapi.RoleUser, Parts: make([]pluginapi.Part, len(blocks))}
	for i, block := range blocks {
		message.Parts[i] = geminiDecisionPart(block)
	}
	p := &pluginapi.Prompt{
		Raw:      raw,
		Messages: []pluginapi.Message{message},
		Params:   pluginapi.Params{Model: req.Model},
	}
	p.Reset()
	return p, nil
}

// geminiInputShape is how a Gemini input was written: a string, one content
// block, or a list of blocks. An edited input keeps its shape.
type geminiInputShape int

const (
	geminiInputString geminiInputShape = iota
	geminiInputBlock
	geminiInputList
)

// geminiDecisionBlocks returns the input's content blocks; a string input is
// one block, the string itself.
func geminiDecisionBlocks(input json.RawMessage) ([]gjson.Result, geminiInputShape, error) {
	trimmed := bytes.TrimSpace(input)
	if len(trimmed) == 0 {
		return nil, geminiInputString, nil
	}
	if !gjson.ValidBytes(trimmed) {
		return nil, geminiInputString, fmt.Errorf("exchange: the Gemini decision input is not valid JSON")
	}
	value := gjson.ParseBytes(trimmed)
	switch {
	case value.IsArray():
		return value.Array(), geminiInputList, nil
	case value.IsObject():
		return []gjson.Result{value}, geminiInputBlock, nil
	default:
		return []gjson.Result{value}, geminiInputString, nil
	}
}

func geminiDecisionPart(block gjson.Result) pluginapi.Part {
	if !block.IsObject() {
		// A string input, or a value Gemini will refuse; text either way.
		return pluginapi.Part{Kind: pluginapi.PartText, Text: block.String()}
	}
	mediaType := lastMember(block, "mime_type").String()
	switch lastMember(block, "type").String() {
	case "text":
		return pluginapi.Part{Kind: pluginapi.PartText, Text: lastMember(block, "text").String()}
	case "image":
		link := lastMember(block, "uri").String()
		if data := lastMember(block, "data").String(); data != "" {
			link = "data:" + mediaType + ";base64," + data
		}
		return pluginapi.Part{Kind: pluginapi.PartImage, MediaType: mediaType, URL: link, Raw: json.RawMessage(block.Raw)}
	case "audio":
		if data := lastMember(block, "data").String(); data != "" {
			return pluginapi.Part{Kind: pluginapi.PartAudio, MediaType: mediaType, Data: []byte(data), Raw: json.RawMessage(block.Raw)}
		}
	}
	return pluginapi.Part{Kind: pluginapi.PartOpaque, Raw: json.RawMessage(block.Raw)}
}

// lastMember returns the block's last member of that name. A block may
// repeat a name, and a parser that keeps one value per name keeps the last,
// so that is the value a guardrail must judge.
func lastMember(block gjson.Result, name string) gjson.Result {
	var found gjson.Result
	block.ForEach(func(key, value gjson.Result) bool {
		if key.String() == name {
			found = value
		}
		return true
	})
	return found
}

// ApplyToGeminiDecisionRequest returns a copy of original with the edits to
// the input message applied: edited text, and replaced inline images and
// audio. Blocks that were not edited keep their exact JSON. Removing the
// input is an error, since the request would have nothing to decide on.
// Edits a decision request has no place for, such as inserted messages or
// parameter changes, are not applied; GeminiDecisionUncarriedEdits lists
// them.
func ApplyToGeminiDecisionRequest(original *core.GeminiDecisionRequest, p *pluginapi.Prompt) (*core.GeminiDecisionRequest, error) {
	if original == nil || p == nil {
		return nil, fmt.Errorf("exchange: nil Gemini decision request or prompt")
	}
	result := *original
	switch p.Changes().Messages[GeminiDecisionInputMessageID] {
	case "":
		return &result, nil
	case pluginapi.ChangeRemoved:
		return nil, fmt.Errorf("exchange: the Gemini decision input was removed")
	}
	msg := p.Message(GeminiDecisionInputMessageID)
	if msg == nil {
		return nil, fmt.Errorf("exchange: the Gemini decision input was removed")
	}
	blocks, shape, err := geminiDecisionBlocks(original.Input)
	if err != nil {
		return nil, err
	}
	if len(blocks) != len(msg.Parts) {
		return nil, fmt.Errorf("exchange: the Gemini decision input has %d blocks, the edited message %d parts", len(blocks), len(msg.Parts))
	}
	edited := make([]json.RawMessage, len(blocks))
	for i, block := range blocks {
		edited[i] = geminiDecisionBlock(block, geminiDecisionPart(block), msg.Parts[i])
	}
	if shape == geminiInputList {
		result.Input, err = json.Marshal(edited)
		if err != nil {
			return nil, fmt.Errorf("exchange: encode Gemini decision input: %w", err)
		}
		return &result, nil
	}
	if len(edited) == 1 {
		result.Input = edited[0]
	}
	return &result, nil
}

// geminiDecisionBlock returns block carrying the edit that turned was into
// now, or block as sent when the part was not edited.
func geminiDecisionBlock(block gjson.Result, was, now pluginapi.Part) json.RawMessage {
	if !block.IsObject() {
		if now.Text == was.Text {
			return json.RawMessage(block.Raw)
		}
		return encodeJSONString(now.Text)
	}
	set := map[string]string{}
	switch {
	case now.Kind == pluginapi.PartText && now.Text != was.Text:
		set["text"] = now.Text
	case now.Kind == pluginapi.PartImage && now.URL != was.URL:
		if rest, inline := strings.CutPrefix(now.URL, "data:"); inline {
			meta, data, _ := strings.Cut(rest, ",")
			mediaType, _, _ := strings.Cut(meta, ";")
			set["data"], set["mime_type"] = data, mediaType
		} else {
			set["uri"] = now.URL
		}
	case now.Kind == pluginapi.PartAudio && (!bytes.Equal(now.Data, was.Data) || now.MediaType != was.MediaType):
		set["data"], set["mime_type"] = string(now.Data), now.MediaType
	default:
		return json.RawMessage(block.Raw)
	}
	// An image holds its bytes or a link, never both.
	_, inline := set["data"]
	_, linked := set["uri"]
	var out bytes.Buffer
	out.WriteByte('{')
	write := func(key string, value []byte) {
		if out.Len() > 1 {
			out.WriteByte(',')
		}
		out.Write(encodeJSONString(key))
		out.WriteByte(':')
		out.Write(value)
	}
	// A replaced member is written once: a repeat of its name would carry
	// the value the guardrail replaced.
	written := map[string]bool{}
	block.ForEach(func(key, value gjson.Result) bool {
		name := key.String()
		if (inline && name == "uri") || (linked && name == "data") || written[name] {
			return true
		}
		if replacement, ok := set[name]; ok {
			write(name, encodeJSONString(replacement))
			written[name] = true
			return true
		}
		write(name, []byte(value.Raw))
		return true
	})
	for _, name := range []string{"data", "uri", "mime_type", "text"} {
		if replacement, ok := set[name]; ok && !written[name] {
			write(name, encodeJSONString(replacement))
		}
	}
	out.WriteByte('}')
	return out.Bytes()
}

func encodeJSONString(text string) json.RawMessage {
	encoded, _ := json.Marshal(text)
	return encoded
}

// GeminiDecisionUncarriedEdits describes the kinds of prompt edits
// ApplyToGeminiDecisionRequest does not apply ("inserted message", parameter
// "temperature"), deduplicated and sorted, or nil when every edit was
// carried.
func GeminiDecisionUncarriedEdits(p *pluginapi.Prompt) []string {
	return uncarriedEditsBeside(p, GeminiDecisionInputMessageID)
}
