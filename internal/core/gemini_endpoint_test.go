package core

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseGeminiModelMethodPath(t *testing.T) {
	tests := []struct {
		path   string
		model  string
		method string
		ok     bool
	}{
		{path: "/v1beta/models/gemini-2.5-flash:generateContent", model: "gemini-2.5-flash", method: "generateContent", ok: true},
		{path: "/v1beta/models/openai/gpt-4o:streamGenerateContent", model: "openai/gpt-4o", method: "streamGenerateContent", ok: true},
		// A model ID may contain colons itself; the method follows the last one.
		{path: "/v1beta/models/ollama/llama3:8b:generateContent", model: "ollama/llama3:8b", method: "generateContent", ok: true},
		{path: "/v1beta/models/gemini-2.5-flash:countTokens", model: "gemini-2.5-flash", method: "countTokens", ok: true},
		{path: "/v1beta/models/gemini-2.5-flash:generateContent/", model: "gemini-2.5-flash", method: "generateContent", ok: true},
		{path: "/v1beta/models/gemini-2.5-flash"},
		{path: "/v1beta/models/:generateContent"},
		{path: "/v1beta/models/gemini-2.5-flash:"},
		{path: "/v1beta/models"},
		// The same methods at API version v1.
		{path: "/v1/models/gemini-2.5-flash:generateContent", model: "gemini-2.5-flash", method: "generateContent", ok: true},
		{path: "/v1/models/openai/gpt-4o:streamGenerateContent", model: "openai/gpt-4o", method: "streamGenerateContent", ok: true},
		{path: "/v1/models/gemini-2.5-flash"},
		{path: "/v1/chat/completions"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			model, method, ok := ParseGeminiModelMethodPath(tt.path)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.model, model)
			assert.Equal(t, tt.method, method)
		})
	}
}

func TestRecordedEndpoint(t *testing.T) {
	tests := map[string]string{
		"/v1/chat/completions":                               "/v1/chat/completions",
		"/v1/responses/resp_1":                               "/v1/responses/resp_1",
		"/v1beta/models/gemini-2.5-flash:generateContent":    "/v1beta/models/{model}:generateContent",
		"/v1beta/models/openai/gpt-4o:streamGenerateContent": "/v1beta/models/{model}:streamGenerateContent",
		// A trailing slash is classified as the same route, so it is recorded as it.
		"/v1beta/models/gemini-2.5-flash:generateContent/": "/v1beta/models/{model}:generateContent",
		"/v1beta/models/gemini-2.5-flash:countTokens":      "/v1beta/models/gemini-2.5-flash:countTokens",
		"/v1beta/models/gemini-2.5-flash":                  "/v1beta/models/gemini-2.5-flash",
		// The v1 alias is recorded under the same template.
		"/v1/models/gemini-2.5-flash:generateContent":    "/v1beta/models/{model}:generateContent",
		"/v1/models/openai/gpt-4o:streamGenerateContent": "/v1beta/models/{model}:streamGenerateContent",
		"/v1/models/ollama/llama3:8b":                    "/v1/models/ollama/llama3:8b",
		"/v1/models":                                     "/v1/models",
	}
	for path, want := range tests {
		assert.Equal(t, want, RecordedEndpoint(path), path)
	}
}

func TestIsGeminiAPIPath(t *testing.T) {
	assert.True(t, IsGeminiAPIPath("/v1beta/models"))
	assert.True(t, IsGeminiAPIPath("/v1beta/models/gemini-2.5-flash:generateContent"))
	assert.False(t, IsGeminiAPIPath("/v1/models"))
	assert.False(t, IsGeminiAPIPath("/v1beta"))
	// Under /v1 only the generation methods are the Gemini API: a model ID
	// with a colon is still an OpenAI-compatible retrieve.
	assert.True(t, IsGeminiAPIPath("/v1/models/gemini-2.5-flash:generateContent"))
	assert.True(t, IsGeminiAPIPath("/v1/models/openai/gpt-4o:streamGenerateContent"))
	assert.False(t, IsGeminiAPIPath("/v1/models/ollama/llama3:8b"))
	assert.False(t, IsGeminiAPIPath("/v1/models/gemini-2.5-flash:countTokens"))
	assert.False(t, IsGeminiAPIPath("/v1/models/gemini-2.5-flash"))
}

func TestIsGeminiClient(t *testing.T) {
	tests := []struct {
		name   string
		header http.Header
		want   bool
	}{
		{name: "api key header", header: http.Header{"X-Goog-Api-Key": {"k"}}, want: true},
		{name: "python sdk", header: http.Header{"X-Goog-Api-Client": {"google-genai-sdk/3.7.0 gl-python/3.11.12"}}, want: true},
		{name: "js sdk", header: http.Header{"X-Goog-Api-Client": {"google-genai-sdk/3.7.0 gl-node/26.0.0"}}, want: true},
		{name: "openai client", header: http.Header{"Authorization": {"Bearer k"}, "User-Agent": {"OpenAI/Python 2.1.0"}}},
		{name: "other google client", header: http.Header{"X-Goog-Api-Client": {"gl-python/3.11"}}},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, IsGeminiClient(tt.header), tt.name)
	}
}
