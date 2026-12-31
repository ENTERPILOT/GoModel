package sidehop

import (
	"io"
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateBatchCompletesInlineItems(t *testing.T) {
	var uploaded []byte
	server, capture := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/files" {
			_, _ = w.Write([]byte(`{"id":"batch_1","object":"batch","status":"validating"}`))
			return
		}
		file, _, err := r.FormFile("file")
		if assert.NoError(t, err) {
			uploaded, err = io.ReadAll(file)
			assert.NoError(t, err)
		}
		_, _ = w.Write([]byte(`{"id":"file-1","object":"file","purpose":"batch"}`))
	})
	req := &core.BatchRequest{
		Endpoint: "/v1/chat/completions",
		Requests: []core.BatchRequestItem{{CustomID: "a", Body: json.RawMessage(`{"model":"glm-5.4"}`)}},
	}

	_, err := newTestProvider(server.URL).CreateBatch(t.Context(), req)
	require.NoError(t, err)
	assert.JSONEq(t, `{"custom_id":"a","method":"POST","url":"/v1/chat/completions","body":{"model":"glm-5.4"}}`, string(uploaded))
	sent := capture.Last(t).JSON(t)
	assert.Equal(t, "file-1", sent["input_file_id"])
	assert.Equal(t, "/v1/chat/completions", sent["endpoint"])
	assert.Empty(t, req.Requests[0].URL, "the caller's request is not modified")
}

func TestCreateBatchRejectsOtherEndpoints(t *testing.T) {
	tests := []struct {
		name string
		req  *core.BatchRequest
	}{
		{name: "missing request"},
		{name: "batch endpoint", req: &core.BatchRequest{InputFileID: "file-1", Endpoint: "/v1/embeddings"}},
		{name: "item url", req: &core.BatchRequest{
			Endpoint: "/v1/chat/completions",
			Requests: []core.BatchRequestItem{{URL: "/v1/responses", Body: json.RawMessage(`{}`)}},
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server, capture := providertest.JSONServer(t, http.StatusOK, `{}`)
			_, err := newTestProvider(server.URL).CreateBatch(t.Context(), tc.req)
			providertest.AssertUnsupported(t, err)
			assert.Zero(t, capture.Count(), "nothing is sent upstream")
		})
	}
}
