package providers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
)

// TestRegistrySelectorLookupMatchesStringLookup pins the selector-keyed fast
// path to the qualified-string lookup it shortcuts: for every selector shape
// (provider bucket hit, raw slash-shaped model ID, unknown model, unknown
// provider, configured provider with a foreign model, empty parts), both
// paths must return the same entry.
func TestRegistrySelectorLookupMatchesStringLookup(t *testing.T) {
	registry := NewModelRegistry()
	registry.RegisterProviderWithNameAndType(&registryMockProvider{
		name: "openai-primary",
		modelsResponse: &core.ModelsResponse{
			Object: "list",
			Data:   []core.Model{{ID: "gpt-4o", Object: "model", OwnedBy: "openai"}},
		},
	}, "openai-primary", "openai")
	registry.RegisterProviderWithNameAndType(&registryMockProvider{
		name: "groq",
		modelsResponse: &core.ModelsResponse{
			Object: "list",
			Data:   []core.Model{{ID: "meta-llama/llama-3-70b", Object: "model", OwnedBy: "meta"}},
		},
	}, "groq", "groq")
	require.NoError(t, registry.Initialize(context.Background()))

	selectors := []core.ModelSelector{
		{Provider: "openai-primary", Model: "gpt-4o"},
		{Provider: "groq", Model: "meta-llama/llama-3-70b"},
		{Provider: "meta-llama", Model: "llama-3-70b"},
		{Provider: "", Model: "gpt-4o"},
		{Provider: "", Model: "meta-llama/llama-3-70b"},
		{Provider: "openai-primary", Model: "missing-model"},
		{Provider: "unknown-provider", Model: "gpt-4o"},
		{Provider: "", Model: "missing"},
		{Provider: "openai-primary", Model: ""},
		{Provider: "", Model: ""},
	}

	for _, selector := range selectors {
		qualified := selector.QualifiedModel()
		t.Run(qualified, func(t *testing.T) {
			assert.Same(t, registry.GetModel(qualified), registry.GetModelForSelector(selector))
		})
	}
}

// catalogScanLookup exposes a registry without its selector indexes, so a
// router built on it resolves through the catalog scan the indexes replace.
type catalogScanLookup struct {
	core.ModelLookup
	registry *ModelRegistry
}

func (l catalogScanLookup) ListModelsWithProvider() []ModelWithProvider {
	return l.registry.ListModelsWithProvider()
}

func (l catalogScanLookup) ProviderNames() []string {
	return l.registry.ProviderNames()
}

func (l catalogScanLookup) ProviderByType(providerType string) core.Provider {
	return l.registry.ProviderByType(providerType)
}

func newSlashModelRegistry() *ModelRegistry {
	openai := &mockProvider{name: "openai"}
	groq := &mockProvider{name: "groq"}
	hub := &mockProvider{name: "hub"}
	hubEU := &mockProvider{name: "hub-eu"}
	entry := func(provider *mockProvider, providerType, modelID string) registryModelEntry {
		return registryModelEntry{provider: provider, providerName: provider.name, providerType: providerType, modelID: modelID}
	}
	registry := newTestRegistryWithModels(
		entry(openai, "openai", "gpt-4o"),
		entry(groq, "groq", "qwen/qwen3-32b"),
		entry(groq, "groq", "aggregator/only-groq"),
		entry(groq, "groq", "cached-type/only-groq"),
		entry(hub, "aggregator", "meta-llama/llama-3.3-70b"),
		entry(hub, "aggregator", "aggregator/auto"),
		entry(hub, "aggregator", "openai/o9"),
		entry(hub, "aggregator", "hub/free"),
		entry(hubEU, "aggregator", "meta-llama/llama-3.3-70b"),
		entry(hubEU, "aggregator", "aggregator/auto"),
	)

	// A provider registered without a type whose models carry one, as a cache
	// restore produces: only the models know "cached-type" is a provider type.
	legacy := &mockProvider{name: "legacy"}
	registry.RegisterProviderWithNameAndType(legacy, "legacy", "")
	registry.discoveredByProvider["legacy"] = map[string]*ModelInfo{
		"legacy-model": {
			Model:        core.Model{ID: "legacy-model", Object: "model"},
			Provider:     legacy,
			ProviderName: "legacy",
			ProviderType: "cached-type",
		},
	}
	registry.publishFilteredInventoryLocked()
	registry.invalidateSortedCaches()
	return registry
}

// TestRouterResolvesSlashModelIDs covers requests whose model ID itself
// contains a slash. The registry answers them from its slash-model index; each
// case must also match the catalog scan that index replaces.
func TestRouterResolvesSlashModelIDs(t *testing.T) {
	registry := newSlashModelRegistry()
	indexed, err := NewRouter(registry)
	require.NoError(t, err)
	require.NotNil(t, indexed.caps.slashModels)
	scanned, err := NewRouter(catalogScanLookup{ModelLookup: registry, registry: registry})
	require.NoError(t, err)
	require.Nil(t, scanned.caps.selectorResolver)
	require.Nil(t, scanned.caps.slashModels)

	tests := []struct {
		name         string
		model        string
		providerHint string
		want         string
		wantChanged  bool
	}{
		{name: "owned by one provider", model: "qwen/qwen3-32b", want: "groq/qwen/qwen3-32b", wantChanged: true},
		{name: "padded", model: "  qwen/qwen3-32b ", want: "groq/qwen/qwen3-32b", wantChanged: true},
		// The winner is the first public selector: "hub-eu/..." sorts before
		// "hub/..." although "hub" sorts before "hub-eu".
		{name: "owned by several providers", model: "meta-llama/llama-3.3-70b", want: "hub-eu/meta-llama/llama-3.3-70b", wantChanged: true},
		{name: "prefix is the owning provider name", model: "hub/free", want: "hub/hub/free", wantChanged: true},
		{name: "prefix is the owning provider type", model: "aggregator/auto", want: "hub-eu/aggregator/auto", wantChanged: true},
		{name: "prefix is another configured provider name", model: "openai/o9", want: "openai/o9"},
		{name: "prefix is another provider type", model: "aggregator/only-groq", want: "aggregator/only-groq"},
		{name: "prefix is a provider type only models carry", model: "cached-type/only-groq", want: "cached-type/only-groq"},
		{name: "explicit provider owns the model", model: "qwen/qwen3-32b", providerHint: "groq", want: "groq/qwen/qwen3-32b"},
		{name: "explicit provider repeated in the model", model: "hub/free", providerHint: "hub", want: "hub/hub/free", wantChanged: true},
		{name: "explicit provider does not own the model", model: "qwen/qwen3-32b", providerHint: "nobody", want: "nobody/qwen/qwen3-32b"},
		{name: "unknown model", model: "nobody/nothing", want: "nobody/nothing"},
		{name: "unknown model under a known prefix", model: "meta-llama/missing", want: "meta-llama/missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requested := core.NewRequestedModelSelector(tt.model, tt.providerHint)

			selector, changed, err := indexed.ResolveModel(requested)
			require.NoError(t, err)
			assert.Equal(t, tt.want, selector.QualifiedModel())
			assert.Equal(t, tt.wantChanged, changed)

			scanSelector, scanChanged, err := scanned.ResolveModel(requested)
			require.NoError(t, err)
			assert.Equal(t, scanSelector, selector)
			assert.Equal(t, scanChanged, changed)
		})
	}
}

// The slash-model index is rebuilt whenever the catalog changes: a provider
// whose inventory went stale stops winning a shared model ID, and an
// unregistered provider's models stop resolving.
func TestRouterSlashModelIndexFollowsCatalogChanges(t *testing.T) {
	registry := newSlashModelRegistry()
	router, err := NewRouter(registry)
	require.NoError(t, err)
	resolve := func(model string) string {
		selector, _, err := router.ResolveModel(core.NewRequestedModelSelector(model, ""))
		require.NoError(t, err)
		return selector.QualifiedModel()
	}

	require.Equal(t, "hub-eu/meta-llama/llama-3.3-70b", resolve("meta-llama/llama-3.3-70b"))
	require.Equal(t, "groq/qwen/qwen3-32b", resolve("qwen/qwen3-32b"))

	registry.markProviderInventoryStale("hub-eu")
	assert.Equal(t, "hub/meta-llama/llama-3.3-70b", resolve("meta-llama/llama-3.3-70b"))

	registry.UnregisterProvider("groq")
	assert.Equal(t, "qwen/qwen3-32b", resolve("qwen/qwen3-32b"))
}
