package gemini

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

const geminiDecisionAnswer = `{
  "answers": {
    "escalate": {"type": "noul", "noul": 0.93, "confidence": 0.93},
    "department": {"type": "choice", "choice": "billing", "probabilities": {"billing": 0.6, "shipping": 0.3, "false": 0.1}, "confidence": 0.6},
    "question_3": {"type": "score", "score": 0.8, "legend": {"0": "Calm", "1": "Angry: Raised voice"}, "probabilities": {"0": 0.2, "1": 0.8}, "confidence": 0.8}
  },
  "usage": {"total_input_tokens": 101, "input_tokens_by_modality": [{"modality": "text", "tokens": 101}], "total_output_tokens": 0, "total_tokens": 101}
}`

func decisionProvider(t *testing.T, status int, answer string) (*Provider, *providertest.Capture) {
	t.Helper()
	server, capture := providertest.JSONServer(t, status, answer)
	provider := newTestProvider("gemini-key", server.Client(), llmclient.Hooks{})
	provider.SetModelsURL(server.URL + "/v1beta")
	return provider, capture
}

func decisionRequest(endpoint, body string) *core.PassthroughRequest {
	return &core.PassthroughRequest{
		Method:    http.MethodPost,
		Endpoint:  endpoint,
		Operation: "decisions",
		Model:     "gemini-decision-1",
		Body:      io.NopCloser(strings.NewReader(body)),
		// A caller's key in Gemini's header must never replace the provider's.
		Headers: http.Header{"Content-Type": {"application/json"}, "X-Trace": {"t-1"}, "X-Goog-Api-Key": {"callers-gateway-key"}},
	}
}

func readBody(t *testing.T, resp *core.PassthroughResponse) string {
	t.Helper()
	require.NotNil(t, resp)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(body)
}

// An OpenAI Decisions request reaches Gemini's Decisions API as noul,
// choice, and score questions, and the answer comes back in OpenAI's shapes.
func TestDecisions_TranslatesOpenAIDecisionsToGemini(t *testing.T) {
	provider, capture := decisionProvider(t, http.StatusOK, geminiDecisionAnswer)

	resp, err := provider.Decisions(context.Background(), decisionRequest("decisions", `{
		"model": "gemini-decision-1",
		"input": [{"role": "user", "content": [{"type": "input_text", "text": "Shoes arrived late."}, {"type": "input_text", "text": "I was charged twice."}]}],
		"questions": [
			{"type": "predicate", "name": "escalate", "instructions": "Does this need urgent attention?"},
			{"type": "choice", "name": "department", "instructions": "Which team?",
			 "choices": [{"value": "billing", "description": "Charges"}, {"value": "shipping"}, {"value": false, "description": "Neither"}]},
			{"type": "score", "instructions": "How frustrated?", "levels": [{"label": "Calm"}, {"label": "Angry", "description": "Raised voice"}]}
		],
		"prompt_cache_key": "support"
	}`))
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, http.MethodPost, sent.Method)
	assert.Equal(t, "/v1beta/decisions", sent.Path)
	assert.Equal(t, "gemini-key", sent.Header.Get("x-goog-api-key"))
	assert.Equal(t, "t-1", sent.Header.Get("X-Trace"))
	assert.JSONEq(t, `{
		"model": "gemini-decision-1",
		"input": "Shoes arrived late.\n\nI was charged twice.",
		"questions": {
			"escalate": {"type": "noul", "instructions": "Does this need urgent attention?"},
			"department": {"type": "choice", "instructions": "Which team?", "criteria": {"billing": "Charges", "shipping": "", "false": "Neither"}},
			"question_3": {"type": "score", "instructions": "How frustrated?", "criteria": ["Calm", "Angry: Raised voice"]}
		}
	}`, string(sent.Body))

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, `{
		"answers": [
			{"name": "escalate", "type": "predicate", "probability": 0.93},
			{"name": "department", "type": "choice", "choice": "billing", "confidence": 0.6,
			 "probabilities": [{"value": "billing", "probability": 0.6}, {"value": "shipping", "probability": 0.3}, {"value": false, "probability": 0.1}]},
			{"name": null, "type": "score", "score": 0.8, "confidence": 0.8,
			 "probabilities": [{"label": "Calm", "probability": 0.2, "value": 0}, {"label": "Angry", "probability": 0.8, "value": 1}]}
		],
		"model": "gemini-decision-1",
		"usage": {"input_tokens": 101, "input_tokens_details": {"cache_write_tokens": 0, "cached_tokens": 0},
		          "output_tokens": 0, "output_tokens_details": {"reasoning_tokens": 0}, "total_tokens": 101}
	}`, readBody(t, resp))
}

// Gemini reads images in any image type, inline or by link, so both reach
// it; TypeSafe's image opt-in header stays behind.
func TestDecisions_CarriesImagesToGemini(t *testing.T) {
	provider, capture := decisionProvider(t, http.StatusOK, `{"answers": {"damaged": {"type": "noul", "noul": 0.9, "confidence": 0.9}}, "usage": {"total_input_tokens": 300}}`)

	resp, err := provider.Decisions(context.Background(), decisionRequest("decisions", `{
		"model": "gemini-decision-1",
		"input": [{"role": "user", "content": [
			{"type": "input_text", "text": "Return request photos."},
			{"type": "input_image", "image_url": "data:image/webp;base64,UklGRg=="},
			{"type": "input_image", "image_url": "https://example.com/parcel.jpg?size=large"},
			{"type": "input_image", "image_url": "https://example.com/photo"}
		]}],
		"questions": [{"type": "predicate", "name": "damaged", "instructions": "Damaged?"}]
	}`))
	require.NoError(t, err)
	_ = readBody(t, resp)

	sent := capture.Last(t)
	assert.Empty(t, sent.Header.Get("TypeSafe-Danger-Zone-Images"))
	assert.JSONEq(t, `[
		{"type": "text", "text": "Return request photos."},
		{"type": "image", "data": "UklGRg==", "mime_type": "image/webp"},
		{"type": "image", "uri": "https://example.com/parcel.jpg?size=large", "mime_type": "image/jpeg"},
		{"type": "image", "uri": "https://example.com/photo", "mime_type": "image/jpeg"}
	]`, gjson.GetBytes(sent.Body, "input").Raw)
}

func TestDecisions_RefusesImagesGeminiCannotFetch(t *testing.T) {
	provider, capture := decisionProvider(t, http.StatusOK, `{}`)

	for _, imageURL := range []string{"parcel.jpg", "data:image/png,rawbytes", "data:;base64,AAAA", "data:application/pdf;base64,JVBERi0="} {
		_, err := provider.Decisions(context.Background(), decisionRequest("decisions", `{
			"model": "gemini-decision-1",
			"input": [{"role": "user", "content": [{"type": "input_image", "image_url": "`+imageURL+`"}]}],
			"questions": [{"type": "predicate", "instructions": "?"}]
		}`))
		providertest.AssertUnsupported(t, err)
		assert.Contains(t, err.Error(), "image_url must be", imageURL)
	}
	assert.Zero(t, capture.Count())
}

// A Gemini Decisions request is forwarded as sent and its answer relayed.
func TestGeminiDecisions_ForwardsNativeRequests(t *testing.T) {
	provider, capture := decisionProvider(t, http.StatusOK, geminiDecisionAnswer)
	const body = `{"model":"gemini-decision-1","input":[{"type":"audio","uri":"https://example.com/call.wav","mime_type":"audio/wav"}],"questions":{"angry":{"type":"noul","instructions":"Angry?","criteria":{"true_description":"Raised voice"}}}}`

	resp, err := provider.GeminiDecisions(context.Background(), decisionRequest("decisions", body))
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, "/v1beta/decisions", sent.Path)
	assert.Equal(t, "gemini-key", sent.Header.Get("x-goog-api-key"))
	assert.Equal(t, body, string(sent.Body))
	assert.JSONEq(t, geminiDecisionAnswer, readBody(t, resp))
}

// A System One request is answered by Gemini's Decisions API in System
// One's shapes.
func TestGeminiDecisions_AnswersSystemOneRequests(t *testing.T) {
	provider, capture := decisionProvider(t, http.StatusOK, `{"answers": {"refund": {"type": "noul", "noul": 0.9, "confidence": 0.9}}, "usage": {"total_input_tokens": 20, "total_output_tokens": 0, "total_tokens": 20}}`)

	resp, err := provider.GeminiDecisions(context.Background(), decisionRequest(core.DecisionsSystemOneEndpoint,
		`{"model":"gemini-decision-1","state":{"ticket":"Refund please"},"questions":{"refund":{"type":"noul","instructions":"Refund?"}}}`))
	require.NoError(t, err)

	assert.JSONEq(t, `{"model":"gemini-decision-1","input":"{\"ticket\":\"Refund please\"}","questions":{"refund":{"type":"noul","instructions":"Refund?"}}}`,
		string(capture.Last(t).Body))
	assert.Equal(t, "application/json", http.Header(resp.Headers).Get("Content-Type"))
	assert.JSONEq(t, `{"model":"gemini-decision-1","answers":{"refund":{"type":"noul","noul":0.9,"confidence":0.9}},"usage":{"input_tokens":20,"output_tokens":0}}`,
		readBody(t, resp))
}

// Gemini's errors, such as a safety block, are relayed as Gemini wrote them
// for the gateway to parse.
func TestDecisions_RelaysGeminiErrors(t *testing.T) {
	const blocked = `{"error":{"code":"safety","message":"Request blocked due to safety violations (harmful content). Please modify your input and retry."}}`
	requests := map[string]func(p *Provider) (*core.PassthroughResponse, error){
		"openai": func(p *Provider) (*core.PassthroughResponse, error) {
			return p.Decisions(context.Background(), decisionRequest("decisions", `{"model":"gemini-decision-1","input":"x","questions":[{"type":"predicate","instructions":"?"}]}`))
		},
		"systemone": func(p *Provider) (*core.PassthroughResponse, error) {
			return p.GeminiDecisions(context.Background(), decisionRequest(core.DecisionsSystemOneEndpoint, `{"model":"gemini-decision-1","state":"x","questions":{"q":{"type":"noul","instructions":"?"}}}`))
		},
		"gemini": func(p *Provider) (*core.PassthroughResponse, error) {
			return p.GeminiDecisions(context.Background(), decisionRequest("decisions", `{"model":"gemini-decision-1","input":"x","questions":{"q":{"type":"noul","instructions":"?"}}}`))
		},
	}
	for name, send := range requests {
		t.Run(name, func(t *testing.T) {
			provider, _ := decisionProvider(t, http.StatusBadRequest, blocked)
			resp, err := send(provider)
			require.NoError(t, err)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.JSONEq(t, blocked, readBody(t, resp))
		})
	}
}

func TestDecisions_UntranslatableAnswerIsAProviderError(t *testing.T) {
	provider, _ := decisionProvider(t, http.StatusOK, `{"candidates": []}`)

	_, err := provider.Decisions(context.Background(), decisionRequest("decisions", `{"model":"gemini-decision-1","input":"x","questions":[{"type":"predicate","instructions":"?"}]}`))
	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, http.StatusBadGateway, gatewayErr.HTTPStatusCode())
	assert.Contains(t, gatewayErr.Message, "failed to translate Gemini's decision answer")
}

// Vertex AI has no Decisions endpoint, so a gemini provider on the Vertex
// backend refuses before calling it.
func TestDecisions_VertexBackendIsRefused(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, geminiDecisionAnswer)
	provider := NewVertexWithHTTPClient(providers.ProviderConfig{BaseURL: server.URL}, providertest.Options(llmclient.Hooks{}), server.Client())

	_, err := provider.GeminiDecisions(context.Background(), decisionRequest("decisions", `{"model":"gemini-decision-1","input":"x","questions":{}}`))
	providertest.AssertUnsupported(t, err)
	assert.Contains(t, err.Error(), "not Vertex AI")
	assert.Zero(t, capture.Count())
}

// A decision model is listed as a utility model with no generation mode, so
// chat routes refuse it and the decision routes accept it.
func TestListModels_ListsDecisionModelsAsUtility(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"models": [
		{"name": "models/gemini-decision-1", "displayName": "Gemini Decision 1", "inputTokenLimit": 262144, "supportedGenerationMethods": ["decide"]},
		{"name": "models/gemini-2.5-flash", "supportedGenerationMethods": ["generateContent"]}
	]}`)
	provider := newTestProvider("gemini-key", server.Client(), llmclient.Hooks{})
	provider.SetModelsURL(server.URL)

	resp, err := provider.ListModels(context.Background())
	require.NoError(t, err)
	require.Len(t, resp.Data, 2)

	decision := resp.Data[0]
	assert.Equal(t, "gemini-decision-1", decision.ID)
	require.NotNil(t, decision.Metadata)
	assert.Empty(t, decision.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryUtility}, decision.Metadata.Categories)
	assert.True(t, decision.Metadata.Capabilities["vision"])
	require.NotNil(t, decision.Metadata.ContextWindow)
	assert.Equal(t, 262144, *decision.Metadata.ContextWindow)
	assert.Equal(t, []string{"chat"}, resp.Data[1].Metadata.Modes)
}

// A listing in the OpenAI-compatible shape says nothing about methods; a
// decision model is still told apart by its ID.
func TestListModels_OpenAICompatibleListingKeepsDecisionModelsUtility(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"object": "list", "data": [
		{"id": "models/gemini-decision-1", "object": "model"},
		{"id": "models/gemini-2.5-flash", "object": "model"}
	]}`)
	provider := newTestProvider("gemini-key", server.Client(), llmclient.Hooks{})
	provider.SetModelsURL(server.URL)

	resp, err := provider.ListModels(context.Background())
	require.NoError(t, err)
	require.Len(t, resp.Data, 2)
	require.NotNil(t, resp.Data[0].Metadata)
	assert.Equal(t, []core.ModelCategory{core.CategoryUtility}, resp.Data[0].Metadata.Categories)
	assert.Empty(t, resp.Data[0].Metadata.Modes)
	assert.Nil(t, resp.Data[1].Metadata)
}
