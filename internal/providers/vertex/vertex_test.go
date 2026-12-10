package vertex

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/googlecommon"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"golang.org/x/oauth2"
)

const (
	nativeBasePath      = "/v1/projects/prod-ai/locations/us-central1/publishers/google"
	generateContentJSON = `{
		"responseId": "vertex-auth",
		"candidates": [{
			"content": {"role": "model", "parts": [{"text": "ok"}]},
			"finishReason": "STOP"
		}]
	}`
)

// tokenServer answers every OAuth token exchange with accessToken; the
// recorder keeps the form body so the test can inspect the grant type.
func tokenServer(t *testing.T, accessToken string) (string, *providertest.Capture) {
	t.Helper()
	server, capture := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": accessToken,
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	})
	return server.URL, capture
}

func TestProviderDoesNotExposeFilesOrBatches(t *testing.T) {
	provider := newProvider(testConfig(), providers.ProviderOptions{}, authedTestClient(http.DefaultClient), true)
	_, ok := any(provider).(core.NativeFileProvider)
	assert.False(t, ok, "provider should not implement core.NativeFileProvider")
	_, ok = any(provider).(core.NativeBatchProvider)
	assert.False(t, ok, "provider should not implement core.NativeBatchProvider")
}

func TestEmbeddingsUsesNativePrediction(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"predictions": [
			{"embeddings": {"values": [0.1, 0.2, 0.3], "statistics": {"token_count": 4}}},
			{"embeddings": {"values": [0.4, 0.5, 0.6], "statistics": {"token_count": 5}}}
		]
	}`)

	var operation string
	dimensions := 3
	cfg := testConfig()
	cfg.BaseURL = server.URL + nativeBasePath
	provider := newProvider(cfg, providers.ProviderOptions{Hooks: llmclient.Hooks{
		OnRequestStart: func(ctx context.Context, info llmclient.RequestInfo) context.Context {
			operation = info.Operation
			return ctx
		},
	}}, authedTestClient(server.Client()), true)

	resp, err := provider.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model:      "google/text-embedding-005",
		Input:      []string{"hello", "world"},
		Dimensions: &dimensions,
	})
	require.NoError(t, err)

	req := capture.Last(t)
	assert.Equal(t, nativeBasePath+"/models/text-embedding-005:predict", req.Path)
	assert.Equal(t, "Bearer vertex-token", req.Header.Get("Authorization"))
	assert.Empty(t, req.Header.Get("x-goog-api-key"))
	var payload vertexEmbeddingPredictRequest
	require.NoError(t, json.Unmarshal(req.Body, &payload))
	require.Len(t, payload.Instances, 2)
	assert.Equal(t, "hello", payload.Instances[0].Content)
	assert.Equal(t, "world", payload.Instances[1].Content)
	assert.Equal(t, float64(3), payload.Parameters["outputDimensionality"])

	assert.Equal(t, "vertex", resp.Provider)
	require.Len(t, resp.Data, 2)
	assert.Equal(t, `[0.1,0.2,0.3]`, string(resp.Data[0].Embedding))
	assert.Equal(t, 9, resp.Usage.PromptTokens)
	assert.Equal(t, 9, resp.Usage.TotalTokens)
	assert.Equal(t, llmclient.OperationEmbeddings, operation)
}

func TestEmbeddingsSplitsInputsIntoVertexBatches(t *testing.T) {
	server, capture := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		var body vertexEmbeddingPredictRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(body.Instances) > 250 {
			http.Error(w, `{"error":{"code":400,"message":"Too many instances: the maximum is 250","status":"INVALID_ARGUMENT"}}`, http.StatusBadRequest)
			return
		}
		predictions := make([]map[string]any, 0, len(body.Instances))
		for _, instance := range body.Instances {
			n, err := strconv.Atoi(strings.TrimPrefix(instance.Content, "input-"))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			predictions = append(predictions, map[string]any{
				"embeddings": map[string]any{
					"values":     []float64{float64(n)},
					"statistics": map[string]any{"token_count": 1},
				},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"predictions": predictions})
	})
	cfg := testConfig()
	cfg.BaseURL = server.URL + nativeBasePath
	provider := newProvider(cfg, providers.ProviderOptions{}, authedTestClient(server.Client()), true)

	inputs := make([]string, 300)
	for i := range inputs {
		inputs[i] = "input-" + strconv.Itoa(i)
	}
	resp, err := provider.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model: "text-embedding-005",
		Input: inputs,
	})
	require.NoError(t, err)

	var batchSizes []int
	for _, sent := range capture.All() {
		instances, ok := sent.JSON(t)["instances"].([]any)
		require.True(t, ok, "instances must be an array")
		batchSizes = append(batchSizes, len(instances))
	}
	assert.Equal(t, []int{250, 50}, batchSizes)
	require.Len(t, resp.Data, 300)
	for i, data := range resp.Data {
		assert.Equal(t, i, data.Index)
		assert.Equal(t, "["+strconv.Itoa(i)+"]", string(data.Embedding))
	}
	assert.Equal(t, 300, resp.Usage.PromptTokens)
	assert.Equal(t, 300, resp.Usage.TotalTokens)
}

func TestEmbeddingsRejectsEmptyStringInBatch(t *testing.T) {
	provider := newProvider(testConfig(), providers.ProviderOptions{}, authedTestClient(http.DefaultClient), true)

	_, err := provider.Embeddings(context.Background(), &core.EmbeddingRequest{
		Model: "google/text-embedding-005",
		Input: []string{"hello", "", "world"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "embedding input must not be empty")
}

func TestOpenAIEmbeddingResponseSupportsBase64Encoding(t *testing.T) {
	resp, err := openAIEmbeddingResponse(&core.EmbeddingRequest{
		Model:          "google/text-embedding-005",
		EncodingFormat: "base64",
	}, &vertexEmbeddingPredictResponse{
		Predictions: []vertexEmbeddingPrediction{{
			Embeddings: vertexEmbeddingValues{
				Values:     []float64{0.5, -1.25},
				Statistics: vertexEmbeddingStatistics{TokenCount: 3},
			},
		}},
	})
	require.NoError(t, err)
	require.Len(t, resp.Data, 1)

	var encoded string
	require.NoError(t, json.Unmarshal(resp.Data[0].Embedding, &encoded))
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	require.Len(t, decoded, 8)

	values := []float32{
		math.Float32frombits(binary.LittleEndian.Uint32(decoded[0:4])),
		math.Float32frombits(binary.LittleEndian.Uint32(decoded[4:8])),
	}
	assert.Equal(t, []float32{0.5, -1.25}, values)
	assert.Equal(t, 3, resp.Usage.PromptTokens)
	assert.Equal(t, 3, resp.Usage.TotalTokens)
}

func TestNewAcceptsBaseURLWithoutProjectLocation(t *testing.T) {
	provider := newProvider(providers.ProviderConfig{
		Type:     "vertex",
		AuthType: "gcp_adc",
		BaseURL:  "https://proxy.example.com" + nativeBasePath,
	}, providers.ProviderOptions{}, authedTestClient(http.DefaultClient), true)
	require.NoError(t, provider.ready())
}

func TestNewRejectsUnsupportedAuthType(t *testing.T) {
	provider := newProvider(providers.ProviderConfig{
		Type:     "vertex",
		AuthType: "api_key",
		BaseURL:  "https://proxy.example.com" + nativeBasePath,
	}, providers.ProviderOptions{}, authedTestClient(http.DefaultClient), true)

	err := provider.ready()
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unsupported vertex AI auth type "api_key"`)
}

func TestNewAuthFormsInjectBearerToken(t *testing.T) {
	tests := []struct {
		name      string
		authType  string
		token     string
		grantType string
		configure func(t *testing.T, cfg *providers.ProviderConfig, tokenURL string)
	}{
		{
			name:      "ADC",
			authType:  "gcp_adc",
			token:     "adc-token",
			grantType: "refresh_token",
			configure: func(t *testing.T, cfg *providers.ProviderConfig, tokenURL string) {
				t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", vertexADCCredentialsFile(t, tokenURL))
			},
		},
		{
			name:      "service account JSON",
			authType:  "gcp_service_account",
			token:     "service-account-token",
			grantType: "urn:ietf:params:oauth:grant-type:jwt-bearer",
			configure: func(t *testing.T, cfg *providers.ProviderConfig, tokenURL string) {
				cfg.ServiceAccountJSON = vertexServiceAccountCredentials(t, tokenURL)
			},
		},
		{
			name:      "service account file",
			authType:  "gcp_service_account",
			token:     "service-account-token",
			grantType: "urn:ietf:params:oauth:grant-type:jwt-bearer",
			configure: func(t *testing.T, cfg *providers.ProviderConfig, tokenURL string) {
				cfg.ServiceAccountFile = vertexServiceAccountCredentialsFile(t, tokenURL)
			},
		},
		{
			name:      "service account JSON base64",
			authType:  "gcp_service_account",
			token:     "service-account-token",
			grantType: "urn:ietf:params:oauth:grant-type:jwt-bearer",
			configure: func(t *testing.T, cfg *providers.ProviderConfig, tokenURL string) {
				credentials := vertexServiceAccountCredentials(t, tokenURL)
				cfg.ServiceAccountJSONBase64 = base64.StdEncoding.EncodeToString([]byte(credentials))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokenURL, tokenCapture := tokenServer(t, tt.token)
			upstream, upstreamCapture := providertest.JSONServer(t, http.StatusOK, generateContentJSON)

			cfg := testConfig()
			cfg.AuthType = tt.authType
			cfg.APIMode = "native"
			cfg.BaseURL = upstream.URL + nativeBasePath
			tt.configure(t, &cfg, tokenURL)

			provider := New(cfg, providers.ProviderOptions{})
			resp, err := provider.ChatCompletion(context.Background(), &core.ChatRequest{
				Model:    "google/gemini-2.5-flash",
				Messages: []core.Message{{Role: "user", Content: "Hello"}},
			})
			require.NoError(t, err)
			require.NotNil(t, resp)
			assert.Equal(t, "vertex", resp.Provider)

			form, err := url.ParseQuery(string(tokenCapture.Last(t).Body))
			require.NoError(t, err)
			assert.Equal(t, tt.grantType, form.Get("grant_type"))

			req := upstreamCapture.Last(t)
			assert.Equal(t, nativeBasePath+"/models/gemini-2.5-flash:generateContent", req.Path)
			assert.Equal(t, "Bearer "+tt.token, req.Header.Get("Authorization"))
			assert.Empty(t, req.Header.Get("x-goog-api-key"))
		})
	}
}

func TestVertexBaseURLs(t *testing.T) {
	tests := []struct {
		name       string
		cfg        providers.ProviderConfig
		wantCompat string
		wantNative string
	}{
		{
			name: "derives official vertex bases from project and location",
			cfg: providers.ProviderConfig{
				VertexProject:  "prod-ai",
				VertexLocation: "us-central1",
			},
			wantCompat: "https://aiplatform.googleapis.com/v1/projects/prod-ai/locations/us-central1/endpoints/openapi",
			wantNative: "https://aiplatform.googleapis.com" + nativeBasePath,
		},
		{
			name: "custom OpenAI-compatible vertex URL derives native sibling",
			cfg: providers.ProviderConfig{
				BaseURL: "https://proxy.example.com/v1/projects/prod-ai/locations/us-central1/endpoints/openapi/",
			},
			wantCompat: "https://proxy.example.com/v1/projects/prod-ai/locations/us-central1/endpoints/openapi",
			wantNative: "https://proxy.example.com" + nativeBasePath,
		},
		{
			name: "custom native vertex URL derives OpenAI-compatible sibling",
			cfg: providers.ProviderConfig{
				BaseURL: "https://proxy.example.com" + nativeBasePath + "/",
			},
			wantCompat: "https://proxy.example.com/v1/projects/prod-ai/locations/us-central1/endpoints/openapi",
			wantNative: "https://proxy.example.com" + nativeBasePath,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotCompat, gotNative := googlecommon.VertexBaseURLs(tt.cfg.BaseURL, tt.cfg.VertexProject, tt.cfg.VertexLocation)
			assert.Equal(t, tt.wantCompat, gotCompat)
			assert.Equal(t, tt.wantNative, gotNative)
		})
	}
}

func testConfig() providers.ProviderConfig {
	return providers.ProviderConfig{
		Type:           "vertex",
		AuthType:       "gcp_adc",
		VertexProject:  "prod-ai",
		VertexLocation: "us-central1",
	}
}

func authedTestClient(base *http.Client) *http.Client {
	return googlecommon.HTTPClient(base, oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: "vertex-token",
		TokenType:   "Bearer",
	}), "")
}

func vertexADCCredentialsFile(t *testing.T, tokenURL string) string {
	t.Helper()
	return vertexADCCredentialsFileWithQuotaProject(t, tokenURL, "")
}

func vertexADCCredentialsFileWithQuotaProject(t *testing.T, tokenURL, quotaProject string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "adc.json")
	contents := map[string]string{
		"type":          "authorized_user",
		"client_id":     "adc-client-id",
		"client_secret": "adc-client-secret",
		"refresh_token": "adc-refresh-token",
		"token_uri":     tokenURL,
	}
	if quotaProject != "" {
		contents["quota_project_id"] = quotaProject
	}
	encoded, err := json.Marshal(contents)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, encoded, 0o600))
	return path
}

func TestNewSetsQuotaProjectHeaderOnVertexRequests(t *testing.T) {
	tests := []struct {
		name      string
		configure func(t *testing.T, cfg *providers.ProviderConfig, tokenURL string)
		wantProj  string
	}{
		{
			name: "ADC quota project wins over VERTEX_PROJECT",
			configure: func(t *testing.T, cfg *providers.ProviderConfig, tokenURL string) {
				t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", vertexADCCredentialsFileWithQuotaProject(t, tokenURL, "billing-project"))
				cfg.AuthType = "gcp_adc"
			},
			wantProj: "billing-project",
		},
		{
			name: "ADC without quota project falls back to VERTEX_PROJECT",
			configure: func(t *testing.T, cfg *providers.ProviderConfig, tokenURL string) {
				t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", vertexADCCredentialsFile(t, tokenURL))
				cfg.AuthType = "gcp_adc"
			},
			wantProj: "prod-ai",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tokenURL, _ := tokenServer(t, "token")
			upstream, capture := providertest.JSONServer(t, http.StatusOK, generateContentJSON)

			cfg := testConfig()
			cfg.APIMode = "native"
			cfg.BaseURL = upstream.URL + nativeBasePath
			tt.configure(t, &cfg, tokenURL)

			provider := New(cfg, providers.ProviderOptions{})
			_, err := provider.ChatCompletion(context.Background(), &core.ChatRequest{
				Model:    "google/gemini-2.5-flash",
				Messages: []core.Message{{Role: "user", Content: "hi"}},
			})
			require.NoError(t, err)
			assert.Equal(t, tt.wantProj, capture.Last(t).Header.Get("X-Goog-User-Project"))
		})
	}
}

// TestProviderHeadersNeverReachTheTokenEndpoint pins where the operator's
// static headers go: to the Vertex API the provider calls, never to the
// Google token endpoint its credentials are exchanged at. A proxy secret
// meant for the provider's edge must not reach an identity service.
func TestProviderHeadersNeverReachTheTokenEndpoint(t *testing.T) {
	tokenURL, tokenCapture := tokenServer(t, "service-account-token")
	upstream, capture := providertest.JSONServer(t, http.StatusOK, generateContentJSON)

	cfg := testConfig()
	cfg.APIMode = "native"
	cfg.AuthType = "gcp_service_account"
	cfg.BaseURL = upstream.URL + nativeBasePath
	cfg.ServiceAccountJSON = vertexServiceAccountCredentials(t, tokenURL)

	provider := New(cfg, providers.ProviderOptions{Headers: map[string]string{"X-Edge-Auth": "edge-token"}})
	_, err := provider.ChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "google/gemini-2.5-flash",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)

	sent := capture.Last(t)
	assert.Equal(t, "edge-token", sent.Header.Get("X-Edge-Auth"))
	assert.Equal(t, "Bearer service-account-token", sent.Header.Get("Authorization"))

	require.Positive(t, tokenCapture.Count(), "the token endpoint was never called")
	for _, exchange := range tokenCapture.All() {
		assert.Empty(t, exchange.Header.Get("X-Edge-Auth"), "the token endpoint must not receive a provider header")
	}
}

func vertexServiceAccountCredentialsFile(t *testing.T, tokenURL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "service-account.json")
	require.NoError(t, os.WriteFile(path, []byte(vertexServiceAccountCredentials(t, tokenURL)), 0o600))
	return path
}

func vertexServiceAccountCredentials(t *testing.T, tokenURL string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	keyBytes, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: keyBytes,
	})
	contents := map[string]string{
		"type":           "service_account",
		"client_email":   "service@example.com",
		"private_key_id": "test-key-id",
		"private_key":    string(keyPEM),
		"token_uri":      tokenURL,
	}
	encoded, err := json.Marshal(contents)
	require.NoError(t, err)
	return string(encoded)
}

func TestCreateImageDelegatesToGeminiPredict(t *testing.T) {
	t.Setenv("USE_GOOGLE_GEMINI_NATIVE_API", "true")
	server, capture := providertest.JSONServer(t, http.StatusOK, `{"predictions": [{"bytesBase64Encoded": "aW1n", "mimeType": "image/png"}]}`)

	cfg := testConfig()
	cfg.BaseURL = server.URL + nativeBasePath
	provider := newProvider(cfg, providers.ProviderOptions{}, authedTestClient(server.Client()), true)

	resp, err := provider.CreateImage(context.Background(), &core.ImageGenerationRequest{
		Model:  "google/imagen-4.0-generate-001",
		Prompt: "a mountain",
	})
	require.NoError(t, err)

	req := capture.Last(t)
	assert.Equal(t, nativeBasePath+"/models/imagen-4.0-generate-001:predict", req.Path)
	assert.Equal(t, "Bearer vertex-token", req.Header.Get("Authorization"))
	require.Len(t, resp.Data, 1)
	assert.Equal(t, "aW1n", resp.Data[0].B64JSON)
	assert.Equal(t, "vertex", resp.Provider)
}

// countingRoundTripper records how many requests travelled through it, so the
// test can tell a configured transport that carried the request from one that
// was replaced.
type countingRoundTripper struct {
	base  http.RoundTripper
	calls atomic.Int64
}

func (t *countingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	t.calls.Add(1)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(req)
}

// A configured HTTP client is a transport override, not a credential: Vertex
// layers its Google credentials over that transport. Using it as supplied would
// send requests with no ADC or service-account token, since Vertex's own
// headers add only the request ID.
func TestNewAppliesCredentialsOverConfiguredHTTPClient(t *testing.T) {
	tokenURL, _ := tokenServer(t, "adc-token")
	upstream, upstreamCapture := providertest.JSONServer(t, http.StatusOK, generateContentJSON)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", vertexADCCredentialsFile(t, tokenURL))

	cfg := testConfig()
	cfg.APIMode = "native"
	cfg.BaseURL = upstream.URL + nativeBasePath

	counted := &countingRoundTripper{base: upstream.Client().Transport}
	provider := New(cfg, providers.ProviderOptions{HTTPClient: &http.Client{Transport: counted}})

	resp, err := provider.ChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "google/gemini-2.5-flash",
		Messages: []core.Message{{Role: "user", Content: "Hello"}},
	})
	require.NoError(t, err)
	require.NotNil(t, resp)

	req := upstreamCapture.Last(t)
	assert.Equal(t, "Bearer adc-token", req.Header.Get("Authorization"), "the configured transport must not bypass Vertex credentials")
	assert.Positive(t, counted.calls.Load(), "the configured transport must still carry the request")
}

// authRecorder answers every Vertex request with generateContentJSON and
// records where it went and how it was authenticated, so a test can name a
// Google host without reaching it. Token exchanges with tokenHost go through.
type authRecorder struct {
	tokenHost string
	hosts     []string
	auth      []string
}

func (r *authRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == r.tokenHost {
		return http.DefaultTransport.RoundTrip(req)
	}
	r.hosts = append(r.hosts, req.URL.Host)
	r.auth = append(r.auth, req.Header.Get("Authorization"))
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(generateContentJSON)),
		Request:    req,
	}, nil
}

// TestNew_HostCredentialDestination pins where the host's Google credentials
// may go. A provider declared in config.yaml or the environment keeps sending
// them wherever the operator points it. One saved through the admin API sends
// them to Google's own Vertex AI endpoints only: against any other base URL
// it needs service-account JSON of its own.
func TestNew_HostCredentialDestination(t *testing.T) {
	const custom = "https://vertex-proxy.example.com" + nativeBasePath
	tests := []struct {
		name     string
		managed  bool
		baseURL  string
		creds    string // "adc", "file", "json", or "base64"
		wantHost string // empty: the provider refuses to build
		want     string
	}{
		{name: "declared, ADC, custom endpoint", baseURL: custom, creds: "adc", wantHost: "vertex-proxy.example.com", want: "Bearer adc-token"},
		{name: "declared, key file, custom endpoint", baseURL: custom, creds: "file", wantHost: "vertex-proxy.example.com", want: "Bearer sa-token"},
		{name: "managed, ADC, custom endpoint", managed: true, baseURL: custom, creds: "adc"},
		{name: "managed, key file, custom endpoint", managed: true, baseURL: custom, creds: "file"},
		{name: "managed, own JSON, custom endpoint", managed: true, baseURL: custom, creds: "json", wantHost: "vertex-proxy.example.com", want: "Bearer sa-token"},
		{name: "managed, own base64 JSON, custom endpoint", managed: true, baseURL: custom, creds: "base64", wantHost: "vertex-proxy.example.com", want: "Bearer sa-token"},
		{name: "managed, ADC, Google lookalike host", managed: true, baseURL: "https://aiplatform.googleapis.com.example.com" + nativeBasePath, creds: "adc"},
		{name: "managed, ADC, Google endpoint on another port", managed: true, baseURL: "https://aiplatform.googleapis.com:8443" + nativeBasePath, creds: "adc"},
		{name: "managed, ADC, Google endpoint over http", managed: true, baseURL: "http://aiplatform.googleapis.com" + nativeBasePath, creds: "adc"},
		{name: "managed, ADC, default endpoint", managed: true, creds: "adc", wantHost: "aiplatform.googleapis.com", want: "Bearer adc-token"},
		{name: "managed, ADC, regional endpoint", managed: true, baseURL: "https://us-central1-aiplatform.googleapis.com" + nativeBasePath, creds: "adc", wantHost: "us-central1-aiplatform.googleapis.com", want: "Bearer adc-token"},
		{name: "managed, ADC, multi-region endpoint", managed: true, baseURL: "https://aiplatform.eu.rep.googleapis.com" + nativeBasePath, creds: "adc", wantHost: "aiplatform.eu.rep.googleapis.com", want: "Bearer adc-token"},
		{name: "managed, key file, default endpoint", managed: true, creds: "file", wantHost: "aiplatform.googleapis.com", want: "Bearer sa-token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token := "adc-token"
			if tt.creds != "adc" {
				token = "sa-token"
			}
			tokenURL, tokenCapture := tokenServer(t, token)
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", vertexADCCredentialsFile(t, tokenURL))

			cfg := testConfig()
			cfg.Managed = tt.managed
			cfg.APIMode = "native"
			cfg.BaseURL = tt.baseURL
			switch tt.creds {
			case "file":
				cfg.AuthType = "gcp_service_account"
				cfg.ServiceAccountFile = vertexServiceAccountCredentialsFile(t, tokenURL)
			case "json":
				cfg.AuthType = "gcp_service_account"
				cfg.ServiceAccountJSON = vertexServiceAccountCredentials(t, tokenURL)
			case "base64":
				cfg.AuthType = "gcp_service_account"
				cfg.ServiceAccountJSONBase64 = base64.StdEncoding.EncodeToString([]byte(vertexServiceAccountCredentials(t, tokenURL)))
			}

			parsed, err := url.Parse(tokenURL)
			require.NoError(t, err)
			recorder := &authRecorder{tokenHost: parsed.Host}
			provider := New(cfg, providers.ProviderOptions{HTTPClient: &http.Client{Transport: recorder}})
			_, err = provider.ChatCompletion(context.Background(), &core.ChatRequest{
				Model:    "google/gemini-2.5-flash",
				Messages: []core.Message{{Role: "user", Content: "hi"}},
			})

			if tt.wantHost == "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "only sent to Google's Vertex AI endpoints")
				assert.Empty(t, recorder.hosts, "a refused provider must not send requests")
				assert.Zero(t, tokenCapture.Count(), "a refused provider must not exchange the host's credentials")
				return
			}
			require.NoError(t, err)
			require.Len(t, recorder.auth, 1)
			assert.Equal(t, tt.wantHost, recorder.hosts[0])
			assert.Equal(t, tt.want, recorder.auth[0])
		})
	}
}

// The deployment path: a labeled native-mode Vertex provider hands its labels
// to the Gemini adapter, which sends them with generateContent.
func TestNativeModeSendsVertexLabels(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, generateContentJSON)
	cfg := testConfig()
	cfg.APIMode = "native"
	cfg.BaseURL = server.URL + nativeBasePath
	cfg.VertexLabels = map[string]string{"code-review": "private"}
	provider := newProvider(cfg, providers.ProviderOptions{}, authedTestClient(server.Client()), true)

	_, err := provider.ChatCompletion(context.Background(), &core.ChatRequest{
		Model:    "google/gemini-2.5-flash",
		Messages: []core.Message{{Role: "user", Content: "Hello"}},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"code-review": "private"}, capture.Last(t).JSON(t)["labels"])
}
