package aimlapi

import (
	"context"
	"net/http"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

// Catalog entry types this adapter can serve. AI/ML API lists every model it
// hosts under /models (image, video, audio, realtime, ...), tagging each entry
// with the API it is called through.
const (
	typeChatCompletions = "openai/chat-completions"
	typeEmbeddings      = "openai/embeddings"
)

type modelsResponse struct {
	Data []modelInfo `json:"data"`
}

type modelInfo struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Info struct {
		Name          string `json:"name"`
		Developer     string `json:"developer"`
		Description   string `json:"description"`
		ContextLength int    `json:"contextLength"`
		OutputMax     int    `json:"outputMax"`
	} `json:"info"`
}

// ListModels fetches AI/ML API's live /models catalog and keeps the entries
// served through chat completions or embeddings. Image, video, audio,
// realtime and other entries are skipped.
func (p *Provider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var upstream modelsResponse
	if err := p.Do(ctx, llmclient.Request{
		Method:   http.MethodGet,
		Endpoint: "/models",
	}, &upstream); err != nil {
		return nil, err
	}
	return providers.ModelList(upstream.Data, modelInfo.toCore), nil
}

func (m modelInfo) toCore() core.Model {
	id := strings.TrimSpace(m.ID)
	if id == "" {
		return core.Model{}
	}
	// An entry without a type is kept with no modes rather than guessed at;
	// a typed entry outside chat and embeddings is dropped.
	var modes []string
	switch strings.TrimSpace(m.Type) {
	case "":
	case typeChatCompletions:
		modes = []string{"chat", "responses"}
	case typeEmbeddings:
		modes = []string{"embedding"}
	default:
		return core.Model{}
	}
	metadata := &core.ModelMetadata{
		DisplayName: strings.TrimSpace(m.Info.Name),
		Description: strings.TrimSpace(m.Info.Description),
	}
	if len(modes) > 0 {
		metadata.Modes = modes
		metadata.Categories = core.CategoriesForModes(modes)
	}
	if m.Info.ContextLength > 0 {
		metadata.ContextWindow = new(m.Info.ContextLength)
	}
	if m.Info.OutputMax > 0 {
		metadata.MaxOutputTokens = new(m.Info.OutputMax)
	}
	ownedBy := strings.TrimSpace(m.Info.Developer)
	if ownedBy == "" {
		ownedBy = "aimlapi"
	}
	return core.Model{
		ID:       id,
		Object:   "model",
		OwnedBy:  ownedBy,
		Metadata: metadata,
	}
}
