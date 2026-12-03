package core

import (
	"net/http"
	"strings"
)

// Gemini API dialect (generativelanguage.googleapis.com). Its inference routes
// name the model and the method in the path instead of the body:
// /v1beta/models/{model}:{method}.
const (
	// GeminiAPIPathPrefix is the root of the Gemini-dialect routes at API
	// version v1beta. The generation methods are also served under /v1/models
	// (see IsGeminiAPIPath).
	GeminiAPIPathPrefix = "/v1beta/"

	GeminiMethodGenerateContent       = "generateContent"
	GeminiMethodStreamGenerateContent = "streamGenerateContent"

	// The endpoints usage and the request log record these routes under. The
	// request path carries the model, so recording it verbatim would split
	// one endpoint into one per model, which no operation filter could match;
	// the path template keeps it a single, filterable value.
	GeminiGenerateContentEndpoint       = geminiModelsPathPrefix + "{model}:" + GeminiMethodGenerateContent
	GeminiStreamGenerateContentEndpoint = geminiModelsPathPrefix + "{model}:" + GeminiMethodStreamGenerateContent

	geminiModelsPathPrefix = "/v1beta/models/"

	// geminiV1ModelsPathPrefix is where Gemini SDKs that default to API
	// version v1 send their requests. /v1 is the OpenAI-compatible namespace,
	// so only the generation methods are served there as Gemini routes; the
	// shared model list and retrieve routes pick the dialect by client (see
	// IsGeminiClient).
	geminiV1ModelsPathPrefix = "/v1/models/"
)

// IsGeminiAPIPath reports whether path belongs to the Gemini-dialect surface:
// everything under /v1beta, and the generation methods under /v1/models.
func IsGeminiAPIPath(path string) bool {
	return strings.HasPrefix(path, GeminiAPIPathPrefix) || isGeminiV1InferencePath(path)
}

// isGeminiV1InferencePath reports whether path is a generation method of the
// Gemini API at API version v1.
func isGeminiV1InferencePath(path string) bool {
	if !strings.HasPrefix(path, geminiV1ModelsPathPrefix) {
		return false
	}
	_, method, ok := ParseGeminiModelMethodPath(path)
	return ok && isGeminiInferenceMethod(method)
}

func isGeminiInferenceMethod(method string) bool {
	return method == GeminiMethodGenerateContent || method == GeminiMethodStreamGenerateContent
}

// IsGeminiClient reports whether a request comes from a Google Gen AI SDK,
// which always sends its key in x-goog-api-key and names itself in
// x-goog-api-client. Routes shared with the OpenAI-compatible API (the model
// list and retrieve) use it to answer in the Gemini dialect.
func IsGeminiClient(header http.Header) bool {
	if header.Get("x-goog-api-key") != "" {
		return true
	}
	return strings.Contains(strings.ToLower(header.Get("x-goog-api-client")), "genai-sdk/")
}

// ParseGeminiModelMethodPath splits /v1beta/models/{model}:{method}, or the
// same path under /v1/models, into its model and method. The model is everything up to the last colon, so
// provider-qualified IDs (openai/gpt-4o) and IDs that contain colons
// themselves (ollama/llama3:8b) both parse. One trailing slash is ignored, as
// it is when a path is classified (see DescribeEndpointPath).
func ParseGeminiModelMethodPath(path string) (model, method string, ok bool) {
	trimmed := strings.TrimSuffix(path, "/")
	rest, found := strings.CutPrefix(trimmed, geminiModelsPathPrefix)
	if !found {
		if rest, found = strings.CutPrefix(trimmed, geminiV1ModelsPathPrefix); !found {
			return "", "", false
		}
	}
	sep := strings.LastIndexByte(rest, ':')
	if sep <= 0 || sep == len(rest)-1 {
		return "", "", false
	}
	return rest[:sep], rest[sep+1:], true
}

// isGeminiInferencePath reports whether path is a Gemini-dialect route the
// gateway translates to chat.
func isGeminiInferencePath(path string) bool {
	_, method, ok := ParseGeminiModelMethodPath(path)
	return ok && isGeminiInferenceMethod(method)
}

// RecordedEndpoint returns the endpoint a request path is recorded under in
// usage data and the request log: the path itself, except for routes that
// carry the model in the path, which are recorded under their path template.
// The /v1 generation routes are an alias of the /v1beta ones and are recorded
// under the same template, so one filter covers both.
func RecordedEndpoint(path string) string {
	if !IsGeminiAPIPath(path) {
		return path
	}
	_, method, ok := ParseGeminiModelMethodPath(path)
	if !ok {
		return path
	}
	switch method {
	case GeminiMethodGenerateContent:
		return GeminiGenerateContentEndpoint
	case GeminiMethodStreamGenerateContent:
		return GeminiStreamGenerateContentEndpoint
	}
	return path
}
