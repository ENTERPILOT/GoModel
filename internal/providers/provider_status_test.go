package providers

import (
	"encoding/json"
	"testing"

	"github.com/enterpilot/gomodel/config"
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

func TestSanitizeProviderConfigs_OmitsEmptyModelFilter(t *testing.T) {
	got := SanitizeProviderConfigs(map[string]ProviderConfig{
		"plain": {Type: "openai"},
		"blank": {
			Type:        "openai",
			ModelFilter: config.ModelFilter{Include: []string{"  "}},
		},
		"filtered": {
			Type:        "openrouter",
			ModelFilter: config.ModelFilter{Include: []string{"*:free"}},
		},
	})
	require.Len(t, got, 3)

	byName := make(map[string]SanitizedProviderConfig, len(got))
	for _, provider := range got {
		byName[provider.Name] = provider
	}

	for _, name := range []string{"plain", "blank"} {
		data, err := json.Marshal(byName[name])
		require.NoError(t, err)
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &raw))
		assert.NotContains(t, raw, "model_filter")
	}

	data, err := json.Marshal(byName["filtered"])
	require.NoError(t, err)
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &raw))
	require.Contains(t, raw, "model_filter")
	assert.JSONEq(t, `{"include":["*:free"]}`, string(raw["model_filter"]))
}
