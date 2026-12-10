// Package vertex provides Google Vertex AI Gemini integration.
package vertex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/anthropic"
	"github.com/enterpilot/gomodel/internal/providers/gemini"
	"github.com/enterpilot/gomodel/internal/providers/googlecommon"
)

// Registration provides factory registration for the Vertex AI provider.
var Registration = providers.Registration{
	Type: "vertex",
	New:  New,
	Discovery: providers.DiscoveryConfig{
		// Vertex never takes an API key: it authenticates with Application
		// Default Credentials or a service account, against either an explicit
		// base URL or the project/location pair. api_mode is honored through
		// the Gemini adapter Vertex delegates translation to (VERTEX_API_MODE),
		// except anthropic, which sends chat to Claude on the Anthropic
		// publisher endpoints.
		CredentialFields: []providers.CredentialField{
			{Name: providers.CredentialFieldAuthType, Options: []string{authTypeGCPADC, authTypeServiceAccount}},
			{Name: providers.CredentialFieldVertexProject},
			{Name: providers.CredentialFieldVertexLocation},
			{Name: providers.CredentialFieldServiceAccountJSON},
			{Name: providers.CredentialFieldServiceAccountFile},
			{Name: providers.CredentialFieldServiceAccountJSONBase64, Advanced: true},
			{Name: providers.CredentialFieldBaseURL, Advanced: true},
			{Name: providers.CredentialFieldAPIMode, Advanced: true, Options: []string{apiModeNative, apiModeOpenAICompatible, apiModeAnthropic}},
			{Name: providers.CredentialFieldGCPScope, Advanced: true},
		},
		// The quota project comes from the Google credentials, and
		// api_mode: anthropic runs the Anthropic adapter, which sets
		// anthropic-version. It sets no anthropic-beta on Vertex, which
		// has no OAuth flag to keep, so a configured one is allowed.
		ReservedHeaders: []string{googlecommon.QuotaProjectHeader, "anthropic-version"},
	},
}

const (
	authTypeGCPADC         = "gcp_adc"
	authTypeServiceAccount = "gcp_service_account"
	// The api_mode values the docs use; the Gemini adapter that reads them
	// accepts further spellings of each.
	apiModeNative           = "native"
	apiModeOpenAICompatible = "openai_compatible"
	// apiModeAnthropic serves chat and Responses from Claude through the
	// Anthropic Messages API on Vertex's rawPredict endpoints.
	apiModeAnthropic = "anthropic"
)

// Provider implements Vertex AI through Gemini chat helpers plus Vertex-native
// embedding prediction.
type Provider struct {
	gemini       *gemini.Provider
	nativeClient *llmclient.Client
	authType     string
	// messages serves chat and Responses in api_mode anthropic; nil otherwise.
	messages *anthropic.Provider
	// providerName is the configured instance name when the factory supplied
	// one, the provider type otherwise.
	providerName string
	configErr    error
}

// New creates a new Vertex AI provider.
func New(providerCfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	return newProvider(providerCfg, opts, opts.HTTPClient, false)
}

// newProvider builds the provider over baseHTTPClient. preauthenticated says
// the caller already layered Google credentials onto that client, which only
// the tests do. Otherwise the supplied client is the *base* for Vertex's own
// authenticated client rather than a replacement for it: ProviderOptions
// .HTTPClient is a transport override, not a credential, and Vertex headers
// add only the request ID, so using it as-is would send requests with no ADC
// or service-account token at all.
func newProvider(providerCfg providers.ProviderConfig, opts providers.ProviderOptions, baseHTTPClient *http.Client, preauthenticated bool) *Provider {
	providerCfg.Backend = "vertex"
	p := &Provider{
		authType:     normalizeAuthType(providerCfg),
		providerName: opts.ClientName("vertex"),
	}
	p.validateConfig(providerCfg)

	authClient := baseHTTPClient
	if !preauthenticated {
		authClient = p.authHTTPClient(providerCfg, baseHTTPClient)
	}
	p.gemini = gemini.NewVertexWithHTTPClient(providerCfg, opts, authClient)
	if useAnthropicAPI(providerCfg.APIMode) {
		// The Google bearer token is the only credential, so the adapter gets
		// no API keys of its own. It reports this instance's name, falling
		// back to "vertex" rather than "anthropic".
		messagesOpts := opts
		messagesOpts.Name = p.providerName
		messagesOpts.Keys = nil
		messagesOpts.HTTPClient = anthropicHTTPClient(authClient)
		messages := anthropic.New(providers.ProviderConfig{BaseURL: vertexAnthropicBaseURL(providerCfg)}, messagesOpts)
		p.messages, _ = messages.(*anthropic.Provider)
	}
	nativeBaseURL := vertexNativeBaseURL(providerCfg)
	nativeCfg := llmclient.Config{
		ProviderName:   p.providerName,
		BaseURL:        nativeBaseURL,
		Retry:          opts.Resilience.Retry,
		Hooks:          opts.Hooks,
		Headers:        opts.Headers,
		CircuitBreaker: opts.Resilience.CircuitBreaker,
	}
	if authClient != nil {
		p.nativeClient = llmclient.NewWithHTTPClient(authClient, nativeCfg, p.setHeaders)
	} else {
		p.nativeClient = llmclient.New(nativeCfg, p.setHeaders)
	}
	return p
}

func (p *Provider) validateConfig(providerCfg providers.ProviderConfig) {
	if !providers.HasResolvedProviderValue(providerCfg.BaseURL) &&
		(!providers.HasResolvedProviderValue(providerCfg.VertexProject) || !providers.HasResolvedProviderValue(providerCfg.VertexLocation)) {
		p.configErr = fmt.Errorf("vertex AI requires base_url or vertex_project and vertex_location")
		return
	}
	if len(providerCfg.VertexLabels) > 0 && useAnthropicAPI(providerCfg.APIMode) {
		// Refused rather than dropped: Claude calls would bill unlabeled.
		p.configErr = fmt.Errorf("vertex_labels requires api_mode native: labels are sent only on Gemini generateContent calls, not Claude ones")
		return
	}
	if !validAuthType(providerCfg.AuthType) {
		p.configErr = fmt.Errorf("unsupported vertex AI auth type %q", providerCfg.AuthType)
		return
	}
	switch p.authType {
	case authTypeGCPADC:
		return
	case authTypeServiceAccount:
		if googlecommon.HasServiceAccount(buildGoogleAuthConfig(providerCfg)) {
			return
		}
		p.configErr = fmt.Errorf("vertex AI service account auth requires service_account_file, service_account_json, or service_account_json_base64")
	default:
		p.configErr = fmt.Errorf("unsupported normalized vertex AI auth type %q", p.authType)
	}
}

func validAuthType(authType string) bool {
	switch strings.ToLower(strings.TrimSpace(authType)) {
	case "", "gcp_adc", "adc", "google_adc", "gcp_service_account", "service_account":
		return true
	default:
		return false
	}
}

func normalizeAuthType(providerCfg providers.ProviderConfig) string {
	return googlecommon.NormalizeAuthType(providerCfg.AuthType, googlecommon.HasServiceAccount(buildGoogleAuthConfig(providerCfg)))
}

func (p *Provider) authHTTPClient(providerCfg providers.ProviderConfig, base *http.Client) *http.Client {
	if p.configErr != nil {
		return base
	}
	authCfg := buildGoogleAuthConfig(providerCfg)
	authCfg.AuthType = p.authType
	if providerCfg.Managed && googlecommon.UsesHostCredentials(authCfg) && !onVertexHost(providerCfg.BaseURL) {
		// The host's Google credentials belong to whoever runs the gateway. A
		// provider declared in config.yaml or the environment comes from that
		// operator; one saved through the admin API may come from an identity
		// that is not trusted with host secrets, so it gets them only for
		// Google's own Vertex AI endpoints.
		p.configErr = errHostCredentialsWithheld
		return base
	}
	if base == nil {
		base = httpclient.NewDefaultHTTPClient()
	}
	// Token exchange must use the same (possibly proxied) transport as the
	// API calls it authenticates.
	creds, err := googlecommon.FindCredentials(googlecommon.CredentialsContext(base), authCfg)
	if err != nil {
		p.configErr = err
		return base
	}
	quotaProject := creds.QuotaProjectID
	if strings.TrimSpace(quotaProject) == "" {
		quotaProject = strings.TrimSpace(providerCfg.VertexProject)
	}
	return googlecommon.HTTPClient(base, creds.TokenSource, quotaProject)
}

var errHostCredentialsWithheld = errors.New("a custom Vertex AI base URL needs auth_type gcp_service_account with its own service_account_json: the host's Google credentials are only sent to Google's Vertex AI endpoints")

// onVertexHost reports whether a base URL keeps requests on Google's own
// Vertex AI hosts: a Vertex endpoint URL, or none at all, where the adapter
// uses aiplatform.googleapis.com.
func onVertexHost(baseURL string) bool {
	return strings.TrimSpace(baseURL) == "" || providers.IsVertexEndpoint(baseURL)
}

func buildGoogleAuthConfig(providerCfg providers.ProviderConfig) googlecommon.Config {
	return googlecommon.Config{
		AuthType:                 providerCfg.AuthType,
		ServiceAccountFile:       providerCfg.ServiceAccountFile,
		ServiceAccountJSON:       providerCfg.ServiceAccountJSON,
		ServiceAccountJSONBase64: providerCfg.ServiceAccountJSONBase64,
		Scope:                    providerCfg.GCPScope,
	}
}

func (p *Provider) ready() error {
	if p.configErr == nil {
		return nil
	}
	return core.NewProviderError("vertex", http.StatusBadGateway, "invalid Vertex AI provider configuration: "+p.configErr.Error(), p.configErr)
}

func (p *Provider) setHeaders(req *http.Request) {
	if requestID := core.GetRequestID(req.Context()); requestID != "" {
		req.Header.Set("X-Request-Id", requestID)
	}
}

// ChatCompletion sends a chat completion request to Vertex AI Gemini.
func (p *Provider) ChatCompletion(ctx context.Context, req *core.ChatRequest) (*core.ChatResponse, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	var resp *core.ChatResponse
	var err error
	if p.messages != nil {
		resp, err = p.messages.ChatCompletion(ctx, req)
	} else {
		resp, err = p.gemini.ChatCompletion(ctx, req)
	}
	if resp != nil {
		resp.Provider = "vertex"
	}
	return resp, err
}

// StreamChatCompletion returns a raw response body for streaming.
func (p *Provider) StreamChatCompletion(ctx context.Context, req *core.ChatRequest) (io.ReadCloser, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	if p.messages != nil {
		return p.messages.StreamChatCompletion(ctx, req)
	}
	return p.gemini.StreamChatCompletion(ctx, req)
}

// CreateImage sends an image generation request through the embedded Gemini
// adapter, whose Vertex backend serves Imagen through :predict and Gemini
// image models through generateContent on the publisher endpoints.
func (p *Provider) CreateImage(ctx context.Context, req *core.ImageGenerationRequest) (*core.ImageGenerationResponse, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	return p.gemini.CreateImage(ctx, req)
}

// CreateImageEdit sends an image edit request through the embedded Gemini
// adapter (Gemini image models only; see the gemini package for the rules).
func (p *Provider) CreateImageEdit(ctx context.Context, req *core.ImageEditRequest) (*core.ImageGenerationResponse, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	return p.gemini.CreateImageEdit(ctx, req)
}

// ListModels retrieves Vertex AI publisher models.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	if p.messages != nil {
		// Vertex has no project-scoped listing of Claude models; the
		// configured models list is authoritative.
		return nil, core.ErrModelListingUnsupported
	}
	return p.gemini.ListModels(ctx)
}

// Responses sends a Responses API request to Vertex AI Gemini.
func (p *Provider) Responses(ctx context.Context, req *core.ResponsesRequest) (*core.ResponsesResponse, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	if p.messages != nil {
		return p.messages.Responses(ctx, req)
	}
	return providers.ResponsesViaChat(ctx, p, req, p.providerName)
}

// StreamResponses returns a raw response body for streaming Responses API.
func (p *Provider) StreamResponses(ctx context.Context, req *core.ResponsesRequest) (io.ReadCloser, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	if p.messages != nil {
		return p.messages.StreamResponses(ctx, req)
	}
	return providers.StreamResponsesViaChat(ctx, p, req, p.providerName)
}

// Embeddings sends an embedding request through Vertex AI native prediction.
func (p *Provider) Embeddings(ctx context.Context, req *core.EmbeddingRequest) (*core.EmbeddingResponse, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	if req == nil {
		return nil, core.NewInvalidRequestError("embedding request is required", nil)
	}
	inputs, err := providers.EmbeddingInputs(req.Input)
	if err != nil {
		return nil, err
	}

	parameters := map[string]any{
		"autoTruncate": true,
	}
	if req.Dimensions != nil && *req.Dimensions > 0 {
		parameters["outputDimensionality"] = *req.Dimensions
	}

	var merged vertexEmbeddingPredictResponse
	for start := 0; ; start += maxEmbeddingInstances {
		end := min(start+maxEmbeddingInstances, len(inputs))
		body := vertexEmbeddingPredictRequest{
			Instances:  make([]vertexEmbeddingInstance, 0, end-start),
			Parameters: parameters,
		}
		for _, input := range inputs[start:end] {
			body.Instances = append(body.Instances, vertexEmbeddingInstance{Content: input})
		}

		var resp vertexEmbeddingPredictResponse
		err = p.nativeClient.Do(ctx, llmclient.Request{
			Method:    http.MethodPost,
			Endpoint:  vertexPredictEndpoint(req.Model),
			Operation: llmclient.OperationEmbeddings,
			Model:     req.Model,
			Body:      body,
		}, &resp)
		if err != nil {
			return nil, err
		}
		// A mismatched count would silently misalign indexes with inputs.
		if len(resp.Predictions) != len(body.Instances) {
			return nil, core.NewProviderError("vertex", http.StatusBadGateway,
				fmt.Sprintf("Vertex AI returned %d embeddings for %d inputs", len(resp.Predictions), len(body.Instances)), nil)
		}
		merged.Predictions = append(merged.Predictions, resp.Predictions...)
		if end == len(inputs) {
			break
		}
	}
	return openAIEmbeddingResponse(req, &merged)
}

// maxEmbeddingInstances is the most instances Vertex AI's text embeddings
// :predict accepts per call; larger OpenAI inputs are split across calls.
const maxEmbeddingInstances = 250

type vertexEmbeddingPredictRequest struct {
	Instances  []vertexEmbeddingInstance `json:"instances"`
	Parameters map[string]any            `json:"parameters,omitempty"`
}

type vertexEmbeddingInstance struct {
	Content string `json:"content"`
}

type vertexEmbeddingPredictResponse struct {
	Predictions []vertexEmbeddingPrediction `json:"predictions"`
}

type vertexEmbeddingPrediction struct {
	Embeddings vertexEmbeddingValues `json:"embeddings"`
	Values     []float64             `json:"values,omitempty"`
}

type vertexEmbeddingValues struct {
	Values     []float64                 `json:"values"`
	Statistics vertexEmbeddingStatistics `json:"statistics"`
}

type vertexEmbeddingStatistics struct {
	TokenCount int  `json:"token_count"`
	Truncated  bool `json:"truncated"`
}

func openAIEmbeddingResponse(req *core.EmbeddingRequest, resp *vertexEmbeddingPredictResponse) (*core.EmbeddingResponse, error) {
	out := &core.EmbeddingResponse{
		Object:   "list",
		Data:     make([]core.EmbeddingData, 0, len(resp.Predictions)),
		Model:    req.Model,
		Provider: "vertex",
	}
	for i, prediction := range resp.Predictions {
		values := prediction.Embeddings.Values
		if len(values) == 0 {
			values = prediction.Values
		}
		embedding, err := providers.EncodeEmbeddingValues(values, req.EncodingFormat)
		if err != nil {
			return nil, core.NewProviderError("vertex", http.StatusBadGateway, "failed to encode Vertex AI embedding response", err)
		}
		out.Data = append(out.Data, core.EmbeddingData{
			Object:    "embedding",
			Embedding: embedding,
			Index:     i,
		})
		out.Usage.PromptTokens += prediction.Embeddings.Statistics.TokenCount
	}
	out.Usage.TotalTokens = out.Usage.PromptTokens
	return out, nil
}

func vertexNativeBaseURL(providerCfg providers.ProviderConfig) string {
	_, nativeBaseURL := googlecommon.VertexBaseURLs(providerCfg.BaseURL, providerCfg.VertexProject, providerCfg.VertexLocation)
	return nativeBaseURL
}

func vertexPredictEndpoint(model string) string {
	model = normalizeVertexModelID(model)
	return "/models/" + url.PathEscape(model) + ":predict"
}

func normalizeVertexModelID(model string) string {
	model = strings.TrimSpace(model)
	if idx := strings.LastIndex(model, "/models/"); idx >= 0 {
		model = model[idx+len("/models/"):]
	}
	model = strings.TrimPrefix(model, "models/")
	model = strings.TrimPrefix(model, "google/")
	return model
}

var (
	_ core.Provider          = (*Provider)(nil)
	_ core.ImageProvider     = (*Provider)(nil)
	_ core.ImageEditProvider = (*Provider)(nil)
)
