package providers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizeProviderConfigs_TrimsModelsAndDropsEmpty(t *testing.T) {
	got := SanitizeProviderConfigs(map[string]ProviderConfig{
		"openai": {
			Type:   "openai",
			Models: []string{" gpt-4o ", "", "   ", "gpt-4o-mini"},
		},
	})
	require.Len(t, got, 1)
	assert.Equal(t, []string{"gpt-4o", "gpt-4o-mini"}, got[0].Models)
}
