package core

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDescribeEndpointPath(t *testing.T) {
	tests := []struct {
		path        string
		managed     bool
		dialect     string
		operation   Operation
		bodyMode    BodyMode
		interaction bool
	}{
		{path: "/v1/chat/completions", managed: true, dialect: "openai_compat", operation: OperationChatCompletions, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1/chat/completions/", managed: true, dialect: "openai_compat", operation: OperationChatCompletions, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1/responses/resp_1", managed: true, dialect: "openai_compat", operation: OperationResponses, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/responses/resp_1/input_items", managed: true, dialect: "openai_compat", operation: OperationResponses, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/conversations", managed: true, dialect: "openai_compat", operation: OperationConversations, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/conversations/conv_1", managed: true, dialect: "openai_compat", operation: OperationConversations, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/conversations/conv_1/items", managed: true, dialect: "openai_compat", operation: OperationConversations, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/conversations/conv_1/items/msg_1", managed: true, dialect: "openai_compat", operation: OperationConversations, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/batches", managed: true, dialect: "openai_compat", operation: OperationBatches, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/messages/batches", managed: true, dialect: "anthropic", operation: OperationBatches, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/messages/batches/msgbatch_1/results", managed: true, dialect: "anthropic", operation: OperationBatches, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/embeddings/", managed: true, dialect: "openai_compat", operation: OperationEmbeddings, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1/files/file_1", managed: true, dialect: "openai_compat", operation: OperationFiles, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/audio/speech", managed: false, dialect: "openai_compat", operation: OperationAudioSpeech, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1/audio/transcriptions", managed: false, dialect: "openai_compat", operation: OperationAudioTranscriptions, bodyMode: BodyModeMultipart, interaction: true},
		{path: "/v1/audio/translations", managed: false, dialect: "openai_compat", operation: OperationAudioTranslations, bodyMode: BodyModeMultipart, interaction: true},
		{path: "/v1/images/generations", managed: false, dialect: "openai_compat", operation: OperationImageGenerations, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1/images/edits", managed: false, dialect: "openai_compat", operation: OperationImageEdits, bodyMode: BodyModeMultipart, interaction: true},
		{path: "/v1/realtime", managed: false, dialect: "openai_compat", operation: OperationRealtime, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/realtime/calls", managed: false, dialect: "openai_compat", operation: OperationRealtime, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/realtime/client_secrets", managed: false, dialect: "openai_compat", operation: OperationRealtime, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/realtime/translations", managed: false, dialect: "openai_compat", operation: OperationRealtime, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/realtime/translations/calls", managed: false, dialect: "openai_compat", operation: OperationRealtime, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/realtime/translations/client_secrets", managed: false, dialect: "openai_compat", operation: OperationRealtime, bodyMode: BodyModeNone, interaction: true},
		{path: "/mcp", managed: false, dialect: "mcp", operation: OperationMCP, bodyMode: BodyModeNone, interaction: true},
		{path: "/mcp/linear", managed: false, dialect: "mcp", operation: OperationMCP, bodyMode: BodyModeNone, interaction: true},
		{path: "/v1/systemone", managed: true, dialect: "systemone", operation: OperationSystemOne, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1/systemone/permute", managed: true, dialect: "systemone", operation: OperationSystemOne, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1/systemone/separate", managed: true, dialect: "systemone", operation: OperationSystemOne, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1/decisions", managed: true, dialect: "openai_compat", operation: OperationDecisions, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1/systemone/other", managed: false, dialect: "", operation: "", bodyMode: BodyModeNone, interaction: false},
		{path: "/p/openai/responses", managed: true, dialect: "provider_passthrough", operation: OperationProviderPassthrough, bodyMode: BodyModeOpaque, interaction: true},
		{path: "/v1beta/models", managed: false, dialect: "gemini", operation: "", bodyMode: BodyModeNone, interaction: false},
		{path: "/v1beta/models/deepseek-v4.1-flash-1017", managed: false, dialect: "gemini", operation: "", bodyMode: BodyModeNone, interaction: false},
		{path: "/v1beta/models/deepseek-v4.1-flash:free", managed: false, dialect: "gemini", operation: "", bodyMode: BodyModeNone, interaction: false},
		{path: "/v1beta/models/deepseek-v4.1-flash-1017:generateContent", managed: true, dialect: "gemini", operation: OperationChatCompletions, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1beta/models/deepseek-v4.1-flash:free:streamGenerateContent", managed: true, dialect: "gemini", operation: OperationChatCompletions, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1beta/models/tokenharbor/deepseek-v4.1-flash-1017:countTokens", managed: true, dialect: "gemini", operation: OperationChatCompletions, bodyMode: BodyModeJSON, interaction: true},
		{path: "/v1/models", managed: false, dialect: "", operation: "", bodyMode: BodyModeNone, interaction: false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			got := DescribeEndpointPath(tt.path)
			require.Equal(t, tt.interaction, got.ModelInteraction)
			require.Equal(t, tt.managed, got.IngressManaged)
			require.Equal(t, tt.dialect, got.Dialect)
			require.Equal(t, tt.operation, got.Operation)
			require.Equal(t, tt.bodyMode, got.BodyMode)
		})
	}
}

func TestDescribeEndpoint_UsesMethodForBodyMode(t *testing.T) {
	tests := []struct {
		method   string
		path     string
		bodyMode BodyMode
	}{
		{method: http.MethodPost, path: "/v1/batches", bodyMode: BodyModeJSON},
		{method: http.MethodGet, path: "/v1/batches", bodyMode: BodyModeNone},
		{method: http.MethodPost, path: "/v1/chat/completions/", bodyMode: BodyModeJSON},
		{method: http.MethodPost, path: "/v1/responses", bodyMode: BodyModeJSON},
		{method: http.MethodGet, path: "/v1/responses/resp_1", bodyMode: BodyModeNone},
		{method: http.MethodGet, path: "/v1/responses/resp_1/input_items", bodyMode: BodyModeNone},
		{method: http.MethodPost, path: "/v1/responses/resp_1/cancel", bodyMode: BodyModeNone},
		{method: http.MethodDelete, path: "/v1/responses/resp_1", bodyMode: BodyModeNone},
		{method: http.MethodPost, path: "/v1/responses/input_tokens", bodyMode: BodyModeJSON},
		{method: http.MethodPost, path: "/v1/responses/compact", bodyMode: BodyModeJSON},
		{method: http.MethodPost, path: "/v1/conversations", bodyMode: BodyModeJSON},
		{method: http.MethodPost, path: "/v1/conversations/conv_1", bodyMode: BodyModeJSON},
		{method: http.MethodGet, path: "/v1/conversations/conv_1", bodyMode: BodyModeNone},
		{method: http.MethodDelete, path: "/v1/conversations/conv_1", bodyMode: BodyModeNone},
		{method: http.MethodPost, path: "/v1/conversations/conv_1/items", bodyMode: BodyModeJSON},
		{method: http.MethodGet, path: "/v1/conversations/conv_1/items", bodyMode: BodyModeNone},
		{method: http.MethodGet, path: "/v1/conversations/conv_1/items/msg_1", bodyMode: BodyModeNone},
		{method: http.MethodDelete, path: "/v1/conversations/conv_1/items/msg_1", bodyMode: BodyModeNone},
		{method: http.MethodPost, path: "/v1/files", bodyMode: BodyModeMultipart},
		{method: http.MethodPost, path: "/v1/files/", bodyMode: BodyModeMultipart},
		{method: http.MethodGet, path: "/v1/files/file_1", bodyMode: BodyModeNone},
		{method: http.MethodPost, path: "/v1/audio/speech", bodyMode: BodyModeJSON},
		{method: http.MethodPost, path: "/v1/audio/transcriptions", bodyMode: BodyModeMultipart},
		{method: http.MethodPost, path: "/v1/audio/translations", bodyMode: BodyModeMultipart},
		{method: http.MethodPost, path: "/v1/images/generations", bodyMode: BodyModeJSON},
		{method: http.MethodPost, path: "/v1/images/edits", bodyMode: BodyModeMultipart},
		{method: http.MethodPost, path: "/v1/batches/batch_1/cancel", bodyMode: BodyModeNone},
		{method: http.MethodGet, path: "/v1/realtime", bodyMode: BodyModeNone},
		{method: http.MethodGet, path: "/v1/realtime/translations", bodyMode: BodyModeNone},
		{method: http.MethodPost, path: "/v1/realtime/calls", bodyMode: BodyModeOpaque},
		{method: http.MethodPost, path: "/v1/realtime/translations/calls", bodyMode: BodyModeOpaque},
		{method: http.MethodPost, path: "/v1/realtime/client_secrets", bodyMode: BodyModeJSON},
		{method: http.MethodPost, path: "/v1/realtime/translations/client_secrets", bodyMode: BodyModeJSON},
		{method: http.MethodPost, path: "/mcp", bodyMode: BodyModeJSON},
		{method: http.MethodGet, path: "/mcp", bodyMode: BodyModeNone},
		{method: http.MethodDelete, path: "/mcp", bodyMode: BodyModeNone},
		{method: http.MethodPost, path: "/mcp/linear", bodyMode: BodyModeJSON},
		{method: http.MethodGet, path: "/mcp/linear", bodyMode: BodyModeNone},
		{method: http.MethodDelete, path: "/mcp/linear", bodyMode: BodyModeNone},
		{method: http.MethodGet, path: "/v1/models", bodyMode: BodyModeNone},
		{method: http.MethodGet, path: "/v1beta/models", bodyMode: BodyModeNone},
		{method: http.MethodGet, path: "/v1beta/models/deepseek-v4.1-flash-1017", bodyMode: BodyModeNone},
		{method: http.MethodPost, path: "/v1beta/models/deepseek-v4.1-flash:free:streamGenerateContent", bodyMode: BodyModeJSON},
		{method: http.MethodGet, path: "/v1beta/models/deepseek-v4.1-flash:free:streamGenerateContent", bodyMode: BodyModeNone},
		{method: http.MethodPut, path: "/v1beta/models/deepseek-v4.1-flash-1017:generateContent", bodyMode: BodyModeNone},
		{method: http.MethodDelete, path: "/v1beta/models/deepseek-v4.1-flash-1017:countTokens", bodyMode: BodyModeNone},
	}

	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			got := DescribeEndpoint(tt.method, tt.path)
			require.Equal(t, tt.bodyMode, got.BodyMode)
		})
	}
}

func TestParseProviderPassthroughPath(t *testing.T) {
	provider, endpoint, ok := ParseProviderPassthroughPath("/p/anthropic/messages/batches")
	require.True(t, ok)
	require.Equal(t, "anthropic", provider)
	require.Equal(t, "messages/batches", endpoint)
}

func TestParseGeminiModelActionPath(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		wantModel  string
		wantAction string
		wantOK     bool
	}{
		{
			name:       "simple generateContent",
			path:       "/v1beta/models/deepseek-v4.1-flash-1017:generateContent",
			wantModel:  "deepseek-v4.1-flash-1017",
			wantAction: "generateContent",
			wantOK:     true,
		},
		{
			name:       "slash qualified model",
			path:       "/v1beta/models/tokenharbor/deepseek-v4.1-flash-1017:countTokens",
			wantModel:  "tokenharbor/deepseek-v4.1-flash-1017",
			wantAction: "countTokens",
			wantOK:     true,
		},
		{
			name:       "colon suffixed model with streamGenerateContent",
			path:       "/v1beta/models/deepseek-v4.1-flash:free:streamGenerateContent?alt=sse",
			wantModel:  "deepseek-v4.1-flash:free",
			wantAction: "streamGenerateContent",
			wantOK:     true,
		},
		{
			// The path is already decoded (URL.Path): a literal "%3A" is part
			// of the model ID ("%253A" on the wire), never an action separator.
			name:       "literal percent sequence stays in the model",
			path:       "/v1beta/models/odd%3Aname:generateContent",
			wantModel:  "odd%3Aname",
			wantAction: "generateContent",
			wantOK:     true,
		},
		{name: "literal percent-encoded colon is not an action separator", path: "/v1beta/models/m%3AgenerateContent", wantOK: false},
		{name: "unknown action rejected", path: "/v1beta/models/deepseek-v4.1-flash-1017:unknown", wantOK: false},
		{name: "missing action rejected", path: "/v1beta/models/deepseek-v4.1-flash-1017", wantOK: false},
		{name: "empty model rejected", path: "/v1beta/models/:generateContent", wantOK: false},
		{name: "whitespace model rejected", path: "/v1beta/models/   :generateContent", wantOK: false},
		{name: "path traversal rejected", path: "/v1beta/models/../secret:generateContent", wantOK: false},
		{name: "leading slash in model rejected", path: "/v1beta/models//secret:generateContent", wantOK: false},
		{name: "trailing slash in model rejected", path: "/v1beta/models/secret/:generateContent", wantOK: false},
		{name: "trailing colon in model rejected", path: "/v1beta/models/secret::generateContent", wantOK: false},
		{name: "hash in model rejected", path: "/v1beta/models/secret#frag:generateContent", wantOK: false},
		{name: "backslash in model rejected", path: "/v1beta/models/secret\\foo:generateContent", wantOK: false},
		{name: "wrong prefix rejected", path: "/v1/models/deepseek-v4.1-flash:generateContent", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model, action, ok := ParseGeminiModelActionPath(tt.path)
			require.Equal(t, tt.wantOK, ok, "ParseGeminiModelActionPath(%q)", tt.path)
			require.Equal(t, tt.wantModel, model)
			require.Equal(t, tt.wantAction, action)
		})
	}
}

func TestParseGeminiModelPath(t *testing.T) {
	tests := []struct {
		name      string
		path      string
		wantModel string
		wantOK    bool
	}{
		{name: "simple model", path: "/v1beta/models/deepseek-v4.1-flash-1017", wantModel: "deepseek-v4.1-flash-1017", wantOK: true},
		{name: "slash model", path: "/v1beta/models/tokenharbor/deepseek-v4.1-flash-1017", wantModel: "tokenharbor/deepseek-v4.1-flash-1017", wantOK: true},
		{name: "colon suffixed model", path: "/v1beta/models/deepseek-v4.1-flash:free", wantModel: "deepseek-v4.1-flash:free", wantOK: true},
		{name: "list root rejected", path: "/v1beta/models", wantOK: false},
		{name: "list root trailing slash rejected", path: "/v1beta/models/", wantOK: false},
		{name: "generateContent action rejected", path: "/v1beta/models/m:generateContent", wantOK: false},
		{name: "streamGenerateContent action rejected", path: "/v1beta/models/m:streamGenerateContent", wantOK: false},
		{name: "countTokens action rejected", path: "/v1beta/models/m:countTokens", wantOK: false},
		{name: "literal percent sequence is not decoded again", path: "/v1beta/models/m%3AgenerateContent", wantModel: "m%3AgenerateContent", wantOK: true},
		{name: "path traversal rejected", path: "/v1beta/models/../secret", wantOK: false},
		{name: "empty whitespace rejected", path: "/v1beta/models/ ", wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model, ok := ParseGeminiModelPath(tt.path)
			require.Equal(t, tt.wantOK, ok, "ParseGeminiModelPath(%q)", tt.path)
			require.Equal(t, tt.wantModel, model)
		})
	}
}

func TestRecordedEndpoint(t *testing.T) {
	tests := map[string]string{
		"/v1/chat/completions":                                           "/v1/chat/completions",
		"/v1beta/models":                                                 "/v1beta/models",
		"/v1beta/models/gpt-4o":                                          "/v1beta/models/gpt-4o",
		"/v1beta/models/gpt-4o:generateContent":                          "/v1beta/models/{model}:generateContent",
		"/v1beta/models/openai/gpt-4o:streamGenerateContent":             "/v1beta/models/{model}:streamGenerateContent",
		"/v1beta/models/openrouter/deepseek-v4.1-flash:free:countTokens": "/v1beta/models/{model}:countTokens",
		"/v1beta/models/gpt-4o:unknownAction":                            "/v1beta/models/gpt-4o:unknownAction",
	}
	for path, want := range tests {
		got := RecordedEndpoint(path)
		assert.Equal(t, want, got, path)
		// A recorded template is what operation filters match.
		if got != path {
			paths, ok := PathsForOperation(OperationChatCompletions)
			require.True(t, ok)
			assert.Contains(t, paths.Exact, got)
		}
	}
}

func TestDescribeEndpoint_GeminiContracts(t *testing.T) {
	desc := DescribeEndpoint(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash:free:streamGenerateContent")
	require.True(t, desc.ModelInteraction)
	require.True(t, desc.IngressManaged)
	require.Equal(t, "gemini", desc.Dialect)
	require.Equal(t, OperationChatCompletions, desc.Operation)
	require.Equal(t, BodyModeJSON, desc.BodyMode)

	listDesc := DescribeEndpoint(http.MethodGet, "/v1beta/models")
	require.False(t, listDesc.ModelInteraction)
	require.False(t, listDesc.IngressManaged)
	require.Equal(t, "gemini", listDesc.Dialect)
	require.Equal(t, BodyModeNone, listDesc.BodyMode)

	getDesc := DescribeEndpoint(http.MethodGet, "/v1beta/models/deepseek-v4.1-flash-1017")
	require.False(t, getDesc.ModelInteraction)
	require.False(t, getDesc.IngressManaged)
	require.Equal(t, "gemini", getDesc.Dialect)
	require.Equal(t, BodyModeNone, getDesc.BodyMode)

	v1ModelsDesc := DescribeEndpoint(http.MethodGet, "/v1/models")
	require.Equal(t, EndpointDescriptor{BodyMode: BodyModeNone}, v1ModelsDesc)
}
