package providers

import (
	"context"
	"fmt"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
)

// buildBenchRegistry creates a registry holding exactly totalModels models,
// distributed round-robin across providersN providers, mirroring a realistic
// multi-provider catalog. Model IDs are globally unique (model-<i>) so the count
// is exact regardless of how it divides across providers.
func buildBenchRegistry(providersN, totalModels int) *ModelRegistry {
	provs := make([]*mockProvider, providersN)
	for p := range provs {
		provs[p] = &mockProvider{name: fmt.Sprintf("prov%d", p)}
	}
	entries := make([]registryModelEntry, 0, totalModels)
	for i := range totalModels {
		p := i % providersN
		entries = append(entries, registryModelEntry{
			provider:     provs[p],
			providerName: provs[p].name,
			providerType: provs[p].name,
			modelID:      fmt.Sprintf("model-%d", i),
		})
	}
	return newTestRegistryWithModels(entries...)
}

// benchSelector returns a "<provider>/<model>" selector that exists in a registry
// built by buildBenchRegistry(providersN, totalModels), picking a mid-catalog
// model. Position is irrelevant to the O(1) index but the model must exist.
func benchSelector(providersN, totalModels int) string {
	mid := totalModels / 2
	return fmt.Sprintf("prov%d/model-%d", mid%providersN, mid)
}

// BenchmarkResolvePerRequest simulates the resolution calls a single chat
// request makes through the Router against a populated catalog: ResolveModel +
// Supports + GetProviderType + GetProviderName (the ~per-request fan-out).
func BenchmarkResolvePerRequest(b *testing.B) {
	for _, n := range []int{50, 300, 1000} {
		b.Run(fmt.Sprintf("models=%d", n), func(b *testing.B) {
			reg := buildBenchRegistry(6, n)
			router, err := NewRouter(reg)
			if err != nil {
				b.Fatalf("NewRouter: %v", err)
			}
			// A mid-catalog qualified selector, the common production case.
			sel := benchSelector(6, n)

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				requested := core.NewRequestedModelSelector(sel, "")
				if _, _, err := router.ResolveModel(requested); err != nil {
					b.Fatalf("ResolveModel: %v", err)
				}
				_ = router.Supports(sel)
				_ = router.GetProviderType(sel)
				_ = router.GetProviderName(sel)
			}
		})
	}
}

// BenchmarkRouterChatCompletion measures a full Router.ChatCompletion dispatch
// against a populated catalog with an in-memory provider, so the number of
// registry lock acquisitions per request shows up in ns/op.
func BenchmarkRouterChatCompletion(b *testing.B) {
	for _, n := range []int{50, 1000} {
		b.Run(fmt.Sprintf("models=%d", n), func(b *testing.B) {
			reg := buildBenchRegistry(6, n)
			router, err := NewRouter(reg)
			if err != nil {
				b.Fatalf("NewRouter: %v", err)
			}
			ctx := context.Background()
			req := &core.ChatRequest{
				Model:    benchSelector(6, n),
				Messages: []core.Message{{Role: "user", Content: "hello"}},
			}

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := router.ChatCompletion(ctx, req); err != nil {
					b.Fatalf("ChatCompletion: %v", err)
				}
			}
		})
	}
}

// BenchmarkListModelsWithProvider isolates the full-catalog defensive copy.
func BenchmarkListModelsWithProvider(b *testing.B) {
	for _, n := range []int{50, 300, 1000} {
		b.Run(fmt.Sprintf("models=%d", n), func(b *testing.B) {
			reg := buildBenchRegistry(6, n)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = reg.ListModelsWithProvider()
			}
		})
	}
}

// buildSlashBenchRegistry creates an aggregator-style registry: totalModels
// models spread round-robin across providersN providers, every model ID
// slash-shaped ("vendor<v>/model-<i>"). Each provider is registered once, so
// provider lookups cost what they do in production.
func buildSlashBenchRegistry(providersN, vendorsN, totalModels int) *ModelRegistry {
	registry := NewModelRegistry()
	provs := make([]*mockProvider, providersN)
	for p := range provs {
		provs[p] = &mockProvider{name: fmt.Sprintf("prov%d", p)}
		registry.RegisterProviderWithNameAndType(provs[p], provs[p].name, provs[p].name)
		registry.discoveredByProvider[provs[p].name] = make(map[string]*ModelInfo)
	}
	for i := range totalModels {
		p := provs[i%providersN]
		id := fmt.Sprintf("vendor%d/model-%d", i%vendorsN, i)
		registry.discoveredByProvider[p.name][id] = &ModelInfo{
			Model:        core.Model{ID: id, Object: "model"},
			Provider:     p,
			ProviderName: p.name,
			ProviderType: p.name,
		}
	}
	registry.publishFilteredInventoryLocked()
	registry.invalidateSortedCaches()
	return registry
}

// BenchmarkResolveSlashModelID measures ResolveModel for a request that names
// a slash-shaped model ID without a provider prefix ("vendor/model"). "owned"
// is a model the catalog lists; "unknown" is one it does not (typos, probing).
func BenchmarkResolveSlashModelID(b *testing.B) {
	const providersN, vendorsN = 6, 20
	for _, n := range []int{1000, 5000} {
		router, err := NewRouter(buildSlashBenchRegistry(providersN, vendorsN, n))
		if err != nil {
			b.Fatalf("NewRouter: %v", err)
		}
		mid := n / 2
		cases := []struct {
			name, model string
			wantChanged bool
		}{
			{name: "owned", model: fmt.Sprintf("vendor%d/model-%d", mid%vendorsN, mid), wantChanged: true},
			{name: "unknown", model: "vendor0/missing"},
		}
		for _, tc := range cases {
			b.Run(fmt.Sprintf("%s/models=%d", tc.name, n), func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					_, changed, err := router.ResolveModel(core.NewRequestedModelSelector(tc.model, ""))
					if err != nil || changed != tc.wantChanged {
						b.Fatalf("ResolveModel(%q) changed=%v err=%v", tc.model, changed, err)
					}
				}
			})
		}
	}
}
