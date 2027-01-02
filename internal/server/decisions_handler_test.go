package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/plugins"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/usage"
)

const decisionQuestions = `[{"type":"predicate","name":"refund","instructions":"Is the customer asking for money back?"}]`

func decisionBody(model string) string {
	return `{"model":"` + model + `","input":"I was charged twice for card 4111.","questions":` + decisionQuestions + `,"prompt_cache_key":"support"}`
}

// scriptedDecisionsProvider serves Decisions for the given provider types,
// answering by the model each body forwards, and records every call as
// "<provider name> <provider type> <model>".
type scriptedDecisionsProvider struct {
	*mockProvider
	types []string
	// statuses maps a forwarded model to the status it answers with; 200 by
	// default.
	statuses map[string]int
	catalog  map[string]core.Model
	// cost, when set, is reported as usage.cost, as OpenRouter does.
	cost string
	// imageReaders records what each provider instance says about reading
	// images; an instance it does not list says nothing.
	imageReaders map[string]bool
	calls        []string
	bodies       []map[string]any
	// endpoints records each call's Endpoint, which marks System One models
	// on providers that also serve Decisions natively.
	endpoints []string
	// upstream records the plugin upstream headers each call's context
	// carried.
	upstream []http.Header
}

func (p *scriptedDecisionsProvider) DecisionsReadImages(providerName string) (bool, bool) {
	reads, known := p.imageReaders[providerName]
	return reads, known
}

func (p *scriptedDecisionsProvider) LookupModel(model string) (*core.Model, bool) {
	found, ok := p.catalog[model]
	return &found, ok
}

func (p *scriptedDecisionsProvider) ResolveUnlistedModel(selector core.ModelSelector) (core.ModelSelector, string, bool) {
	return resolveMockUnlistedJevModel(p.mockProvider, selector)
}

func newScriptedDecisionsProvider(models map[string]string, types ...string) *scriptedDecisionsProvider {
	mock := &mockProvider{providerTypes: map[string]string{}, providerNames: map[string]string{}}
	for qualified, providerType := range models {
		providerName, model, _ := strings.Cut(qualified, "/")
		mock.supportedModels = append(mock.supportedModels, model)
		mock.providerTypes[qualified] = providerType
		mock.providerNames[qualified] = providerName
	}
	return &scriptedDecisionsProvider{mockProvider: mock, types: types, statuses: map[string]int{}}
}

func (p *scriptedDecisionsProvider) DecisionsProviderTypes() []string { return p.types }

func (p *scriptedDecisionsProvider) Decisions(ctx context.Context, providerType string, req *core.PassthroughRequest) (*core.PassthroughResponse, error) {
	p.upstream = append(p.upstream, core.PluginUpstreamHeaders(ctx))
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var sent map[string]any
	if err := json.Unmarshal(raw, &sent); err != nil {
		return nil, err
	}
	model, _ := sent["model"].(string)
	p.calls = append(p.calls, req.ProviderName+" "+providerType+" "+model)
	p.bodies = append(p.bodies, sent)
	p.endpoints = append(p.endpoints, req.Endpoint)

	status := p.statuses[model]
	body := `{"error":{"message":"overloaded"}}`
	if status == 0 {
		status = http.StatusOK
		body = `{"answers":[{"name":"refund","type":"predicate","probability":0.98}],"model":"` + model + `-answered",` +
			`"usage":{"input_tokens":40,"input_tokens_details":{"cache_write_tokens":0,"cached_tokens":0},"output_tokens":0,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":40` +
			p.costMember() + `}}`
	}
	return &core.PassthroughResponse{
		StatusCode: status,
		Headers:    map[string][]string{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}, nil
}

func (p *scriptedDecisionsProvider) costMember() string {
	if p.cost == "" {
		return ""
	}
	return `,"cost":` + p.cost
}

func newDecisionsTestProvider() *scriptedDecisionsProvider {
	return newScriptedDecisionsProvider(map[string]string{
		"openai/gpt-6-luna":            "openai",
		"kev/kev-latest":               "jev",
		"openrouter/typesafe/jev-1.13": "openrouter",
	}, "openai", "jev")
}

var decisionAliases = systemOneAliasResolver{
	"classifier": {Provider: "openai", Model: "gpt-6-luna"},
	"router":     {Provider: "openrouter", Model: "typesafe/jev-1.13"},
}

// Without a provider that serves Decisions the endpoint does not exist,
// whatever the model.
func TestDecisions_UnavailableWithoutDecisionsProvider(t *testing.T) {
	provider := newScriptedDecisionsProvider(map[string]string{"openrouter/typesafe/jev-1.13": "openrouter"})
	handler := NewHandler(provider, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("openrouter/typesafe/jev-1.13"))
	require.NoError(t, handler.Decisions(c))

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "openai, jev, openrouter, azure, gemini, or primeintellect provider")
	assert.Empty(t, provider.calls)
}

// A virtual model resolves to its target, and the body reaches the provider
// unchanged except for the concrete model name; usage is recorded under the
// model that answered.
func TestDecisions_ForwardsAndRecordsUsage(t *testing.T) {
	provider := newDecisionsTestProvider()
	usageLogger := &collectingUsageLogger{config: usage.Config{Enabled: true}}
	handler := newHandlerWithAuthorizer(provider, nil, usageLogger, nil, decisionAliases, nil, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("classifier"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"probability":0.98`)

	assert.Equal(t, []string{"openai openai gpt-6-luna"}, provider.calls)
	sent := provider.bodies[0]
	assert.Equal(t, "I was charged twice for card 4111.", sent["input"])
	assert.Equal(t, "support", sent["prompt_cache_key"])
	questions, err := json.Marshal(sent["questions"])
	require.NoError(t, err)
	assert.JSONEq(t, decisionQuestions, string(questions))

	require.Len(t, usageLogger.entries, 1)
	entry := usageLogger.entries[0]
	assert.Equal(t, 40, entry.InputTokens)
	assert.Equal(t, "/v1/decisions", entry.Endpoint)
	assert.Equal(t, "openai", entry.Provider)
	assert.Equal(t, "gpt-6-luna-answered", entry.Model)
}

// A jev model is routed to its named provider instance, which translates
// the request to System One.
func TestDecisions_RoutesJevModelsToTheirProvider(t *testing.T) {
	provider := newDecisionsTestProvider()
	handler := NewHandler(provider, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("kev/kev-latest"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"kev jev kev-latest"}, provider.calls)
}

// A model on a provider without a Decisions API is rejected with an
// explanation, whether named directly or through a virtual model.
func TestDecisions_RejectsModelsWithoutDecisionsAPI(t *testing.T) {
	for _, model := range []string{"openrouter/typesafe/jev-1.13", "router"} {
		t.Run(model, func(t *testing.T) {
			provider := newDecisionsTestProvider()
			handler := newHandlerWithAuthorizer(provider, nil, nil, nil, decisionAliases, nil, nil, nil, nil)

			c, rec := echotest.Post(t, "/v1/decisions", decisionBody(model))
			require.NoError(t, handler.Decisions(c))

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), "provider type openrouter, which has no decisions API")
			assert.Empty(t, provider.calls)
		})
	}
}

func TestDecisions_RequiresModel(t *testing.T) {
	provider := newDecisionsTestProvider()
	handler := NewHandler(provider, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1/decisions", `{"input":"hi","questions":[]}`)
	require.NoError(t, handler.Decisions(c))

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "model is required")
}

func TestDecisions_RefusesAmbiguousMembersBeforeGuardrails(t *testing.T) {
	controlProvider := newDecisionsTestProvider()
	controlPatcher := &forbiddenPromptBlockingPatcher{}
	controlHandler := newHandlerWithAuthorizer(controlProvider, nil, nil, nil, nil, nil, nil, nil, controlPatcher)

	c, rec := echotest.Post(t, "/v1/decisions",
		`{"model":"openai/gpt-6-luna","input":"FORBIDDEN payload","questions":`+decisionQuestions+`}`)
	require.NoError(t, controlHandler.Decisions(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Request blocked by policy")
	assert.Equal(t, 1, controlPatcher.calls)
	assert.Empty(t, controlProvider.calls)

	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "duplicate top-level input",
			body: `{"model":"openai/gpt-6-luna","input":"FORBIDDEN payload","input":"hello","questions":` + decisionQuestions + `}`,
			want: `repeats the member \"input\"`,
		},
		{
			name: "re-cased duplicate top-level input",
			body: `{"model":"openai/gpt-6-luna","input":"FORBIDDEN payload","INPUT":"hello","questions":` + decisionQuestions + `}`,
			want: `repeats the member \"input\"`,
		},
		{
			name: "single re-cased top-level input",
			body: `{"model":"openai/gpt-6-luna","INPUT":"card 4111","questions":` + decisionQuestions + `}`,
			want: `spells \"input\" as \"INPUT\"`,
		},
		{
			name: "unicode SimpleFold top-level questions",
			body: `{"model":"openai/gpt-6-luna","input":"hello","que\u017ftions":` + decisionQuestions + `}`,
			want: `spells \"questions\" as \"queſtions\"`,
		},
		{
			name: "duplicate top-level model",
			body: `{"model":"openrouter/typesafe/jev-1.13","model":"openai/gpt-6-luna","input":"hello","questions":` + decisionQuestions + `}`,
			want: `repeats the member \"model\"`,
		},
		{
			name: "duplicate nested text in input part",
			body: `{"model":"openai/gpt-6-luna","input":[{"role":"user","content":[{"type":"input_text","text":"FORBIDDEN payload","text":"hello"}]}],"questions":` + decisionQuestions + `}`,
			want: `input: an item repeats the member \"text\"`,
		},
		{
			name: "re-cased text in input part",
			body: `{"model":"kev/kev-latest","input":[{"role":"user","content":[{"type":"input_text","TEXT":"FORBIDDEN payload"}]}],"questions":` + decisionQuestions + `}`,
			want: `input: an item spells \"text\" as \"TEXT\"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := newDecisionsTestProvider()
			patcher := &forbiddenPromptBlockingPatcher{}
			handler := newHandlerWithAuthorizer(provider, nil, nil, nil, nil, nil, nil, nil, patcher)

			c, rec := echotest.Post(t, "/v1/decisions", tt.body)
			require.NoError(t, handler.Decisions(c))

			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), tt.want)
			assert.Zero(t, patcher.calls)
			assert.Empty(t, provider.calls)
		})
	}
}

// inputRedactingPatcher stands in for an anonymizing guardrail.
type inputRedactingPatcher struct{ stateRedactingPatcher }

func (inputRedactingPatcher) PatchDecisionRequest(_ context.Context, req *core.DecisionRequest) (*core.DecisionRequest, error) {
	patched := *req
	patched.Input = json.RawMessage(strings.ReplaceAll(string(req.Input), "4111", "[card]"))
	return &patched, nil
}

// Guardrails see the input and their edits reach the provider; the rest of
// the body is untouched.
func TestDecisions_GuardrailsEditInput(t *testing.T) {
	provider := newDecisionsTestProvider()
	handler := newHandlerWithAuthorizer(provider, nil, nil, nil, decisionAliases, nil, nil, nil, inputRedactingPatcher{})

	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("classifier"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	sent := provider.bodies[0]
	assert.Equal(t, "I was charged twice for card [card].", sent["input"])
	assert.Equal(t, "gpt-6-luna", sent["model"])
	assert.Equal(t, "support", sent["prompt_cache_key"])
}

// A header a prompt-phase plugin wrote to Exchange.Headers.Upstream reaches
// the provider, also when the guardrails leave the input unchanged.
func TestDecisions_CarriesPluginUpstreamHeaders(t *testing.T) {
	provider := newDecisionsTestProvider()
	handler := newHandlerWithAuthorizer(provider, nil, nil, nil, decisionAliases, nil, nil, nil, upstreamHeaderPatcher{})

	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("classifier"))
	ctx, _ := plugins.WithRequestState(c.Request().Context())
	c.SetRequest(c.Request().WithContext(ctx))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	require.Len(t, provider.upstream, 1)
	assert.Equal(t, "acme", provider.upstream[0].Get("Helicone-Property-Tenant"))
}

// Failover moves between providers with a Decisions API, across APIs: a
// failing Kev server falls over to OpenAI, skipping OpenRouter, which has
// none.
func TestDecisions_FailsOverToTheNextDecisionsTarget(t *testing.T) {
	provider := newDecisionsTestProvider()
	provider.statuses["kev-latest"] = http.StatusServiceUnavailable
	handler := newHandler(provider, nil, nil, nil, nil, nil, failoverResolverStub{selectors: []core.ModelSelector{
		{Provider: "openrouter", Model: "typesafe/jev-1.13"},
		{Provider: "openai", Model: "gpt-6-luna"},
	}}, nil)

	entry := &requestlog.LogEntry{Data: &requestlog.LogData{}}
	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("kev/kev-latest"), echotest.WithValue(string(requestlog.LogEntryKey), entry))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	assert.Equal(t, []string{"kev jev kev-latest", "openai openai gpt-6-luna"}, provider.calls)
	require.NotNil(t, entry.Data.Failover)
	assert.Equal(t, "openai/gpt-6-luna", entry.Data.Failover.TargetModel)
}

// Through the full middleware stack an unavailable endpoint answers 404
// before the model is resolved, and a served call is logged and its usage
// recorded under /v1/decisions.
func TestDecisions_ThroughServer(t *testing.T) {
	t.Run("unavailable", func(t *testing.T) {
		provider := newScriptedDecisionsProvider(map[string]string{"openrouter/typesafe/jev-1.13": "openrouter"})
		srv := New(provider, &Config{})

		for _, body := range []string{`{"input":"hi","questions":[]}`, decisionBody("no-such-model")} {
			rec := postJSON(t, srv, "/v1/decisions", body)
			assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		}
	})

	t.Run("served", func(t *testing.T) {
		provider := newDecisionsTestProvider()
		requestLogger := &capturingRequestLogger{config: requestlog.Config{Enabled: true, LogBodies: true}}
		usageLogger := &collectingUsageLogger{config: usage.Config{Enabled: true}}
		srv := New(provider, &Config{RequestLogger: requestLogger, UsageLogger: usageLogger, ModelResolver: decisionAliases})

		rec := postJSON(t, srv, "/v1/decisions", decisionBody("classifier"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

		require.Len(t, requestLogger.entries, 1)
		entry := requestLogger.entries[0]
		assert.Equal(t, "/v1/decisions", entry.Path)
		assert.Equal(t, "classifier", entry.RequestedModel)
		assert.Equal(t, "openai/gpt-6-luna", entry.ResolvedModel)
		assert.Equal(t, "openai", entry.Provider)

		require.Len(t, usageLogger.entries, 1)
		assert.Equal(t, "/v1/decisions", usageLogger.entries[0].Endpoint)
		assert.Equal(t, entry.RequestID, usageLogger.entries[0].RequestID)
	})
}

const decisionImageBody = `{"model":"%s","input":[{"role":"user","content":[` +
	`{"type":"input_text","text":"Is the box damaged?"},{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="}]}],` +
	`"questions":[{"type":"predicate","name":"damaged","instructions":"Damaged?"}]}`

// newVisionDecisionsProvider adds hosted Jev, which reads images, next to a
// text-only Kev server, as the jev provider catalogs them.
func newVisionDecisionsProvider() *scriptedDecisionsProvider {
	provider := newScriptedDecisionsProvider(map[string]string{
		"openai/gpt-6-luna": "openai",
		"jev/jev-latest":    "jev",
		"kev/kev-latest":    "jev",
	}, "openai", "jev")
	provider.catalog = map[string]core.Model{
		"jev/jev-latest":    {ID: "jev-latest", Metadata: &core.ModelMetadata{Capabilities: map[string]bool{"vision": true}}},
		"kev/kev-latest":    {ID: "kev-latest", Metadata: &core.ModelMetadata{Capabilities: map[string]bool{"vision": false}}},
		"openai/gpt-6-luna": {ID: "gpt-6-luna", Metadata: &core.ModelMetadata{Capabilities: map[string]bool{"vision": true}}},
	}
	return provider
}

// An image request to a model that reads text only is refused before it is
// sent: a Kev server would read the image references as text.
func TestDecisions_RefusesImagesForTextOnlyModels(t *testing.T) {
	provider := newVisionDecisionsProvider()
	handler := NewHandler(provider, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1/decisions", fmt.Sprintf(decisionImageBody, "kev/kev-latest"))
	require.NoError(t, handler.Decisions(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "does not read images")
	assert.Empty(t, provider.calls)

	c, rec = echotest.Post(t, "/v1/decisions", fmt.Sprintf(decisionImageBody, "jev/jev-latest"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"jev jev jev-latest"}, provider.calls)
}

// Failover skips a target that cannot read the input: a request with images
// moves past the text-only Kev server to the next target that reads images,
// while a text request may still use it.
func TestDecisions_FailoverSkipsTargetsThatCannotReadImages(t *testing.T) {
	failovers := failoverResolverStub{selectors: []core.ModelSelector{
		{Provider: "kev", Model: "kev-latest"},
		{Provider: "openai", Model: "gpt-6-luna"},
	}}

	provider := newVisionDecisionsProvider()
	provider.statuses["jev-latest"] = http.StatusServiceUnavailable
	handler := newHandler(provider, nil, nil, nil, nil, nil, failovers, nil)
	c, rec := echotest.Post(t, "/v1/decisions", fmt.Sprintf(decisionImageBody, "jev/jev-latest"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"jev jev jev-latest", "openai openai gpt-6-luna"}, provider.calls)

	provider = newVisionDecisionsProvider()
	provider.statuses["jev-latest"] = http.StatusServiceUnavailable
	handler = newHandler(provider, nil, nil, nil, nil, nil, failovers, nil)
	c, rec = echotest.Post(t, "/v1/decisions", decisionBody("jev/jev-latest"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"jev jev jev-latest", "kev jev kev-latest"}, provider.calls)
}

// A chain whose first target reads text only still serves images: the
// request starts at the first failover target that reads them, while text
// requests keep the first target. The promoted target is the one logged.
func TestDecisions_ImagesStartAtTheFirstTargetThatReadsThem(t *testing.T) {
	failovers := failoverResolverStub{selectors: []core.ModelSelector{{Provider: "openai", Model: "gpt-6-luna"}}}

	provider := newVisionDecisionsProvider()
	handler := newHandler(provider, nil, nil, nil, nil, nil, failovers, nil)
	entry := &requestlog.LogEntry{Data: &requestlog.LogData{}}
	c, rec := echotest.Post(t, "/v1/decisions", fmt.Sprintf(decisionImageBody, "kev/kev-latest"), echotest.WithValue(string(requestlog.LogEntryKey), entry))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"openai openai gpt-6-luna"}, provider.calls)
	assert.Equal(t, "openai/gpt-6-luna", entry.ResolvedModel)

	c, rec = echotest.Post(t, "/v1/decisions", decisionBody("kev/kev-latest"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"openai openai gpt-6-luna", "kev jev kev-latest"}, provider.calls)
}

// An Azure deployment without a Decisions API, such as a chat deployment, is
// forwarded rather than refused, and Foundry's own error reaches the caller.
func TestDecisions_RelaysAzureErrors(t *testing.T) {
	provider := newScriptedDecisionsProvider(map[string]string{"azure/gpt-4.1-mini": "azure"}, "azure")
	provider.catalog = map[string]core.Model{
		"azure/gpt-4.1-mini": {ID: "gpt-4.1-mini", Metadata: &core.ModelMetadata{Modes: []string{"chat"}}},
	}
	provider.statuses["gpt-4.1-mini"] = http.StatusBadRequest
	handler := NewHandler(provider, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("azure/gpt-4.1-mini"))
	require.NoError(t, handler.Decisions(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "overloaded", "the upstream's message")
	assert.Equal(t, []string{"decisions"}, provider.endpoints)
}

// Azure's System One models read text only, so an image request whose chain
// starts at one starts at the first target that reads images instead: an
// Azure gpt-6-luna deployment, which takes OpenAI's Decisions natively, or
// another provider. Text keeps the System One model.
func TestDecisions_AzureSystemOneModelsHandImagesToFailover(t *testing.T) {
	for _, next := range []core.ModelSelector{{Provider: "azure", Model: "gpt-6-luna"}, {Provider: "openai", Model: "gpt-6-luna"}} {
		t.Run(next.QualifiedModel(), func(t *testing.T) {
			provider := newScriptedDecisionsProvider(map[string]string{
				"azure/ms-decision-1": "azure",
				"azure/gpt-6-luna":    "azure",
				"openai/gpt-6-luna":   "openai",
			}, "azure", "openai")
			provider.catalog = map[string]core.Model{
				"azure/gpt-6-luna": {ID: "gpt-6-luna", Metadata: &core.ModelMetadata{
					Modes: []string{"chat", "responses"}, Capabilities: map[string]bool{"vision": true},
				}},
			}
			handler := newHandler(provider, nil, nil, nil, nil, nil, failoverResolverStub{selectors: []core.ModelSelector{next}}, nil)

			c, rec := echotest.Post(t, "/v1/decisions", fmt.Sprintf(decisionImageBody, "azure/ms-decision-1"))
			require.NoError(t, handler.Decisions(c))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			c, rec = echotest.Post(t, "/v1/decisions", decisionBody("azure/ms-decision-1"))
			require.NoError(t, handler.Decisions(c))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			assert.Equal(t, []string{next.Provider + " " + next.Provider + " gpt-6-luna", "azure azure ms-decision-1"}, provider.calls)
			assert.Equal(t, []string{"decisions", core.DecisionsSystemOneEndpoint}, provider.endpoints)
		})
	}
}

// An image link sent to a jev model, which takes images inline only, says so.
func TestDecisions_ImageLinksToJevAskForInlineData(t *testing.T) {
	provider := newVisionDecisionsProvider()
	handler := NewHandler(provider, nil, nil, nil)
	body := `{"model":"jev/jev-latest","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}],"questions":[{"type":"predicate","instructions":"?"}]}`

	c, rec := echotest.Post(t, "/v1/decisions", body)
	require.NoError(t, handler.Decisions(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "not a link")
	assert.Empty(t, provider.calls)
}

// denyingAuthorizer denies the listed models and allows the rest.
type denyingAuthorizer map[string]bool

func (a denyingAuthorizer) ValidateModelAccess(_ context.Context, _ core.RequestedModelSelector, selector core.ModelSelector) error {
	if a[selector.QualifiedModel()] {
		return core.NewAuthenticationError("", "model "+selector.QualifiedModel()+" is not allowed")
	}
	return nil
}

func (denyingAuthorizer) ValidateProviderAccess(context.Context, string) error {
	return nil
}

func (a denyingAuthorizer) AllowsModel(_ context.Context, _ core.RequestedModelSelector, selector core.ModelSelector) bool {
	return !a[selector.QualifiedModel()]
}

func (denyingAuthorizer) FilterPublicModels(_ context.Context, models []core.Model) []core.Model {
	return models
}

// A target the caller may not use is passed over when choosing where an
// image request starts, as failover passes over it, rather than ending the
// search with an access error.
func TestDecisions_ImagesSkipTargetsTheCallerMayNotUse(t *testing.T) {
	provider := newVisionDecisionsProvider()
	provider.supportedModels = append(provider.supportedModels, "gpt-6-luna")
	provider.providerTypes["openai-b/gpt-6-luna"] = "openai"
	provider.providerNames["openai-b/gpt-6-luna"] = "openai-b"
	failovers := failoverResolverStub{selectors: []core.ModelSelector{
		{Provider: "openai", Model: "gpt-6-luna"},
		{Provider: "openai-b", Model: "gpt-6-luna"},
	}}
	handler := newHandlerWithAuthorizer(provider, nil, nil, nil, nil, denyingAuthorizer{"openai/gpt-6-luna": true}, nil, failovers, nil)

	c, rec := echotest.Post(t, "/v1/decisions", fmt.Sprintf(decisionImageBody, "kev/kev-latest"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"openai-b openai gpt-6-luna"}, provider.calls)
}

// requestedNameAuthorizer allows every model and records, per checked model,
// the model name the request was said to ask for.
type requestedNameAuthorizer map[string]string

func (a requestedNameAuthorizer) ValidateModelAccess(_ context.Context, requested core.RequestedModelSelector, selector core.ModelSelector) error {
	a[selector.QualifiedModel()] = requested.Model
	return nil
}

func (requestedNameAuthorizer) ValidateProviderAccess(context.Context, string) error { return nil }

func (a requestedNameAuthorizer) AllowsModel(ctx context.Context, requested core.RequestedModelSelector, selector core.ModelSelector) bool {
	return a.ValidateModelAccess(ctx, requested, selector) == nil
}

func (requestedNameAuthorizer) FilterPublicModels(_ context.Context, models []core.Model) []core.Model {
	return models
}

// Every access check of a Decisions request carries the model the request
// named, so an allowlist that names a virtual model covers the resolved model
// and the failover target an image request starts at.
func TestDecisions_AccessChecksCarryTheRequestedModel(t *testing.T) {
	provider := newVisionDecisionsProvider()
	failovers := failoverResolverStub{selectors: []core.ModelSelector{{Provider: "openai", Model: "gpt-6-luna"}}}
	authorizer := requestedNameAuthorizer{}
	handler := newHandlerWithAuthorizer(provider, nil, nil, nil, nil, authorizer, nil, failovers, nil)

	c, rec := echotest.Post(t, "/v1/decisions", fmt.Sprintf(decisionImageBody, "kev/kev-latest"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, requestedNameAuthorizer{
		"kev/kev-latest":    "kev/kev-latest",
		"openai/gpt-6-luna": "kev/kev-latest",
	}, authorizer)
}

// A Kev provider whose models carry no capabilities, as with models_mode:
// allowlist, still says it reads no images, so an image request skips it
// before dispatch instead of failing there with a 400 that stops failover.
func TestDecisions_ProviderSaysWhetherItReadsImages(t *testing.T) {
	provider := newVisionDecisionsProvider()
	delete(provider.catalog, "kev/kev-latest")
	provider.imageReaders = map[string]bool{"kev": false, "jev": true}
	failovers := failoverResolverStub{selectors: []core.ModelSelector{{Provider: "openai", Model: "gpt-6-luna"}}}
	handler := newHandler(provider, nil, nil, nil, nil, nil, failovers, nil)

	c, rec := echotest.Post(t, "/v1/decisions", fmt.Sprintf(decisionImageBody, "kev/kev-latest"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"openai openai gpt-6-luna"}, provider.calls)

	handler = NewHandler(provider, nil, nil, nil)
	c, rec = echotest.Post(t, "/v1/decisions", fmt.Sprintf(decisionImageBody, "kev/kev-latest"))
	require.NoError(t, handler.Decisions(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "does not read images")
}

// imageRemovingPatcher stands in for a guardrail that strips images from the
// input. It returns a copy, leaving the request it was given untouched.
type imageRemovingPatcher struct{ stateRedactingPatcher }

func (imageRemovingPatcher) PatchDecisionRequest(_ context.Context, req *core.DecisionRequest) (*core.DecisionRequest, error) {
	patched := *req
	patched.Input = json.RawMessage(`[{"role":"user","content":[{"type":"input_text","text":"Is the box damaged?"}]}]`)
	return &patched, nil
}

// Routing reads the images the guarded input still holds: once a guardrail
// has removed them, a text-only model answers the request instead of being
// refused or skipped for images it will never receive.
func TestDecisions_RoutesOnTheGuardedInput(t *testing.T) {
	provider := newVisionDecisionsProvider()
	failovers := failoverResolverStub{selectors: []core.ModelSelector{{Provider: "openai", Model: "gpt-6-luna"}}}
	handler := newHandler(provider, nil, nil, nil, nil, nil, failovers, imageRemovingPatcher{})

	c, rec := echotest.Post(t, "/v1/decisions", fmt.Sprintf(decisionImageBody, "kev/kev-latest"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"kev jev kev-latest"}, provider.calls)
	forwarded, err := json.Marshal(provider.bodies[0]["input"])
	require.NoError(t, err)
	assert.NotContains(t, string(forwarded), "input_image")
}

// newOpenRouterDecisionsProvider configures OpenRouter, which serves chat
// models and System One decision models from one provider, next to OpenAI.
func newOpenRouterDecisionsProvider() *scriptedDecisionsProvider {
	provider := newScriptedDecisionsProvider(map[string]string{
		"openrouter/typesafe/jev-1.13":  "openrouter",
		"openrouter/openai/gpt-4o-mini": "openrouter",
		"openai/gpt-6-luna":             "openai",
	}, "openai", "openrouter")
	provider.catalog = map[string]core.Model{
		"openrouter/typesafe/jev-1.13": {ID: "typesafe/jev-1.13", Metadata: &core.ModelMetadata{
			Categories: []core.ModelCategory{core.CategoryUtility},
		}},
		"openrouter/openai/gpt-4o-mini": {ID: "openai/gpt-4o-mini", Metadata: &core.ModelMetadata{
			Modes: []string{"chat"}, Categories: []core.ModelCategory{core.CategoryTextGeneration},
		}},
	}
	return provider
}

// OpenRouter answers Decisions with its System One decision models; its chat
// models are refused with the reason, as /v1/systemone refuses them.
func TestDecisions_OpenRouterServesOnlyDecisionModels(t *testing.T) {
	provider := newOpenRouterDecisionsProvider()
	handler := NewHandler(provider, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("openrouter/typesafe/jev-1.13"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"openrouter openrouter typesafe/jev-1.13"}, provider.calls)

	c, rec = echotest.Post(t, "/v1/decisions", decisionBody("openrouter/openai/gpt-4o-mini"))
	require.NoError(t, handler.Decisions(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "is a chat model, not a System One model")
	assert.Len(t, provider.calls, 1, "the chat model must not be called")
}

// Azure serves OpenAI's Decisions API natively (gpt-6-luna) and System One
// (Microsoft-Decision-1), so every Azure model may answer, and the gateway
// marks the System One ones: a utility model, or a deployment the catalog
// does not describe, since a Microsoft-Decision-1 deployment cannot carry the
// model's name.
func TestDecisions_AzureMarksSystemOneModels(t *testing.T) {
	provider := newScriptedDecisionsProvider(map[string]string{
		"azure/ms-decision-1": "azure",
		"azure/my-decider":    "azure",
		"azure/gpt-6-luna":    "azure",
	}, "azure")
	provider.catalog = map[string]core.Model{
		"azure/ms-decision-1": {ID: "ms-decision-1", Metadata: &core.ModelMetadata{
			Categories: []core.ModelCategory{core.CategoryUtility},
		}},
		"azure/gpt-6-luna": {ID: "gpt-6-luna", Metadata: &core.ModelMetadata{
			Modes: []string{"chat", "responses"}, Categories: []core.ModelCategory{core.CategoryTextGeneration},
		}},
	}
	handler := NewHandler(provider, nil, nil, nil)

	for _, model := range []string{"azure/ms-decision-1", "azure/my-decider", "azure/gpt-6-luna"} {
		c, rec := echotest.Post(t, "/v1/decisions", decisionBody(model))
		require.NoError(t, handler.Decisions(c))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	assert.Equal(t, []string{"azure azure ms-decision-1", "azure azure my-decider", "azure azure gpt-6-luna"}, provider.calls)
	assert.Equal(t, []string{core.DecisionsSystemOneEndpoint, core.DecisionsSystemOneEndpoint, "decisions"}, provider.endpoints)
}

// Failover skips OpenRouter's chat models, which have no Decisions API.
func TestDecisions_FailoverSkipsOpenRouterChatModels(t *testing.T) {
	provider := newOpenRouterDecisionsProvider()
	provider.statuses["gpt-6-luna"] = http.StatusServiceUnavailable
	handler := newHandler(provider, nil, nil, nil, nil, nil, failoverResolverStub{selectors: []core.ModelSelector{
		{Provider: "openrouter", Model: "openai/gpt-4o-mini"},
		{Provider: "openrouter", Model: "typesafe/jev-1.13"},
	}}, nil)

	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("openai/gpt-6-luna"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, []string{"openai openai gpt-6-luna", "openrouter openrouter typesafe/jev-1.13"}, provider.calls)
}

// OpenRouter reports what it charged as usage.cost; the translated answer
// carries it, so usage records the charge rather than a price from rates.
func TestDecisions_RecordsOpenRoutersReportedCost(t *testing.T) {
	provider := newOpenRouterDecisionsProvider()
	provider.cost = "0.00003"
	usageLogger := &collectingUsageLogger{config: usage.Config{Enabled: true}}
	handler := newHandlerWithAuthorizer(provider, nil, usageLogger, nil, nil, nil, nil, nil, nil)

	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("openrouter/typesafe/jev-1.13"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, usageLogger.entries, 1)
	assert.InDelta(t, 0.00003, usageLogger.entries[0].RawData["cost"], 1e-12)
}

func TestDecisions_PrimeIntellectRoutesDecisionModelsAndRejectsChatAndImageLinks(t *testing.T) {
	provider := newScriptedDecisionsProvider(map[string]string{
		"primeintellect/cloudflare/clef":            "primeintellect",
		"primeintellect/typesafe-ai/jev":            "primeintellect",
		"primeintellect/PrimeIntellect/INTELLECT-4": "primeintellect",
	}, "primeintellect")
	provider.catalog = map[string]core.Model{
		"primeintellect/cloudflare/clef": {ID: "cloudflare/clef", Metadata: &core.ModelMetadata{
			Categories:   []core.ModelCategory{core.CategoryUtility},
			Capabilities: map[string]bool{"vision": true},
		}},
		"primeintellect/typesafe-ai/jev": {ID: "typesafe-ai/jev", Metadata: &core.ModelMetadata{
			Categories:   []core.ModelCategory{core.CategoryUtility},
			Capabilities: map[string]bool{"vision": false},
		}},
		"primeintellect/PrimeIntellect/INTELLECT-4": {ID: "PrimeIntellect/INTELLECT-4", Metadata: &core.ModelMetadata{
			Modes:      []string{"chat"},
			Categories: []core.ModelCategory{core.CategoryTextGeneration},
		}},
	}
	handler := NewHandler(provider, nil, nil, nil)

	// Decision model succeeds.
	c, rec := echotest.Post(t, "/v1/decisions", decisionBody("primeintellect/cloudflare/clef"))
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Inline data URL image succeeds on vision decision model.
	inlineImageBody := `{"model":"primeintellect/cloudflare/clef","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="}]}],"questions":` + decisionQuestions + `}`
	c, rec = echotest.Post(t, "/v1/decisions", inlineImageBody)
	require.NoError(t, handler.Decisions(c))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	// Remote image link is rejected before upstream.
	linkImageBody := `{"model":"primeintellect/cloudflare/clef","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}],"questions":` + decisionQuestions + `}`
	c, rec = echotest.Post(t, "/v1/decisions", linkImageBody)
	require.NoError(t, handler.Decisions(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "base64 data URL")

	// Text-only decision model rejects images.
	textOnlyImageBody := `{"model":"primeintellect/typesafe-ai/jev","input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo="}]}],"questions":` + decisionQuestions + `}`
	c, rec = echotest.Post(t, "/v1/decisions", textOnlyImageBody)
	require.NoError(t, handler.Decisions(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "does not read images")

	// A link to a text-only decision model is not told to send the image inline,
	// which that model could not read either.
	textOnlyLinkBody := `{"model":"primeintellect/typesafe-ai/jev","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}],"questions":` + decisionQuestions + `}`
	c, rec = echotest.Post(t, "/v1/decisions", textOnlyLinkBody)
	require.NoError(t, handler.Decisions(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "does not read images")
	assert.NotContains(t, rec.Body.String(), "base64 data URL")

	// Chat model on primeintellect is rejected.
	c, rec = echotest.Post(t, "/v1/decisions", decisionBody("primeintellect/PrimeIntellect/INTELLECT-4"))
	require.NoError(t, handler.Decisions(c))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "is a chat model, not a decision model")

	assert.Equal(t, []string{
		"primeintellect primeintellect cloudflare/clef",
		"primeintellect primeintellect cloudflare/clef",
	}, provider.calls)
}
