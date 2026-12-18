package core

import (
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// "provider" is the gateway's routing hint as a string. OpenRouter reads its
// routing preferences from an object under the same name, which is forwarded
// like any member the gateway does not model.
func TestRequestJSON_ProviderMember(t *testing.T) {
	const routing = `{"order":["anthropic"],"allow_fallbacks":false}`
	tests := []struct {
		name         string
		provider     string
		wantProvider string
		wantRouting  string
		wantErr      string
	}{
		{name: "string is the routing hint", provider: `"openrouter"`, wantProvider: "openrouter"},
		{name: "object is forwarded", provider: routing, wantRouting: routing},
		{name: "null is no hint", provider: `null`},
		{name: "string after an object replaces it", provider: routing + `,"provider":"openrouter"`, wantProvider: "openrouter"},
		{name: "object after a string replaces it", provider: `"openrouter","provider":` + routing, wantRouting: routing},
		{name: "number is rejected", provider: `12`, wantErr: "invalid request body: provider: must be a string"},
		{name: "array is rejected", provider: `["anthropic"]`, wantErr: "invalid request body: provider: must be a string"},
	}
	bodies := map[string]struct {
		body   string
		decode func(t *testing.T, body []byte) (provider string, extra UnknownJSONFields, remarshaled []byte, err error)
	}{
		"chat": {
			body: `{"model":"anthropic/claude-opus-4.6","provider":%s,"messages":[{"role":"user","content":"hi"}]}`,
			decode: func(t *testing.T, body []byte) (string, UnknownJSONFields, []byte, error) {
				var req ChatRequest
				if err := json.Unmarshal(body, &req); err != nil {
					return "", UnknownJSONFields{}, nil, err
				}
				out, err := json.Marshal(req)
				require.NoError(t, err)
				return req.Provider, req.ExtraFields, out, nil
			},
		},
		"responses": {
			body: `{"model":"anthropic/claude-opus-4.6","provider":%s,"input":"hi"}`,
			decode: func(t *testing.T, body []byte) (string, UnknownJSONFields, []byte, error) {
				var req ResponsesRequest
				if err := json.Unmarshal(body, &req); err != nil {
					return "", UnknownJSONFields{}, nil, err
				}
				out, err := json.Marshal(req)
				require.NoError(t, err)
				return req.Provider, req.ExtraFields, out, nil
			},
		},
	}
	for kind, request := range bodies {
		for _, tt := range tests {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				body := []byte(strings.Replace(request.body, "%s", tt.provider, 1))

				provider, extra, remarshaled, err := request.decode(t, body)

				if tt.wantErr != "" {
					require.Error(t, err)
					assert.Equal(t, tt.wantErr, NewInvalidRequestBodyError(body, err).Message)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tt.wantProvider, provider)
				if tt.wantRouting == "" {
					assert.Nil(t, extra.Lookup("provider"))
					return
				}
				assert.JSONEq(t, tt.wantRouting, string(extra.Lookup("provider")))
				assert.JSONEq(t, string(body), string(remarshaled), "the routing object reaches the upstream as sent")
			})
		}
	}
}
