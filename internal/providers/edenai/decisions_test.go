package edenai

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

func TestDecisions(t *testing.T) {
	const body = `{"model":"azure/microsoft-decision-1@eu","input":"Refund please","questions":[{"type":"predicate","name":"refund","instructions":"Refund?"}]}`
	for _, tc := range []struct {
		name     string
		status   int
		answer   string
		wantCost string
	}{
		{"reported", 200, `{"model":"decision-1","answers":{"refund":{"type":"noul","noul":0.9}},"usage":{"input_tokens":20,"output_tokens":2},"cost":0.00001806}`, "0.00001806"},
		{"zero", 200, `{"cost":0}`, "0"},
		{"invalid", 200, `{"cost":-1}`, ""},
		{"nested wins", 200, `{"usage":{"cost":0.1},"cost":0.2}`, "0.1"},
		{"upstream error", 422, `{"error":"unknown decision model"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, tc.status, tc.answer)
			p := newTestProvider("test-key", server.URL+"/v3", server.Client(), llmclient.Hooks{})
			resp, err := p.Decisions(t.Context(), &core.PassthroughRequest{Method: http.MethodPost, Body: io.NopCloser(strings.NewReader(body)), Headers: http.Header{"Content-Type": {"application/json"}}})
			require.NoError(t, err)
			defer resp.Body.Close()
			sent := capture.Last(t)
			assert.Equal(t, "/v3/alpha/decisions", sent.Path)
			assert.Equal(t, "Bearer test-key", sent.Header.Get("Authorization"))
			assert.JSONEq(t, `{"model":"azure/microsoft-decision-1@eu","state":"Refund please","questions":{"refund":{"type":"noul","instructions":"Refund?"}}}`, string(sent.Body))
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.Equal(t, tc.status, resp.StatusCode)
			if tc.status != 200 {
				assert.JSONEq(t, tc.answer, string(got))
				return
			}
			if tc.name == "reported" {
				assert.Contains(t, string(got), `{"name":"refund","type":"predicate","probability":0.9}`)
				assert.Contains(t, string(got), `"total_tokens":22`)
			}
			var translated struct {
				Usage struct {
					Cost json.RawMessage `json:"cost"`
				} `json:"usage"`
			}
			require.NoError(t, json.Unmarshal(got, &translated))
			assert.Equal(t, tc.wantCost, string(translated.Usage.Cost))
		})
	}
}

func TestDecisionsRefuseImages(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{}`)
	p := newTestProvider("test-key", server.URL+"/v3", server.Client(), llmclient.Hooks{})
	const body = `{"model":"jev-latest","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="}]}],"questions":[{"type":"predicate","instructions":"?"}]}`
	_, err := p.Decisions(t.Context(), &core.PassthroughRequest{Body: io.NopCloser(strings.NewReader(body))})
	require.ErrorContains(t, err, "read text only")
	assert.Zero(t, capture.Count())
	assert.False(t, p.DecisionsReadImages())
}
