package imagineart

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
)

// generation is one ImagineArt generation job, as returned by the submit
// call and by GET /generations/{id}/status inside the data envelope.
type generation struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Images []struct {
		URL string `json:"url"`
	} `json:"images"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type generationEnvelope struct {
	Data generation `json:"data"`
}

// CreateImage submits an image generation job per requested image and polls
// each until it completes, returning the signed output URLs in the
// OpenAI-compatible envelope. ImagineArt generations are asynchronous by
// design: POST /image/generate answers 202 with a pending job.
func (p *Provider) CreateImage(ctx context.Context, req *core.ImageGenerationRequest) (*core.ImageGenerationResponse, error) {
	if err := core.ValidateImageGenerationRequest(req); err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(req.ResponseFormat)) {
	case "", "url":
	default:
		return nil, core.NewInvalidRequestError("imagineart images support the url response format only", nil)
	}
	if req.Quality != "" {
		return nil, core.NewInvalidRequestError("imagineart images do not support quality", nil)
	}
	input, err := imageInput(req)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{
		"model": strings.TrimSpace(req.Model),
		"input": input,
	})
	if err != nil {
		return nil, core.NewInvalidRequestError("failed to encode imagineart image request", err)
	}

	result := &core.ImageGenerationResponse{Created: time.Now().Unix(), Provider: "imagineart"}
	for range req.ImageCount() {
		imageURL, err := p.generateOne(ctx, strings.TrimSpace(req.Model), body)
		if err != nil {
			return nil, err
		}
		result.Data = append(result.Data, core.ImageData{URL: imageURL})
	}
	return result, nil
}

// generateOne submits one job and polls it to completion. The model rides on
// both requests so per-model circuit breakers and traffic counts see them,
// and one credential is pinned for the whole job.
func (p *Provider) generateOne(ctx context.Context, model string, body []byte) (string, error) {
	ctx = p.pinKey(ctx)
	// The submit answers 202, which the shared client's Do treats as an
	// error (only 200 is success there), so it goes through passthrough and
	// the envelope is parsed here, as MiniMax's image endpoint does.
	upstream, err := p.Passthrough(ctx, &core.PassthroughRequest{
		Method:    http.MethodPost,
		Endpoint:  "/image/generate",
		Operation: string(core.OperationImageGenerations),
		Model:     model,
		Body:      io.NopCloser(bytes.NewReader(body)),
		Headers:   http.Header{"Content-Type": {"application/json"}},
	})
	if err != nil {
		return "", err
	}
	if upstream == nil || upstream.Body == nil {
		return "", core.NewEmptyProviderResponseError("imagineart")
	}
	defer func() { _ = upstream.Body.Close() }()
	responseBody, err := io.ReadAll(upstream.Body)
	if err != nil {
		return "", core.NewProviderError("imagineart", http.StatusBadGateway, "failed to read image generation response", err)
	}
	if upstream.StatusCode != http.StatusOK && upstream.StatusCode != http.StatusAccepted {
		return "", core.ParseProviderError("imagineart", upstream.StatusCode, responseBody, nil)
	}
	var submitted generationEnvelope
	if err := json.Unmarshal(responseBody, &submitted); err != nil {
		return "", core.NewProviderError("imagineart", http.StatusBadGateway, "failed to parse image generation response", err)
	}
	job := submitted.Data
	if strings.TrimSpace(job.ID) == "" && job.Status != "completed" {
		return "", core.NewProviderError("imagineart", http.StatusBadGateway, "image generation response contains no job id", nil)
	}

	// The deadline bounds the whole polling phase, including a status
	// request already in flight when it expires.
	pollCtx, cancel := context.WithTimeout(ctx, p.pollTimeout)
	defer cancel()
	for {
		switch strings.ToLower(strings.TrimSpace(job.Status)) {
		case "completed":
			for _, image := range job.Images {
				if strings.TrimSpace(image.URL) != "" {
					return image.URL, nil
				}
			}
			return "", core.NewProviderError("imagineart", http.StatusBadGateway, "image generation completed without an image url", nil)
		case "failed":
			message := "image generation failed"
			if job.Error != nil && strings.TrimSpace(job.Error.Message) != "" {
				message = job.Error.Message
			}
			return "", core.NewProviderError("imagineart", http.StatusBadGateway, message, nil)
		}
		select {
		case <-pollCtx.Done():
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", core.NewProviderError("imagineart", http.StatusGatewayTimeout,
				fmt.Sprintf("image generation %s did not complete within %s", job.ID, p.pollTimeout), nil)
		case <-time.After(p.pollInterval):
		}
		var polled generationEnvelope
		if err := p.client.Do(pollCtx, llmclient.Request{
			Method:   http.MethodGet,
			Endpoint: "/generations/" + url.PathEscape(job.ID) + "/status",
			Model:    model,
		}, &polled); err != nil {
			if ctx.Err() == nil && pollCtx.Err() != nil {
				return "", core.NewProviderError("imagineart", http.StatusGatewayTimeout,
					fmt.Sprintf("image generation %s did not complete within %s", job.ID, p.pollTimeout), nil)
			}
			return "", err
		}
		job = polled.Data
	}
}

// imageInput builds the model's input object. Fields the gateway does not
// type (aspect_ratio, style, resolution, image_urls, ...) are forwarded
// verbatim, since each ImagineArt model declares its own inputs and the API
// rejects fields a model does not accept. The typed OpenAI size is
// translated to the closest aspect_ratio unless the client sent one itself.
func imageInput(req *core.ImageGenerationRequest) (map[string]any, error) {
	input := map[string]any{}
	if !req.ExtraFields.IsEmpty() {
		body, err := json.Marshal(req)
		if err != nil {
			return nil, core.NewInvalidRequestError("invalid image generation request: "+err.Error(), err)
		}
		fields := make(map[string]any)
		if err := json.Unmarshal(body, &fields); err != nil {
			return nil, core.NewInvalidRequestError("invalid image generation request: "+err.Error(), err)
		}
		for _, key := range []string{"model", "prompt", "n", "response_format", "size", "quality", "user", "stream", "provider"} {
			delete(fields, key)
		}
		input = fields
	}
	input["prompt"] = req.Prompt
	if _, ok := input["aspect_ratio"]; !ok {
		if ratio := aspectRatioForSize(req.Size); ratio != "" {
			input["aspect_ratio"] = ratio
		}
	}
	return input, nil
}

// aspectRatioForSize translates an OpenAI size to an ImagineArt aspect
// ratio. Pixel sizes and ratio strings both reduce to the closest ratio in
// the intersection every image model accepts (verified against the live
// catalog's per-model aspect_ratio inputs): wider sets such as 21:9 or 4:5
// are rejected by some models, so a translated size must never land on one.
// A client that wants a model-specific ratio sends aspect_ratio itself,
// which passes through verbatim. Anything unparseable, including "auto", is
// omitted so the model default applies.
func aspectRatioForSize(size string) string {
	size = strings.ToLower(strings.TrimSpace(size))
	if size == "" || size == "auto" {
		return ""
	}
	separator := "x"
	if strings.Contains(size, ":") {
		separator = ":"
	}
	width, height, ok := strings.Cut(size, separator)
	w, errW := strconv.Atoi(width)
	h, errH := strconv.Atoi(height)
	if !ok || errW != nil || errH != nil || w <= 0 || h <= 0 {
		return ""
	}
	ratios := []struct {
		label string
		value float64
	}{
		{"1:1", 1}, {"4:3", 4.0 / 3}, {"3:4", 3.0 / 4}, {"3:2", 3.0 / 2},
		{"2:3", 2.0 / 3}, {"16:9", 16.0 / 9}, {"9:16", 9.0 / 16},
	}
	target := float64(w) / float64(h)
	best := ratios[0]
	for _, ratio := range ratios[1:] {
		if math.Abs(math.Log(target/ratio.value)) < math.Abs(math.Log(target/best.value)) {
			best = ratio
		}
	}
	return best.label
}
