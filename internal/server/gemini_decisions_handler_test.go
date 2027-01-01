package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
)

const (
	geminiDecisionQuestions = `{"refund":{"type":"noul","instructions":"Is the customer asking for money back?"}}`
	geminiDecisionAnswer    = `{"answers":{"refund":{"type":"noul","noul":0.98,"confidence":0.98}},"usage":{"total_input_tokens":40,"total_output_tokens":0,"total_tokens":40}}`
)

func geminiDecisionBody(model string) string {
	return `{"model":"` + model + `","input":"I was charged twice for card 4111.","questions":` + geminiDecisionQuestions + `}`
}

// geminiDecisionsProvider configures a gemini provider with a decision model
// and a chat model, a local Kev server, and an OpenAI chat model. It records
// what each gemini call was sent and answers in the shape the call's
// endpoint asks for; System One calls go through the mock's passthrough.
type geminiDecisionsProvider struct {
	*mockProvider
	endpoints []string
	bodies    []string
	headers   []http.Header
}

func newGeminiDecisionsProvider() *geminiDecisionsProvider {
	models := map[string]string{
		"gemini/gemini-decision-1": "gemini",
		"gemini/gemini-2.5-flash":  "gemini",
		"kev/kev-latest":           "jev",
		"openai/gpt-5-mini":        "openai",
	}
	mock := &mockProvider{
		providerTypes: models,
		providerNames: map[string]string{},
		passthroughResponse: &core.PassthroughResponse{
			StatusCode: http.StatusOK,
			Headers:    map[string][]string{"Content-Type": {"application/json"}, "Content-Length": {"7"}},
			Body:       io.NopCloser(strings.NewReader(systemOneAnswer)),
		},
	}
	for qualified := range models {
		providerName, model, _ := strings.Cut(qualified, "/")
		mock.supportedModels = append(mock.supportedModels, model)
		mock.providerNames[qualified] = providerName
	}
	return &geminiDecisionsProvider{mockProvider: mock}
}

func (p *geminiDecisionsProvider) LookupModel(model string) (*core.Model, bool) {
	switch model {
	case "gemini/gemini-decision-1":
		return &core.Model{ID: "gemini-decision-1", Metadata: &core.ModelMetadata{Categories: []core.ModelCategory{core.CategoryUtility}}}, true
	case "gemini/gemini-2.5-flash":
		return &core.Model{ID: "gemini-2.5-flash", Metadata: &core.ModelMetadata{Modes: []string{"chat"}}}, true
	}
	return nil, false
}

func (p *geminiDecisionsProvider) DecisionsReadImages(providerName string) (bool, bool) {
	return false, providerName == "kev"
}

func (p *geminiDecisionsProvider) GeminiDecisions(_ context.Context, _ string, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	p.endpoints = append(p.endpoints, req.Endpoint)
	p.bodies = append(p.bodies, string(raw))
	p.headers = append(p.headers, req.Headers)
	answer := geminiDecisionAnswer
	if req.Endpoint == core.DecisionsSystemOneEndpoint {
		answer = systemOneAnswer
	}
	return &core.PassthroughResponse{
		StatusCode: http.StatusOK,
		Headers:    map[string][]string{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(answer)),
	}, nil
}

var geminiDecisionAliases = systemOneAliasResolver{
	"classifier": {Provider: "gemini", Model: "gemini-decision-1"},
}

// Gemini clients send the gateway's key as x-goog-api-key. It authenticates
// them to the gateway and goes no further, whichever provider answers; other
// request headers are forwarded.
func TestGeminiDecisions_KeepsTheGatewayKeyFromProviders(t *testing.T) {
	for _, model := range []string{"gemini/gemini-decision-1", "kev/kev-latest"} {
		t.Run(model, func(t *testing.T) {
			provider := newGeminiDecisionsProvider()
			handler := NewHandler(provider, nil, nil, nil)

			c, rec := echotest.Post(t, "/v1beta/decisions", geminiDecisionBody(model),
				echotest.WithHeader("x-goog-api-key", "gateway-key"), echotest.WithHeader("X-Trace", "t-1"))
			require.NoError(t, handler.GeminiDecisions(c))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			var sent http.Header
			if len(provider.headers) > 0 {
				sent = provider.headers[0]
			} else {
				require.NotNil(t, provider.lastPassthroughReq)
				sent = provider.lastPassthroughReq.Headers
			}
			assert.Empty(t, sent.Values("x-goog-api-key"))
			assert.Equal(t, "t-1", sent.Get("X-Trace"))
		})
	}
}

// A Gemini Decisions request for a Gemini decision model reaches the
// provider as sent, under the routed model's name, and the answer is
// relayed unchanged.
func TestGeminiDecisions_ForwardsNativelyToGemini(t *testing.T) {
	for _, model := range []string{"gemini-decision-1", "gemini/gemini-decision-1", "classifier"} {
		t.Run(model, func(t *testing.T) {
			provider := newGeminiDecisionsProvider()
			handler := newHandlerWithAuthorizer(provider, nil, nil, nil, geminiDecisionAliases, nil, nil, nil, nil)

			c, rec := echotest.Post(t, "/v1beta/decisions", geminiDecisionBody(model))
			require.NoError(t, handler.GeminiDecisions(c))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			require.Equal(t, []string{"decisions"}, provider.endpoints)
			assert.JSONEq(t, geminiDecisionBody("gemini-decision-1"), provider.bodies[0])
			assert.JSONEq(t, geminiDecisionAnswer, rec.Body.String())
			assert.Nil(t, provider.lastPassthroughReq)
		})
	}
}

// A System One model answers a Gemini Decisions request too: the request is
// translated to System One and the answer back to Gemini's shape.
func TestGeminiDecisions_TranslatesForSystemOneModels(t *testing.T) {
	provider := newGeminiDecisionsProvider()
	handler := NewHandler(provider, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1beta/decisions", geminiDecisionBody("kev/kev-latest"))
	require.NoError(t, handler.GeminiDecisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Empty(t, provider.endpoints)
	assert.Equal(t, "jev", provider.lastPassthroughProvider)
	assert.Equal(t, "systemone", provider.lastPassthroughReq.Endpoint)
	body := forwardedSystemOneBody(t, provider.mockProvider)
	assert.Equal(t, "kev-latest", body["model"])
	assert.Equal(t, "I was charged twice for card 4111.", body["state"])
	assert.Contains(t, body, "questions")
	assert.NotContains(t, body, "input")

	assert.JSONEq(t, `{"answers":{"refund":{"type":"noul","noul":0.98,"confidence":0.98}},"usage":{"total_input_tokens":275,"total_output_tokens":20,"total_tokens":295}}`, rec.Body.String())
	assert.Empty(t, rec.Header().Get("Content-Length"), "the upstream's length describes the body it sent, not the translated one")
}

// Only decision models answer: a chat model, on Gemini or elsewhere, is
// refused in Gemini's error envelope before any provider is called.
func TestGeminiDecisions_RejectsModelsThatAnswerNoDecisions(t *testing.T) {
	tests := []struct {
		model string
		want  string
	}{
		{model: "gemini/gemini-2.5-flash", want: "is a chat model, not a decision model"},
		{model: "openai/gpt-5-mini", want: "is served by provider type openai"},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			provider := newGeminiDecisionsProvider()
			handler := NewHandler(provider, nil, nil, nil)

			c, rec := echotest.Post(t, "/v1beta/decisions", geminiDecisionBody(tt.model))
			require.NoError(t, handler.GeminiDecisions(c))

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			var envelope struct {
				Error struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
					Status  string `json:"status"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
			assert.Equal(t, http.StatusBadRequest, envelope.Error.Code)
			assert.Equal(t, "INVALID_ARGUMENT", envelope.Error.Status)
			assert.Contains(t, envelope.Error.Message, tt.want)
			assert.Contains(t, envelope.Error.Message, "gemini-decision-1")
			assert.Empty(t, provider.endpoints)
			assert.Nil(t, provider.lastPassthroughReq)
		})
	}
}

func TestGeminiDecisions_RequiresAModel(t *testing.T) {
	handler := NewHandler(newGeminiDecisionsProvider(), nil, nil, nil)

	c, rec := echotest.Post(t, "/v1beta/decisions", `{"input":"hi","questions":{}}`)
	require.NoError(t, handler.GeminiDecisions(c))

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "model is required")
}

// Without a provider that answers decisions the endpoint does not exist,
// whatever the model.
func TestGeminiDecisions_UnavailableWithoutADecisionProvider(t *testing.T) {
	provider := &mockProvider{
		supportedModels: []string{"gpt-5-mini"},
		providerTypes:   map[string]string{"openai/gpt-5-mini": "openai"},
		providerNames:   map[string]string{"openai/gpt-5-mini": "openai"},
	}
	handler := NewHandler(provider, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1beta/decisions", geminiDecisionBody("openai/gpt-5-mini"))
	require.NoError(t, handler.GeminiDecisions(c))

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "gemini, jev, openrouter, or azure provider")
}

// Audio, video, documents, and linked images are Gemini's alone: a System
// One model is refused them before the upstream, and so is an image on a
// provider that reads text only.
func TestGeminiDecisions_RefusesMediaTheModelCannotRead(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "audio", input: `[{"type":"audio","uri":"https://example.com/call.wav","mime_type":"audio/wav"}]`, want: "does not read audio blocks"},
		{name: "a document", input: `{"type":"document","data":"JVBERi0=","mime_type":"application/pdf"}`, want: "does not read document blocks"},
		{name: "a linked image", input: `[{"type":"image","uri":"https://example.com/a.png","mime_type":"image/png"}]`, want: "does not read linked images"},
		{name: "an image that is not a PNG or JPEG", input: `[{"type":"image","data":"UklGRg==","mime_type":"image/webp"}]`, want: "does not read image/webp images"},
		{name: "an image on a text-only server", input: `[{"type":"image","data":"iVBORw0KGgo=","mime_type":"image/png"}]`, want: "does not read images"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newGeminiDecisionsProvider()
			handler := NewHandler(provider, nil, nil, nil)

			c, rec := echotest.Post(t, "/v1beta/decisions", `{"model":"kev/kev-latest","input":`+tt.input+`,"questions":`+geminiDecisionQuestions+`}`)
			require.NoError(t, handler.GeminiDecisions(c))

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), tt.want)
			assert.Nil(t, provider.lastPassthroughReq)

			// Gemini's own model reads all of it.
			c, rec = echotest.Post(t, "/v1beta/decisions", `{"model":"gemini/gemini-decision-1","input":`+tt.input+`,"questions":`+geminiDecisionQuestions+`}`)
			require.NoError(t, handler.GeminiDecisions(c))
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		})
	}
}

// A block that names a member twice is ambiguous: a guardrail could judge one
// value while the model reads the other. It is refused before either.
func TestGeminiDecisions_RefusesBlocksThatRepeatAMember(t *testing.T) {
	bodies := []struct {
		name  string
		input string
		want  string
	}{
		{name: "repeated text", input: `[{"type":"text","text":"blocked","text":"safe"}]`, want: `repeats the member \"text\"`},
		{name: "re-cased repeated text", input: `[{"type":"text","text":"blocked","TEXT":"safe"}]`, want: `repeats the member \"text\"`},
		{name: "re-cased single text", input: `[{"type":"text","TEXT":"blocked"}]`, want: `spells \"text\" as \"TEXT\"`},
		{name: "re-cased mime_type", input: `[{"type":"image","data":"iVBORw0KGgo=","MIME_TYPE":"image/png"}]`, want: `spells \"mime_type\" as \"MIME_TYPE\"`},
	}
	for _, model := range []string{"gemini/gemini-decision-1", "kev/kev-latest"} {
		for _, tt := range bodies {
			t.Run(model+"/"+tt.name, func(t *testing.T) {
				provider := newGeminiDecisionsProvider()
				patcher := &forbiddenPromptBlockingPatcher{}
				handler := newHandlerWithAuthorizer(provider, nil, nil, nil, nil, nil, nil, nil, patcher)

				c, rec := echotest.Post(t, "/v1beta/decisions", `{"model":"`+model+`","input":`+tt.input+`,"questions":`+geminiDecisionQuestions+`}`)
				require.NoError(t, handler.GeminiDecisions(c))

				assert.Equal(t, http.StatusBadRequest, rec.Code)
				assert.Contains(t, rec.Body.String(), tt.want)
				assert.Zero(t, patcher.calls)
				assert.Nil(t, provider.lastPassthroughReq)
				assert.Empty(t, provider.endpoints)
			})
		}
	}
}

// Top-level members must also appear once in their canonical spelling:
// goccy/go-json keeps the last case-insensitive match for guardrails while
// gjson and upstreams read the first exact match, which would otherwise let a
// duplicate or re-cased input smuggle blocked text past prompt guardrails.
func TestGeminiDecisions_RefusesAmbiguousTopLevelMembersBeforeGuardrails(t *testing.T) {
	for _, model := range []string{"kev/kev-latest", "gemini/gemini-decision-1"} {
		t.Run(model, func(t *testing.T) {
			control := newGeminiDecisionsProvider()
			controlPatcher := &forbiddenPromptBlockingPatcher{}
			controlHandler := newHandlerWithAuthorizer(control, nil, nil, nil, nil, nil, nil, nil, controlPatcher)

			c, rec := echotest.Post(t, "/v1beta/decisions",
				`{"model":"`+model+`","input":"FORBIDDEN payload","questions":`+geminiDecisionQuestions+`}`)
			require.NoError(t, controlHandler.GeminiDecisions(c))
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), "Request blocked by policy")
			assert.Equal(t, 1, controlPatcher.calls)
			assert.Nil(t, control.lastPassthroughReq)
			assert.Empty(t, control.endpoints)

			tests := []struct {
				name string
				body string
				want string
			}{
				{
					name: "duplicate input",
					body: `{"model":"` + model + `","input":"FORBIDDEN payload","input":"hello","questions":` + geminiDecisionQuestions + `}`,
					want: `repeats the member \"input\"`,
				},
				{
					name: "re-cased duplicate input",
					body: `{"model":"` + model + `","input":"FORBIDDEN payload","INPUT":"hello","questions":` + geminiDecisionQuestions + `}`,
					want: `repeats the member \"input\"`,
				},
				{
					name: "escaped duplicate input",
					body: `{"model":"` + model + `","input":"FORBIDDEN payload","in\u0070ut":"hello","questions":` + geminiDecisionQuestions + `}`,
					want: `repeats the member \"input\"`,
				},
				{
					name: "single re-cased input",
					body: `{"model":"` + model + `","INPUT":"card 4111","questions":` + geminiDecisionQuestions + `}`,
					want: `spells \"input\" as \"INPUT\"`,
				},
				{
					name: "unicode SimpleFold questions",
					body: `{"model":"` + model + `","input":"hello","que\u017ftions":` + geminiDecisionQuestions + `}`,
					want: `spells \"questions\" as \"queſtions\"`,
				},
				{
					name: "duplicate model",
					body: `{"model":"openai/gpt-5-mini","model":"` + model + `","input":"hello","questions":` + geminiDecisionQuestions + `}`,
					want: `repeats the member \"model\"`,
				},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					provider := newGeminiDecisionsProvider()
					patcher := &forbiddenPromptBlockingPatcher{}
					handler := newHandlerWithAuthorizer(provider, nil, nil, nil, nil, nil, nil, nil, patcher)

					c, rec := echotest.Post(t, "/v1beta/decisions", tt.body)
					require.NoError(t, handler.GeminiDecisions(c))

					assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
					assert.Contains(t, rec.Body.String(), tt.want)
					assert.Zero(t, patcher.calls)
					assert.Nil(t, provider.lastPassthroughReq)
					assert.Empty(t, provider.endpoints)
				})
			}
		})
	}
}

// A request whose first target cannot read its media starts at the first
// failover target that can, as on /v1/decisions: a System One model in front
// of Gemini does not cost the caller an image only Gemini reads.
func TestGeminiDecisions_StartsAtTheTargetThatReadsTheMedia(t *testing.T) {
	provider := newGeminiDecisionsProvider()
	failovers := failoverResolverStub{selectors: []core.ModelSelector{{Provider: "gemini", Model: "gemini-decision-1"}}}
	handler := newHandler(provider, nil, nil, nil, nil, nil, failovers, nil)

	c, rec := echotest.Post(t, "/v1beta/decisions", `{"model":"kev/kev-latest","input":[{"type":"image","data":"UklGRg==","mime_type":"image/webp"}],"questions":`+geminiDecisionQuestions+`}`)
	require.NoError(t, handler.GeminiDecisions(c))

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Nil(t, provider.lastPassthroughReq, "the System One model is skipped")
	require.Equal(t, []string{"decisions"}, provider.endpoints)
	assert.Equal(t, "image/webp", gjson.Get(provider.bodies[0], "input.0.mime_type").String())
}

// geminiInputRedactingPatcher stands in for an anonymizing guardrail.
type geminiInputRedactingPatcher struct{ stateRedactingPatcher }

func (geminiInputRedactingPatcher) PatchGeminiDecisionRequest(_ context.Context, req *core.GeminiDecisionRequest) (*core.GeminiDecisionRequest, error) {
	patched := *req
	patched.Input = json.RawMessage(strings.ReplaceAll(string(req.Input), "4111", "[card]"))
	return &patched, nil
}

// Guardrails see the input and their edits reach the provider; the rest of
// the body is untouched.
func TestGeminiDecisions_GuardrailsEditInput(t *testing.T) {
	provider := newGeminiDecisionsProvider()
	handler := newHandlerWithAuthorizer(provider, nil, nil, nil, geminiDecisionAliases, nil, nil, nil, geminiInputRedactingPatcher{})

	c, rec := echotest.Post(t, "/v1beta/decisions", geminiDecisionBody("classifier"))
	require.NoError(t, handler.GeminiDecisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	require.Len(t, provider.bodies, 1)
	assert.JSONEq(t, strings.Replace(geminiDecisionBody("gemini-decision-1"), "4111", "[card]", 1), provider.bodies[0])
}

// A System One request for a Gemini decision model reaches the gemini
// provider marked for translation, not a System One passthrough, and the
// answer it translates is relayed.
func TestSystemOne_GeminiDecisionModelsAnswer(t *testing.T) {
	provider := newGeminiDecisionsProvider()
	handler := NewHandler(provider, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1/systemone", systemOneBody("gemini/gemini-decision-1"))
	require.NoError(t, handler.SystemOne(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	require.Equal(t, []string{core.DecisionsSystemOneEndpoint}, provider.endpoints)
	assert.JSONEq(t, systemOneBody("gemini-decision-1"), provider.bodies[0])
	assert.JSONEq(t, systemOneAnswer, rec.Body.String())
	assert.Nil(t, provider.lastPassthroughReq)

	// A Gemini chat model answers no decisions, and the Kev diagnostics are
	// Kev's alone.
	c, rec = echotest.Post(t, "/v1/systemone", systemOneBody("gemini/gemini-2.5-flash"))
	require.NoError(t, handler.SystemOne(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "is a chat model, not a System One model")

	c, rec = echotest.Post(t, "/v1/systemone/permute", systemOneBody("gemini/gemini-decision-1"))
	require.NoError(t, handler.SystemOnePermute(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "this route is served by Kev servers")
	assert.Contains(t, rec.Body.String(), "so use a model of a jev provider that points at a Kev server")
}

// A gemini provider serves chat models too, so on /v1/decisions its model
// must be a decision model.
func TestDecisions_GeminiAnswersWithDecisionModelsOnly(t *testing.T) {
	provider := newScriptedDecisionsProvider(map[string]string{
		"gemini/gemini-decision-1": "gemini",
		"gemini/gemini-2.5-flash":  "gemini",
	}, "gemini")
	provider.catalog = map[string]core.Model{
		"gemini/gemini-decision-1": {ID: "gemini-decision-1", Metadata: &core.ModelMetadata{Categories: []core.ModelCategory{core.CategoryUtility}}},
		"gemini/gemini-2.5-flash":  {ID: "gemini-2.5-flash", Metadata: &core.ModelMetadata{Modes: []string{"chat"}}},
	}
	handler := NewHandler(provider, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("gemini/gemini-2.5-flash"))
	require.NoError(t, handler.Decisions(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "is a chat model")
	assert.Empty(t, provider.calls)

	c, rec = echotest.Post(t, "/v1/decisions", decisionBody("gemini/gemini-decision-1"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"gemini gemini gemini-decision-1"}, provider.calls)
	assert.Equal(t, []string{"decisions"}, provider.endpoints)
}

func TestGeminiDecisionBodyMedia(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  geminiDecisionMedia
	}{
		{name: "a string", input: `"late"`},
		{name: "text blocks", input: `[{"type":"text","text":"late"}]`},
		{name: "an inline image", input: `[{"type":"image","data":"AAAA","mime_type":"image/png"}]`, want: geminiDecisionMedia{images: decisionImages{any: true}}},
		{name: "an inline image System One cannot read", input: `[{"type":"image","data":"AAAA","mime_type":"image/webp"},{"type":"image","data":"AAAA"}]`,
			want: geminiDecisionMedia{images: decisionImages{any: true}, imageType: "image/webp"}},
		{name: "a linked image", input: `{"type":"image","uri":"https://example.com/a.png"}`, want: geminiDecisionMedia{images: decisionImages{any: true, links: true}}},
		{name: "video beside an image", input: `[{"type":"image","data":"AAAA","mime_type":"image/jpeg"},{"type":"video","uri":"https://example.com/a.mp4"},{"type":"audio","data":"AAAA"}]`,
			want: geminiDecisionMedia{images: decisionImages{any: true}, other: "video"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, geminiDecisionBodyMedia([]byte(`{"model":"m","input":`+tt.input+`}`)))
		})
	}
}
