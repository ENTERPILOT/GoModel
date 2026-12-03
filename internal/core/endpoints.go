package core

import (
	"net/http"
	"strings"
)

// BodyMode describes the transport shape expected for an endpoint.
type BodyMode string

const (
	BodyModeNone      BodyMode = "none"
	BodyModeJSON      BodyMode = "json"
	BodyModeMultipart BodyMode = "multipart"
	BodyModeOpaque    BodyMode = "opaque"
)

// Operation identifies the gateway operation represented by an endpoint.
type Operation string

const (
	OperationChatCompletions     Operation = "chat_completions"
	OperationResponses           Operation = "responses"
	OperationConversations       Operation = "conversations"
	OperationEmbeddings          Operation = "embeddings"
	OperationBatches             Operation = "batches"
	OperationFiles               Operation = "files"
	OperationAudioSpeech         Operation = "audio_speech"
	OperationAudioTranscriptions Operation = "audio_transcriptions"
	OperationAudioTranslations   Operation = "audio_translations"
	OperationImageGenerations    Operation = "image_generations"
	OperationImageEdits          Operation = "image_edits"
	OperationRealtime            Operation = "realtime"
	OperationProviderPassthrough Operation = "provider_passthrough"
	OperationMCP                 Operation = "mcp"
	OperationSystemOne           Operation = "systemone"
	OperationDecisions           Operation = "decisions"
)

// EndpointDescriptor centralizes the transport-facing classification of model and provider routes.
type EndpointDescriptor struct {
	ModelInteraction bool
	IngressManaged   bool
	Dialect          string
	Operation        Operation
	BodyMode         BodyMode
}

// DescribeEndpoint classifies a request path and method for ADR-0002 ingress handling.
func DescribeEndpoint(method, path string) EndpointDescriptor {
	desc := describeEndpointPath(path)
	desc.BodyMode = bodyModeForEndpoint(method, path, desc.Operation)
	return desc
}

// DescribeEndpointPath classifies a request path for ADR-0002 ingress handling.
func DescribeEndpointPath(path string) EndpointDescriptor {
	desc := describeEndpointPath(path)
	desc.BodyMode = bodyModeForEndpoint("", path, desc.Operation)
	return desc
}

func describeEndpointPath(path string) EndpointDescriptor {
	path = normalizeEndpointPath(path)

	switch {
	case path == "/v1/chat/completions":
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "openai_compat",
			Operation:        OperationChatCompletions,
		}
	case matchesEndpointPath(path, "/v1/responses"):
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "openai_compat",
			Operation:        OperationResponses,
		}
	case path == "/v1/conversations" || strings.HasPrefix(path, "/v1/conversations/"):
		// Conversations are a gateway-managed resource store (no provider
		// call), but they are an ingress-managed /v1 endpoint and are
		// classified as a model interaction path so they appear in request
		// logs alongside the other /v1 endpoints.
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "openai_compat",
			Operation:        OperationConversations,
		}
	case path == "/v1/embeddings":
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "openai_compat",
			Operation:        OperationEmbeddings,
		}
	case path == "/v1/messages/batches" || strings.HasPrefix(path, "/v1/messages/batches/"):
		// Anthropic Message Batches dialect. Translated to the canonical batch
		// type at ingress and served by the same native-batch pipeline as
		// /v1/batches (see ADR-0007 for the edge-translation pattern).
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "anthropic",
			Operation:        OperationBatches,
		}
	case path == "/v1/messages" || path == "/v1/messages/count_tokens":
		// Anthropic Messages dialect. It is translated to the canonical chat
		// type at ingress and runs through the chat-completions pipeline, so it
		// is classified as a chat-completions operation (see ADR-0007).
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "anthropic",
			Operation:        OperationChatCompletions,
		}
	case isGeminiModelActionPath(path):
		// Gemini native ingress dialect (ADR-0017). Translated to the canonical
		// chat type at ingress and dispatched through the chat-completions pipeline.
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "gemini",
			Operation:        OperationChatCompletions,
		}
	case path == "/v1beta/models" || isGeminiModelPath(path):
		return EndpointDescriptor{
			ModelInteraction: false,
			IngressManaged:   false,
			Dialect:          "gemini",
		}
	case path == "/v1/batches" || strings.HasPrefix(path, "/v1/batches/"):
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "openai_compat",
			Operation:        OperationBatches,
		}
	case path == "/v1/files" || strings.HasPrefix(path, "/v1/files/"):
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "openai_compat",
			Operation:        OperationFiles,
		}
	case path == "/v1/audio/speech":
		// Audio endpoints call a provider and incur usage, so they are model
		// interactions and must appear in request logs. They are not
		// IngressManaged: the handlers parse the body themselves (JSON for
		// speech, multipart for transcriptions) rather than going through the
		// translated inference pipeline.
		return EndpointDescriptor{
			ModelInteraction: true,
			Dialect:          "openai_compat",
			Operation:        OperationAudioSpeech,
		}
	case path == "/v1/audio/transcriptions":
		return EndpointDescriptor{
			ModelInteraction: true,
			Dialect:          "openai_compat",
			Operation:        OperationAudioTranscriptions,
		}
	case path == "/v1/audio/translations":
		return EndpointDescriptor{
			ModelInteraction: true,
			Dialect:          "openai_compat",
			Operation:        OperationAudioTranslations,
		}
	case path == "/v1/images/generations":
		// Image generation calls a provider and incurs usage, so it is a model
		// interaction. Like audio it is not IngressManaged: the handler decodes
		// the JSON body itself rather than going through the translated
		// inference pipeline.
		return EndpointDescriptor{
			ModelInteraction: true,
			Dialect:          "openai_compat",
			Operation:        OperationImageGenerations,
		}
	case path == "/v1/images/edits":
		// Image edits upload the source image(s) as multipart/form-data; the
		// handler parses the form itself.
		return EndpointDescriptor{
			ModelInteraction: true,
			Dialect:          "openai_compat",
			Operation:        OperationImageEdits,
		}
	case path == "/v1/systemone" || path == "/v1/systemone/permute" || path == "/v1/systemone/separate":
		// TypeSafe's System One decision API (Jev, Kev) and the diagnostic
		// variants Kev servers add. It has no canonical translation: the body
		// is forwarded to a System One provider unchanged, apart from the
		// routed model and guardrail edits to state.
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "systemone",
			Operation:        OperationSystemOne,
		}
	case path == "/v1/decisions":
		// OpenAI's Decisions API. The body is forwarded unchanged apart from
		// the routed model and guardrail edits to the input; providers with
		// another decision API (Jev's System One) translate it themselves.
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "openai_compat",
			Operation:        OperationDecisions,
		}
	case isRealtimePath(path):
		// The realtime endpoints relay the provider's schema verbatim: /v1/realtime
		// upgrades to a websocket, /v1/realtime/calls exchanges WebRTC SDP, and
		// /v1/realtime/client_secrets mints ephemeral browser credentials, each
		// with a /v1/realtime/translations sibling for speech translation
		// sessions. They are model interactions (incur usage, must be observable)
		// but not IngressManaged: the handlers parse or hijack the transport
		// themselves rather than going through the JSON inference pipeline.
		return EndpointDescriptor{
			ModelInteraction: true,
			Dialect:          "openai_compat",
			Operation:        OperationRealtime,
		}
	case path == "/mcp" || strings.HasPrefix(path, "/mcp/"):
		// The MCP gateway relays JSON-RPC tool traffic to upstream MCP servers.
		// It is a model interaction (incurs usage, must be observable, may hold
		// a long-lived SSE stream that needs the write deadline cleared) but is
		// not IngressManaged: the MCP SDK handler owns the exchange rather than
		// the JSON inference pipeline.
		return EndpointDescriptor{
			ModelInteraction: true,
			Dialect:          "mcp",
			Operation:        OperationMCP,
		}
	case strings.HasPrefix(path, "/p/"):
		return EndpointDescriptor{
			ModelInteraction: true,
			IngressManaged:   true,
			Dialect:          "provider_passthrough",
			Operation:        OperationProviderPassthrough,
		}
	default:
		return EndpointDescriptor{}
	}
}

func bodyModeForEndpoint(method, path string, operation Operation) BodyMode {
	method = strings.ToUpper(strings.TrimSpace(method))
	path = normalizeEndpointPath(path)

	switch operation {
	case OperationChatCompletions:
		if isGeminiModelActionPath(path) && method != "" && method != http.MethodPost {
			return BodyModeNone
		}
		return BodyModeJSON
	case OperationEmbeddings:
		return BodyModeJSON
	case OperationResponses:
		if method == http.MethodPost && (path == "/v1/responses" || path == "/v1/responses/input_tokens" || path == "/v1/responses/compact") {
			return BodyModeJSON
		}
		return BodyModeNone
	case OperationConversations:
		// POST creates (/v1/conversations) or updates (/v1/conversations/{id}).
		if method == http.MethodPost {
			return BodyModeJSON
		}
		return BodyModeNone
	case OperationBatches:
		switch method {
		case http.MethodPost:
			if strings.HasSuffix(path, "/cancel") {
				return BodyModeNone
			}
			return BodyModeJSON
		default:
			return BodyModeNone
		}
	case OperationFiles:
		if method == http.MethodPost && path == "/v1/files" {
			return BodyModeMultipart
		}
		return BodyModeNone
	case OperationAudioSpeech, OperationImageGenerations, OperationSystemOne, OperationDecisions:
		return BodyModeJSON
	case OperationAudioTranscriptions, OperationAudioTranslations, OperationImageEdits:
		return BodyModeMultipart
	case OperationRealtime:
		if method != http.MethodPost {
			return BodyModeNone
		}
		if strings.HasSuffix(path, "/client_secrets") {
			return BodyModeJSON
		}
		if strings.HasSuffix(path, "/calls") {
			// SDP exchange bodies are application/sdp or multipart form data.
			return BodyModeOpaque
		}
		return BodyModeNone
	case OperationMCP:
		if method == http.MethodPost {
			return BodyModeJSON
		}
		return BodyModeNone
	case OperationProviderPassthrough:
		return BodyModeOpaque
	default:
		return BodyModeNone
	}
}

func matchesEndpointPath(path, prefix string) bool {
	if path == prefix {
		return true
	}
	if !strings.HasPrefix(path, prefix) {
		return false
	}
	next := path[len(prefix):]
	return strings.HasPrefix(next, "/")
}

// isRealtimePath reports whether a normalized path is one of the realtime
// endpoints: the conversation surface and the translation surface that mirrors
// it one path segment deeper.
func isRealtimePath(path string) bool {
	switch path {
	case "/v1/realtime", "/v1/realtime/calls", "/v1/realtime/client_secrets",
		"/v1/realtime/translations", "/v1/realtime/translations/calls", "/v1/realtime/translations/client_secrets":
		return true
	}
	return false
}

func normalizeEndpointPath(path string) string {
	path, _, _ = strings.Cut(strings.TrimSpace(path), "?")
	if len(path) > 1 && strings.HasSuffix(path, "/") {
		path = strings.TrimSuffix(path, "/")
	}
	return path
}

// IsModelInteractionPath reports whether a path is a model/provider interaction route.
func IsModelInteractionPath(path string) bool {
	return DescribeEndpointPath(path).ModelInteraction
}

// ParseProviderPassthroughPath extracts provider and endpoint from /p/{provider}/{endpoint...}.
func ParseProviderPassthroughPath(path string) (provider string, endpoint string, ok bool) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(path), "/")
	if !strings.HasPrefix(trimmed, "p/") {
		return "", "", false
	}

	parts := strings.SplitN(strings.TrimPrefix(trimmed, "p/"), "/", 2)
	if len(parts) == 0 {
		return "", "", false
	}

	provider = strings.TrimSpace(parts[0])
	if provider == "" {
		return "", "", false
	}

	if len(parts) == 2 {
		endpoint = strings.TrimSpace(parts[1])
	}
	return provider, endpoint, true
}

const (
	geminiModelsPrefix = "/v1beta/models/"

	// GeminiActionGenerateContent, GeminiActionStreamGenerateContent and
	// GeminiActionCountTokens are the model actions the Gemini ingress serves.
	GeminiActionGenerateContent       = "generateContent"
	GeminiActionStreamGenerateContent = "streamGenerateContent"
	GeminiActionCountTokens           = "countTokens"
)

// IsGeminiAPIPath reports whether path belongs to the Gemini-dialect surface
// (/v1beta), whether or not it names a route the gateway serves.
func IsGeminiAPIPath(path string) bool {
	return path == "/v1beta" || strings.HasPrefix(path, "/v1beta/")
}

// ParseGeminiModelActionPath extracts model and action from
// /v1beta/models/<model>:<action>. Model IDs may contain slashes and colons,
// so the action is whatever follows the last colon. path must already be
// decoded (http.Request.URL.Path): decoding it again would turn a literal
// "%3A" inside a model ID into an action separator.
func ParseGeminiModelActionPath(path string) (model string, action string, ok bool) {
	rest, ok := extractGeminiModelsRest(path)
	if !ok {
		return "", "", false
	}
	idx := strings.LastIndex(rest, ":")
	if idx <= 0 {
		return "", "", false
	}
	model = strings.TrimSpace(rest[:idx])
	action = strings.TrimSpace(rest[idx+1:])
	if !isSafeGeminiModelID(model) || !isValidGeminiModelAction(action) {
		return "", "", false
	}
	return model, action, true
}

// ParseGeminiModelPath extracts <model> from /v1beta/models/<model>, rejecting
// empty/unsafe paths and :<action> action suffixes.
func ParseGeminiModelPath(path string) (model string, ok bool) {
	rest, ok := extractGeminiModelsRest(path)
	if !ok {
		return "", false
	}
	model = strings.TrimSpace(rest)
	if !isSafeGeminiModelID(model) {
		return "", false
	}
	if idx := strings.LastIndex(model, ":"); idx >= 0 && isValidGeminiModelAction(strings.TrimSpace(model[idx+1:])) {
		return "", false
	}
	return model, true
}

// RecordedEndpoint returns the endpoint a request path is recorded under in
// the request log and usage data. Gemini action paths carry the model, so
// recording them verbatim would split one endpoint into one per model that no
// operation filter could match; they are recorded under their route template
// instead. Every other path is recorded as it is.
func RecordedEndpoint(path string) string {
	if !strings.HasPrefix(path, geminiModelsPrefix) {
		return path
	}
	if _, action, ok := ParseGeminiModelActionPath(path); ok {
		return geminiModelsPrefix + "{model}:" + action
	}
	return path
}

func extractGeminiModelsRest(path string) (string, bool) {
	rest, ok := strings.CutPrefix(normalizeEndpointPath(path), geminiModelsPrefix)
	if !ok || strings.ContainsAny(rest, "?#\\") {
		return "", false
	}
	return rest, true
}

func isValidGeminiModelAction(action string) bool {
	switch action {
	case GeminiActionGenerateContent, GeminiActionStreamGenerateContent, GeminiActionCountTokens:
		return true
	default:
		return false
	}
}

func isSafeGeminiModelID(model string) bool {
	return model != "" &&
		!strings.Contains(model, "..") &&
		!strings.HasPrefix(model, "/") &&
		!strings.HasSuffix(model, "/") &&
		!strings.HasPrefix(model, ":") &&
		!strings.HasSuffix(model, ":") &&
		!strings.ContainsAny(model, "?#\\")
}

func isGeminiModelActionPath(path string) bool {
	_, _, ok := ParseGeminiModelActionPath(path)
	return ok
}

func isGeminiModelPath(path string) bool {
	_, ok := ParseGeminiModelPath(path)
	return ok
}
