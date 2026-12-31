// Package core defines the core interfaces and types for the LLM gateway.
package core

import (
	"context"
	"errors"
	"io"
)

// Provider defines the interface for LLM providers
type Provider interface {
	// ChatCompletion executes a chat completion request
	ChatCompletion(ctx context.Context, req *ChatRequest) (*ChatResponse, error)

	// StreamChatCompletion returns a raw SSE stream (caller must close)
	StreamChatCompletion(ctx context.Context, req *ChatRequest) (io.ReadCloser, error)

	// ListModels returns the list of available models
	ListModels(ctx context.Context) (*ModelsResponse, error)

	// Responses executes a Responses API request (OpenAI-compatible)
	Responses(ctx context.Context, req *ResponsesRequest) (*ResponsesResponse, error)

	// StreamResponses returns a raw SSE stream for Responses API (caller must close)
	StreamResponses(ctx context.Context, req *ResponsesRequest) (io.ReadCloser, error)

	// Embeddings sends an embeddings request to the provider
	Embeddings(ctx context.Context, req *EmbeddingRequest) (*EmbeddingResponse, error)
}

// AudioProvider is implemented by providers that support OpenAI-compatible audio
// endpoints: text-to-speech (CreateSpeech) and speech-to-text (CreateTranscription).
// It is optional so providers without audio support can omit it.
type AudioProvider interface {
	CreateSpeech(ctx context.Context, req *AudioSpeechRequest) (*AudioResponse, error)
	CreateTranscription(ctx context.Context, req *AudioTranscriptionRequest) (*AudioResponse, error)
}

// AudioTranslationProvider is implemented by audio providers that support
// translating spoken audio into English through POST /v1/audio/translations.
// It is separate from AudioProvider because transcription support does not imply
// translation support for every upstream provider.
type AudioTranslationProvider interface {
	CreateTranslation(ctx context.Context, req *AudioTranscriptionRequest) (*AudioResponse, error)
}

// AudioVoicesProvider is implemented by providers that can list the voices a
// text-to-speech model offers, served at GET /v1/audio/voices. It is optional.
// Providers ask their upstream listing; the only static list is OpenAI's
// built-in voices, since OpenAI's own listing covers custom voices only and it
// documents a fixed built-in set. Providers without either omit it.
type AudioVoicesProvider interface {
	ListVoices(ctx context.Context, req *AudioVoicesRequest) (*AudioVoicesResponse, error)
}

// ImageProvider is implemented by providers that support the OpenAI-compatible
// image generation endpoint (POST /v1/images/generations). It is optional so
// providers without image models can omit it; the router discovers support by
// interface assertion.
type ImageProvider interface {
	CreateImage(ctx context.Context, req *ImageGenerationRequest) (*ImageGenerationResponse, error)
}

// ImageEditProvider is implemented by providers that support the OpenAI-compatible
// image edit endpoint (POST /v1/images/edits). It is separate from ImageProvider
// because the upstream call is multipart/form-data and not every provider that
// generates images accepts that shape; the router discovers support by
// interface assertion.
type ImageEditProvider interface {
	CreateImageEdit(ctx context.Context, req *ImageEditRequest) (*ImageGenerationResponse, error)
}

// ModerationProvider is implemented by providers that classify content
// through the OpenAI-compatible moderation endpoint (POST /v1/moderations). It
// is optional; the router discovers support by interface assertion.
type ModerationProvider interface {
	CreateModeration(ctx context.Context, req *ModerationRequest) (*ModerationResponse, error)
}

// NativeBatchProvider is implemented by providers that support native discounted batching.
// This is intentionally separate from Provider so unsupported providers can still implement
// regular synchronous APIs without batch capabilities.
type NativeBatchProvider interface {
	CreateBatch(ctx context.Context, req *BatchRequest) (*BatchResponse, error)
	GetBatch(ctx context.Context, id string) (*BatchResponse, error)
	ListBatches(ctx context.Context, limit int, after string) (*BatchListResponse, error)
	CancelBatch(ctx context.Context, id string) (*BatchResponse, error)
	GetBatchResults(ctx context.Context, id string) (*BatchResultsResponse, error)
}

// BatchCreateHintAwareProvider is an optional native batch extension for
// providers that need gateway persistence for per-item endpoint hints.
type BatchCreateHintAwareProvider interface {
	CreateBatchWithHints(ctx context.Context, req *BatchRequest) (*BatchResponse, map[string]string, error)
}

// BatchResultHintAwareProvider is an optional native batch extension for
// providers that need persisted per-item endpoint hints to shape results.
type BatchResultHintAwareProvider interface {
	GetBatchResultsWithHints(ctx context.Context, id string, endpointByCustomID map[string]string) (*BatchResultsResponse, error)
	ClearBatchResultHints(batchID string)
}

// NativeBatchRoutableProvider extends routing with native batch operations.
type NativeBatchRoutableProvider interface {
	CreateBatch(ctx context.Context, providerType string, req *BatchRequest) (*BatchResponse, error)
	GetBatch(ctx context.Context, providerType, id string) (*BatchResponse, error)
	ListBatches(ctx context.Context, providerType string, limit int, after string) (*BatchListResponse, error)
	CancelBatch(ctx context.Context, providerType, id string) (*BatchResponse, error)
	GetBatchResults(ctx context.Context, providerType, id string) (*BatchResultsResponse, error)
}

// ErrNativeBatchDeleteUnsupported reports that a provider's upstream batch
// API has no delete operation. Callers fall back to gateway-local deletion.
var ErrNativeBatchDeleteUnsupported = errors.New("native batch deletion is not supported by this provider")

// NativeBatchDeleteProvider is an optional native batch extension for
// providers whose upstream supports deleting an ended batch (the Anthropic
// Message Batches dialect exposes DELETE; the OpenAI batch API does not).
type NativeBatchDeleteProvider interface {
	DeleteBatch(ctx context.Context, id string) error
}

// NativeBatchDeleteRoutableProvider extends routing with native batch deletion.
type NativeBatchDeleteRoutableProvider interface {
	DeleteBatch(ctx context.Context, providerType, id string) error
}

// NativeBatchProviderTypeLister exposes registered provider types that support
// native batch operations.
type NativeBatchProviderTypeLister interface {
	NativeBatchProviderTypes() []string
}

// NativeBatchHintRoutableProvider is an optional routing extension for
// providers that can consume persisted per-item endpoint hints.
type NativeBatchHintRoutableProvider interface {
	CreateBatchWithHints(ctx context.Context, providerType string, req *BatchRequest) (*BatchResponse, map[string]string, error)
	GetBatchResultsWithHints(ctx context.Context, providerType, id string, endpointByCustomID map[string]string) (*BatchResultsResponse, error)
	ClearBatchResultHints(providerType, batchID string)
}

// NativeBatchInstanceRoutableProvider is an optional routing extension that
// also names the configured provider instance a native batch was submitted
// to. The instance is resolved together with the call, so a provider replaced
// concurrently cannot leave the batch attributed to an instance that did not
// serve it. hints are the persisted per-item endpoint hints, nil when the
// provider returns none.
type NativeBatchInstanceRoutableProvider interface {
	CreateBatchOnInstance(ctx context.Context, providerType string, req *BatchRequest) (resp *BatchResponse, hints map[string]string, providerName string, err error)
}

// NativeFileProvider is implemented by providers that support OpenAI-compatible files APIs.
type NativeFileProvider interface {
	CreateFile(ctx context.Context, req *FileCreateRequest) (*FileObject, error)
	ListFiles(ctx context.Context, purpose string, limit int, after string) (*FileListResponse, error)
	GetFile(ctx context.Context, id string) (*FileObject, error)
	DeleteFile(ctx context.Context, id string) (*FileDeleteResponse, error)
	GetFileContent(ctx context.Context, id string) (*FileContentResponse, error)
}

// NativeFileRoutableProvider extends routing with provider-native file operations.
type NativeFileRoutableProvider interface {
	CreateFile(ctx context.Context, providerType string, req *FileCreateRequest) (*FileObject, error)
	ListFiles(ctx context.Context, providerType, purpose string, limit int, after string) (*FileListResponse, error)
	GetFile(ctx context.Context, providerType, id string) (*FileObject, error)
	DeleteFile(ctx context.Context, providerType, id string) (*FileDeleteResponse, error)
	GetFileContent(ctx context.Context, providerType, id string) (*FileContentResponse, error)
}

// NativeResponseLifecycleProvider is implemented by providers that support
// OpenAI-compatible Responses lifecycle operations.
type NativeResponseLifecycleProvider interface {
	GetResponse(ctx context.Context, id string, params ResponseRetrieveParams) (*ResponsesResponse, error)
	ListResponseInputItems(ctx context.Context, id string, params ResponseInputItemsParams) (*ResponseInputItemListResponse, error)
	CancelResponse(ctx context.Context, id string) (*ResponsesResponse, error)
	DeleteResponse(ctx context.Context, id string) (*ResponseDeleteResponse, error)
}

// NativeResponseUtilityProvider is implemented by providers that support
// OpenAI-compatible Responses utility operations.
type NativeResponseUtilityProvider interface {
	CountResponseInputTokens(ctx context.Context, req *ResponsesRequest) (*ResponseInputTokensResponse, error)
	CompactResponse(ctx context.Context, req *ResponsesRequest) (*ResponseCompactResponse, error)
}

// NativeResponseLifecycleRoutableProvider extends routing with provider-native
// Responses lifecycle operations.
type NativeResponseLifecycleRoutableProvider interface {
	GetResponse(ctx context.Context, providerType, id string, params ResponseRetrieveParams) (*ResponsesResponse, error)
	ListResponseInputItems(ctx context.Context, providerType, id string, params ResponseInputItemsParams) (*ResponseInputItemListResponse, error)
	CancelResponse(ctx context.Context, providerType, id string) (*ResponsesResponse, error)
	DeleteResponse(ctx context.Context, providerType, id string) (*ResponseDeleteResponse, error)
}

// NativeResponseUtilityRoutableProvider extends routing with provider-native
// Responses utility operations.
type NativeResponseUtilityRoutableProvider interface {
	CountResponseInputTokens(ctx context.Context, providerType string, req *ResponsesRequest) (*ResponseInputTokensResponse, error)
	CompactResponse(ctx context.Context, providerType string, req *ResponsesRequest) (*ResponseCompactResponse, error)
}

// NativeFileProviderTypeLister exposes registered provider types that support
// native file operations. This is an internal capability inventory and must not
// depend on the public model catalog.
type NativeFileProviderTypeLister interface {
	NativeFileProviderTypes() []string
}

// NativeResponseProviderTypeLister exposes registered provider types that
// support native Responses lifecycle operations.
type NativeResponseProviderTypeLister interface {
	NativeResponseProviderTypes() []string
}

// NativeResponseUtilityProviderTypeLister exposes registered provider types
// that support native Responses utility operations (/input_tokens, /compact).
type NativeResponseUtilityProviderTypeLister interface {
	NativeResponseUtilityProviderTypes() []string
}

// RoutableProvider extends Provider with routing capability.
// This is implemented by the Router which uses a model registry
// to determine if a model is supported.
type RoutableProvider interface {
	Provider

	Supports(model string) bool
	GetProviderType(model string) string
}

// MessagesTokenCounter is implemented by providers that count the input tokens
// of an Anthropic Messages request exactly through an endpoint of their own.
// It is optional: the router answers ErrMessagesTokenCountUnsupported for a
// route whose provider lacks it, and the Messages API estimates instead. The
// body is the client's original request; the provider forwards the fields its
// endpoint accepts with model replaced by the resolved one.
type MessagesTokenCounter interface {
	CountMessagesTokens(ctx context.Context, model string, body []byte) (int, error)
}

// ChatTokenCounter is implemented by providers that count the input tokens of
// a canonical chat request exactly through an endpoint of their own (OpenAI's
// /responses/input_tokens). It serves Messages token counts for providers
// without a MessagesTokenCounter. It is optional: the router answers
// ErrMessagesTokenCountUnsupported for a route whose provider lacks it, and so
// may the provider for a request its endpoint cannot count; the caller then
// estimates.
type ChatTokenCounter interface {
	CountChatTokens(ctx context.Context, req *ChatRequest) (int, error)
}

// UnlistedModelAcceptor is implemented by providers that serve model IDs
// their listing omits, such as TypeSafe's versioned Jev IDs (jev-1.13.0), so a
// virtual model can target a provider-qualified name the catalog lacks.
type UnlistedModelAcceptor interface {
	AcceptsUnlistedModels() bool
}

// ErrMessagesTokenCountUnsupported reports that the provider owning a model
// has no token counting endpoint, or none that can count the given request.
var ErrMessagesTokenCountUnsupported = errors.New("provider has no token counting endpoint")

// ProviderNameResolver is an optional interface for components that can map a
// routed model selector back to the concrete configured provider instance name.
type ProviderNameResolver interface {
	GetProviderName(model string) string
}

// ProviderTypeNameResolver is an optional interface for components that can map
// a provider type such as "openai" to the concrete configured provider
// instance name used for routing, such as "openai_primary".
type ProviderTypeNameResolver interface {
	GetProviderNameForType(providerType string) string
}

// ProviderNameTypeResolver is an optional interface for components that can map
// a concrete configured provider instance name such as "openai_primary" back to
// its provider type, such as "openai".
type ProviderNameTypeResolver interface {
	GetProviderTypeForName(providerName string) string
}

// ModelExtraContentVendorResolver is implemented by providers whose extra_content
// replay vendor depends on the model. The router asks the selected instance
// and keeps only that vendor; a provider without the interface keeps the
// provider-type default. It is optional.
type ModelExtraContentVendorResolver interface {
	ExtraContentVendor(model string) string
}

// ModelExtraContentVendorContextResolver extends ModelExtraContentVendorResolver
// with request context carrying resolved ModelMetadata and ModelRuntimeTraits.
type ModelExtraContentVendorContextResolver interface {
	ExtraContentVendorWithContext(ctx context.Context, model string) string
}

// AvailabilityChecker is an optional interface for providers that can report
// backend reachability during startup diagnostics.
type AvailabilityChecker interface {
	// CheckAvailability verifies the provider's backend service is reachable.
	// Returns nil if available, error otherwise. Initialization logs failures but
	// keeps the provider registered so later refreshes can retry discovery.
	//
	// The caller owns the deadline: implementations honor ctx and must not
	// impose a timeout of their own, so startup and the request path can each
	// probe on the budget that suits them.
	CheckAvailability(ctx context.Context) error
}

// ModelLookup defines the interface for looking up models and their providers.
// This abstraction allows the Router to be decoupled from the concrete ModelRegistry implementation.
//
// Implementations normalize on write: every provider name, provider type, and
// model ID they return is whitespace-trimmed, so callers compare the values
// directly.
type ModelLookup interface {
	// Supports returns true if the registry has a provider for the given model
	Supports(model string) bool

	// GetProvider returns the provider for the given model, or nil if not found
	GetProvider(model string) Provider

	// GetProviderType returns the provider type string for the given model.
	// Returns empty string if the model is not found.
	GetProviderType(model string) string

	// ListModels returns all models in the registry
	ListModels() []Model

	// ModelCount returns the number of registered models
	ModelCount() int

	// GetProviderName maps a model selector back to the concrete configured
	// provider instance name. Implementations that have no such mapping return
	// an empty string. Same shape as the optional ProviderNameResolver
	// interface used elsewhere for provider-side type assertions.
	GetProviderName(model string) string

	// GetProviderNameForType maps a provider type such as "openai" to the
	// concrete configured instance name chosen for routing, e.g.
	// "openai-primary". Returns empty when no mapping exists.
	GetProviderNameForType(providerType string) string

	// GetProviderTypeForName maps a concrete configured instance name back to
	// its provider type. Returns empty when no mapping exists.
	GetProviderTypeForName(providerName string) string
}
