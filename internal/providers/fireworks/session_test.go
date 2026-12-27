package fireworks

import (
	"context"
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatCompletion_SessionAffinityHeader(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
	provider := newTestProvider("test-api-key", server.URL, nil, llmclient.Hooks{})
	req := &core.ChatRequest{
		Model:    "accounts/fireworks/models/glm-5p2",
		Messages: []core.Message{{Role: "user", Content: "hi"}},
	}

	ctx := core.WithSessionID(context.Background(), "session-123")
	_, err := provider.ChatCompletion(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, "session-123", capture.Last(t).Header.Get(sessionHeader))

	_, err = provider.ChatCompletion(context.Background(), req)
	require.NoError(t, err)
	assert.Empty(t, capture.Last(t).Header.Get(sessionHeader))
}
