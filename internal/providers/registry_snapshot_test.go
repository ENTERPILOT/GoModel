package providers

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
)

func TestRegistrySnapshot_ConcurrentRepublishDoesNotRaceReaders(t *testing.T) {
	registry := NewModelRegistry()
	price := 1.0
	registry.mu.Lock()
	registry.discoveredByProvider["openai"] = map[string]*ModelInfo{
		"gpt-5.5": {
			ProviderName: "openai",
			ProviderType: "openai",
			Model: core.Model{
				ID: "gpt-5.5",
				Metadata: &core.ModelMetadata{
					Pricing: &core.ModelPricing{InputPerMtok: &price},
				},
			},
		},
	}
	registry.publishFilteredInventoryLocked()
	registry.invalidateSortedCaches()
	registry.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 200 {
			info := registry.GetModel("gpt-5.5")
			if info != nil {
				assert.Equal(t, core.ThinkingDefaultOn, info.Traits.ThinkingMode)
				if info.Model.Metadata != nil && info.Model.Metadata.Pricing != nil {
					assert.Equal(t, "USD", info.Model.Metadata.Pricing.Currency)
				}
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := range 200 {
			if i%2 == 0 {
				registry.SetProviderModelFilter("openai", config.ModelFilter{Include: []string{"gpt-*"}})
			} else {
				registry.SetProviderModelFilter("openai", config.ModelFilter{})
			}
		}
	}()
	wg.Wait()

	info := registry.GetModel("gpt-5.5")
	require.NotNil(t, info)
	require.NotNil(t, info.Model.Metadata)
	require.NotNil(t, info.Model.Metadata.Pricing)
	assert.Equal(t, "USD", info.Model.Metadata.Pricing.Currency)
}
