package gemini

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
)

// geminiModel represents a model in Gemini's native API response
type geminiModel struct {
	Name             string   `json:"name"`
	DisplayName      string   `json:"displayName"`
	Description      string   `json:"description"`
	SupportedMethods []string `json:"supportedGenerationMethods"`
	InputTokenLimit  int      `json:"inputTokenLimit"`
	OutputTokenLimit int      `json:"outputTokenLimit"`
	Temperature      *float64 `json:"temperature,omitempty"`
	TopP             *float64 `json:"topP,omitempty"`
	TopK             *int     `json:"topK,omitempty"`
	Thinking         bool     `json:"thinking"`
}

// geminiModelsResponse represents one page of the native Gemini models list.
// The API pages at 50 models by default and hands out nextPageToken until the
// last page, which omits it.
type geminiModelsResponse struct {
	Models          []geminiModel `json:"models"`
	PublisherModels []geminiModel `json:"publisherModels"`
	NextPageToken   string        `json:"nextPageToken"`
}

// maxModelListPages bounds the pagination loop so a server that keeps handing
// out tokens cannot stall discovery. At 50 models a page it covers 1000
// models, far beyond Google's catalog; a listing that still has pages past
// it is reported as an error rather than published incomplete.
const maxModelListPages = 20

func geminiModelSupportedMethods(modelID string, methods []string) (supportsGenerate, supportsEmbed, supportsImage bool) {
	normalized := normalizeGeminiModelID(modelID)
	if isGeminiDecisionModelID(normalized) {
		// A decision model generates nothing, whatever methods it lists.
		return false, false, false
	}
	if len(methods) == 0 {
		isEmbedding := strings.HasPrefix(normalized, "text-embedding-") || strings.HasPrefix(normalized, "gemini-embedding-")
		isGenerate := (strings.HasPrefix(normalized, "gemini-") && !isEmbedding) || strings.HasPrefix(normalized, "gemma-")
		return isGenerate, isEmbedding, strings.HasPrefix(normalized, "imagen-")
	}
	supportsGenerate = slices.Contains(methods, "generateContent") || slices.Contains(methods, "streamGenerateContent")
	// Imagen models list only the predict method; Gemini image models carry
	// generateContent, so their image capability is inferred from the ID.
	supportsImage = (strings.HasPrefix(normalized, "imagen-") && slices.Contains(methods, "predict")) ||
		(supportsGenerate && isGeminiImageModelID(normalized))
	return supportsGenerate, slices.Contains(methods, "embedContent"), supportsImage
}

// isGeminiVideoModel recognizes Google's video generation models: Veo, which
// lists only predictLongRunning (generation is an asynchronous operation), and
// Gemini Omni (gemini-omni-1.2-flash, ...), Veo's replacement on the Gemini
// API. Omni lists generateContent, so it keeps its chat mode, but Google serves
// its video generation through the Interactions API. They are tagged so the
// Models page shows them under Video and the catalog can price them.
func isGeminiVideoModel(modelID string, methods []string) bool {
	normalized := normalizeGeminiModelID(modelID)
	switch {
	case strings.HasPrefix(normalized, "veo-"):
		return len(methods) == 0 || slices.Contains(methods, "predictLongRunning")
	case strings.HasPrefix(normalized, "gemini-omni-"):
		return len(methods) == 0 || slices.Contains(methods, "generateContent")
	}
	return false
}

// isGeminiImageModelID recognizes generateContent models with image output
// (gemini-2.5-flash-image, gemini-2.0-flash-preview-image-generation,
// gemini-3-pro-image-preview, ...) by the -image marker Google uses in their
// IDs, and the Nano Banana line (gemini-nano-banana-2.1, ...) that dropped
// it. This only seeds discovery metadata; registry enrichment overrides it.
func isGeminiImageModelID(normalized string) bool {
	return strings.HasPrefix(normalized, "gemini-") &&
		(strings.Contains(normalized, "-image-") || strings.HasSuffix(normalized, "-image") ||
			strings.Contains(normalized, "nano-banana"))
}

// isGeminiDecisionModelID recognizes the models of Gemini's Decisions API
// (gemini-decision-1), which answer typed questions with probabilities and
// serve no generation method.
func isGeminiDecisionModelID(normalized string) bool {
	return strings.HasPrefix(normalized, "gemini-decision-")
}

// geminiDecisionMetadata describes a decision model. It has no generation
// mode to claim, so like the jev provider's models it is a utility model
// that only the decision endpoints route to. It reads images.
func geminiDecisionMetadata(gm geminiModel) *core.ModelMetadata {
	metadata := &core.ModelMetadata{
		DisplayName:  strings.TrimSpace(gm.DisplayName),
		Description:  strings.TrimSpace(gm.Description),
		Categories:   []core.ModelCategory{core.CategoryUtility},
		Capabilities: map[string]bool{"vision": true},
	}
	if gm.InputTokenLimit > 0 {
		metadata.ContextWindow = new(gm.InputTokenLimit)
	}
	return metadata
}

// geminiDiscoveredMetadata stamps what the native listing says about a model:
// modes/categories from supportedGenerationMethods (so embedding models are
// classified even when the remote model registry has no entry), the display
// name and description, the token limits, and thinking support. Registry
// enrichment merges its entry underneath field by field, and operator config
// on top, so a field the listing reports always wins over the catalog.
func geminiDiscoveredMetadata(gm geminiModel, supportsGenerate, supportsEmbed, supportsImage, supportsVideo bool) *core.ModelMetadata {
	modes := make([]string, 0, 4)
	if supportsGenerate {
		modes = append(modes, "chat")
	}
	if supportsEmbed {
		modes = append(modes, "embedding")
	}
	if supportsImage {
		modes = append(modes, "image_generation")
		if supportsGenerate {
			// Only generateContent image models accept input images to edit;
			// Imagen predict models generate from text alone.
			modes = append(modes, "image_edit")
		}
	}
	if supportsVideo {
		modes = append(modes, "video_generation")
	}
	metadata := &core.ModelMetadata{
		DisplayName: strings.TrimSpace(gm.DisplayName),
		Description: strings.TrimSpace(gm.Description),
	}
	if len(modes) > 0 {
		metadata.Modes = modes
		metadata.Categories = core.CategoriesForModes(modes)
	}
	if gm.InputTokenLimit > 0 {
		metadata.ContextWindow = new(gm.InputTokenLimit)
	}
	// Embedding models report a nominal output limit of 1; only generation
	// models have an output limit worth surfacing.
	if gm.OutputTokenLimit > 0 && supportsGenerate {
		metadata.MaxOutputTokens = new(gm.OutputTokenLimit)
	}
	if gm.Thinking {
		metadata.Capabilities = map[string]bool{"reasoning": true}
	}
	if len(modes) == 0 && metadata.DisplayName == "" && metadata.Description == "" &&
		metadata.ContextWindow == nil && metadata.MaxOutputTokens == nil && metadata.Capabilities == nil {
		return nil
	}
	return metadata
}

// ListModels retrieves the list of available models from Gemini, following
// the native listing's page tokens so models past the first page of 50 are
// not dropped.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	modelsClient := p.modelsClient
	if modelsClient == nil {
		modelsClient = p.nativeClient
	}
	rawResp, err := modelsClient.DoRaw(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: "/models",
	})
	if err != nil {
		return nil, err
	}

	now := time.Now().Unix()

	// Preferred path: native Gemini models response.
	// If the payload contains an explicit "models" field with an empty array,
	// return an empty list instead of falling through to fallback parsing.
	var nativeProbe struct {
		Models          json.RawMessage `json:"models"`
		PublisherModels json.RawMessage `json:"publisherModels"`
	}
	if err := json.Unmarshal(rawResp.Body, &nativeProbe); err == nil && (nativeProbe.Models != nil || nativeProbe.PublisherModels != nil) {
		var geminiResp geminiModelsResponse
		if err := json.Unmarshal(rawResp.Body, &geminiResp); err != nil {
			return nil, core.NewProviderError(p.responseProviderName(), http.StatusBadGateway, "failed to parse native Gemini models response", err)
		}
		modelEntries := append(geminiResp.Models, geminiResp.PublisherModels...)
		// The first page decides the response shape; later pages are native
		// by construction, so they are fetched and appended here. A partial
		// catalog would hide models with nothing to explain why, so a token
		// that repeats or outlives the page cap fails the listing instead.
		seen := map[string]struct{}{}
		token := geminiResp.NextPageToken
		for page := 1; token != "" && page < maxModelListPages; page++ {
			if _, dup := seen[token]; dup {
				return nil, core.NewProviderError(p.responseProviderName(), http.StatusBadGateway, "Gemini models listing repeated page token "+token, nil)
			}
			seen[token] = struct{}{}
			var next geminiModelsResponse
			if err := modelsClient.Do(ctx, llmclient.Request{
				Method:   http.MethodGet,
				Endpoint: "/models?pageToken=" + url.QueryEscape(token),
			}, &next); err != nil {
				return nil, err
			}
			modelEntries = append(modelEntries, next.Models...)
			modelEntries = append(modelEntries, next.PublisherModels...)
			token = next.NextPageToken
		}
		if token != "" {
			return nil, core.NewProviderError(p.responseProviderName(), http.StatusBadGateway, fmt.Sprintf("Gemini models listing did not end within %d pages", maxModelListPages), nil)
		}
		if len(modelEntries) == 0 {
			return &core.ModelsResponse{
				Object: "list",
				Data:   []core.Model{},
			}, nil
		}

		models := make([]core.Model, 0, len(modelEntries))

		for _, gm := range modelEntries {
			modelID := displayModelIDFromGemini(gm.Name, p.backend)

			supportsGenerate, supportsEmbed, supportsImage := geminiModelSupportedMethods(modelID, gm.SupportedMethods)
			supportsVideo := isGeminiVideoModel(modelID, gm.SupportedMethods)

			// Live Translate models list only the Live API method and are
			// served as realtime translation sessions, on the AI Studio backend
			// only. Other Live models are not listed: the gateway has no
			// session type for them.
			supportsLiveTranslate := p.backend != geminiBackendVertex && isLiveTranslateModel(modelID) &&
				slices.Contains(gm.SupportedMethods, "bidiGenerateContent")

			// Decision models answer the Decisions API, which only the Gemini
			// API serves.
			if isGeminiDecisionModelID(normalizeGeminiModelID(modelID)) {
				if p.backend != geminiBackendVertex {
					models = append(models, core.Model{ID: modelID, Object: "model", OwnedBy: "google", Created: now, Metadata: geminiDecisionMetadata(gm)})
				}
				continue
			}

			if (supportsGenerate || supportsEmbed || supportsImage || supportsVideo || supportsLiveTranslate) && isGeminiExposedModel(modelID) {
				models = append(models, core.Model{
					ID:       modelID,
					Object:   "model",
					OwnedBy:  "google",
					Created:  now,
					Metadata: geminiDiscoveredMetadata(gm, supportsGenerate, supportsEmbed, supportsImage, supportsVideo),
				})
			}
		}

		return &core.ModelsResponse{
			Object: "list",
			Data:   models,
		}, nil
	}

	// Fallback path: OpenAI-compatible models list.
	var openAIResp core.ModelsResponse
	if err := json.Unmarshal(rawResp.Body, &openAIResp); err == nil && openAIResp.Object == "list" {
		models := make([]core.Model, 0, len(openAIResp.Data))
		for _, m := range openAIResp.Data {
			modelID := displayModelIDFromGemini(m.ID, p.backend)
			isOpenAICompatModel := isGeminiExposedModel(modelID)
			if !isOpenAICompatModel {
				continue
			}
			model := core.Model{ID: modelID, Object: "model", OwnedBy: "google", Created: now}
			if isGeminiDecisionModelID(normalizeGeminiModelID(modelID)) {
				if p.backend == geminiBackendVertex {
					continue
				}
				model.Metadata = geminiDecisionMetadata(geminiModel{})
			}
			models = append(models, model)
		}
		return &core.ModelsResponse{
			Object: "list",
			Data:   models,
		}, nil
	}

	responsePreview := string(rawResp.Body)
	if len(responsePreview) > 512 {
		responsePreview = responsePreview[:512] + "...(truncated)"
	}
	return nil, core.NewProviderError(p.responseProviderName(), http.StatusBadGateway, "unexpected Gemini models response format", fmt.Errorf("models response body: %s", responsePreview))
}
