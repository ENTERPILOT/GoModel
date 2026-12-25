package guardrails

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/cohere"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCohereReplayedPlanGuardrail(t *testing.T) {
	const sample = "Sample Person"
	analyzer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/supportedentities" {
			_, _ = io.WriteString(w, `["PERSON"]`)
			return
		}
		var input struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if at := strings.Index(input.Text, sample); at >= 0 {
			_ = json.NewEncoder(w).Encode([]map[string]any{{"entity_type": "PERSON", "start": at, "end": at + len(sample), "score": 1}})
		} else {
			_, _ = io.WriteString(w, "[]")
		}
	}))
	defer analyzer.Close()

	for _, tc := range []struct {
		name, action, plan, want string
		blocked                  bool
	}{
		{"anonymize", "anonymize", "Ask Sample Person.", "Ask <PERSON_1>.", false},
		{"block", "block", "Ask Sample Person.", "", true},
		{"allow", "block", "Look up the weather.", "Look up the weather.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{"id":"answer","finish_reason":"COMPLETE","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]},"usage":{}}`)
			streamServer, streamCapture := providertest.SSEServer(t, "data: {\"type\":\"message-start\",\"id\":\"answer\"}\n\ndata: {\"type\":\"content-delta\",\"delta\":{\"message\":{\"content\":{\"text\":\"ok\"}}}}\n\ndata: {\"type\":\"message-end\",\"delta\":{\"finish_reason\":\"COMPLETE\"}}\n\n")
			service := newService(t, newTestStore(Definition{Name: "privacy", Type: "presidio", Config: rawConfig(t, map[string]any{"analyzer_url": analyzer.URL, "roles": []string{"assistant"}, "action": tc.action, "entities": []string{"PERSON"}})}), nil)
			t.Cleanup(func() { _ = service.Close(context.Background()) })
			patcher := NewWorkflowRequestPatcher(staticChains{chainsFor(t, service, StepReference{Ref: "privacy", Step: 1})})
			plan, err := json.Marshal(tc.plan)
			require.NoError(t, err)
			req := decodeChatRequest(t, `{"model":"command-a-03-2025","messages":[{"role":"user","content":"Hello"},{"role":"assistant","content":null,"tool_plan":`+string(plan)+`,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call-1","content":"ok"}]}`)
			ctx := context.Background()
			patched, err := patcher.PatchChatRequest(ctx, req)
			if tc.blocked {
				var gatewayErr *core.GatewayError
				require.ErrorAs(t, err, &gatewayErr)
				require.NotNil(t, gatewayErr.Code)
				assert.Equal(t, "presidio_pii", *gatewayErr.Code)
				require.Nil(t, patched)
				assert.Zero(t, capture.Count())
				assert.Zero(t, streamCapture.Count())
				return
			}
			require.NoError(t, err)
			opts := providertest.Options(llmclient.Hooks{})
			opts.HTTPClient = server.Client()
			provider := cohere.New(providers.ProviderConfig{APIKey: "test", BaseURL: server.URL}, opts)
			_, err = provider.ChatCompletion(ctx, patched)
			require.NoError(t, err)
			assert.Equal(t, tc.want, capture.Last(t).JSON(t)["messages"].([]any)[1].(map[string]any)["tool_plan"])
			opts.HTTPClient = streamServer.Client()
			provider = cohere.New(providers.ProviderConfig{APIKey: "test", BaseURL: streamServer.URL}, opts)
			stream, err := provider.StreamChatCompletion(ctx, patched)
			require.NoError(t, err)
			defer func() { _ = stream.Close() }()
			_, err = io.ReadAll(stream)
			require.NoError(t, err)
			assert.Equal(t, tc.want, streamCapture.Last(t).JSON(t)["messages"].([]any)[1].(map[string]any)["tool_plan"])
			assert.Equal(t, string(plan), string(req.Messages[1].ExtraFields.Lookup("tool_plan")), "original remains unchanged")
		})
	}
}
