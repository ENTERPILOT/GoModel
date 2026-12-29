package cortecs

import (
	"context"
	"net/http"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListModels_CollectsTagsAndPreservesMetadata(t *testing.T) {
	server, capture := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("tag") {
		case "":
			_, _ = w.Write([]byte(`{"object":"list","data":[
				{"id":"   "},
				{"id":"gpt-oss-120b","object":"model","owned_by":"OpenAI","created":10,
				 "description":"Open model",
				 "pricing":{"currency":"USD","input_token":0.2,"output_token":0.8,"cache_read_cost":0.04,"cache_write_cost":0.25},
				 "context_size":131072,"max_output_tokens":32768,
				 "tags":["Instruct","Tools","Reasoning","Vision"],
				 "input_modalities":["text","image"],
				 "supported_features":["json_mode","reasoning","tools"]}
			]}`))
		case "Embedding":
			_, _ = w.Write([]byte(`{"object":"list","data":[
				{"id":"bge-m3","object":"model","owned_by":"BAAI","created":11,
				 "pricing":{"currency":"USD","input_token":0.03,"output_token":0},
				 "context_size":8192,"tags":["Embedding"],"input_modalities":["text"],"output_modalities":["embeddings"]}
			]}`))
		case "Image-Gen":
			_, _ = w.Write([]byte(`{"object":"list","data":[
				{"id":"gemini-2.5-flash-image","object":"model","owned_by":"Google","created":12,
				 "pricing":{"currency":"USD","input_token":0.3,"output_cost_per_image":0.04},
				 "tags":["Image-Gen"],"input_modalities":["text","image"],"output_modalities":["image"]}
			]}`))
		case "Image-Edit":
			_, _ = w.Write([]byte(`{"object":"list","data":[
				{"id":"gemini-2.5-flash-image","object":"model","owned_by":"Google","created":12,
				 "pricing":{"currency":"USD","input_token":0.3,"output_cost_per_image":0.04},
				 "tags":["Image-Edit"],"input_modalities":["text","image"],"output_modalities":["image"]}
			]}`))
		case "Speech":
			_, _ = w.Write([]byte(`{"object":"list","data":[
				{"id":"qwen3-tts-1.7b","object":"model","owned_by":"Alibaba","created":13,
				 "pricing":{"currency":"USD","speech_cost":10},
				 "tags":["Speech"],"input_modalities":["text"],"output_modalities":["audio","speech"]}
			]}`))
		case "Transcription":
			_, _ = w.Write([]byte(`{"object":"list","data":[
				{"id":"whisper-large-v3","object":"model","owned_by":"OpenAI","created":14,
				 "pricing":{"currency":"USD","audio_cost":0.00005},
				 "tags":["Transcription"],"input_modalities":["audio"],"output_modalities":["text","transcription"]}
			]}`))
		default:
			http.Error(w, "unknown tag", http.StatusBadRequest)
		}
	})
	provider := newTestProvider("cortecs-key", server.URL, server.Client(), llmclient.Hooks{})

	resp, err := provider.ListModels(context.Background())
	require.NoError(t, err)

	requests := capture.All()
	require.Len(t, requests, len(modelListTags))
	for i, req := range requests {
		assert.Equal(t, http.MethodGet, req.Method)
		assert.Equal(t, "/models", req.Path)
		assert.Equal(t, "USD", req.Query.Get("currency"))
		assert.Equal(t, "Bearer cortecs-key", req.Header.Get("Authorization"))
		if i == 0 {
			assert.Empty(t, req.Query.Get("tag"))
		}
	}

	require.Len(t, resp.Data, 5, "the image model listed under two tags must be merged once")
	byID := map[string]core.Model{}
	for _, model := range resp.Data {
		byID[model.ID] = model
	}
	require.Len(t, byID, 5)

	chat := byID["gpt-oss-120b"]
	require.NotNil(t, chat.Metadata)
	assert.Equal(t, []string{"chat", "responses"}, chat.Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryTextGeneration}, chat.Metadata.Categories)
	assert.Equal(t, "Open model", chat.Metadata.Description)
	require.NotNil(t, chat.Metadata.ContextWindow)
	assert.Equal(t, 131072, *chat.Metadata.ContextWindow)
	require.NotNil(t, chat.Metadata.MaxOutputTokens)
	assert.Equal(t, 32768, *chat.Metadata.MaxOutputTokens)
	assert.True(t, chat.Metadata.Capabilities["function_calling"])
	assert.True(t, chat.Metadata.Capabilities["reasoning"])
	assert.True(t, chat.Metadata.Capabilities["json_mode"])
	assert.True(t, chat.Metadata.Capabilities["vision"])
	require.NotNil(t, chat.Metadata.Pricing)
	assert.Equal(t, "USD", chat.Metadata.Pricing.Currency)
	require.NotNil(t, chat.Metadata.Pricing.InputPerMtok)
	assert.Equal(t, 0.2, *chat.Metadata.Pricing.InputPerMtok)
	require.NotNil(t, chat.Metadata.Pricing.OutputPerMtok)
	assert.Equal(t, 0.8, *chat.Metadata.Pricing.OutputPerMtok)
	require.NotNil(t, chat.Metadata.Pricing.CachedInputPerMtok)
	assert.Equal(t, 0.04, *chat.Metadata.Pricing.CachedInputPerMtok)
	require.NotNil(t, chat.Metadata.Pricing.CacheWritePerMtok)
	assert.Equal(t, 0.25, *chat.Metadata.Pricing.CacheWritePerMtok)

	embedding := byID["bge-m3"]
	require.NotNil(t, embedding.Metadata)
	assert.Equal(t, []string{"embedding"}, embedding.Metadata.Modes)
	require.NotNil(t, embedding.Metadata.Pricing)
	require.NotNil(t, embedding.Metadata.Pricing.InputPerMtok)
	assert.Equal(t, 0.03, *embedding.Metadata.Pricing.InputPerMtok)
	require.NotNil(t, embedding.Metadata.Pricing.OutputPerMtok)
	assert.Equal(t, 0.0, *embedding.Metadata.Pricing.OutputPerMtok)

	image := byID["gemini-2.5-flash-image"]
	require.NotNil(t, image.Metadata)
	assert.ElementsMatch(t, []string{"image_generation", "image_edit"}, image.Metadata.Modes)
	require.NotNil(t, image.Metadata.Pricing)
	require.NotNil(t, image.Metadata.Pricing.PerImage)
	assert.Equal(t, 0.04, *image.Metadata.Pricing.PerImage)

	speech := byID["qwen3-tts-1.7b"]
	require.NotNil(t, speech.Metadata)
	assert.Equal(t, []string{"audio_speech"}, speech.Metadata.Modes)
	require.NotNil(t, speech.Metadata.Pricing)
	require.NotNil(t, speech.Metadata.Pricing.PerCharacterInput)
	assert.InDelta(t, 0.00001, *speech.Metadata.Pricing.PerCharacterInput, 1e-12)

	transcription := byID["whisper-large-v3"]
	require.NotNil(t, transcription.Metadata)
	assert.Equal(t, []string{"audio_transcription"}, transcription.Metadata.Modes)
	require.NotNil(t, transcription.Metadata.Pricing)
	require.NotNil(t, transcription.Metadata.Pricing.PerSecondInput)
	assert.Equal(t, 0.00005, *transcription.Metadata.Pricing.PerSecondInput)
}

func TestMergeModel_MergesPricingFields(t *testing.T) {
	dst := &modelInfo{
		ID:      "m",
		Pricing: &modelPricing{Currency: "USD", InputToken: new(0.2), OutputToken: new(0.8)},
	}
	src := modelInfo{
		ID:      "m",
		Pricing: &modelPricing{Currency: "USD", InputToken: new(0.3), CacheReadCost: new(0.04), SpeechCost: new(10.0), OutputCostPerImage: new(0.04)},
	}

	mergeModel(dst, src)

	require.NotNil(t, dst.Pricing)
	require.NotNil(t, dst.Pricing.InputToken)
	assert.Equal(t, 0.2, *dst.Pricing.InputToken)
	require.NotNil(t, dst.Pricing.OutputToken)
	assert.Equal(t, 0.8, *dst.Pricing.OutputToken)
	require.NotNil(t, dst.Pricing.CacheReadCost)
	assert.Equal(t, 0.04, *dst.Pricing.CacheReadCost)
	require.NotNil(t, dst.Pricing.SpeechCost)
	assert.Equal(t, 10.0, *dst.Pricing.SpeechCost)
	require.NotNil(t, dst.Pricing.OutputCostPerImage)
	assert.Equal(t, 0.04, *dst.Pricing.OutputCostPerImage)
}

func TestListModels_DefaultQueryRestoresInstructTag(t *testing.T) {
	server, _ := providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("tag") == "" {
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"untagged-model","object":"model"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	})
	provider := newTestProvider("cortecs-key", server.URL, server.Client(), llmclient.Hooks{})

	resp, err := provider.ListModels(context.Background())
	require.NoError(t, err)
	require.Len(t, resp.Data, 1)
	require.NotNil(t, resp.Data[0].Metadata)
	assert.Equal(t, []string{"chat", "responses"}, resp.Data[0].Metadata.Modes)
}

func TestListModels_ReturnsUpstreamError(t *testing.T) {
	server, _ := providertest.JSONServer(t, http.StatusServiceUnavailable, `{"error":{"message":"catalog unavailable"}}`)
	provider := newTestProvider("cortecs-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.ListModels(context.Background())
	require.Error(t, err)

	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, http.StatusServiceUnavailable, gatewayErr.StatusCode)
}
