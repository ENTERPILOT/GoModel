package iteracompute

import (
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPassthroughSemanticEnricher(t *testing.T) {
	assert.Equal(t, "iteracompute", passthroughSemanticEnricher.ProviderType())

	tests := []struct {
		name               string
		info               *core.PassthroughRouteInfo
		wantOperation      string
		wantGenAIOperation string
		wantRequestLogPath string
	}{
		{
			name:               "chat completions",
			info:               &core.PassthroughRouteInfo{Provider: "iteracompute", RawEndpoint: "v1/chat/completions", NormalizedEndpoint: "chat/completions"},
			wantOperation:      "iteracompute.chat_completions",
			wantGenAIOperation: "chat",
			wantRequestLogPath: "/v1/chat/completions",
		},
		{
			name:               "responses",
			info:               &core.PassthroughRouteInfo{Provider: "iteracompute", RawEndpoint: "v1/responses", NormalizedEndpoint: "responses"},
			wantOperation:      "iteracompute.responses",
			wantGenAIOperation: "chat",
			wantRequestLogPath: "/v1/responses",
		},
		{
			name:               "unmapped fallback",
			info:               &core.PassthroughRouteInfo{Provider: "iteracompute", RawEndpoint: "v1/models", NormalizedEndpoint: "models"},
			wantOperation:      "",
			wantGenAIOperation: "",
			wantRequestLogPath: "/p/iteracompute/models",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := passthroughSemanticEnricher.Enrich(nil, nil, tt.info)
			require.NotNil(t, got)
			assert.Equal(t, tt.wantOperation, got.SemanticOperation)
			assert.Equal(t, tt.wantGenAIOperation, got.GenAIOperation)
			assert.Equal(t, tt.wantRequestLogPath, got.RequestLogPath)
		})
	}
}
