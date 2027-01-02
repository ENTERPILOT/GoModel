package primeintellect

import (
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

func decide(t *testing.T, provider *Provider, body string, headers http.Header) (*core.PassthroughResponse, error) {
	t.Helper()
	if headers == nil {
		headers = http.Header{"Content-Type": {"application/json"}}
	}
	// The gateway sets Model from the request body; do the same here.
	var requested struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal([]byte(body), &requested)
	return provider.Decisions(t.Context(), &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "decisions",
		Model:    requested.Model,
		Body:     io.NopCloser(strings.NewReader(body)),
		Headers:  headers,
	})
}

func TestDecisions_TranslatesToEvaluationsAndBack(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"answers": {
			"incident": {"type": "boolean", "probability": 0.95},
			"team": {"type": "choice", "choice": "engineering", "confidence": 0.91,
			         "probabilities": {"engineering": 0.97, "billing": 0.02, "false": 0.01}},
			"question_3": {"type": "score", "score": 1.5, "confidence": 0.8,
			               "probabilities": {"0": 0.1, "1": 0.4, "2": 0.5}}
		},
		"usage": {"inputTokens": 123, "outputTokens": 0},
		"warnings": []
	}`)

	provider := New(providers.ProviderConfig{
		APIKey:  "prime-key",
		BaseURL: server.URL + "/api/v1",
	}, providers.ProviderOptions{}).(*Provider)

	reqBody := `{
		"model": "cloudflare/clef-flash",
		"input": [{"type": "message", "role": "user", "content": [
			{"type": "input_text", "text": "User: the checkout page returns a 500."},
			{"type": "input_text", "text": "It happens every time I pay."}
		]}],
		"questions": [
			{"type": "predicate", "name": "incident", "instructions": "Is the user reporting an outage?"},
			{"type": "choice", "name": "team", "instructions": "Which team?",
			 "choices": [{"value": "engineering", "description": "Bugs, errors, and outages"},
			             {"value": "billing"},
			             {"value": false, "description": "Neither"}]},
			{"type": "score", "instructions": "Severity?",
			 "levels": [{"label": "minor"}, {"label": "major", "description": "Partial outage"}, {"label": "critical"}]}
		]
	}`

	headers := http.Header{
		"Content-Type":    {"application/json"},
		"X-Prime-Team-ID": {"team-123"},
	}
	resp, err := decide(t, provider, reqBody, headers)
	require.NoError(t, err)
	defer resp.Body.Close()

	sent := capture.Last(t)
	assert.Equal(t, "/api/v1/evaluations", sent.Path)
	assert.Equal(t, http.MethodPost, sent.Method)
	assert.Equal(t, "Bearer prime-key", sent.Header.Get("Authorization"))
	assert.Equal(t, "team-123", sent.Header.Get("X-Prime-Team-ID"))
	assert.JSONEq(t, `{
		"model": "cloudflare/clef-flash",
		"state": "User: the checkout page returns a 500.\n\nIt happens every time I pay.",
		"questions": {
			"incident": {"type": "boolean", "instructions": "Is the user reporting an outage?"},
			"team": {"type": "choice", "instructions": "Which team?",
			         "criteria": {"engineering": "Bugs, errors, and outages", "billing": null, "false": "Neither"}},
			"question_3": {"type": "score", "instructions": "Severity?",
			               "criteria": ["minor", {"label": "major", "description": "Partial outage"}, "critical"]}
		}
	}`, string(sent.Body))

	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, `{
		"model": "cloudflare/clef-flash",
		"answers": [
			{"name": "incident", "type": "predicate", "probability": 0.95},
			{"name": "team", "type": "choice", "choice": "engineering", "confidence": 0.91,
			 "probabilities": [{"value": "engineering", "probability": 0.97},
			                   {"value": "billing", "probability": 0.02},
			                   {"value": false, "probability": 0.01}]},
			{"name": null, "type": "score", "score": 1.5, "confidence": 0.8,
			 "probabilities": [{"label": "minor", "probability": 0.1, "value": 0},
			                   {"label": "major", "probability": 0.4, "value": 1},
			                   {"label": "critical", "probability": 0.5, "value": 2}]}
		],
		"usage": {
			"input_tokens": 123,
			"input_tokens_details": {"cache_write_tokens": 0, "cached_tokens": 0},
			"output_tokens": 0,
			"output_tokens_details": {"reasoning_tokens": 0},
			"total_tokens": 123
		}
	}`, string(got))
}

func TestDecisions_BooleanChoiceAndInvalidNameMapping(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"answers": {
			"question_1": {"type": "choice", "choice": "false", "probabilities": {"true": 0.2, "false": 0.8}}
		},
		"usage": {"inputTokens": 40, "outputTokens": 0}
	}`)
	provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL + "/api/v1"}, providers.ProviderOptions{}).(*Provider)

	// Question name with spaces is replaced for Prime Intellect's ID charset
	// and restored on the translated response.
	resp, err := decide(t, provider, `{
		"model": "cloudflare/clef",
		"input": "hello",
		"questions": [
			{"type": "choice", "name": "needs follow up?", "choices": [{"value": true}, {"value": false}]}
		]
	}`, nil)
	require.NoError(t, err)
	defer resp.Body.Close()

	sent := capture.Last(t)
	var sentReq struct {
		Questions map[string]json.RawMessage `json:"questions"`
	}
	require.NoError(t, json.Unmarshal(sent.Body, &sentReq))
	assert.Contains(t, sentReq.Questions, "question_1")

	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(got), `"name":"needs follow up?"`)
	assert.Contains(t, string(got), `"choice":false`)
}

func TestDecisions_InlineImagesForwardedAndRemoteLinksRejected(t *testing.T) {
	t.Run("inline PNG and WebP", func(t *testing.T) {
		server, capture := providertest.JSONServer(t, http.StatusOK, `{
			"answers": {"ok": {"type": "boolean", "probability": 0.8}},
			"usage": {"inputTokens": 50, "outputTokens": 0}
		}`)
		provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL + "/api/v1"}, providers.ProviderOptions{}).(*Provider)

		resp, err := decide(t, provider, `{
			"model": "cloudflare/clef",
			"input": [{"role": "user", "content": [
				{"type": "input_text", "text": "Check these screenshots"},
				{"type": "input_image", "image_url": "data:image/png;base64,iVBORw0KGgo="},
				{"type": "input_image", "image_url": "data:image/webp;base64,UklGRh4="}
			]}],
			"questions": [{"type": "predicate", "name": "ok", "instructions": "Valid?"}]
		}`, nil)
		require.NoError(t, err)
		defer resp.Body.Close()

		sent := capture.Last(t)
		assert.JSONEq(t, `{
			"model": "cloudflare/clef",
			"state": "Check these screenshots",
			"images": ["data:image/png;base64,iVBORw0KGgo=", "data:image/webp;base64,UklGRh4="],
			"questions": {"ok": {"type": "boolean", "instructions": "Valid?"}}
		}`, string(sent.Body))
	})

	t.Run("remote image link rejected", func(t *testing.T) {
		server, capture := providertest.JSONServer(t, http.StatusOK, `{}`)
		provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL + "/api/v1"}, providers.ProviderOptions{}).(*Provider)

		_, err := decide(t, provider, `{
			"model": "cloudflare/clef",
			"input": [{"role": "user", "content": [{"type": "input_image", "image_url": "https://example.com/a.png"}]}],
			"questions": [{"type": "predicate", "instructions": "Valid?"}]
		}`, nil)
		providertest.AssertUnsupported(t, err)
		assert.Contains(t, err.Error(), "base64 data URL")
		assert.Zero(t, capture.Count())
	})

	t.Run("unsupported image format rejected", func(t *testing.T) {
		server, capture := providertest.JSONServer(t, http.StatusOK, `{}`)
		provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL + "/api/v1"}, providers.ProviderOptions{}).(*Provider)

		_, err := decide(t, provider, `{
			"model": "cloudflare/clef",
			"input": [{"role": "user", "content": [{"type": "input_image", "image_url": "data:image/gif;base64,R0lGODlh"}]}],
			"questions": [{"type": "predicate", "instructions": "Valid?"}]
		}`, nil)
		providertest.AssertUnsupported(t, err)
		assert.Contains(t, err.Error(), "PNG, JPEG, or WebP")
		assert.Zero(t, capture.Count())
	})
}

func TestDecisions_ImageLimitsEnforcedBeforeSending(t *testing.T) {
	image := func(size int) string {
		return `{"type": "input_image", "image_url": "data:image/png;base64,` + base64.StdEncoding.EncodeToString(make([]byte, size)) + `"}`
	}
	body := func(images ...string) string {
		return `{
			"model": "cloudflare/clef",
			"input": [{"role": "user", "content": [` + strings.Join(images, ",") + `]}],
			"questions": [{"type": "predicate", "name": "ok", "instructions": "Valid?"}]
		}`
	}
	const mib = 1 << 20

	rejected := []struct {
		name   string
		body   string
		reason string
	}{
		{"five images", body(image(10), image(10), image(10), image(10), image(10)), "at most 4 images"},
		{"image over 4 MiB", body(image(4*mib + 1)), "at most 4 MiB per image"},
		{"images over 8 MiB in total", body(image(3*mib), image(3*mib), image(3*mib)), "at most 8 MiB of images"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{}`)
			provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL + "/api/v1"}, providers.ProviderOptions{}).(*Provider)

			_, err := decide(t, provider, tc.body, nil)
			providertest.AssertUnsupported(t, err)
			assert.Contains(t, err.Error(), tc.reason)
			assert.Zero(t, capture.Count())
		})
	}

	t.Run("four images of 2 MiB are at the limits and sent", func(t *testing.T) {
		server, capture := providertest.JSONServer(t, http.StatusOK, `{
			"answers": {"ok": {"type": "boolean", "probability": 0.8}},
			"usage": {"inputTokens": 50, "outputTokens": 0}
		}`)
		provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL + "/api/v1"}, providers.ProviderOptions{}).(*Provider)

		resp, err := decide(t, provider, body(image(2*mib), image(2*mib), image(2*mib), image(2*mib)), nil)
		require.NoError(t, err)
		defer resp.Body.Close()
		assert.Equal(t, 1, capture.Count())
	})
}

func TestDecisions_MissingOrMismatchedAnswerBecomesRefusal(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{
		"answers": {
			"q1": {"type": "score", "score": 1.0}
		},
		"usage": {"inputTokens": 10, "outputTokens": 0}
	}`)
	provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL + "/api/v1"}, providers.ProviderOptions{}).(*Provider)

	resp, err := decide(t, provider, `{
		"model": "cloudflare/clef",
		"input": "hello",
		"questions": [
			{"type": "predicate", "name": "q1", "instructions": "Yes?"},
			{"type": "predicate", "name": "q2", "instructions": "Missing?"}
		]
	}`, nil)
	require.NoError(t, err)
	defer resp.Body.Close()

	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(got), `{"name":"q1","type":"refusal"}`)
	assert.Contains(t, string(got), `{"name":"q2","type":"refusal"}`)
}

func TestDecisions_ChoiceAnswerWithoutChoiceBecomesRefusal(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{
		"answers": {
			"missing": {"type": "choice"},
			"null": {"type": "choice", "choice": null},
			"empty": {"type": "choice", "choice": ""}
		},
		"usage": {"inputTokens": 10, "outputTokens": 0}
	}`)
	provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL + "/api/v1"}, providers.ProviderOptions{}).(*Provider)

	resp, err := decide(t, provider, `{
		"model": "cloudflare/clef",
		"input": "hello",
		"questions": [
			{"type": "choice", "name": "missing", "instructions": "Pick", "choices": [{"value": ""}, {"value": "a"}]},
			{"type": "choice", "name": "null", "instructions": "Pick", "choices": [{"value": ""}, {"value": "a"}]},
			{"type": "choice", "name": "empty", "instructions": "Pick", "choices": [{"value": ""}, {"value": "a"}]}
		]
	}`, nil)
	require.NoError(t, err)
	defer resp.Body.Close()

	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(got), `{"name":"missing","type":"refusal"}`)
	assert.Contains(t, string(got), `{"name":"null","type":"refusal"}`)
	// An explicit empty string is a real answer when "" is one of the options.
	assert.Contains(t, string(got), `"name":"empty","type":"choice","choice":""`)
}

func TestDecisions_OmitsConfidenceAndProbabilitiesPrimeDidNotSend(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusOK, `{
		"answers": {
			"team": {"type": "choice", "choice": "billing"},
			"severity": {"type": "score", "score": 1.5}
		},
		"usage": {"inputTokens": 10, "outputTokens": 0}
	}`)
	provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL + "/api/v1"}, providers.ProviderOptions{}).(*Provider)

	resp, err := decide(t, provider, `{
		"model": "cloudflare/clef",
		"input": "hello",
		"questions": [
			{"type": "choice", "name": "team", "instructions": "Which team?", "choices": [{"value": "engineering"}, {"value": "billing"}]},
			{"type": "score", "name": "severity", "instructions": "Severity?", "levels": [{"label": "minor"}, {"label": "major"}, {"label": "critical"}]}
		]
	}`, nil)
	require.NoError(t, err)
	defer resp.Body.Close()

	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var out struct {
		Answers []map[string]any `json:"answers"`
	}
	require.NoError(t, json.Unmarshal(got, &out))
	require.Len(t, out.Answers, 2)
	assert.Equal(t, map[string]any{"name": "team", "type": "choice", "choice": "billing"}, out.Answers[0])
	assert.Equal(t, map[string]any{"name": "severity", "type": "score", "score": 1.5}, out.Answers[1])
}

func TestDecisions_RelaysUpstreamError(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusBadRequest, `{"error":{"message":"invalid model"}}`)
	provider := New(providers.ProviderConfig{APIKey: "prime-key", BaseURL: server.URL + "/api/v1"}, providers.ProviderOptions{}).(*Provider)

	resp, err := decide(t, provider, `{
		"model": "cloudflare/clef",
		"input": "hello",
		"questions": [{"type": "predicate", "instructions": "Yes?"}]
	}`, nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestDecisions_ValidationErrors(t *testing.T) {
	provider := New(providers.ProviderConfig{APIKey: "prime-key"}, providers.ProviderOptions{}).(*Provider)

	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "missing input", body: `{"model":"cloudflare/clef","questions":[{"type":"predicate"}]}`, want: "input is required"},
		{name: "empty questions", body: `{"model":"cloudflare/clef","input":"hi","questions":[]}`, want: "at least one question"},
		{name: "duplicate names", body: `{"model":"cloudflare/clef","input":"hi","questions":[{"type":"predicate","name":"a"},{"type":"predicate","name":"a"}]}`, want: "not unique"},
		{name: "unknown type", body: `{"model":"cloudflare/clef","input":"hi","questions":[{"type":"rank"}]}`, want: "not a decision question type"},
		{name: "choice collision", body: `{"model":"cloudflare/clef","input":"hi","questions":[{"type":"choice","choices":[{"value":"true"},{"value":true}]}]}`, want: "not unique"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decide(t, provider, tc.body, nil)
			providertest.AssertUnsupported(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}
