package providers

import (
	"bytes"
	"compress/zlib"
	"io"
	"maps"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

// registryReadSnapshot is an immutable, lock-free view of the routable model
// catalog swapped atomically via ModelRegistry.readSnap whenever models,
// filters, provider registrations, or availability states change.
type registryReadSnapshot struct {
	models           map[string]*ModelInfo
	modelsByProvider map[string]map[string]*ModelInfo
	configuredNames  map[string]struct{}
	qualifiedByName  map[string]core.ModelSelector
	qualifiedByType  map[string]core.ModelSelector
	staleProviders   map[string]bool
}

func (s *registryReadSnapshot) lookup(model string) (*ModelInfo, bool) {
	model = strings.TrimSpace(model)
	providerName, modelID := splitModelSelector(model)
	if providerName != "" {
		if providerModels, ok := s.modelsByProvider[providerName]; ok {
			if info, exists := providerModelInfo(providerModels, modelID, model); exists {
				return info, true
			}
		}
		if _, configured := s.configuredNames[providerName]; configured {
			return nil, false
		}
	}
	info, ok := s.models[model]
	return info, ok
}

func (s *registryReadSnapshot) lookupSelector(selector core.ModelSelector) (*ModelInfo, bool) {
	providerName := strings.TrimSpace(selector.Provider)
	modelID := strings.TrimSpace(selector.Model)
	if providerName == "" || modelID == "" || strings.Contains(providerName, "/") {
		return s.lookup(selector.QualifiedModel())
	}
	if providerModels, ok := s.modelsByProvider[providerName]; ok {
		if info, exists := providerModels[modelID]; exists {
			return info, true
		}
		if info, exists := providerModels[providerName+"/"+modelID]; exists {
			return info, true
		}
	}
	if _, configured := s.configuredNames[providerName]; configured {
		return nil, false
	}
	info, ok := s.models[providerName+"/"+modelID]
	return info, ok
}

// publishReadSnapshotLocked builds and atomically publishes an immutable
// registryReadSnapshot, precomputing ModelRuntimeTraits and normalizing empty
// pricing currencies once on publish. Caller must hold r.mu for writing.
func (r *ModelRegistry) publishReadSnapshotLocked() {
	r.buildSelectorIndexLocked()

	modelsByProvider := make(map[string]map[string]*ModelInfo, len(r.modelsByProvider))
	total := 0
	for providerName, providerModels := range r.modelsByProvider {
		copied := make(map[string]*ModelInfo, len(providerModels))
		for modelID, info := range providerModels {
			if info != nil {
				compilePublishedModelInfo(info, r.providerTypes)
			}
			copied[modelID] = info
		}
		modelsByProvider[providerName] = copied
		total += len(copied)
	}

	models := make(map[string]*ModelInfo, len(r.models))
	maps.Copy(models, r.models)
	for _, info := range models {
		if info != nil {
			compilePublishedModelInfo(info, r.providerTypes)
		}
	}

	configuredNames := make(map[string]struct{}, len(r.providersByName))
	for name := range r.providersByName {
		configuredNames[name] = struct{}{}
	}

	staleProviders := make(map[string]bool, len(r.providerRuntime))
	for name, state := range r.providerRuntime {
		if state.inventoryStale {
			staleProviders[name] = true
		}
	}

	_ = total
	r.readSnap.Store(&registryReadSnapshot{
		models:           models,
		modelsByProvider: modelsByProvider,
		configuredNames:  configuredNames,
		qualifiedByName:  r.qualifiedByName,
		qualifiedByType:  r.qualifiedByType,
		staleProviders:   staleProviders,
	})
}

func compilePublishedModelInfo(info *ModelInfo, providerTypes map[core.Provider]string) {
	pType := info.ProviderType
	if pType == "" && info.Provider != nil {
		pType = providerTypes[info.Provider]
	}
	if meta := info.Model.Metadata; meta != nil && meta.Pricing != nil && strings.TrimSpace(meta.Pricing.Currency) == "" {
		meta.Pricing.Currency = "USD"
	}
	info.Traits = core.CompileModelRuntimeTraits(pType, info.Model.ID, info.Model.Metadata)
}

func compressModelListRaw(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return nil
	}
	var buf bytes.Buffer
	w, err := zlib.NewWriterLevel(&buf, zlib.BestSpeed)
	if err != nil {
		return append([]byte(nil), raw...)
	}
	if _, err := w.Write(raw); err != nil {
		_ = w.Close()
		return append([]byte(nil), raw...)
	}
	if err := w.Close(); err != nil {
		return append([]byte(nil), raw...)
	}
	return buf.Bytes()
}

func decompressModelListRaw(compressed []byte) json.RawMessage {
	if len(compressed) == 0 {
		return nil
	}
	r, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return append(json.RawMessage(nil), compressed...)
	}
	defer func() { _ = r.Close() }()
	raw, err := io.ReadAll(r)
	if err != nil {
		return append(json.RawMessage(nil), compressed...)
	}
	return json.RawMessage(raw)
}

func (r *ModelRegistry) setModelListRawLocked(raw json.RawMessage) {
	r.modelListRawZ = compressModelListRaw(raw)
}

func (r *ModelRegistry) getModelListRawLocked() json.RawMessage {
	return decompressModelListRaw(r.modelListRawZ)
}
