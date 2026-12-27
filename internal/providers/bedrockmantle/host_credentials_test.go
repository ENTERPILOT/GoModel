package bedrockmantle

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// awsHostRecorder answers requests for any host but passHost itself and
// records where they went and how they were authenticated, so a test can name
// an AWS host without reaching it. Requests for passHost go through.
type awsHostRecorder struct {
	passHost string
	hosts    []string
	auth     []string
}

func (r *awsHostRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == r.passHost {
		return http.DefaultTransport.RoundTrip(req)
	}
	r.hosts = append(r.hosts, req.URL.Host)
	r.auth = append(r.auth, req.Header.Get("Authorization"))
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"data":[]}`)),
		Request:    req,
	}, nil
}

// TestNew_HostCredentialDestination pins where the host's AWS credentials may
// go. A provider declared in config.yaml or the environment keeps sending
// them wherever the operator points it. One saved through the admin API sends
// them to AWS's own Bedrock endpoints only: against any other base URL it
// needs an API key of its own.
func TestNew_HostCredentialDestination(t *testing.T) {
	const custom = "custom" // replaced by the fake server's URL
	tests := []struct {
		name     string
		managed  bool
		baseURL  string
		ownKey   string
		envToken string
		wantHost string // empty: the provider refuses to build
		want     string
	}{
		{name: "declared, env token, custom endpoint", baseURL: custom, envToken: "host-token", wantHost: custom, want: "Bearer host-token"},
		{name: "declared, SigV4, custom endpoint", baseURL: custom, wantHost: custom, want: "AWS4-HMAC-SHA256 Credential=AKIDHOST/"},
		{name: "managed, env token, custom endpoint", managed: true, baseURL: custom, envToken: "host-token"},
		{name: "managed, SigV4, custom endpoint", managed: true, baseURL: custom},
		{name: "managed, own key, custom endpoint", managed: true, baseURL: custom, ownKey: "own-key", envToken: "host-token", wantHost: custom, want: "Bearer own-key"},
		{name: "managed, env token, AWS lookalike host", managed: true, baseURL: "https://bedrock-mantle.us-east-1.api.aws.evil.example", envToken: "host-token"},
		{name: "managed, env token, AWS host in userinfo", managed: true, baseURL: "https://bedrock-mantle.us-east-1.api.aws@evil.example", envToken: "host-token"},
		{name: "managed, env token, AWS endpoint on another port", managed: true, baseURL: "https://bedrock-mantle.us-east-1.api.aws:8443", envToken: "host-token"},
		{name: "managed, env token, AWS endpoint over http", managed: true, baseURL: "http://bedrock-mantle.us-east-1.api.aws", envToken: "host-token"},
		{name: "managed, env token, default endpoint", managed: true, envToken: "host-token", wantHost: "bedrock-mantle.us-east-1.api.aws", want: "Bearer host-token"},
		{name: "managed, env token, region", managed: true, baseURL: "eu-central-1", envToken: "host-token", wantHost: "bedrock-mantle.eu-central-1.api.aws", want: "Bearer host-token"},
		{name: "managed, SigV4, region", managed: true, baseURL: "us-gov-west-1", wantHost: "bedrock-mantle.us-gov-west-1.api.aws", want: "AWS4-HMAC-SHA256 Credential=AKIDHOST/"},
		{name: "managed, env token, Mantle endpoint", managed: true, baseURL: "https://bedrock-mantle.us-east-2.api.aws/openai/v1", envToken: "host-token", wantHost: "bedrock-mantle.us-east-2.api.aws", want: "Bearer host-token"},
		{name: "managed, SigV4, runtime endpoint", managed: true, baseURL: "https://bedrock-runtime.us-west-2.amazonaws.com", wantHost: "bedrock-runtime.us-west-2.amazonaws.com", want: "AWS4-HMAC-SHA256 Credential=AKIDHOST/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AWS_BEARER_TOKEN_BEDROCK", tt.envToken)
			t.Setenv("AWS_ACCESS_KEY_ID", "AKIDHOST")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
			t.Setenv("AWS_SESSION_TOKEN", "host-session-token")
			t.Setenv("AWS_PROFILE", "")
			t.Setenv("BEDROCK_MANTLE_REGION", "")
			t.Setenv("AWS_REGION", "us-east-1")
			t.Setenv("AWS_CONFIG_FILE", "/dev/null")
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")

			server, capture := providertest.JSONServer(t, http.StatusOK, `{"data":[]}`)
			parsed, err := url.Parse(server.URL)
			require.NoError(t, err)
			recorder := &awsHostRecorder{passHost: parsed.Host}

			cfg := providers.ProviderConfig{Managed: tt.managed, BaseURL: tt.baseURL}
			if tt.baseURL == custom {
				cfg.BaseURL = server.URL
			}
			opts := providers.ProviderOptions{HTTPClient: &http.Client{Transport: recorder}}
			if tt.ownKey != "" {
				opts.Keys = providers.NewKeyring(tt.ownKey)
			}
			p := New(cfg, opts)

			_, err = p.ListModels(context.Background())
			if tt.wantHost == "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "only sent to AWS Bedrock endpoints")
				_, err = p.ChatCompletion(context.Background(), &core.ChatRequest{
					Model:    "openai.gpt-oss-120b",
					Messages: []core.Message{{Role: "user", Content: "hi"}},
				})
				require.Error(t, err)
				assert.Empty(t, recorder.hosts, "a refused provider must not send requests")
				assert.Zero(t, capture.Count(), "a refused provider must not reach its base URL")
				return
			}
			require.NoError(t, err)

			if tt.wantHost == custom {
				assert.Empty(t, recorder.hosts)
				got := capture.Last(t).Header.Get("Authorization")
				assert.True(t, strings.HasPrefix(got, tt.want), "Authorization = %q, want prefix %q", got, tt.want)
				return
			}
			assert.Zero(t, capture.Count())
			require.Equal(t, []string{tt.wantHost}, recorder.hosts)
			assert.True(t, strings.HasPrefix(recorder.auth[0], tt.want), "Authorization = %q, want prefix %q", recorder.auth[0], tt.want)
		})
	}
}
