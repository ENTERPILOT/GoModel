package providers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/modeldata"
)

func newDashboardOverrideRegistry(t *testing.T, withCatalog bool) *ModelRegistry {
	t.Helper()
	registry := NewModelRegistry()
	provider := &registryMockProvider{
		name: "provider-pollinations",
		modelsResponse: &core.ModelsResponse{
			Object: "list",
			Data: []core.Model{
				{ID: "flux", Object: "model", OwnedBy: "pollinations"},
				{ID: "openai", Object: "model", OwnedBy: "pollinations", Metadata: &core.ModelMetadata{
					Modes:      []string{"chat"},
					Categories: []core.ModelCategory{core.CategoryTextGeneration},
				}},
			},
		},
	}
	registry.RegisterProviderWithNameAndType(provider, "pollinations", "openai")
	if withCatalog {
		raw := []byte(`{
			"version": 1,
			"updated_at": "2025-01-01T00:00:00Z",
			"providers": {"openai": {"display_name": "OpenAI", "api_type": "openai", "supported_modes": ["chat"]}},
			"models": {"openai": {"display_name": "Catalog OpenAI", "modes": ["chat"], "capabilities": {"vision": false}}},
			"provider_models": {"openai/openai": {"model_ref": "openai", "enabled": true, "context_window": 128000}}
		}`)
		list, err := modeldata.Parse(raw)
		require.NoError(t, err)
		registry.SetModelList(list, raw)
	}
	require.NoError(t, registry.Initialize(context.Background()))
	return registry
}

func TestSetDashboardMetadataOverrides_AppliesAndReverts(t *testing.T) {
	for _, withCatalog := range []bool{true, false} {
		name := "without catalog"
		if withCatalog {
			name = "with catalog"
		}
		t.Run(name, func(t *testing.T) {
			registry := newDashboardOverrideRegistry(t, withCatalog)

			registry.SetDashboardMetadataOverrides(map[string]map[string]*core.ModelMetadata{
				"pollinations": {
					"flux":   {Categories: []core.ModelCategory{core.CategoryImage}},
					"openai": {ContextWindow: new(32000), Capabilities: map[string]bool{"vision": true}},
				},
			})

			image := registry.ListModelsWithProviderByCategory(core.CategoryImage)
			require.Len(t, image, 1)
			assert.Equal(t, "flux", image[0].Model.ID)

			info := registry.GetModel("pollinations/openai")
			require.NotNil(t, info)
			require.NotNil(t, info.Model.Metadata)
			require.NotNil(t, info.Model.Metadata.ContextWindow)
			assert.Equal(t, 32000, *info.Model.Metadata.ContextWindow)
			assert.True(t, info.Model.Metadata.Capabilities["vision"])
			assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, info.Model.Metadata.Categories)

			registry.SetDashboardMetadataOverrides(nil)

			assert.Empty(t, registry.ListModelsWithProviderByCategory(core.CategoryImage))
			info = registry.GetModel("pollinations/openai")
			require.NotNil(t, info)
			require.NotNil(t, info.Model.Metadata)
			assert.False(t, info.Model.Metadata.Capabilities["vision"])
			if withCatalog {
				require.NotNil(t, info.Model.Metadata.ContextWindow)
				assert.Equal(t, 128000, *info.Model.Metadata.ContextWindow)
			} else {
				assert.Nil(t, info.Model.Metadata.ContextWindow)
			}
		})
	}
}

func TestSetDashboardMetadataOverrides_WinsOverConfigFieldByField(t *testing.T) {
	registry := NewModelRegistry()
	provider := &registryMockProvider{
		name: "provider-local",
		modelsResponse: &core.ModelsResponse{
			Object: "list",
			Data:   []core.Model{{ID: "llava", Object: "model", OwnedBy: "ollama"}},
		},
	}
	registry.RegisterProviderWithNameAndType(provider, "local", "ollama")
	registry.SetProviderMetadataOverrides("local", map[string]*core.ModelMetadata{
		"llava": {ContextWindow: new(4096), MaxOutputTokens: new(1024), Capabilities: map[string]bool{"vision": false}},
	})
	registry.SetDashboardMetadataOverrides(map[string]map[string]*core.ModelMetadata{
		"local": {"llava": {ContextWindow: new(8192), Capabilities: map[string]bool{"vision": true}}},
	})
	require.NoError(t, registry.Initialize(context.Background()))

	meta := registry.GetModel("local/llava").Model.Metadata
	require.NotNil(t, meta)
	assert.Equal(t, 8192, *meta.ContextWindow)
	assert.Equal(t, 1024, *meta.MaxOutputTokens)
	assert.True(t, meta.Capabilities["vision"])

	layers, ok := registry.ModelMetadataLayers("local", "llava")
	require.True(t, ok)
	require.NotNil(t, layers.Dashboard)
	assert.Equal(t, modeldata.MetadataSourceDashboard, layers.Sources["context_window"])
	assert.Equal(t, modeldata.MetadataSourceConfig, layers.Sources["max_output_tokens"])
	assert.Equal(t, modeldata.MetadataSourceDashboard, layers.Sources["capabilities.vision"])
}

func TestSetDashboardMetadataOverrides_DeepClonesInput(t *testing.T) {
	registry := newDashboardOverrideRegistry(t, false)
	input := map[string]map[string]*core.ModelMetadata{
		"pollinations": {"flux": {ContextWindow: new(1000)}},
	}
	registry.SetDashboardMetadataOverrides(input)

	*input["pollinations"]["flux"].ContextWindow = 1

	meta := registry.GetModel("pollinations/flux").Model.Metadata
	require.NotNil(t, meta)
	assert.Equal(t, 1000, *meta.ContextWindow)
}

// A provider refresh enriches the inventory it fetched outside the registry
// lock. A dashboard save landing between that and the publish must not be
// published over: the storage refresh that follows sees an unchanged set and
// would never repair it.
func TestRefreshPublishKeepsOverrideSavedDuringEnrichment(t *testing.T) {
	tests := []struct {
		name  string
		saved map[string]map[string]*core.ModelMetadata
		want  *int
	}{
		{"no save", map[string]map[string]*core.ModelMetadata{"pollinations": {"flux": {ContextWindow: new(1000)}}}, new(1000)},
		{"changed override", map[string]map[string]*core.ModelMetadata{"pollinations": {"flux": {ContextWindow: new(2000)}}}, new(2000)},
		{"removed override", nil, nil},
	}
	for _, withCatalog := range []bool{true, false} {
		for _, tt := range tests {
			name := tt.name + "/without catalog"
			if withCatalog {
				name = tt.name + "/with catalog"
			}
			t.Run(name, func(t *testing.T) {
				registry := newDashboardOverrideRegistry(t, withCatalog)
				registry.SetDashboardMetadataOverrides(map[string]map[string]*core.ModelMetadata{
					"pollinations": {"flux": {ContextWindow: new(1000)}},
				})

				providers, providerTypes, providerNames := registry.snapshotProviders()
				fetched := registry.fetchAllProviderModels(context.Background(), providers, providerTypes, providerNames, nil, nil, 0)
				_, enrichedAt := registry.enrichFetchedProviderModelMaps(providerTypes, fetched.modelsByProvider)

				registry.SetDashboardMetadataOverrides(tt.saved)

				registry.mu.Lock()
				registry.discoveredByProvider = fetched.modelsByProvider
				registry.publishEnrichedInventoryLocked(enrichedAt)
				registry.mu.Unlock()

				info := registry.GetModel("pollinations/flux")
				require.NotNil(t, info)
				if tt.want == nil {
					if info.Model.Metadata != nil {
						assert.Nil(t, info.Model.Metadata.ContextWindow)
					}
					return
				}
				require.NotNil(t, info.Model.Metadata)
				require.NotNil(t, info.Model.Metadata.ContextWindow)
				assert.Equal(t, *tt.want, *info.Model.Metadata.ContextWindow)
			})
		}
	}
}

// Editing a provider rebinds its inventory before the replacement lists its
// models. The rebound models keep their dashboard metadata, so the edit does
// not drop it until the next successful listing.
func TestReplaceProvider_KeepsDashboardMetadataOverrides(t *testing.T) {
	for _, withCatalog := range []bool{true, false} {
		name := "without catalog"
		if withCatalog {
			name = "with catalog"
		}
		t.Run(name, func(t *testing.T) {
			registry := newDashboardOverrideRegistry(t, withCatalog)
			registry.SetDashboardMetadataOverrides(map[string]map[string]*core.ModelMetadata{
				"pollinations": {"flux": {ContextWindow: new(1000)}},
			})

			registry.replaceProvider(&registryMockProvider{name: "replacement"}, "pollinations", "openai", providerSettings{})

			info := registry.GetModel("pollinations/flux")
			require.NotNil(t, info)
			require.NotNil(t, info.Model.Metadata)
			require.NotNil(t, info.Model.Metadata.ContextWindow)
			assert.Equal(t, 1000, *info.Model.Metadata.ContextWindow)
		})
	}
}

// The same race with a config.yaml override: a provider edit that changes the
// config layer during a refresh's enrichment must not be published over.
func TestRefreshPublishKeepsConfigOverrideSetDuringEnrichment(t *testing.T) {
	registry := newDashboardOverrideRegistry(t, false)

	providers, providerTypes, providerNames := registry.snapshotProviders()
	fetched := registry.fetchAllProviderModels(context.Background(), providers, providerTypes, providerNames, nil, nil, 0)
	_, enrichedAt := registry.enrichFetchedProviderModelMaps(providerTypes, fetched.modelsByProvider)

	registry.SetProviderMetadataOverrides("pollinations", map[string]*core.ModelMetadata{
		"flux": {ContextWindow: new(3000)},
	})

	registry.mu.Lock()
	registry.discoveredByProvider = fetched.modelsByProvider
	registry.publishEnrichedInventoryLocked(enrichedAt)
	registry.mu.Unlock()

	info := registry.GetModel("pollinations/flux")
	require.NotNil(t, info)
	require.NotNil(t, info.Model.Metadata)
	require.NotNil(t, info.Model.Metadata.ContextWindow)
	assert.Equal(t, 3000, *info.Model.Metadata.ContextWindow)
}
