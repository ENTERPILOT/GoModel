package gemini

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/geminiapi"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/systemone"
)

var (
	_ core.DecisionsProvider       = (*Provider)(nil)
	_ core.GeminiDecisionsProvider = (*Provider)(nil)
)

// decisionsEndpoint is where the Gemini API serves its Decisions API, beside
// /models on the native base URL. The model is named in the body.
const decisionsEndpoint = "/decisions"

// maxDecisionAnswerBytes caps the answer read for translation. A request
// holds at most 1,000 questions, so a real answer is far smaller; the cap
// keeps a misbehaving upstream from being buffered whole.
const maxDecisionAnswerBytes = 8 << 20

// Decisions answers an OpenAI Decisions request with Gemini's Decisions API.
// Gemini asks System One's questions (noul, choice, score), so the request is
// translated to System One, as for every System One provider, and from there
// to Gemini; see systemone.AnswerDecisions and GeminiDecisions.
func (p *Provider) Decisions(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	return systemone.AnswerDecisions(ctx, req, p.systemOneDecisions, systemone.Options{
		ProviderType: p.responseProviderName(),
		ImageAsset:   decisionImageAsset,
	})
}

// GeminiDecisions forwards a Gemini Decisions request as sent, and answers a
// System One request (core.DecisionsSystemOneEndpoint) by translating it to
// Gemini's API and the answer back.
func (p *Provider) GeminiDecisions(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	if req == nil || req.Body == nil {
		return nil, core.NewInvalidRequestError("decisions request is required", nil)
	}
	if req.Endpoint == core.DecisionsSystemOneEndpoint {
		return p.systemOneDecisions(ctx, req)
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, core.NewInvalidRequestError("invalid request body: "+err.Error(), err)
	}
	return p.sendDecisions(ctx, req, body)
}

// systemOneDecisions answers a System One request with Gemini's Decisions
// API, so the caller sees System One's shapes.
func (p *Provider) systemOneDecisions(ctx context.Context, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, core.NewInvalidRequestError("invalid request body: "+err.Error(), err)
	}
	plan, err := geminiapi.DecisionFromSystemOne(raw)
	if err != nil {
		return nil, err
	}
	resp, err := p.sendDecisions(ctx, req, plan.Body)
	if err != nil || resp == nil || resp.StatusCode >= http.StatusBadRequest {
		// Errors are relayed as Gemini wrote them; the gateway parses them
		// like any provider error.
		return resp, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxDecisionAnswerBytes+1))
	if err != nil {
		return nil, core.NewProviderError(p.responseProviderName(), http.StatusBadGateway, "failed to read Gemini's decision answer", err)
	}
	if len(answer) > maxDecisionAnswerBytes {
		return nil, core.NewProviderError(p.responseProviderName(), http.StatusBadGateway, "Gemini's decision answer is too large to translate", nil)
	}
	translated, err := plan.Answer(answer)
	if err != nil {
		return nil, core.NewProviderError(p.responseProviderName(), http.StatusBadGateway, "failed to translate Gemini's decision answer: "+err.Error(), err)
	}
	return resp.WithJSONBody(translated), nil
}

// sendDecisions posts a Gemini Decisions body. Only the Gemini API serves
// decisions: Vertex AI has no such endpoint.
func (p *Provider) sendDecisions(ctx context.Context, req *core.PassthroughRequest, body []byte) (*core.PassthroughResponse, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	if p.backend == geminiBackendVertex {
		return nil, core.NewInvalidRequestError("Gemini's Decisions API is served by the Gemini API only, not Vertex AI; use a gemini provider with an API key", nil).WithParam("model")
	}
	headers := req.Headers.Clone()
	if headers == nil {
		headers = http.Header{}
	}
	// Request headers are applied after the provider's own, so a forwarded
	// key would replace the configured one and leak to Google.
	headers.Del("x-goog-api-key")
	// TypeSafe's opt-in for images, set for System One upstreams, means
	// nothing to Google.
	headers.Del("TypeSafe-Danger-Zone-Images")
	headers.Set("Content-Type", "application/json")
	resp, err := p.nativeClient.DoPassthrough(ctx, llmclient.Request{
		Method:    http.MethodPost,
		Endpoint:  decisionsEndpoint,
		Operation: req.Operation,
		Model:     req.Model,
		RawBody:   body,
		Headers:   headers,
	})
	if err != nil {
		return nil, err
	}
	return &core.PassthroughResponse{
		StatusCode: resp.StatusCode,
		Headers:    providers.CloneHTTPHeaders(resp.Header),
		Body:       resp.Body,
	}, nil
}

// decisionImage is the System One image asset a Decisions input_image is
// carried as on its way to Gemini. Format holds the MIME type, and URL a
// link Gemini fetches itself.
type decisionImage struct {
	Type       string `json:"type"`
	Format     string `json:"format,omitempty"`
	DataBase64 string `json:"data_base64,omitempty"`
	URL        string `json:"url,omitempty"`
}

// decisionImageAsset turns an input_image URL into an image asset Gemini
// reads: a base64 data URL inline, in any image type, and a link as a link,
// with the type its extension names when it names one.
func decisionImageAsset(imageURL string) (any, error) {
	imageURL = strings.TrimSpace(imageURL)
	rest, inline := strings.CutPrefix(imageURL, "data:")
	if !inline {
		parsed, err := url.Parse(imageURL)
		if err != nil || parsed.Host == "" {
			return nil, errors.New("image_url must be a base64 data URL (data:image/png;base64,...) or a link")
		}
		format, _, _ := mime.ParseMediaType(mime.TypeByExtension(path.Ext(parsed.Path)))
		if !strings.HasPrefix(format, "image/") {
			format = ""
		}
		return decisionImage{Type: "image", Format: format, URL: imageURL}, nil
	}
	meta, data, ok := strings.Cut(rest, ",")
	mediaType, encoding, _ := strings.Cut(meta, ";")
	mediaType = strings.ToLower(mediaType)
	if !ok || !strings.EqualFold(encoding, "base64") || data == "" || !strings.HasPrefix(mediaType, "image/") {
		return nil, errors.New("image_url must be a base64 data URL of an image (data:image/png;base64,...)")
	}
	return decisionImage{Type: "image", Format: mediaType, DataBase64: data}, nil
}
