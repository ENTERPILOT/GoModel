package exchange

import (
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/pluginapi"
)

func geminiDecision(input string) *core.GeminiDecisionRequest {
	return &core.GeminiDecisionRequest{Model: "gemini-decision-1", Input: json.RawMessage(input)}
}

// The input is one user message with a part per content block, so text and
// image guardrails see what the model will.
func TestFromGeminiDecisionRequestExposesInputAsUserMessage(t *testing.T) {
	p, err := FromGeminiDecisionRequest(geminiDecision(`[
		{"type": "text", "text": "Photo of the parcel. "},
		{"type": "image", "data": "iVBORw0KGgo=", "mime_type": "image/png", "resolution": "low"},
		{"type": "image", "uri": "https://example.com/box.jpg", "mime_type": "image/jpeg"},
		{"type": "audio", "data": "UklGRg==", "mime_type": "audio/wav"},
		{"type": "document", "uri": "https://example.com/invoice.pdf", "mime_type": "application/pdf"},
		{"type": "text", "text": "Was it damaged?"}
	]`))
	require.NoError(t, err)
	require.Len(t, p.Messages, 1)

	message := p.Messages[0]
	assert.Equal(t, GeminiDecisionInputMessageID, message.ID)
	assert.Equal(t, pluginapi.RoleUser, message.Role)
	assert.Equal(t, "gemini-decision-1", p.Params.Model)
	assert.False(t, p.Changes().Dirty)
	assert.Equal(t, "Photo of the parcel. Was it damaged?", message.Text())

	kinds := make([]pluginapi.PartKind, len(message.Parts))
	for i, part := range message.Parts {
		kinds[i] = part.Kind
	}
	assert.Equal(t, []pluginapi.PartKind{pluginapi.PartText, pluginapi.PartImage, pluginapi.PartImage, pluginapi.PartAudio, pluginapi.PartOpaque, pluginapi.PartText}, kinds)

	data, mediaType, ok := message.Parts[1].DecodeMedia()
	require.True(t, ok)
	assert.Equal(t, "image/png", mediaType)
	assert.Equal(t, "\x89PNG\r\n\x1a\n", string(data))
	assert.Equal(t, "https://example.com/box.jpg", message.Parts[2].URL)
	_, mediaType, ok = message.Parts[3].DecodeMedia()
	require.True(t, ok)
	assert.Equal(t, "audio/wav", mediaType)
}

func TestFromGeminiDecisionRequestInputShapes(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "a string", input: `"charged twice"`, want: "charged twice"},
		{name: "one block", input: `{"type": "text", "text": "charged twice"}`, want: "charged twice"},
		{name: "no input", input: ``, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := FromGeminiDecisionRequest(geminiDecision(tt.input))
			require.NoError(t, err)
			require.Len(t, p.Messages, 1)
			assert.Equal(t, tt.want, p.Messages[0].Text())
		})
	}

	_, err := FromGeminiDecisionRequest(geminiDecision(`{"type":`))
	assert.Error(t, err)
}

// A repeated member name must not carry the text a guardrail replaced. The
// bytes are compared: a JSON comparison would keep only one of the repeats.
func TestApplyToGeminiDecisionRequest_EditLeavesNoRepeatedMember(t *testing.T) {
	original := geminiDecision(`[{"type":"text","text":"card 4111","text":"card 4222"}]`)
	p, err := FromGeminiDecisionRequest(original)
	require.NoError(t, err)
	require.NoError(t, p.SetText(GeminiDecisionInputMessageID, 0, "card [redacted]"))

	applied, err := ApplyToGeminiDecisionRequest(original, p)
	require.NoError(t, err)
	assert.Equal(t, `[{"type":"text","text":"card [redacted]"}]`, string(applied.Input))
}

func TestApplyToGeminiDecisionRequest(t *testing.T) {
	const blocks = `[{"type":"text","text":"John wrote: "},{"type":"image","data":"iVBORw0KGgo=","mime_type":"image/png","resolution":"low"},{"type":"image","uri":"https://example.com/a.jpg","mime_type":"image/jpeg"},{"type":"text","text":"refund me"}]`
	tests := []struct {
		name      string
		input     string
		edit      func(p *pluginapi.Prompt) error
		wantInput string
		wantErr   string
	}{
		{
			name:      "untouched",
			input:     blocks,
			edit:      func(*pluginapi.Prompt) error { return nil },
			wantInput: blocks,
		},
		{
			name:  "a string stays a string",
			input: `"John wants a refund"`,
			edit: func(p *pluginapi.Prompt) error {
				return p.SetText(GeminiDecisionInputMessageID, 0, "[name] wants a refund")
			},
			wantInput: `"[name] wants a refund"`,
		},
		{
			name:  "one block stays one block",
			input: `{"type":"text","text":"John wants a refund"}`,
			edit: func(p *pluginapi.Prompt) error {
				return p.SetText(GeminiDecisionInputMessageID, 0, "[name] wants a refund")
			},
			wantInput: `{"type":"text","text":"[name] wants a refund"}`,
		},
		{
			name:      "edited text lands in its own block",
			input:     blocks,
			edit:      func(p *pluginapi.Prompt) error { return p.SetText(GeminiDecisionInputMessageID, 0, "[name] wrote: ") },
			wantInput: `[{"type":"text","text":"[name] wrote: "},{"type":"image","data":"iVBORw0KGgo=","mime_type":"image/png","resolution":"low"},{"type":"image","uri":"https://example.com/a.jpg","mime_type":"image/jpeg"},{"type":"text","text":"refund me"}]`,
		},
		{
			name:  "a replaced inline image keeps the block's other members",
			input: blocks,
			edit: func(p *pluginapi.Prompt) error {
				return p.SetMedia(GeminiDecisionInputMessageID, 1, "image/jpeg", []byte("blurred"))
			},
			wantInput: `[{"type":"text","text":"John wrote: "},{"type":"image","data":"Ymx1cnJlZA==","mime_type":"image/jpeg","resolution":"low"},{"type":"image","uri":"https://example.com/a.jpg","mime_type":"image/jpeg"},{"type":"text","text":"refund me"}]`,
		},
		{
			name:  "replaced audio keeps the block's other members",
			input: `[{"type":"text","text":"Call: "},{"type":"audio","data":"UklGRg==","mime_type":"audio/wav","label":"call"}]`,
			edit: func(p *pluginapi.Prompt) error {
				return p.SetMedia(GeminiDecisionInputMessageID, 1, "audio/mpeg", []byte("bleeped"))
			},
			wantInput: `[{"type":"text","text":"Call: "},{"type":"audio","data":"YmxlZXBlZA==","mime_type":"audio/mpeg","label":"call"}]`,
		},
		{
			name:  "a replaced linked image carries bytes instead of the link",
			input: blocks,
			edit: func(p *pluginapi.Prompt) error {
				return p.SetMedia(GeminiDecisionInputMessageID, 2, "image/png", []byte("blurred"))
			},
			wantInput: `[{"type":"text","text":"John wrote: "},{"type":"image","data":"iVBORw0KGgo=","mime_type":"image/png","resolution":"low"},{"type":"image","mime_type":"image/png","data":"Ymx1cnJlZA=="},{"type":"text","text":"refund me"}]`,
		},
		{
			name:    "a removed input is refused",
			input:   blocks,
			edit:    func(p *pluginapi.Prompt) error { return p.Remove(GeminiDecisionInputMessageID) },
			wantErr: "input was removed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := geminiDecision(tt.input)
			p, err := FromGeminiDecisionRequest(original)
			require.NoError(t, err)
			require.NoError(t, tt.edit(p))

			applied, err := ApplyToGeminiDecisionRequest(original, p)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.JSONEq(t, tt.wantInput, string(applied.Input))
			assert.Equal(t, "gemini-decision-1", applied.Model)
			assert.Equal(t, tt.input, string(original.Input), "the original request is not edited")
		})
	}
}

// Only the input message is carried; other edits are listed so the caller
// can report them.
func TestGeminiDecisionUncarriedEdits(t *testing.T) {
	p, err := FromGeminiDecisionRequest(geminiDecision(`"hi"`))
	require.NoError(t, err)
	assert.Nil(t, GeminiDecisionUncarriedEdits(p))

	require.NoError(t, p.SetText(GeminiDecisionInputMessageID, 0, "hello"))
	assert.Nil(t, GeminiDecisionUncarriedEdits(p))

	p.Insert(0, pluginapi.TextMessage(pluginapi.RoleSystem, "Be strict."))
	p.SetParam("temperature", 0.0)
	assert.Equal(t, []string{`inserted message`, `parameter "temperature"`}, GeminiDecisionUncarriedEdits(p))
}
