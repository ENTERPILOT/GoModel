package bedrock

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
	base     http.RoundTripper
	hosts    []string
	auth     []string
}

func (r *awsHostRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == r.passHost {
		return r.base.RoundTrip(req)
	}
	r.hosts = append(r.hosts, req.URL.Host)
	r.auth = append(r.auth, req.Header.Get("Authorization"))
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(authEchoBody)),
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
		// wantHosts are the control-plane and runtime hosts; nil means the
		// provider refuses to build.
		wantHosts []string
		want      string
	}{
		{name: "declared, env token, custom endpoint", baseURL: custom, envToken: "host-token", wantHosts: []string{custom, custom}, want: "Bearer host-token"},
		{name: "declared, SigV4, custom endpoint", baseURL: custom, wantHosts: []string{custom, custom}, want: "AWS4-HMAC-SHA256 Credential=AKIDHOST/"},
		{name: "managed, env token, custom endpoint", managed: true, baseURL: custom, envToken: "host-token"},
		{name: "managed, SigV4, custom endpoint", managed: true, baseURL: custom},
		{name: "managed, own key, custom endpoint", managed: true, baseURL: custom, ownKey: "own-key", envToken: "host-token", wantHosts: []string{custom, custom}, want: "Bearer own-key"},
		{name: "managed, env token, AWS lookalike host", managed: true, baseURL: "https://bedrock-runtime.us-east-1.amazonaws.com.evil.example", envToken: "host-token"},
		{name: "managed, env token, AWS host in userinfo", managed: true, baseURL: "https://bedrock-runtime.us-east-1.amazonaws.com@evil.example", envToken: "host-token"},
		{name: "managed, env token, AWS endpoint on another port", managed: true, baseURL: "https://bedrock-runtime.us-east-1.amazonaws.com:8443", envToken: "host-token"},
		{name: "managed, SigV4, AWS endpoint over http", managed: true, baseURL: "http://bedrock-runtime.us-east-1.amazonaws.com"},
		{name: "managed, env token, host passed as a region", managed: true, baseURL: "evil.example", envToken: "host-token"},
		{name: "managed, env token, default endpoint", managed: true, envToken: "host-token", wantHosts: []string{"bedrock.us-east-1.amazonaws.com", "bedrock-runtime.us-east-1.amazonaws.com"}, want: "Bearer host-token"},
		{name: "managed, env token, region", managed: true, baseURL: "eu-central-1", envToken: "host-token", wantHosts: []string{"bedrock.eu-central-1.amazonaws.com", "bedrock-runtime.eu-central-1.amazonaws.com"}, want: "Bearer host-token"},
		{name: "managed, SigV4, region", managed: true, baseURL: "us-gov-west-1", wantHosts: []string{"bedrock.us-gov-west-1.amazonaws.com", "bedrock-runtime.us-gov-west-1.amazonaws.com"}, want: "AWS4-HMAC-SHA256 Credential=AKIDHOST/"},
		{name: "managed, env token, runtime endpoint", managed: true, baseURL: "https://bedrock-runtime.us-west-2.amazonaws.com", envToken: "host-token", wantHosts: []string{"bedrock.us-west-2.amazonaws.com", "bedrock-runtime.us-west-2.amazonaws.com"}, want: "Bearer host-token"},
		{name: "managed, env token, China endpoint", managed: true, baseURL: "https://bedrock-runtime.cn-north-1.amazonaws.com.cn", envToken: "host-token", wantHosts: []string{"bedrock.cn-north-1.amazonaws.com.cn", "bedrock-runtime.cn-north-1.amazonaws.com.cn"}, want: "Bearer host-token"},
		{name: "managed, SigV4, FIPS endpoint", managed: true, baseURL: "https://bedrock-runtime-fips.us-gov-west-1.amazonaws.com", wantHosts: []string{"bedrock-runtime-fips.us-gov-west-1.amazonaws.com", "bedrock-runtime-fips.us-gov-west-1.amazonaws.com"}, want: "AWS4-HMAC-SHA256 Credential=AKIDHOST/"},
		{name: "managed, env token, VPC endpoint", managed: true, baseURL: "https://vpce-0a1b2c-abcd.bedrock-runtime.us-east-1.vpce.amazonaws.com", envToken: "host-token", wantHosts: []string{"vpce-0a1b2c-abcd.bedrock-runtime.us-east-1.vpce.amazonaws.com", "vpce-0a1b2c-abcd.bedrock-runtime.us-east-1.vpce.amazonaws.com"}, want: "Bearer host-token"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AWS_BEARER_TOKEN_BEDROCK", tt.envToken)
			t.Setenv("AWS_ACCESS_KEY_ID", "AKIDHOST")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
			t.Setenv("AWS_SESSION_TOKEN", "host-session-token")
			t.Setenv("AWS_PROFILE", "")
			t.Setenv("AWS_REGION", "us-east-1")
			t.Setenv("AWS_CONFIG_FILE", "/dev/null")
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")

			// Bearer tokens require HTTPS.
			server, capture := providertest.TLSServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, authEchoBody)
			})
			parsed, err := url.Parse(server.URL)
			require.NoError(t, err)
			recorder := &awsHostRecorder{passHost: parsed.Host, base: server.Client().Transport}

			cfg := providers.ProviderConfig{Managed: tt.managed, BaseURL: tt.baseURL}
			if tt.baseURL == custom {
				cfg.BaseURL = server.URL
			}
			opts := providers.ProviderOptions{HTTPClient: &http.Client{Transport: recorder}}
			if tt.ownKey != "" {
				opts.Keys = providers.NewKeyring(tt.ownKey)
			}
			p := New(cfg, opts)

			_, listErr := p.ListModels(context.Background())
			_, chatErr := p.ChatCompletion(context.Background(), &core.ChatRequest{
				Model:    "amazon.nova-micro-v1:0",
				Messages: []core.Message{{Role: "user", Content: "hi"}},
			})

			if tt.wantHosts == nil {
				for _, err := range []error{listErr, chatErr} {
					require.Error(t, err)
					assert.Contains(t, err.Error(), "only sent to AWS Bedrock endpoints")
				}
				assert.Empty(t, recorder.hosts, "a refused provider must not send requests")
				assert.Zero(t, capture.Count(), "a refused provider must not reach its base URL")
				return
			}
			require.NoError(t, listErr)
			require.NoError(t, chatErr)

			var hosts, auth []string
			if tt.baseURL == custom {
				for _, req := range capture.All() {
					hosts = append(hosts, custom)
					auth = append(auth, req.Header.Get("Authorization"))
				}
			} else {
				assert.Zero(t, capture.Count())
				hosts, auth = recorder.hosts, recorder.auth
			}
			require.Equal(t, tt.wantHosts, hosts)
			for _, got := range auth {
				assert.True(t, strings.HasPrefix(got, tt.want), "Authorization = %q, want prefix %q", got, tt.want)
			}
		})
	}
}
