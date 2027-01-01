package googlecommon

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

func TestServiceAccountJSONDecodesURLSafeBase64(t *testing.T) {
	want := []byte{0xfb, 0xff, 0xfe}
	encoded := base64.RawURLEncoding.EncodeToString(want)

	got, err := serviceAccountJSON(Config{ServiceAccountJSONBase64: encoded})
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestServiceAccountJSONDecodesPaddedURLSafeBase64(t *testing.T) {
	want := []byte{0xfb, 0xff, 0xfe}
	encoded := base64.URLEncoding.EncodeToString(want)

	got, err := serviceAccountJSON(Config{ServiceAccountJSONBase64: encoded})
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestServiceAccountJSONReportsOriginalBase64DecodeError(t *testing.T) {
	_, err := serviceAccountJSON(Config{ServiceAccountJSONBase64: "not valid base64!"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "standard base64 decode failed")
}

func TestUsesHostCredentials(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want bool
	}{
		{name: "default is ADC", cfg: Config{}, want: true},
		{name: "explicit ADC", cfg: Config{AuthType: "gcp_adc"}, want: true},
		{name: "explicit ADC beside own JSON", cfg: Config{AuthType: "adc", ServiceAccountJSON: "{}"}, want: true},
		{name: "key file on the host", cfg: Config{AuthType: "gcp_service_account", ServiceAccountFile: "/etc/sa.json"}, want: true},
		{name: "inferred key file on the host", cfg: Config{ServiceAccountFile: "/etc/sa.json"}, want: true},
		{name: "own JSON", cfg: Config{AuthType: "gcp_service_account", ServiceAccountJSON: "{}"}, want: false},
		{name: "own base64 JSON", cfg: Config{AuthType: "service_account", ServiceAccountJSONBase64: "e30="}, want: false},
		{name: "inferred own JSON", cfg: Config{ServiceAccountJSON: "{}"}, want: false},
		{name: "own JSON wins over key file", cfg: Config{ServiceAccountJSON: "{}", ServiceAccountFile: "/etc/sa.json"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, UsesHostCredentials(tt.cfg))
		})
	}
}

func TestFindCredentialsAndHTTPClientAuthSelection(t *testing.T) {
	tests := []struct {
		name        string
		cfg         func(t *testing.T, tokenURL string) Config
		wantToken   string
		wantScope   string
		wantADCFile bool
	}{
		{
			name: "service account base64 uses service account path and default scope",
			cfg: func(t *testing.T, tokenURL string) Config {
				credentials := serviceAccountCredentials(t, tokenURL)
				encoded := base64.StdEncoding.EncodeToString([]byte(credentials))
				_, err := serviceAccountJSON(Config{ServiceAccountJSONBase64: encoded})
				require.NoError(t, err)

				return Config{ServiceAccountJSONBase64: encoded}
			},
			wantToken: "service-account-token",
			wantScope: DefaultScope,
		},
		{
			name: "empty service account config uses ADC path",
			cfg: func(t *testing.T, tokenURL string) Config {
				t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcCredentialsFile(t, tokenURL))
				return Config{Scope: "https://www.googleapis.com/auth/custom"}
			},
			wantToken:   "adc-token",
			wantADCFile: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotForm url.Values
			tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// require cannot stop the test from the server goroutine, so a
				// bad form ends the request here instead.
				if !assert.NoError(t, r.ParseForm()) {
					http.Error(w, "invalid form", http.StatusBadRequest)
					return
				}
				gotForm = r.PostForm
				token := tt.wantToken
				if gotForm.Get("grant_type") == "urn:ietf:params:oauth:grant-type:jwt-bearer" {
					token = "service-account-token"
				} else if gotForm.Get("grant_type") == "refresh_token" {
					token = "adc-token"
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": token,
					"token_type":   "Bearer",
					"expires_in":   3600,
				})
			}))
			defer tokenServer.Close()

			creds, err := FindCredentials(context.Background(), tt.cfg(t, tokenServer.URL))
			require.NoError(t, err)

			upstream, capture := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})

			client := HTTPClient(upstream.Client(), creds.TokenSource, "")
			resp, err := client.Get(upstream.URL)
			require.NoError(t, err)
			_ = resp.Body.Close()

			assert.Equal(t, "Bearer "+tt.wantToken, capture.Last(t).Header.Get("Authorization"))
			if tt.wantScope != "" {
				assert.Equal(t, tt.wantScope, tokenRequestScope(t, gotForm))
			}
			if tt.wantADCFile {
				assert.Equal(t, "adc-refresh-token", gotForm.Get("refresh_token"))
			}
		})
	}
}

func adcCredentialsFile(t *testing.T, tokenURL string) string {
	t.Helper()
	return adcCredentialsFileWithQuotaProject(t, tokenURL, "")
}

func adcCredentialsFileWithQuotaProject(t *testing.T, tokenURL, quotaProject string) string {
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
	err = os.WriteFile(path, encoded, 0o600)
	require.NoError(t, err)

	return path
}

// staticTokenServer answers every token request with accessToken.
func staticTokenServer(t *testing.T, accessToken string) *httptest.Server {
	t.Helper()
	server, _ := providertest.JSONServer(t, http.StatusOK, `{"access_token":"`+accessToken+`","token_type":"Bearer","expires_in":3600}`)
	return server
}

func TestFindCredentialsReadsADCQuotaProject(t *testing.T) {
	tokenServer := staticTokenServer(t, "adc-token")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcCredentialsFileWithQuotaProject(t, tokenServer.URL, "billing-target"))

	creds, err := FindCredentials(context.Background(), Config{})
	require.NoError(t, err)
	assert.Equal(t, "billing-target", creds.QuotaProjectID)
}

func TestFindCredentialsReadsServiceAccountProject(t *testing.T) {
	tokenServer := staticTokenServer(t, "sa-token")

	saJSON := serviceAccountCredentialsWithProject(t, tokenServer.URL, "sa-home-project")
	creds, err := FindCredentials(context.Background(), Config{ServiceAccountJSON: saJSON})
	require.NoError(t, err)
	assert.Equal(t, "sa-home-project", creds.QuotaProjectID)
}

func TestHTTPClientQuotaProjectHeader(t *testing.T) {
	tests := []struct {
		name         string
		quotaProject string
	}{
		{name: "set when configured", quotaProject: "billing-target"},
		{name: "omitted when empty", quotaProject: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream, capture := providertest.Server(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})

			source := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token", TokenType: "Bearer"})
			client := HTTPClient(upstream.Client(), source, tt.quotaProject)
			resp, err := client.Get(upstream.URL)
			require.NoError(t, err)
			_ = resp.Body.Close()

			header := capture.Last(t).Header
			if tt.quotaProject == "" {
				assert.NotContains(t, header, QuotaProjectHeader)
				return
			}
			assert.Equal(t, tt.quotaProject, header.Get(QuotaProjectHeader))
		})
	}
}

func serviceAccountCredentialsWithProject(t *testing.T, tokenURL, projectID string) string {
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
	if projectID != "" {
		contents["project_id"] = projectID
	}
	encoded, err := json.Marshal(contents)
	require.NoError(t, err)

	return string(encoded)
}

func serviceAccountCredentials(t *testing.T, tokenURL string) string {
	t.Helper()
	return serviceAccountCredentialsWithProject(t, tokenURL, "")
}

func tokenRequestScope(t *testing.T, form url.Values) string {
	t.Helper()
	if scope := form.Get("scope"); scope != "" {
		return scope
	}
	assertion := form.Get("assertion")
	parts := strings.Split(assertion, ".")
	require.GreaterOrEqual(t, len(parts), 2, "JWT assertion = %q, want header.payload.signature", assertion)

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)

	var claims struct {
		Scope string `json:"scope"`
	}
	err = json.Unmarshal(payload, &claims)
	require.NoError(t, err)

	return claims.Scope
}

// A provider behind an outbound proxy hands its proxied client to
// CredentialsContext; the token exchange must then travel through that client
// rather than the default transport.
func TestCredentialsContextRoutesTokenExchangeThroughTheClient(t *testing.T) {
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"via-client","token_type":"Bearer","expires_in":3600}`))
	}))
	defer tokenServer.Close()

	var calls atomic.Int32
	base := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return http.DefaultTransport.RoundTrip(r)
	})}

	creds, err := FindCredentials(CredentialsContext(base), Config{
		AuthType:           "gcp_service_account",
		ServiceAccountJSON: serviceAccountCredentials(t, tokenServer.URL),
	})
	require.NoError(t, err)
	token, err := creds.TokenSource.Token()
	require.NoError(t, err)
	assert.Equal(t, "via-client", token.AccessToken)
	assert.Equal(t, int32(1), calls.Load(), "token exchange must use the supplied client")
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The OAuth transport adds the token on every request, including a
// redirected one, so the client must not follow a redirect to another origin.
func TestHTTPClientDoesNotSendTokenAcrossOrigins(t *testing.T) {
	var otherAuth atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherAuth.Store(r.Header.Get("Authorization"))
	}))
	defer other.Close()
	origin := httptest.NewServer(http.RedirectHandler(other.URL+"/steal", http.StatusTemporaryRedirect))
	defer origin.Close()

	source := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token", TokenType: "Bearer"})
	client := HTTPClient(httpclient.NewHTTPClient(nil), source, "")

	resp, err := client.Get(origin.URL + "/v1/models")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
	assert.Nil(t, otherAuth.Load(), "the other origin was contacted")
}

func TestFindCredentialsRejectsInvalidServiceAccountFiles(t *testing.T) {
	t.Run("directory", func(t *testing.T) {
		_, err := FindCredentials(t.Context(), Config{
			AuthType:           "gcp_service_account",
			ServiceAccountFile: t.TempDir(),
		})
		require.ErrorContains(t, err, "read service account file")
		require.ErrorContains(t, err, "not a regular file")
	})

	t.Run("oversized file", func(t *testing.T) {
		big := filepath.Join(t.TempDir(), "huge-sa.json")
		require.NoError(t, os.WriteFile(big, make([]byte, maxServiceAccountFileBytes+1), 0o600))

		_, err := FindCredentials(t.Context(), Config{
			AuthType:           "gcp_service_account",
			ServiceAccountFile: big,
		})
		require.ErrorContains(t, err, "read service account file")
		require.ErrorContains(t, err, "larger than 1 MiB")
	})

	t.Run("inline PEM contents rejected without echoing private key", func(t *testing.T) {
		saJSON := serviceAccountCredentials(t, "https://oauth2.googleapis.com/token")
		_, err := FindCredentials(t.Context(), Config{
			AuthType:           "gcp_service_account",
			ServiceAccountFile: saJSON,
		})
		require.ErrorContains(t, err, "service_account_file expects a file path")
		assert.NotContains(t, err.Error(), "PRIVATE KEY")
	})

	t.Run("valid regular file", func(t *testing.T) {
		tokenServer := staticTokenServer(t, "sa-file-token")
		path := filepath.Join(t.TempDir(), "sa.json")
		require.NoError(t, os.WriteFile(path, []byte(serviceAccountCredentialsWithProject(t, tokenServer.URL, "file-proj")), 0o600))

		creds, err := FindCredentials(t.Context(), Config{
			AuthType:           "gcp_service_account",
			ServiceAccountFile: path,
		})
		require.NoError(t, err)
		assert.Equal(t, "file-proj", creds.QuotaProjectID)
	})
}
