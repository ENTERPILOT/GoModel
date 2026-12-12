package core

import (
	"bytes"
	"context"
	"strings"
	"sync"

	"github.com/tidwall/gjson"
)

// imageInputProbeKey stores the lazy image-input check for the request.
const imageInputProbeKey contextKey = "image-input-probe"

// WithImageInputProbe attaches a lazy check for whether the request carries
// image input. The probe runs at most once, and only when routing asks: most
// requests never pay for reading the body.
func WithImageInputProbe(ctx context.Context, probe func() bool) context.Context {
	if probe == nil {
		return ctx
	}
	return context.WithValue(ctx, imageInputProbeKey, sync.OnceValue(probe))
}

// RequestHasImageInput reports whether the request carries image input. It is
// false when no probe is attached.
func RequestHasImageInput(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	probe, ok := ctx.Value(imageInputProbeKey).(func() bool)
	return ok && probe()
}

// imagePartTypes are the content-part types that carry an image in the
// request dialects the gateway accepts: Chat Completions (image_url),
// Responses (input_image, and the computer_screenshot a computer call
// returns), and Anthropic Messages (image).
var imagePartTypes = map[string]struct{}{
	"image_url":           {},
	"input_image":         {},
	"image":               {},
	"computer_screenshot": {},
}

// maxImagePartDepth bounds the walk below messages/input: message, content
// list, part, and one nested level for tool results that return images.
const maxImagePartDepth = 6

// BodyHasImageInput reports whether a Chat Completions, Responses,
// Anthropic Messages, or Gemini generateContent JSON body carries an image
// content part. It scans the raw bytes without decoding the request.
func BodyHasImageInput(body []byte) bool {
	// Every image part spells "image" or "screenshot". JSON escapes can hide
	// "image" from a byte search, and each of its letters escapes to \u006x,
	// so a body with such an escape is walked too.
	if !bytes.Contains(body, []byte(`image`)) && !bytes.Contains(body, []byte(`screenshot`)) && !bytes.Contains(body, []byte(`\u006`)) {
		return false
	}
	root := gjson.ParseBytes(body)
	return hasImagePart(root.Get("messages"), 0) || hasImagePart(root.Get("input"), 0) || hasGeminiImage(root.Get("contents"))
}

// hasGeminiImage reports whether Gemini contents carry inline image data.
// Gemini parts have no type: an image is an inlineData blob (inline_data in
// the REST spelling) with an image MIME type.
func hasGeminiImage(contents gjson.Result) bool {
	found := false
	contents.ForEach(func(_, content gjson.Result) bool {
		content.Get("parts").ForEach(func(_, part gjson.Result) bool {
			for _, path := range []string{"inlineData.mimeType", "inlineData.mime_type", "inline_data.mimeType", "inline_data.mime_type"} {
				if strings.HasPrefix(part.Get(path).String(), "image/") {
					found = true
					return false
				}
			}
			return true
		})
		return !found
	})
	return found
}

// hasImagePart walks message and content lists looking for an image part.
// Nested content and output lists cover Anthropic tool_result blocks and
// Responses tool outputs that return images.
func hasImagePart(value gjson.Result, depth int) bool {
	if depth > maxImagePartDepth {
		return false
	}
	if value.IsArray() {
		found := false
		value.ForEach(func(_, item gjson.Result) bool {
			found = hasImagePart(item, depth+1)
			return !found
		})
		return found
	}
	if !value.IsObject() {
		return false
	}
	if _, ok := imagePartTypes[value.Get("type").String()]; ok {
		return true
	}
	return hasImagePart(value.Get("content"), depth+1) || hasImagePart(value.Get("output"), depth+1)
}
