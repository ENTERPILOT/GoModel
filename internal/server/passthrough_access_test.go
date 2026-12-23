package server

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

// Passthrough reaches the provider account directly, so a managed key needs
// passthrough access; the master key keeps it.
func TestProviderPassthroughRoute_RequiresPassthroughAccess(t *testing.T) {
	authenticator := mockAuthenticator{
		enabled:          true,
		tokenToID:        map[string]string{"sk_gom_plain": "key-plain", "sk_gom_proxy": "key-proxy"},
		tokenPassthrough: map[string]bool{"sk_gom_proxy": true},
	}
	tests := []struct {
		name       string
		token      string
		websocket  bool
		wantStatus int
	}{
		{name: "key without passthrough", token: "sk_gom_plain", wantStatus: http.StatusForbidden},
		{name: "websocket upgrade without passthrough", token: "sk_gom_plain", websocket: true, wantStatus: http.StatusForbidden},
		{name: "key with passthrough", token: "sk_gom_proxy", wantStatus: http.StatusOK},
		{name: "master key", token: "master", wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockProvider{passthroughResponse: okPassthroughResponse()}
			srv := New(mock, &Config{MasterKey: "master", Authenticator: authenticator})
			req := httptest.NewRequest(http.MethodGet, "/p/openai/models", nil)
			req.Header.Set("Authorization", "Bearer "+tt.token)
			if tt.websocket {
				req.Header.Set("Connection", "Upgrade")
				req.Header.Set("Upgrade", "websocket")
			}
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			if tt.wantStatus == http.StatusForbidden {
				assert.Contains(t, rec.Body.String(), "passthrough_access_denied")
				assert.Nil(t, mock.lastPassthroughReq, "a denied request must not reach the provider")
				return
			}
			assert.NotNil(t, mock.lastPassthroughReq)
		})
	}
}

// A request that names no model, such as GET /files, acts on the whole
// provider account: it is authorized for the provider instance it routes to,
// not skipped.
func TestProviderPassthroughRoute_AuthorizesProviderForModellessRequest(t *testing.T) {
	denied := core.NewInvalidRequestError(`this API key needs all of provider "anthropic_eu"`, nil).WithCode("model_access_denied")
	tests := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{name: "provider granted", wantStatus: http.StatusOK},
		{name: "provider not granted", err: denied, wantStatus: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockProvider{
				passthroughResponse: okPassthroughResponse(),
				providerTypes:       map[string]string{"anthropic_eu/claude-sonnet-4-6": "anthropic"},
				providerNames:       map[string]string{"anthropic_eu/claude-sonnet-4-6": "anthropic_eu"},
			}
			authorizer := &recordingModelAuthorizer{err: tt.err}
			srv := New(mock, &Config{ModelAuthorizer: authorizer})
			req := httptest.NewRequest(http.MethodGet, "/p/anthropic/v1/files", nil)
			rec := httptest.NewRecorder()

			srv.ServeHTTP(rec, req)

			require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			assert.Equal(t, "anthropic_eu", authorizer.lastProvider)
			assert.Empty(t, authorizer.lastSelector.Model, "no model check runs for a model-less request")
			if tt.err != nil {
				assert.Contains(t, rec.Body.String(), "model_access_denied")
				assert.Nil(t, mock.lastPassthroughReq, "a denied request must not reach the provider")
				return
			}
			assert.NotNil(t, mock.lastPassthroughReq)
		})
	}
}

func okPassthroughResponse() *core.PassthroughResponse {
	return &core.PassthroughResponse{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
	}
}

// The passthrough endpoint is the decoded request path, so encoded dot
// segments, "?" and "#" would otherwise reshape the upstream URL. So could a
// path character that is still encoded after that decode, or a backslash
// standing in for a slash; other encoded characters pass.
func TestProviderPassthroughRoute_RejectsEndpointsThatEscapeTheBasePath(t *testing.T) {
	tests := []struct {
		name         string
		target       string
		wantStatus   int
		wantEndpoint string
	}{
		{name: "plain endpoint", target: "/p/openai/files/abc", wantStatus: http.StatusOK, wantEndpoint: "files/abc"},
		{name: "real query string is kept", target: "/p/openai/files?limit=1", wantStatus: http.StatusOK, wantEndpoint: "files?limit=1"},
		{name: "dotted name is not a dot segment", target: "/p/openai/files/a..b", wantStatus: http.StatusOK, wantEndpoint: "files/a..b"},
		{name: "encoded dot-dot segments", target: "/p/openai/%2e%2e/%2e%2e/admin", wantStatus: http.StatusBadRequest},
		{name: "encoded slashes around dot-dot", target: "/p/openai/..%2f..%2fadmin", wantStatus: http.StatusBadRequest},
		{name: "encoded single dot segment", target: "/p/openai/files/%2e/abc", wantStatus: http.StatusBadRequest},
		{name: "dot-dot after v1 alias", target: "/p/openai/v1/%2e%2e/admin", wantStatus: http.StatusBadRequest},
		{name: "encoded question mark", target: "/p/openai/files/x%3Finjected=1", wantStatus: http.StatusBadRequest},
		{name: "encoded hash", target: "/p/openai/files/x%23frag", wantStatus: http.StatusBadRequest},
		{name: "encoded space and colon in an id", target: "/p/openai/models/ft%3Agpt-4o%3Aorg%20a", wantStatus: http.StatusOK, wantEndpoint: "models/ft:gpt-4o:org a"},
		{name: "encoded plus and at sign in an id", target: "/p/openai/files/a%2Bb%40c", wantStatus: http.StatusOK, wantEndpoint: "files/a+b@c"},
		{name: "double-encoded space and colon stay encoded", target: "/p/openai/files/a%2520b%253Ac", wantStatus: http.StatusOK, wantEndpoint: "files/a%20b%3Ac"},
		{name: "double-encoded percent sign", target: "/p/openai/files/100%2525", wantStatus: http.StatusOK, wantEndpoint: "files/100%25"},
		{name: "trailing percent sign", target: "/p/openai/files/50%25", wantStatus: http.StatusOK, wantEndpoint: "files/50%"},
		{name: "backslash inside a name", target: "/p/openai/files/a%5Cb", wantStatus: http.StatusOK, wantEndpoint: `files/a\b`},
		{name: "double-encoded dot-dot segments", target: "/p/openai/%252e%252e/%252e%252e/admin", wantStatus: http.StatusBadRequest},
		{name: "double-encoded dot-dot in upper-case hex", target: "/p/openai/%252E%252E/admin", wantStatus: http.StatusBadRequest},
		{name: "double-encoded dot-dot in mixed-case hex", target: "/p/openai/%252e%252E/admin", wantStatus: http.StatusBadRequest},
		{name: "double-encoded single dot segment", target: "/p/openai/files/%252e/abc", wantStatus: http.StatusBadRequest},
		{name: "double-encoded dot inside a name", target: "/p/openai/files/a%252eb", wantStatus: http.StatusBadRequest},
		{name: "double-encoded slashes around dot-dot", target: "/p/openai/..%252f..%252fadmin", wantStatus: http.StatusBadRequest},
		{name: "double-encoded slash in upper-case hex", target: "/p/openai/files%252Fabc", wantStatus: http.StatusBadRequest},
		{name: "double-encoded backslash", target: "/p/openai/files%255cabc", wantStatus: http.StatusBadRequest},
		{name: "double-encoded backslash in upper-case hex", target: "/p/openai/files%255Cabc", wantStatus: http.StatusBadRequest},
		{name: "double-encoded dot-dot after v1 alias", target: "/p/openai/v1/%252e%252e/admin", wantStatus: http.StatusBadRequest},
		{name: "encoded backslashes around dot-dot", target: "/p/openai/..%5c..%5cadmin", wantStatus: http.StatusBadRequest},
		{name: "encoded backslash before dot-dot", target: "/p/openai/files%5c..", wantStatus: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mock := &mockProvider{passthroughResponse: okPassthroughResponse()}
			srv := New(mock, &Config{})

			req := httptest.NewRequest(http.MethodGet, tt.target, nil)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)

			require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			if tt.wantStatus != http.StatusOK {
				assert.Contains(t, rec.Body.String(), "invalid_request_error")
				assert.Contains(t, rec.Body.String(), "provider passthrough endpoint cannot contain")
				assert.Nil(t, mock.lastPassthroughReq, "rejected endpoint reached the provider")
				return
			}
			require.NotNil(t, mock.lastPassthroughReq)
			assert.Equal(t, tt.wantEndpoint, mock.lastPassthroughReq.Endpoint)
		})
	}
}

// OpenRouter's native body carries "provider" as a routing object, not the
// gateway's provider name. The model named beside it is still the one the
// upstream runs, so it is checked like any other: a key limited to one model
// keeps working, and cannot reach another by adding the object.
func TestProviderPassthroughRoute_AuthorizesModelBesideProviderRoutingObject(t *testing.T) {
	const routing = `"provider":{"order":["anthropic"],"allow_fallbacks":false,"sort":{"by":"price"}}`
	bodies := []struct {
		name        string
		body        string
		knownLength bool
	}{
		{name: "small body captured inline", body: `{"model":"moonshotai/kimi-k3.1-pro",` + routing + `,"stream":true}`, knownLength: true},
		{name: "routing object first", body: `{` + routing + `,"model":"moonshotai/kimi-k3.1-pro","stream":true}`, knownLength: true},
		{name: "unknown length", body: `{"model":"moonshotai/kimi-k3.1-pro",` + routing + `,"stream":true}`},
		{name: "past the peek limit", body: `{"padding":"` + strings.Repeat("x", 65*1024) + `",` + routing + `,"model":"moonshotai/kimi-k3.1-pro","stream":true}`, knownLength: true},
	}
	denied := core.NewInvalidRequestError("requested model is not available for this API key", nil).WithCode("model_access_denied")
	for _, body := range bodies {
		for _, allowed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/allowed=%t", body.name, allowed), func(t *testing.T) {
				mock := &mockProvider{passthroughResponse: okPassthroughResponse()}
				authorizer := &recordingModelAuthorizer{}
				if !allowed {
					authorizer.err = denied
				}
				srv := New(mock, &Config{ModelAuthorizer: authorizer})
				req := httptest.NewRequest(http.MethodPost, "/p/openrouter/v1/chat/completions", strings.NewReader(body.body))
				if !body.knownLength {
					req.ContentLength = -1
				}
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()

				srv.ServeHTTP(rec, req)

				assert.Equal(t, "moonshotai/kimi-k3.1-pro", authorizer.lastSelector.Model, "the model beside the routing object is the one checked")
				assert.Empty(t, authorizer.lastProvider, "a body that names a model needs no provider-wide grant")
				if !allowed {
					require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
					assert.Nil(t, mock.lastPassthroughReq, "a denied request must not reach the provider")
					return
				}
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.NotNil(t, mock.lastPassthroughReq)
				assert.Equal(t, "moonshotai/kimi-k3.1-pro", mock.lastPassthroughReq.Model)
				assert.True(t, mock.lastPassthroughReq.Stream)
				forwarded, err := io.ReadAll(mock.lastPassthroughReq.Body)
				require.NoError(t, err)
				assert.Equal(t, body.body, string(forwarded))
			})
		}
	}
}

// A model grant for one configured instance must not authorize a native
// submission dispatched to another instance of the same provider type, even
// when the model is registered only under the granted instance.
func TestPassthroughAccessSelectorBindsToDispatchedInstance(t *testing.T) {
	provider := &mockProvider{
		providerTypes: map[string]string{"imagineart_a/flux": "imagineart"},
		providerNames: map[string]string{"imagineart_a/flux": "imagineart_a"},
	}
	selector, ok := passthroughAccessSelector(provider, &core.PassthroughRouteInfo{
		Provider:     "imagineart",
		ProviderName: "imagineart_b",
		Model:        "flux",
	})
	require.True(t, ok)
	assert.Equal(t, "imagineart_b", selector.Provider)
	assert.Equal(t, "flux", selector.Model)
}

// An account-scoped endpoint, such as a job-status read, needs the whole
// provider even when the caller adds a model field to the request: the hint
// is not bound to the job in the path.
func TestValidatePassthroughAccessRequiresProviderForAccountScopedEndpoint(t *testing.T) {
	authorizer := &recordingModelAuthorizer{}
	service := &passthroughService{modelAuthorizer: authorizer}
	err := service.validatePassthroughAccess(t.Context(), &core.PassthroughRouteInfo{
		Provider:               "imagineart",
		ProviderName:           "imagineart_a",
		Model:                  "flux",
		RequiresProviderAccess: true,
	})
	require.NoError(t, err)
	assert.Equal(t, "imagineart_a", authorizer.lastProvider)
	assert.Empty(t, authorizer.lastSelector.Model, "no model check runs for an account-scoped endpoint")
}
