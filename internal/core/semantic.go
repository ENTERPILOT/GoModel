package core

import (
	"bytes"
	"net/http"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
)

// RouteHints holds minimal routing-relevant request hints derived from the
// transport snapshot.
//
// These hints are intentionally smaller than a full semantic interpretation.
//
// Lifecycle:
//   - DeriveWhiteBoxPrompt seeds these values directly from transport/body data.
//   - Canonical JSON decode may refine them from a cached request object.
//   - Selector normalization (ParseModelSelector / RequestedModelSelector.Normalize)
//     canonicalizes model/provider values in place.
//
// Consumers that require canonical selector state should prefer a cached canonical
// request or normalize the selector before relying on these fields.
type RouteHints struct {
	Model    string
	Provider string
	Endpoint string
}

// PassthroughRouteInfo is typed passthrough metadata derived from ingress
// transport and later enrichment stages.
//
// RawEndpoint reflects the route-relative provider endpoint from the inbound
// path. NormalizedEndpoint, SemanticOperation, and RequestLogPath are optional and
// may be filled by later gateway enrichment before execution. Once cached on
// WhiteBoxPrompt or Workflow, it should be treated as immutable by later
// request stages.
type PassthroughRouteInfo struct {
	Provider           string // resolved provider type (e.g. "anthropic")
	ProviderName       string // original configured provider instance name (e.g. "teste")
	RawEndpoint        string
	NormalizedEndpoint string
	SemanticOperation  string
	GenAIOperation     string // standard GenAI operation, if this is an inference call
	Stream             bool   // explicit streaming intent derived from the request body
	StreamUncertain    bool   // bounded opaque-body inspection could not determine stream intent
	// ModelAmbiguous reports that the opaque body names a model more than once,
	// so no single value can be authorized: the upstream's parser decides which
	// one wins, and the gateway cannot know. Such a request is rejected rather
	// than forwarded unchecked.
	ModelAmbiguous bool
	// FallbackModels lists the models the opaque body's "models" member names.
	// OpenRouter may answer from any of them, so each is authorized like Model.
	FallbackModels []string
	RequestLogPath string
	Model          string
}

type semanticCacheKey string

const (
	semanticChatRequestKey      semanticCacheKey = "chat_request"
	semanticResponsesRequestKey semanticCacheKey = "responses_request"
	semanticEmbeddingRequestKey semanticCacheKey = "embedding_request"
	semanticBatchRequestKey     semanticCacheKey = "batch_request"
	semanticBatchMetadataKey    semanticCacheKey = "batch_metadata"
	semanticFileRequestKey      semanticCacheKey = "file_request"
	semanticPassthroughRouteKey semanticCacheKey = "passthrough_route"
)

// WhiteBoxPrompt is the gateway's best-effort semantic extraction from the
// transport snapshot.
// It may be partial and should not be treated as authoritative transport state.
//
// The semantics are populated incrementally:
//   - transport seeds RouteType/OperationType plus sparse RouteHints
//   - route-specific metadata may be cached on demand
//   - canonical request decode may cache a parsed request and refine RouteHints
//   - selector normalization may rewrite selector hints into canonical form
type WhiteBoxPrompt struct {
	RouteType     string
	OperationType string
	RouteHints    RouteHints
	// StreamRequested reports that the inbound request explicitly asked for
	// streaming semantics. This is request intent, not endpoint capability.
	StreamRequested bool
	// JSONBodyParsed reports that the captured request body was parsed as JSON
	// (for selector peeking and/or canonical request decode).
	JSONBodyParsed bool

	cache map[semanticCacheKey]any
}

// CachedChatRequest returns the cached canonical chat request, if present.
func (env *WhiteBoxPrompt) CachedChatRequest() *ChatRequest {
	req, _ := cachedSemanticValue[*ChatRequest](env, semanticChatRequestKey)
	return req
}

// CachedResponsesRequest returns the cached canonical responses request, if present.
func (env *WhiteBoxPrompt) CachedResponsesRequest() *ResponsesRequest {
	req, _ := cachedSemanticValue[*ResponsesRequest](env, semanticResponsesRequestKey)
	return req
}

// CachedEmbeddingRequest returns the cached canonical embeddings request, if present.
func (env *WhiteBoxPrompt) CachedEmbeddingRequest() *EmbeddingRequest {
	req, _ := cachedSemanticValue[*EmbeddingRequest](env, semanticEmbeddingRequestKey)
	return req
}

// CachedBatchRequest returns the cached canonical batch create request, if present.
func (env *WhiteBoxPrompt) CachedBatchRequest() *BatchRequest {
	req, _ := cachedSemanticValue[*BatchRequest](env, semanticBatchRequestKey)
	return req
}

// CachedBatchRouteInfo returns cached sparse batch route info, if present.
func (env *WhiteBoxPrompt) CachedBatchRouteInfo() *BatchRouteInfo {
	req, _ := cachedSemanticValue[*BatchRouteInfo](env, semanticBatchMetadataKey)
	return req
}

// CachedFileRouteInfo returns cached sparse file route info, if present.
func (env *WhiteBoxPrompt) CachedFileRouteInfo() *FileRouteInfo {
	req, _ := cachedSemanticValue[*FileRouteInfo](env, semanticFileRequestKey)
	return req
}

// CachedPassthroughRouteInfo returns cached typed passthrough route info, if present.
func (env *WhiteBoxPrompt) CachedPassthroughRouteInfo() *PassthroughRouteInfo {
	req, _ := cachedSemanticValue[*PassthroughRouteInfo](env, semanticPassthroughRouteKey)
	return req
}

// CanonicalSelectorFromCachedRequest returns model/provider selector hints from
// any cached canonical JSON request for the current operation kind.
func (env *WhiteBoxPrompt) CanonicalSelectorFromCachedRequest() (model, provider string, ok bool) {
	if env == nil {
		return "", "", false
	}
	codec, ok := canonicalOperationCodecFor(Operation(env.OperationType))
	if !ok {
		return "", "", false
	}
	req, ok := cachedSemanticAny(env, codec.key)
	if !ok {
		return "", "", false
	}
	return semanticSelectorFromCanonicalRequest(req)
}

func (env *WhiteBoxPrompt) cacheValue(key semanticCacheKey, value any) {
	if env == nil || value == nil {
		return
	}
	if env.cache == nil {
		env.cache = make(map[semanticCacheKey]any, 4)
	}
	env.cache[key] = value
}

func cachedSemanticValue[T any](env *WhiteBoxPrompt, key semanticCacheKey) (T, bool) {
	var zero T
	if env == nil || env.cache == nil {
		return zero, false
	}
	value, ok := env.cache[key]
	if !ok {
		return zero, false
	}
	typed, ok := value.(T)
	if !ok {
		return zero, false
	}
	return typed, true
}

func cachedSemanticAny(env *WhiteBoxPrompt, key semanticCacheKey) (any, bool) {
	if env == nil || env.cache == nil {
		return nil, false
	}
	value, ok := env.cache[key]
	return value, ok
}

func cacheBatchRouteMetadata(env *WhiteBoxPrompt, req *BatchRouteInfo) {
	if env == nil || req == nil {
		return
	}
	env.cacheValue(semanticBatchMetadataKey, req)
}

// CacheFileRouteInfo stores sparse file route metadata on the request semantics.
func CacheFileRouteInfo(env *WhiteBoxPrompt, req *FileRouteInfo) {
	if env == nil || req == nil {
		return
	}
	env.cacheValue(semanticFileRequestKey, req)
	if req.Provider != "" && env.RouteHints.Provider == "" {
		env.RouteHints.Provider = req.Provider
	}
}

// CachePassthroughRouteInfo stores typed passthrough route metadata on the request semantics.
func CachePassthroughRouteInfo(env *WhiteBoxPrompt, req *PassthroughRouteInfo) {
	if env == nil || req == nil {
		return
	}
	env.cacheValue(semanticPassthroughRouteKey, req)
	if req.Provider != "" {
		env.RouteHints.Provider = req.Provider
	}
	if req.RawEndpoint != "" {
		env.RouteHints.Endpoint = req.RawEndpoint
	}
	if req.Model != "" {
		env.RouteHints.Model = req.Model
	}
}

// DeriveWhiteBoxPrompt derives best-effort request semantics from the captured
// transport snapshot.
// Unknown or invalid bodies are tolerated; the returned envelope may be partial.
func DeriveWhiteBoxPrompt(snapshot *RequestSnapshot) *WhiteBoxPrompt {
	if snapshot == nil {
		return nil
	}

	env := &WhiteBoxPrompt{
		RouteHints: RouteHints{
			Endpoint: snapshot.Path,
		},
	}

	desc := DescribeEndpointPath(snapshot.Path)
	if desc.Operation == "" {
		return nil
	}
	env.RouteType = desc.Dialect
	env.OperationType = string(desc.Operation)

	if env.OperationType == string(OperationFiles) {
		CacheFileRouteInfo(env, DeriveFileRouteInfoFromTransport(snapshot.Method, snapshot.Path, snapshot.routeParams, snapshot.queryParams))
	}
	if env.OperationType == string(OperationBatches) {
		cacheBatchRouteMetadata(env, DeriveBatchRouteInfoFromTransport(snapshot.Method, snapshot.Path, snapshot.routeParams, snapshot.queryParams))
	}

	if env.RouteType == "provider_passthrough" {
		CachePassthroughRouteInfo(env, derivePassthroughRouteInfoFromTransport(snapshot))
	}

	ApplyCapturedBodySelectorHints(env, snapshot.capturedBody)
	return env
}

// ApplyCapturedBodySelectorHints records the model, provider, and stream hints
// a captured JSON body carries. A body that is not a JSON object is ignored.
func ApplyCapturedBodySelectorHints(env *WhiteBoxPrompt, body []byte) {
	trimmed := bytes.TrimSpace(body)
	if env == nil || len(trimmed) == 0 || trimmed[0] != '{' {
		return
	}
	if model, provider, stream, parsed := deriveSnapshotSelectorHintsGJSON(trimmed); parsed {
		ApplyBodySelectorHints(env, model, provider, stream)
	}
}

// RefreshWhiteBoxPrompt rebuilds request semantics after a deferred body read
// while retaining passthrough metadata added by provider-owned enrichment.
// Body-derived model and stream intent from the refreshed snapshot remain
// authoritative when the complete body parses successfully.
func RefreshWhiteBoxPrompt(snapshot *RequestSnapshot, previous *WhiteBoxPrompt) *WhiteBoxPrompt {
	refreshed := DeriveWhiteBoxPrompt(snapshot)
	if refreshed == nil || previous == nil {
		return refreshed
	}

	current := refreshed.CachedPassthroughRouteInfo()
	prior := previous.CachedPassthroughRouteInfo()
	if current == nil || prior == nil {
		return refreshed
	}

	merged := *prior
	if current.Provider != "" && merged.Provider == "" {
		merged.Provider = current.Provider
	}
	if current.RawEndpoint != "" {
		merged.RawEndpoint = current.RawEndpoint
	}
	if refreshed.JSONBodyParsed {
		merged.Model = current.Model
		merged.Stream = current.Stream
		merged.StreamUncertain = current.StreamUncertain
	}
	CachePassthroughRouteInfo(refreshed, &merged)
	refreshed.StreamRequested = merged.Stream
	return refreshed
}

// ApplyBodySelectorHints records selector hints parsed from a request body.
// The hints are intentionally sparse and best-effort; canonical request decode
// remains authoritative for translated JSON requests.
func ApplyBodySelectorHints(env *WhiteBoxPrompt, model, provider string, stream bool) {
	if env == nil {
		return
	}
	env.JSONBodyParsed = true
	env.RouteHints.Model = model
	if env.RouteHints.Provider == "" {
		env.RouteHints.Provider = provider
	}
	env.StreamRequested = stream
	if passthrough := env.CachedPassthroughRouteInfo(); passthrough != nil {
		cloned := *passthrough
		if cloned.Provider == "" {
			cloned.Provider = provider
		}
		if model != "" {
			cloned.Model = model
		}
		cloned.Stream = stream
		cloned.StreamUncertain = false
		CachePassthroughRouteInfo(env, &cloned)
	}
}

// ApplyBodyStreamHint records independently decoded streaming intent without
// claiming that the request body or its model selector was fully parsed.
func ApplyBodyStreamHint(env *WhiteBoxPrompt, stream bool) {
	applyBodyStreamHint(env, stream, false)
}

// ApplyPartialBodyStreamHint records streaming intent observed in an incomplete
// body while preserving that the final value remains uncertain.
func ApplyPartialBodyStreamHint(env *WhiteBoxPrompt, stream bool) {
	applyBodyStreamHint(env, stream, true)
}

func applyBodyStreamHint(env *WhiteBoxPrompt, stream, uncertain bool) {
	if env == nil {
		return
	}
	env.StreamRequested = stream
	if passthrough := env.CachedPassthroughRouteInfo(); passthrough != nil {
		cloned := *passthrough
		cloned.Stream = stream
		cloned.StreamUncertain = uncertain
		CachePassthroughRouteInfo(env, &cloned)
	}
}

// MarkPassthroughModelAmbiguous records that the opaque body carries more than
// one top-level model field, so the request's model cannot be authorized. Any
// model hint already taken from the body is dropped with it: a first-match
// peek would have kept whichever value came first, which is not necessarily
// the one the upstream's parser uses.
func MarkPassthroughModelAmbiguous(env *WhiteBoxPrompt) {
	if env == nil {
		return
	}
	env.RouteHints.Model = ""
	if passthrough := env.CachedPassthroughRouteInfo(); passthrough != nil {
		cloned := *passthrough
		cloned.ModelAmbiguous = true
		cloned.Model = ""
		CachePassthroughRouteInfo(env, &cloned)
	}
}

// SetPassthroughFallbackModels records the models the opaque body names in its
// "models" member, so the passthrough route can authorize each one.
func SetPassthroughFallbackModels(env *WhiteBoxPrompt, models []string) {
	if env == nil || len(models) == 0 {
		return
	}
	if passthrough := env.CachedPassthroughRouteInfo(); passthrough != nil {
		cloned := *passthrough
		cloned.FallbackModels = models
		CachePassthroughRouteInfo(env, &cloned)
	}
}

// MarkPassthroughStreamUncertain records that bounded opaque-body inspection
// stopped before it could determine explicit streaming intent.
func MarkPassthroughStreamUncertain(env *WhiteBoxPrompt) {
	if env == nil {
		return
	}
	if passthrough := env.CachedPassthroughRouteInfo(); passthrough != nil {
		cloned := *passthrough
		cloned.StreamUncertain = true
		CachePassthroughRouteInfo(env, &cloned)
	}
}

func derivePassthroughRouteInfoFromTransport(snapshot *RequestSnapshot) *PassthroughRouteInfo {
	if snapshot == nil {
		return nil
	}
	info := &PassthroughRouteInfo{
		RequestLogPath: snapshot.Path,
	}
	if provider := snapshot.routeParams["provider"]; provider != "" {
		info.Provider = provider
	}
	if endpoint := snapshot.routeParams["endpoint"]; endpoint != "" {
		info.RawEndpoint = endpoint
	}
	if info.Provider == "" || info.RawEndpoint == "" {
		if provider, endpoint, ok := ParseProviderPassthroughPath(snapshot.Path); ok {
			if info.Provider == "" {
				info.Provider = provider
			}
			if info.RawEndpoint == "" {
				info.RawEndpoint = endpoint
			}
		}
	}
	if info.Provider == "" && info.RawEndpoint == "" && info.RequestLogPath == "" {
		return nil
	}
	return info
}

func deriveSnapshotSelectorHintsGJSON(body []byte) (model, provider string, stream, parsed bool) {
	if !gjson.ValidBytes(body) {
		return "", "", false, false
	}

	// GetBytes peeks without gjson.ParseBytes's full copy of the body; the
	// leading byte is the object check the parse used to make.
	if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || trimmed[0] != '{' {
		return "", "", false, false
	}

	// gjson returns the first matching top-level field. That differs from
	// encoding/json on duplicate keys, but the hot-path speedup is worth it here:
	// duplicate selector keys are not expected from real clients, and we accept
	// the first-match behavior to keep ingress peeking cheap.
	modelResult := gjson.GetBytes(body, "model")
	if !snapshotSelectorStringAllowed(modelResult) {
		return "", "", false, false
	}
	// A provider object is not the gateway's routing hint: an OpenRouter body
	// carries its routing preferences there. It names no provider, and the
	// model beside it is still the request's model.
	providerResult := gjson.GetBytes(body, "provider")
	if !providerResult.IsObject() && !snapshotSelectorStringAllowed(providerResult) {
		return "", "", false, false
	}
	streamResult := gjson.GetBytes(body, "stream")
	if !snapshotSelectorBoolAllowed(streamResult) {
		return "", "", false, false
	}

	// GetBytes results own their strings (unlike Parse results, which alias
	// the body), so these values can land in RouteHints — which lives on the
	// request context for the whole, possibly streaming, request — without
	// pinning a request-sized backing string.
	if modelResult.Type == gjson.String {
		model = modelResult.String()
	}
	if providerResult.Type == gjson.String {
		provider = providerResult.String()
	}
	if streamResult.Type == gjson.True || streamResult.Type == gjson.False {
		stream = streamResult.Bool()
	}
	return model, provider, stream, true
}

func snapshotSelectorStringAllowed(result gjson.Result) bool {
	if !result.Exists() {
		return true
	}
	return result.Type == gjson.String || result.Type == gjson.Null
}

func snapshotSelectorBoolAllowed(result gjson.Result) bool {
	if !result.Exists() {
		return true
	}
	return result.Type == gjson.True || result.Type == gjson.False || result.Type == gjson.Null
}

// DeriveFileRouteInfoFromTransport derives sparse file route info from transport metadata.
func DeriveFileRouteInfoFromTransport(method, path string, routeParams map[string]string, queryParams map[string][]string) *FileRouteInfo {
	req := &FileRouteInfo{
		Action:   fileActionFromTransport(method, path),
		Provider: firstTransportValue(queryParams, "provider"),
		Purpose:  firstTransportValue(queryParams, "purpose"),
		After:    firstTransportValue(queryParams, "after"),
		LimitRaw: firstTransportValue(queryParams, "limit"),
		FileID:   fileIDFromTransport(path, routeParams),
	}
	if req.LimitRaw != "" {
		if parsed, err := strconv.Atoi(req.LimitRaw); err == nil {
			req.Limit = parsed
			req.HasLimit = true
		}
	}
	if req.Action == "" && req.Provider == "" && req.Purpose == "" && req.After == "" && req.LimitRaw == "" && req.FileID == "" {
		return nil
	}
	return req
}

// DeriveBatchRouteInfoFromTransport derives sparse batch route info from transport metadata.
func DeriveBatchRouteInfoFromTransport(method, path string, routeParams map[string]string, queryParams map[string][]string) *BatchRouteInfo {
	req := &BatchRouteInfo{
		Action:   batchActionFromTransport(method, path),
		BatchID:  batchIDFromTransport(path, routeParams),
		After:    firstTransportValue(queryParams, "after"),
		LimitRaw: firstTransportValue(queryParams, "limit"),
	}
	if req.LimitRaw != "" {
		if parsed, err := strconv.Atoi(req.LimitRaw); err == nil {
			req.Limit = parsed
			req.HasLimit = true
		}
	}
	if req.Action == "" && req.BatchID == "" && req.After == "" && req.LimitRaw == "" {
		return nil
	}
	return req
}

func fileActionFromTransport(method, path string) string {
	switch {
	case path == "/v1/files" && method == http.MethodPost:
		return FileActionCreate
	case path == "/v1/files" && method == http.MethodGet:
		return FileActionList
	case strings.HasSuffix(path, "/content") && method == http.MethodGet:
		return FileActionContent
	case strings.HasPrefix(path, "/v1/files/") && method == http.MethodGet:
		return FileActionGet
	case strings.HasPrefix(path, "/v1/files/") && method == http.MethodDelete:
		return FileActionDelete
	default:
		return ""
	}
}

func fileIDFromTransport(path string, routeParams map[string]string) string {
	if id := strings.TrimSpace(routeParams["id"]); id != "" {
		return id
	}

	trimmed := strings.Trim(strings.TrimSpace(path), "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 3 || parts[0] != "v1" || parts[1] != "files" {
		return ""
	}
	return strings.TrimSpace(parts[2])
}

// normalizeBatchTransportPath maps the Anthropic Message Batches route root
// (/v1/messages/batches) onto the canonical /v1/batches root so one
// derivation covers both batch ingress dialects.
func normalizeBatchTransportPath(path string) string {
	if path == "/v1/messages/batches" || strings.HasPrefix(path, "/v1/messages/batches/") {
		return "/v1/batches" + strings.TrimPrefix(path, "/v1/messages/batches")
	}
	return path
}

func batchActionFromTransport(method, path string) string {
	path = normalizeBatchTransportPath(path)
	switch {
	case path == "/v1/batches" && method == http.MethodPost:
		return BatchActionCreate
	case path == "/v1/batches" && method == http.MethodGet:
		return BatchActionList
	case strings.HasSuffix(path, "/results") && strings.HasPrefix(path, "/v1/batches/") && method == http.MethodGet:
		return BatchActionResults
	case strings.HasSuffix(path, "/cancel") && strings.HasPrefix(path, "/v1/batches/") && method == http.MethodPost:
		return BatchActionCancel
	case strings.HasPrefix(path, "/v1/batches/") && method == http.MethodDelete:
		return BatchActionDelete
	case strings.HasPrefix(path, "/v1/batches/") && method == http.MethodGet:
		return BatchActionGet
	default:
		return ""
	}
}

func batchIDFromTransport(path string, routeParams map[string]string) string {
	if id := strings.TrimSpace(routeParams["id"]); id != "" {
		return id
	}

	trimmed := strings.Trim(strings.TrimSpace(normalizeBatchTransportPath(path)), "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 3 || parts[0] != "v1" || parts[1] != "batches" {
		return ""
	}
	return strings.TrimSpace(parts[2])
}

func firstTransportValue(values map[string][]string, key string) string {
	if len(values) == 0 {
		return ""
	}
	items, ok := values[key]
	if !ok || len(items) == 0 {
		return ""
	}
	return strings.TrimSpace(items[0])
}
