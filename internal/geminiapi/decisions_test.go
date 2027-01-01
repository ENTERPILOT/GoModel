package geminiapi

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
)

// A System One request reaches Gemini with its state as the input and its
// questions under the same names; only the criteria spellings Gemini does
// not take are rewritten.
func TestDecisionFromSystemOne_TranslatesRequest(t *testing.T) {
	plan, err := DecisionFromSystemOne([]byte(`{
		"model": "gemini-decision-1",
		"state": "Shoes arrived late. I was charged twice.",
		"questions": {
			"escalate": {"type": "noul", "instructions": "Urgent?"},
			"department": {"type": "choice", "instructions": "Which team?",
			               "criteria": {"shipping": "Delays", "billing": "Charges", "other": null}},
			"frustration": {"type": "score", "instructions": "How frustrated?",
			                "criteria": ["Calm", {"label": "Angry", "description": "Raised voice"}, {"label": "Furious"}]}
		},
		"temperature": 0
	}`))
	require.NoError(t, err)

	assert.JSONEq(t, `{
		"model": "gemini-decision-1",
		"input": "Shoes arrived late. I was charged twice.",
		"questions": {
			"escalate": {"type": "noul", "instructions": "Urgent?"},
			"department": {"type": "choice", "instructions": "Which team?",
			               "criteria": {"shipping": "Delays", "billing": "Charges", "other": ""}},
			"frustration": {"type": "score", "instructions": "How frustrated?",
			                "criteria": ["Calm", "Angry: Raised voice", "Furious"]}
		}
	}`, string(plan.Body))
	// Option order is the caller's, as System One reads it.
	assert.Regexp(t, `"shipping".*"billing".*"other"`, string(plan.Body))
}

func TestDecisionFromSystemOne_State(t *testing.T) {
	tests := []struct {
		name      string
		request   string
		wantInput string
	}{
		{
			name:      "a record is sent as JSON text",
			request:   `{"state": {"ticket": "late", "tier": 2}, "questions": {}}`,
			wantInput: `"{\"ticket\": \"late\", \"tier\": 2}"`,
		},
		{
			name:      "a list without assets is a record too",
			request:   `{"state": ["a", "b"], "questions": {}}`,
			wantInput: `"[\"a\", \"b\"]"`,
		},
		{
			name: "image assets become image blocks where their references stand",
			request: `{"state": ["Photo of the parcel:", "img-1", "Was it damaged?", "Reply soon.", "img-2"],
			           "assets": {"img-1": {"type": "image", "format": "jpg", "data_base64": "/9j/4AAQ"},
			                      "img-2": {"type": "image", "format": "image/webp", "url": "https://example.com/box.webp"}},
			           "questions": {}}`,
			wantInput: `[
				{"type": "text", "text": "Photo of the parcel:"},
				{"type": "image", "data": "/9j/4AAQ", "mime_type": "image/jpeg"},
				{"type": "text", "text": "Was it damaged?\n\nReply soon."},
				{"type": "image", "uri": "https://example.com/box.webp", "mime_type": "image/webp"}
			]`,
		},
		{
			name:      "a linked image of unstated type is sent with the type Gemini requires",
			request:   `{"state": ["img"], "assets": {"img": {"type": "image", "url": "https://example.com/photo"}}, "questions": {}}`,
			wantInput: `[{"type": "image", "uri": "https://example.com/photo", "mime_type": "image/jpeg"}]`,
		},
		{
			name: "a record keeps its images where it refers to them",
			request: `{"state": {"door": "ref-door", "note": "ref-door is the front door", "tags": ["a", "ref-door"]},
			           "assets": {"ref-door": {"type": "image", "data_base64": "iVBORw0KGgo="}},
			           "questions": {}}`,
			wantInput: `[
				{"type": "text", "text": "{\"door\":"},
				{"type": "image", "data": "iVBORw0KGgo=", "mime_type": "image/png"},
				{"type": "text", "text": ",\"note\":\"ref-door is the front door\",\"tags\":[\"a\","},
				{"type": "image", "data": "iVBORw0KGgo=", "mime_type": "image/png"},
				{"type": "text", "text": "]}"}
			]`,
		},
		{
			name: "a record beside assets it does not use is JSON text",
			request: `{"state": {"ticket": "late"}, "assets": {"img": {"type": "image", "format": "png", "data_base64": "AAAA"}},
			           "questions": {}}`,
			wantInput: `"{\"ticket\": \"late\"}"`,
		},
		{
			name: "records in a list are read for references too",
			request: `{"state": ["Compare:", {"before": "img"}, 3],
			           "assets": {"img": {"type": "image", "format": "png", "data_base64": "AAAA"}}, "questions": {}}`,
			wantInput: `[
				{"type": "text", "text": "Compare:\n\n{\"before\":"},
				{"type": "image", "data": "AAAA", "mime_type": "image/png"},
				{"type": "text", "text": "}\n\n3"}
			]`,
		},
		{
			name:      "an empty list beside assets is still a state",
			request:   `{"state": [], "assets": {"img": {"type": "image", "format": "png", "data_base64": "AAAA"}}, "questions": {}}`,
			wantInput: `"[]"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := DecisionFromSystemOne([]byte(tt.request))
			require.NoError(t, err)
			assert.JSONEq(t, tt.wantInput, gjson.GetBytes(plan.Body, "input").Raw)
		})
	}
}

func TestRepeatedObjectMember(t *testing.T) {
	tests := []struct {
		name     string
		object   string
		want     string
		repeated bool
	}{
		{name: "unique members", object: `{"model": "jev-latest", "input": "late", "questions": {}}`},
		{name: "not an object", object: `["late"]`},
		{name: "exact duplicate input", object: `{"model": "jev-latest", "input": "blocked", "input": "safe", "questions": {}}`, want: "input", repeated: true},
		{name: "re-cased duplicate input", object: `{"model": "jev-latest", "input": "blocked", "INPUT": "safe", "questions": {}}`, want: "input", repeated: true},
		{name: "escaped duplicate input", object: `{"model": "jev-latest", "input": "blocked", "in\u0070ut": "safe", "questions": {}}`, want: "input", repeated: true},
		{name: "unicode SimpleFold duplicate state", object: `{"state": "blocked", "ſtate": "safe", "questions": {}}`, want: "state", repeated: true},
		{name: "escaped unicode SimpleFold duplicate state", object: `{"state": "blocked", "\u017ftate": "safe", "questions": {}}`, want: "state", repeated: true},
		{name: "duplicate model", object: `{"model": "a", "model": "b"}`, want: "model", repeated: true},
		{name: "unnamed duplicate", object: `{"": 1, "": 2}`, repeated: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, repeated := RepeatedObjectMember([]byte(tt.object))
			assert.Equal(t, tt.want, name)
			assert.Equal(t, tt.repeated, repeated)
		})
	}
}

func TestRepeatedInputMember(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		want     string
		repeated bool
	}{
		{name: "a string", input: `"late"`},
		{name: "no input", input: ``},
		{name: "one block", input: `{"type": "text", "text": "late"}`},
		{name: "blocks", input: `[{"type": "text", "text": "late"}, {"type": "image", "data": "AAAA", "mime_type": "image/png"}]`},
		{name: "one block repeating a member", input: `{"type": "text", "text": "blocked", "text": "safe"}`, want: "text", repeated: true},
		{name: "one block repeating a member in another case", input: `{"type": "text", "text": "blocked", "TEXT": "safe"}`, want: "text", repeated: true},
		{name: "one block repeating an escaped member", input: `{"type": "text", "text": "blocked", "te\u0078t": "safe"}`, want: "text", repeated: true},
		{name: "a later block repeating a member", input: `[{"type": "text", "text": "late"}, {"type": "image", "uri": "https://a", "uri": "https://b"}]`, want: "uri", repeated: true},
		{name: "a nested message part repeating a member", input: `[{"role": "user", "content": [{"type": "input_text", "text": "blocked", "text": "safe"}]}]`, want: "text", repeated: true},
		{name: "a block repeating an unnamed member", input: `{"type": "text", "": "blocked", "": "safe"}`, repeated: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, repeated := RepeatedInputMember([]byte(tt.input))
			assert.Equal(t, tt.want, name)
			assert.Equal(t, tt.repeated, repeated)
		})
	}
}

func TestRepeatedInputMember_DeepNesting(t *testing.T) {
	const depth = 4000
	nested := strings.Repeat("[", depth) + `{"type":"text","text":"blocked","TEXT":"safe"}` + strings.Repeat("]", depth)

	name, repeated, _, _, err := ScanInputMembers([]byte(nested), "type", "text")
	require.NoError(t, err)
	assert.True(t, repeated)
	assert.Equal(t, "text", name)

	_, _, _, _, err = ScanInputMembers([]byte(`{"type":"text"}{"extra":true}`))
	require.Error(t, err)
	_, _, _, _, _, err = ScanObjectMembers([]byte(`{"state":"ok"}{"extra":true}`))
	require.Error(t, err)
	_, _, _, _, _, err = ScanObjectMembers([]byte(`[`))
	require.Error(t, err)
}

func BenchmarkScanInputMembers_DeepNesting(b *testing.B) {
	const depth = 4000
	nested := []byte(strings.Repeat("[", depth) + `{"type":"text","text":"blocked","TEXT":"safe"}` + strings.Repeat("]", depth))
	b.ReportAllocs()
	b.SetBytes(int64(len(nested)))
	for b.Loop() {
		_, repeated, _, _, err := ScanInputMembers(nested, "type", "text")
		if err != nil || !repeated {
			b.Fatalf("ScanInputMembers() = (%v, %v), want repeated without error", repeated, err)
		}
	}
}

// Gemini's input repeats an image at every reference to it, so a state that
// refers to one large image many times is refused before it is expanded.
func TestDecisionFromSystemOne_BoundsRepeatedImages(t *testing.T) {
	image := strings.Repeat("A", 1<<20)
	request := func(references int) []byte {
		return []byte(`{"state": [` + strings.TrimSuffix(strings.Repeat(`"img",`, references), ",") + `],
			"assets": {"img": {"type": "image", "format": "png", "data_base64": "` + image + `"}}, "questions": {}}`)
	}

	plan, err := DecisionFromSystemOne(request(3))
	require.NoError(t, err)
	assert.Equal(t, int64(3), gjson.GetBytes(plan.Body, "input.#").Int())

	_, err = DecisionFromSystemOne(request(40))
	gatewayErr, ok := err.(*core.GatewayError)
	require.True(t, ok, "want a gateway error, got %v", err)
	assert.Equal(t, core.ErrorTypeInvalidRequest, gatewayErr.Type)
	assert.Contains(t, gatewayErr.Message, "refers to image assets too often")
}

func TestDecisionFromSystemOne_RefusesWhatGeminiCannotRead(t *testing.T) {
	tests := []struct {
		name    string
		request string
		want    string
		param   string
	}{
		{name: "not JSON", request: `{"state":`, want: "not valid JSON"},
		{name: "not an object", request: `[]`, want: "JSON object is required"},
		{name: "repeated state", request: `{"state": "blocked", "state": "safe", "questions": {}}`, want: `repeats the member "state"`, param: "state"},
		{name: "re-cased repeated state", request: `{"state": "blocked", "STATE": "safe", "questions": {}}`, want: `repeats the member "state"`, param: "state"},
		{name: "unicode SimpleFold repeated state", request: `{"state": "blocked", "\u017ftate": "safe", "questions": {}}`, want: `repeats the member "state"`, param: "state"},
		{name: "no state", request: `{"questions": {}}`, want: "state is required", param: "state"},
		{name: "null state", request: `{"state": null, "questions": {}}`, want: "state is required", param: "state"},
		{name: "questions as a list", request: `{"state": "x", "questions": []}`, want: "questions must map", param: "questions"},
		{
			name:    "an asset that is not an image",
			request: `{"state": ["clip"], "assets": {"clip": {"type": "audio", "data_base64": "AAAA"}}, "questions": {}}`,
			want:    `not "audio"`, param: "assets",
		},
		{
			name:    "an inline image without a format whose bytes are no image's",
			request: `{"state": ["img"], "assets": {"img": {"type": "image", "data_base64": "AAAA"}}, "questions": {}}`,
			want:    "needs a format", param: "assets",
		},
		{
			name:    "an image asset without bytes or a link",
			request: `{"state": ["img"], "assets": {"img": {"type": "image", "format": "png"}}, "questions": {}}`,
			want:    "needs data_base64 or url", param: "assets",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecisionFromSystemOne([]byte(tt.request))
			gatewayErr, ok := err.(*core.GatewayError)
			require.True(t, ok, "want a gateway error, got %v", err)
			assert.Equal(t, core.ErrorTypeInvalidRequest, gatewayErr.Type)
			assert.Contains(t, gatewayErr.Message, tt.want)
			if tt.param != "" {
				require.NotNil(t, gatewayErr.Param)
				assert.Equal(t, tt.param, *gatewayErr.Param)
			}
		})
	}
}

// Gemini takes question keys of letters, digits, hyphens, and underscores
// only. System One takes any name, so other keys are replaced on the way in
// and restored in the answer.
func TestDecisionFromSystemOne_RenamesKeysGeminiRefuses(t *testing.T) {
	plan, err := DecisionFromSystemOne([]byte(`{
		"model": "gemini-decision-1",
		"state": "x",
		"questions": {
			"is damaged?": {"type": "noul", "instructions": "Damaged?"},
			"question_2": {"type": "noul", "instructions": "Late?"},
			"zwrot.towaru": {"type": "noul", "instructions": "Refund?"}
		}
	}`))
	require.NoError(t, err)

	var keys []string
	gjson.GetBytes(plan.Body, "questions").ForEach(func(key, _ gjson.Result) bool {
		keys = append(keys, key.String())
		return true
	})
	assert.Equal(t, []string{"question_1", "question_2", "question_3"}, keys)

	// Gemini answers in an order of its own; the caller's is restored.
	answer, err := plan.Answer([]byte(`{"answers": {
		"question_3": {"type": "noul", "noul": 0.5, "confidence": 0.5},
		"question_1": {"type": "noul", "noul": 0.9, "confidence": 0.9},
		"question_2": {"type": "noul", "noul": 0.2, "confidence": 0.8}
	}, "usage": {"total_input_tokens": 30, "total_output_tokens": 0, "total_tokens": 30}}`))
	require.NoError(t, err)
	var answered []string
	gjson.GetBytes(answer, "answers").ForEach(func(key, _ gjson.Result) bool {
		answered = append(answered, key.String())
		return true
	})
	assert.Equal(t, []string{"is damaged?", "question_2", "zwrot.towaru"}, answered)
	assert.JSONEq(t, `{
		"model": "gemini-decision-1",
		"answers": {
			"is damaged?": {"type": "noul", "noul": 0.9, "confidence": 0.9},
			"question_2": {"type": "noul", "noul": 0.2, "confidence": 0.8},
			"zwrot.towaru": {"type": "noul", "noul": 0.5, "confidence": 0.5}
		},
		"usage": {"input_tokens": 30, "output_tokens": 0}
	}`, string(answer))
}

// A replacement key never takes a name the caller used for another question.
func TestDecisionFromSystemOne_ReplacementKeysAvoidCallerKeys(t *testing.T) {
	plan, err := DecisionFromSystemOne([]byte(`{"state": "x", "questions": {
		"a b": {"type": "noul", "instructions": "?"},
		"question_1": {"type": "noul", "instructions": "?"}
	}}`))
	require.NoError(t, err)
	questions := gjson.GetBytes(plan.Body, "questions")
	assert.True(t, questions.Get("question_1_2").Exists())
	assert.True(t, questions.Get("question_1").Exists())
}

func TestSystemOneDecision_AnswerKeepsGeminisAnswers(t *testing.T) {
	plan, err := DecisionFromSystemOne([]byte(`{"model": "gemini-decision-1", "state": "x", "questions": {
		"department": {"type": "choice", "instructions": "?", "criteria": {"billing": "", "shipping": ""}},
		"severity": {"type": "score", "instructions": "?", "criteria": ["Low", "High"]}
	}}`))
	require.NoError(t, err)

	answer, err := plan.Answer([]byte(`{
		"answers": {
			"department": {"type": "choice", "choice": "billing", "probabilities": {"billing": 0.99, "shipping": 0.01}, "confidence": 0.99},
			"severity": {"type": "score", "score": 0.83, "legend": {"0": "Low", "1": "High"}, "probabilities": {"0": 0.17, "1": 0.83}, "confidence": 0.83}
		},
		"usage": {"total_input_tokens": 100, "input_tokens_by_modality": [{"modality": "text", "tokens": 100}], "total_output_tokens": 0, "total_tokens": 100}
	}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"model": "gemini-decision-1",
		"answers": {
			"department": {"type": "choice", "choice": "billing", "probabilities": {"billing": 0.99, "shipping": 0.01}, "confidence": 0.99},
			"severity": {"type": "score", "score": 0.83, "legend": {"0": "Low", "1": "High"}, "probabilities": {"0": 0.17, "1": 0.83}, "confidence": 0.83}
		},
		"usage": {"input_tokens": 100, "output_tokens": 0}
	}`, string(answer))
}

func TestSystemOneDecision_AnswerRefusesUnusableAnswers(t *testing.T) {
	plan, err := DecisionFromSystemOne([]byte(`{"state": "x", "questions": {}}`))
	require.NoError(t, err)
	for _, answer := range []string{`not json`, `{}`, `{"answers": []}`} {
		_, err := plan.Answer([]byte(answer))
		assert.Error(t, err, answer)
	}
}

// A Gemini request reaches a System One model with its text as the state
// and its questions under the same names.
func TestDecisionToSystemOne_TranslatesRequest(t *testing.T) {
	plan, err := DecisionToSystemOne([]byte(`{
		"model": "jev-latest",
		"input": [{"type": "text", "text": "Shoes arrived late. "}, {"type": "text", "text": "I was charged twice."}],
		"questions": {
			"defect": {"type": "noul", "instructions": [{"type": "text", "text": "Is it "}, {"type": "text", "text": "a defect?"}],
			           "criteria": {"true_description": "The product is broken.", "false_description": "A preference complaint."}},
			"department": {"type": "choice", "instructions": "Which team?", "criteria": {"shipping": "Delays", "other": ""}},
			"frustration": {"type": "score", "instructions": {"type": "text", "text": "How frustrated?"}, "criteria": ["Calm", "Angry"]}
		}
	}`))
	require.NoError(t, err)

	assert.False(t, plan.Images)
	assert.JSONEq(t, `{
		"model": "jev-latest",
		"state": "Shoes arrived late. I was charged twice.",
		"questions": {
			"defect": {"type": "noul", "instructions": "Is it a defect?\n\nTrue: The product is broken.\nFalse: A preference complaint."},
			"department": {"type": "choice", "instructions": "Which team?", "criteria": {"shipping": "Delays", "other": null}},
			"frustration": {"type": "score", "instructions": "How frustrated?", "criteria": ["Calm", "Angry"]}
		}
	}`, string(plan.Body))
}

// Inline PNG and JPEG images become System One image assets, referenced from
// the state where the image stood.
func TestDecisionToSystemOne_CarriesInlineImagesAsAssets(t *testing.T) {
	plan, err := DecisionToSystemOne([]byte(`{
		"model": "jev-latest",
		"input": [
			{"type": "text", "text": "Photo:"},
			{"type": "image", "data": "/9j/4AAQ", "mime_type": "image/jpeg", "resolution": "low"},
			{"type": "text", "text": "Damaged?"}
		],
		"questions": {"damaged": {"type": "noul", "instructions": "Damaged?"}}
	}`))
	require.NoError(t, err)
	require.True(t, plan.Images)

	state := gjson.GetBytes(plan.Body, "state").Array()
	require.Len(t, state, 3)
	assert.Equal(t, "Photo:", state[0].String())
	assert.Equal(t, "Damaged?", state[2].String())
	ref := state[1].String()
	assert.Regexp(t, `^image-[0-9a-f-]{36}$`, ref)
	assert.JSONEq(t, `{"type": "image", "format": "jpg", "data_base64": "/9j/4AAQ"}`, gjson.GetBytes(plan.Body, "assets").Get(ref).Raw)
}

func TestDecisionToSystemOne_Input(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantState string
	}{
		{name: "a string", input: `"late"`, wantState: `"late"`},
		{name: "one block", input: `{"type": "text", "text": "late"}`, wantState: `"late"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan, err := DecisionToSystemOne([]byte(`{"model": "jev-latest", "input": ` + tt.input + `, "questions": {}}`))
			require.NoError(t, err)
			assert.JSONEq(t, tt.wantState, gjson.GetBytes(plan.Body, "state").Raw)
		})
	}
}

func TestDecisionToSystemOne_RefusesWhatSystemOneCannotRead(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "no input", input: `null`, want: "input is required"},
		{name: "a number", input: `7`, want: "input must be a string"},
		{name: "audio", input: `[{"type": "audio", "uri": "https://example.com/a.wav", "mime_type": "audio/wav"}]`, want: `"audio" block`},
		{name: "a document", input: `{"type": "document", "data": "JVBERi0=", "mime_type": "application/pdf"}`, want: `"document" block`},
		{name: "a linked image", input: `[{"type": "image", "uri": "https://example.com/a.png", "mime_type": "image/png"}]`, want: "takes images inline"},
		{name: "a WebP image", input: `[{"type": "image", "data": "UklGRg==", "mime_type": "image/webp"}]`, want: `not "image/webp"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := DecisionToSystemOne([]byte(`{"model": "jev-latest", "input": ` + tt.input + `, "questions": {}}`))
			gatewayErr, ok := err.(*core.GatewayError)
			require.True(t, ok, "want a gateway error, got %v", err)
			assert.Equal(t, core.ErrorTypeInvalidRequest, gatewayErr.Type)
			assert.Contains(t, gatewayErr.Message, tt.want)
			require.NotNil(t, gatewayErr.Param)
			assert.Equal(t, "input", *gatewayErr.Param)
		})
	}

	t.Run("repeated top-level input", func(t *testing.T) {
		_, err := DecisionToSystemOne([]byte(`{"model": "jev-latest", "input": "blocked", "input": "safe", "questions": {}}`))
		var gatewayErr *core.GatewayError
		require.ErrorAs(t, err, &gatewayErr)
		assert.Equal(t, core.ErrorTypeInvalidRequest, gatewayErr.Type)
		assert.Contains(t, gatewayErr.Message, `repeats the member "input"`)
		require.NotNil(t, gatewayErr.Param)
		assert.Equal(t, "input", *gatewayErr.Param)
	})

	t.Run("repeated input block member", func(t *testing.T) {
		_, err := DecisionToSystemOne([]byte(`{"model": "jev-latest", "input": [{"type": "text", "text": "blocked", "text": "safe"}], "questions": {}}`))
		var gatewayErr *core.GatewayError
		require.ErrorAs(t, err, &gatewayErr)
		assert.Equal(t, core.ErrorTypeInvalidRequest, gatewayErr.Type)
		assert.Contains(t, gatewayErr.Message, `repeats the member "text"`)
		require.NotNil(t, gatewayErr.Param)
		assert.Equal(t, "input", *gatewayErr.Param)
	})
}

// A System One answer comes back in Gemini's shape: the same answers, with
// the confidence Gemini gives a noul and the legend it gives a score, and
// usage under Gemini's names.
func TestDecisionAsSystemOne_AnswerCompletesGeminisShape(t *testing.T) {
	plan, err := DecisionToSystemOne([]byte(`{"model": "jev-latest", "input": "x", "questions": {
		"escalate": {"type": "noul", "instructions": "?"},
		"department": {"type": "choice", "instructions": "?", "criteria": {"billing": "", "shipping": ""}},
		"severity": {"type": "score", "instructions": "?", "criteria": ["Low", "High"]},
		"mood": {"type": "score", "instructions": "?", "criteria": ["Calm", "Angry"]}
	}}`))
	require.NoError(t, err)

	answer, err := plan.Answer([]byte(`{
		"model": "jev-1.13.0",
		"answers": {
			"escalate": {"type": "noul", "noul": 0.07},
			"department": {"type": "choice", "choice": "billing", "confidence": 0.6, "probabilities": {"billing": 0.6, "shipping": 0.4}},
			"severity": {"type": "score", "score": 0.8, "confidence": 0.8, "probabilities": {"0": 0.2, "1": 0.8}},
			"mood": {"type": "score", "score": 0.1, "confidence": 0.9, "legend": {"0": "calm", "1": "angry"}, "probabilities": {"0": 0.9, "1": 0.1}}
		},
		"usage": {"input_tokens": 101, "output_tokens": 12, "cost": 0.00002}
	}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"answers": {
			"escalate": {"type": "noul", "noul": 0.07, "confidence": 0.93},
			"department": {"type": "choice", "choice": "billing", "confidence": 0.6, "probabilities": {"billing": 0.6, "shipping": 0.4}},
			"severity": {"type": "score", "score": 0.8, "confidence": 0.8, "probabilities": {"0": 0.2, "1": 0.8}, "legend": {"0": "Low", "1": "High"}},
			"mood": {"type": "score", "score": 0.1, "confidence": 0.9, "legend": {"0": "calm", "1": "angry"}, "probabilities": {"0": 0.9, "1": 0.1}}
		},
		"usage": {"total_input_tokens": 101, "total_output_tokens": 12, "total_tokens": 113, "cost": 0.00002}
	}`, string(answer))
}
