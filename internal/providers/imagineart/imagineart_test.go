package imagineart

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

func TestCreateImageSubmitsAndPolls(t *testing.T) {
	var polls atomic.Int32
	server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/image/generate": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"success","data":{"id":"gen_1","status":"pending"}}`)
		},
		"/generations/gen_1/status": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if polls.Add(1) == 1 {
				_, _ = io.WriteString(w, `{"status":"success","data":{"id":"gen_1","status":"processing"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"status":"success","data":{"id":"gen_1","status":"completed","images":[{"url":"https://cdn.example.com/a.png"}]}}`)
		},
	})
	provider := newTestProvider("test-key", server.URL, server.Client(), llmclient.Hooks{})

	resp, err := provider.CreateImage(context.Background(), &core.ImageGenerationRequest{
		Model:  "imagineart-2.0",
		Prompt: "a red convertible",
		Size:   "1792x1024",
	})
	require.NoError(t, err)
	require.Len(t, resp.Data, 1)
	assert.Equal(t, "https://cdn.example.com/a.png", resp.Data[0].URL)

	requests := capture.All()
	require.Len(t, requests, 3)
	assert.Equal(t, "Bearer test-key", requests[0].Header.Get("Authorization"))
	sent := requests[0].JSON(t)
	assert.Equal(t, "imagineart-2.0", sent["model"])
	input, ok := sent["input"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "a red convertible", input["prompt"])
	assert.Equal(t, "16:9", input["aspect_ratio"])
}

func TestCreateImageForwardsNativeInputFields(t *testing.T) {
	server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/image/generate": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":{"id":"gen_2","status":"completed","images":[{"url":"https://cdn.example.com/b.png"}]}}`)
		},
	})
	provider := newTestProvider("test-key", server.URL, server.Client(), llmclient.Hooks{})

	var req core.ImageGenerationRequest
	require.NoError(t, req.UnmarshalJSON([]byte(
		`{"model":"imagineart-1.5-pro","prompt":"poster","aspect_ratio":"4:5","style":"vivid"}`)))
	_, err := provider.CreateImage(context.Background(), &req)
	require.NoError(t, err)

	input, ok := capture.Last(t).JSON(t)["input"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "4:5", input["aspect_ratio"])
	assert.Equal(t, "vivid", input["style"])
}

func TestCreateImageFailedJob(t *testing.T) {
	server, _ := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/image/generate": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":{"id":"gen_3","status":"failed","error":{"message":"prompt rejected"}}}`)
		},
	})
	provider := newTestProvider("test-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.CreateImage(context.Background(), &core.ImageGenerationRequest{
		Model: "imagineart-2.0", Prompt: "x",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "prompt rejected")
}

func TestCreateImageRejectsUnsupportedOptions(t *testing.T) {
	provider := newTestProvider("test-key", "http://127.0.0.1:1", http.DefaultClient, llmclient.Hooks{})

	_, err := provider.CreateImage(context.Background(), &core.ImageGenerationRequest{
		Model: "imagineart-2.0", Prompt: "x", ResponseFormat: "b64_json",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "url response format")

	_, err = provider.CreateImage(context.Background(), &core.ImageGenerationRequest{
		Model: "imagineart-2.0", Prompt: "x", Quality: "high",
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "quality")
}

func TestListModels(t *testing.T) {
	server, _ := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/models": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":[
				{"id":"imagineart-2.0","type":"image","name":"ImagineArt 2.0","maker":"ImagineArt","description":"Image generation"},
				{"id":"imagineart-frame-1.0","type":"video","name":"Frame 1.0","maker":"ImagineArt","description":"Avatar video"}
			]}`)
		},
	})
	provider := newTestProvider("test-key", server.URL, server.Client(), llmclient.Hooks{})

	resp, err := provider.ListModels(context.Background())
	require.NoError(t, err)
	require.Len(t, resp.Data, 2)
	assert.Equal(t, "imagineart-2.0", resp.Data[0].ID)
	require.NotNil(t, resp.Data[0].Metadata)
	assert.Equal(t, []string{"image_generation"}, resp.Data[0].Metadata.Modes)
	assert.Equal(t, "imagineart-frame-1.0", resp.Data[1].ID)
	require.NotNil(t, resp.Data[1].Metadata)
	assert.Empty(t, resp.Data[1].Metadata.Modes)
	assert.Equal(t, []core.ModelCategory{core.CategoryVideo}, resp.Data[1].Metadata.Categories)
}

func TestUnsupportedCapabilities_ReturnInvalidRequestErrors(t *testing.T) {
	provider := newTestProvider("test-key", "http://127.0.0.1:1", http.DefaultClient, llmclient.Hooks{})
	ctx := context.Background()

	_, err := provider.ChatCompletion(ctx, &core.ChatRequest{})
	providertest.AssertUnsupported(t, err)
	_, err = provider.StreamChatCompletion(ctx, &core.ChatRequest{})
	providertest.AssertUnsupported(t, err)
	_, err = provider.Responses(ctx, &core.ResponsesRequest{})
	providertest.AssertUnsupported(t, err)
	_, err = provider.StreamResponses(ctx, &core.ResponsesRequest{})
	providertest.AssertUnsupported(t, err)
	_, err = provider.Embeddings(ctx, &core.EmbeddingRequest{})
	providertest.AssertUnsupported(t, err)
}

func TestAspectRatioForSize(t *testing.T) {
	assert.Equal(t, "", aspectRatioForSize(""))
	assert.Equal(t, "", aspectRatioForSize("auto"))
	assert.Equal(t, "3:4", aspectRatioForSize("4:5"), "4:5 is rejected by some models, so size translation stays in the shared set")
	assert.Equal(t, "16:9", aspectRatioForSize("2560x1080"), "21:9 is rejected by some models")
	assert.Equal(t, "3:4", aspectRatioForSize("1024x1280"))
	assert.Equal(t, "1:1", aspectRatioForSize("1024x1024"))
	assert.Equal(t, "16:9", aspectRatioForSize("1792x1024"))
	assert.Equal(t, "9:16", aspectRatioForSize("1024x1792"))
	assert.Equal(t, "", aspectRatioForSize("wide"))
}

// A job's submission and polls must stay on one account's key even when
// several keys rotate; rotation spreads independent jobs instead.
func TestCreateImagePinsOneKeyPerJob(t *testing.T) {
	var jobs atomic.Int32
	server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/image/generate": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"success","data":{"id":"gen_`+string(rune('0'+jobs.Add(1)))+`","status":"pending"}}`)
		},
		"/generations/gen_1/status": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":{"id":"gen_1","status":"completed","images":[{"url":"https://cdn.example.com/1.png"}]}}`)
		},
		"/generations/gen_2/status": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":{"id":"gen_2","status":"completed","images":[{"url":"https://cdn.example.com/2.png"}]}}`)
		},
	})
	provider := newTestProvider("key-a", server.URL, server.Client(), llmclient.Hooks{})
	provider.keys = providers.NewKeyring("key-a", "key-b")

	_, err := provider.CreateImage(context.Background(), &core.ImageGenerationRequest{
		Model: "imagineart-2.0", Prompt: "x", N: new(2),
	})
	require.NoError(t, err)

	requests := capture.All()
	require.Len(t, requests, 4)
	assert.Equal(t, "Bearer key-a", requests[0].Header.Get("Authorization"))
	assert.Equal(t, "Bearer key-a", requests[1].Header.Get("Authorization"), "poll keeps the submitting key")
	assert.Equal(t, "Bearer key-b", requests[2].Header.Get("Authorization"), "next job rotates")
	assert.Equal(t, "Bearer key-b", requests[3].Header.Get("Authorization"))
}

// The poll deadline cancels a status request already in flight instead of
// letting it run to the HTTP client's own timeout.
func TestCreateImagePollTimeoutCancelsInFlightPoll(t *testing.T) {
	server, _ := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/image/generate": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"status":"success","data":{"id":"gen_slow","status":"pending"}}`)
		},
		"/generations/gen_slow/status": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":{"id":"gen_slow","status":"processing"}}`)
		},
	})
	provider := newTestProvider("test-key", server.URL, server.Client(), llmclient.Hooks{})
	provider.pollTimeout = 50 * time.Millisecond

	start := time.Now()
	_, err := provider.CreateImage(context.Background(), &core.ImageGenerationRequest{
		Model: "imagineart-2.0", Prompt: "x",
	})
	require.Error(t, err)
	var gatewayErr *core.GatewayError
	require.ErrorAs(t, err, &gatewayErr)
	assert.Equal(t, http.StatusGatewayTimeout, gatewayErr.HTTPStatusCode())
	assert.Contains(t, err.Error(), "did not complete within")
	assert.Less(t, time.Since(start), time.Second)
}

func TestListModelsFollowsCursorPagination(t *testing.T) {
	server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/models": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("cursor") == "page-2" {
				_, _ = io.WriteString(w, `{"status":"success","data":[
					{"id":"imagineart-frame-1.0","type":"video","name":"Frame 1.0","maker":"ImagineArt"}
				],"pagination":{"limit":1,"has_more":false,"next_cursor":null}}`)
				return
			}
			_, _ = io.WriteString(w, `{"status":"success","data":[
				{"id":"imagineart-2.0","type":"image","name":"ImagineArt 2.0","maker":"ImagineArt"}
			],"pagination":{"limit":1,"has_more":true,"next_cursor":"page-2"}}`)
		},
	})
	provider := newTestProvider("test-key", server.URL, server.Client(), llmclient.Hooks{})

	resp, err := provider.ListModels(context.Background())
	require.NoError(t, err)
	require.Len(t, resp.Data, 2)
	assert.Equal(t, "imagineart-2.0", resp.Data[0].ID)
	assert.Equal(t, "imagineart-frame-1.0", resp.Data[1].ID)
	assert.Len(t, capture.All(), 2)
}

// An upstream that keeps handing out fresh cursors must not make discovery
// crawl forever: the listing stops at the page cap and reports an error
// instead of returning a partial catalog.
func TestListModelsStopsAtPageCap(t *testing.T) {
	var pages atomic.Int32
	server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
		"/models": func(w http.ResponseWriter, _ *http.Request) {
			page := pages.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":"success","data":[
				{"id":"model-%d","type":"image","name":"Model","maker":"ImagineArt"}
			],"pagination":{"limit":1,"has_more":true,"next_cursor":"cursor-%d"}}`, page, page)
		},
	})
	provider := newTestProvider("test-key", server.URL, server.Client(), llmclient.Hooks{})

	_, err := provider.ListModels(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "did not end within")
	assert.Len(t, capture.All(), maxModelPages)
}

// A page that claims more results but gives no usable way to reach them is
// a broken catalog, not a complete one: returning the partial list would
// replace the registry inventory with a truncated set.
func TestListModelsErrorsOnUnusableCursor(t *testing.T) {
	for name, firstPage := range map[string]string{
		"blank cursor": `{"status":"success","data":[
			{"id":"imagineart-2.0","type":"image","name":"ImagineArt 2.0","maker":"ImagineArt"}
		],"pagination":{"limit":1,"has_more":true,"next_cursor":""}}`,
		"repeated cursor": `{"status":"success","data":[
			{"id":"imagineart-2.0","type":"image","name":"ImagineArt 2.0","maker":"ImagineArt"}
		],"pagination":{"limit":1,"has_more":true,"next_cursor":"page-2"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			server, _ := providertest.RouteServer(t, map[string]http.HandlerFunc{
				"/models": func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.URL.Query().Get("cursor") == "page-2" {
						_, _ = io.WriteString(w, `{"status":"success","data":[
							{"id":"imagineart-frame-1.0","type":"video","name":"Frame 1.0","maker":"ImagineArt"}
						],"pagination":{"limit":1,"has_more":true,"next_cursor":"page-2"}}`)
						return
					}
					_, _ = io.WriteString(w, firstPage)
				},
			})
			provider := newTestProvider("test-key", server.URL, server.Client(), llmclient.Hooks{})

			_, err := provider.ListModels(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "continuation cursor")
		})
	}
}
