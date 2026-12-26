package imagineart

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

func TestPassthroughSemanticEnricher(t *testing.T) {
	require.NotNil(t, Registration.PassthroughSemanticEnricher)
	assert.Equal(t, "imagineart", passthroughSemanticEnricher.ProviderType())

	tests := map[string]struct {
		operation string
		genAI     string
	}{
		"/image/generate": {"imagineart.image_generate", string(core.OperationImageGenerations)},
		"/video/generate": {"imagineart.video_generate", ""},
		"/models":         {"imagineart.models", ""},
		"/cost":           {"imagineart.cost", ""},
	}
	for endpoint, want := range tests {
		info := passthroughSemanticEnricher.Enrich(nil, nil, &core.PassthroughRouteInfo{
			Provider: "imagineart", RawEndpoint: endpoint, NormalizedEndpoint: endpoint,
		})
		require.NotNil(t, info, "endpoint %q", endpoint)
		assert.Equal(t, want.operation, info.SemanticOperation, "endpoint %q", endpoint)
		assert.Equal(t, want.genAI, info.GenAIOperation, "endpoint %q", endpoint)
		assert.Equal(t, "/p/imagineart"+endpoint, info.RequestLogPath, "endpoint %q", endpoint)
	}
}

// Only the generation submissions act on the model the body names. The
// status read is addressed by job id, so a model field added to it must not
// narrow authorization to a model grant; the catalog and pricing routes are
// account-scoped the same way.
func TestPassthroughSemanticEnricherRequiresProviderAccessOffGeneration(t *testing.T) {
	tests := map[string]bool{
		"/image/generate":               false,
		"/video/generate":               false,
		"/generations/job-1/status":     true,
		"/models":                       true,
		"/cost":                         true,
		"/generations/job-1/status?x=1": true,
	}
	for endpoint, want := range tests {
		info := passthroughSemanticEnricher.Enrich(nil, nil, &core.PassthroughRouteInfo{
			Provider: "imagineart", RawEndpoint: endpoint, NormalizedEndpoint: endpoint, Model: "some-model",
		})
		require.NotNil(t, info, "endpoint %q", endpoint)
		assert.Equal(t, want, info.RequiresProviderAccess, "endpoint %q", endpoint)
	}
}
