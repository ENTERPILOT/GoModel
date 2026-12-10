package gemini

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
)

// The Live API websocket. Its path names the API version, taken from the
// configured base URL.
const (
	liveServicePath    = "/ws/google.ai.generativelanguage.%s.GenerativeService.BidiGenerateContent"
	liveDefaultVersion = "v1beta"
)

// RealtimeTarget implements core.RealtimeProvider for Gemini Live Translate,
// the speech translation models of the Gemini Live API. The Live API has its
// own websocket protocol, so the target carries a translator that converts the
// session to and from the OpenAI realtime translation events. Only translation
// sessions are served: a Live conversation model would accept the same setup
// and answer as an assistant instead of translating. The credential travels in
// the x-goog-api-key header and must never be logged.
func (p *Provider) RealtimeTarget(ctx context.Context, req *core.RealtimeRequest) (*core.RealtimeTarget, error) {
	if req == nil || strings.TrimSpace(req.Model) == "" {
		return nil, core.NewInvalidRequestError("model is required for realtime sessions", nil)
	}
	if err := p.ready(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.CallID) != "" {
		return nil, core.NewInvalidRequestError("gemini does not support realtime calls", nil)
	}
	if p.backend == geminiBackendVertex {
		return nil, core.NewInvalidRequestError("gemini realtime sessions need the AI Studio backend", nil)
	}
	model := strings.TrimPrefix(strings.TrimSpace(req.Model), "models/")
	if !req.HasIntent(core.RealtimeIntentTranslation) || !isLiveTranslateModel(model) {
		return nil, core.NewInvalidRequestError(
			"gemini realtime serves translation sessions on live translate models only: use /v1/realtime/translations with a model such as gemini-3.5-live-translate-preview", nil)
	}

	endpoint, err := liveURL(p.modelsURL)
	if err != nil {
		return nil, err
	}
	headers := http.Header{}
	if apiKey := p.keys.NextForContext(ctx); apiKey != "" {
		headers.Set("x-goog-api-key", apiKey)
	}
	return &core.RealtimeTarget{
		URL:        endpoint,
		Headers:    headers,
		HTTPClient: p.nativeClient.HTTPClient(),
		// Gemini reports token usage about once a second, which the translator
		// adds up and the gateway records when the session ends. The relayed
		// audio is not metered as a fallback: the meter counts every append the
		// client sends, including ones the translator refuses, and Gemini's
		// own report is what it bills.
		Translator: newLiveTranslator(model),
	}, nil
}

// SupportsRealtimeIntent implements core.RealtimeIntentProvider.
func (p *Provider) SupportsRealtimeIntent(intent string) bool {
	return core.EqualRealtimeIntent(intent, core.RealtimeIntentTranslation)
}

// isLiveTranslateModel reports whether a model id names a Live Translate model
// (gemini-3.5-live-translate-preview and its successors).
func isLiveTranslateModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "live-translate")
}

// liveURL maps the native API base URL to the Live API websocket:
// https://host/v1beta -> wss://host/ws/...v1beta.GenerativeService.BidiGenerateContent.
// It keeps the host and any path prefix a reverse proxy adds.
func liveURL(baseURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return "", core.NewInvalidRequestError("invalid realtime base url: "+baseURL, err)
	}
	scheme := "wss"
	if strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "ws") {
		scheme = "ws"
	}
	prefix, version := strings.TrimRight(u.Path, "/"), liveDefaultVersion
	if i := strings.LastIndex(prefix, "/"); i >= 0 && strings.HasPrefix(prefix[i+1:], "v1") {
		prefix, version = prefix[:i], prefix[i+1:]
	}
	live := url.URL{Scheme: scheme, Host: u.Host, Path: prefix + strings.Replace(liveServicePath, "%s", version, 1)}
	return live.String(), nil
}

// Compile-time assertions that Gemini implements the realtime capabilities.
var (
	_ core.RealtimeProvider       = (*Provider)(nil)
	_ core.RealtimeIntentProvider = (*Provider)(nil)
)
