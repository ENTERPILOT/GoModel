package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

type explodingValidationReadCloser struct{}

var benchmarkSelectorValidationBody = []byte(`{
	"provider":"openai",
	"model":"gpt-4o-mini",
	"messages":[{"role":"user","content":"hi"}],
	"response_format":{"type":"json_schema"}
}`)

type modelCountingValidationProvider struct {
	*mockProvider
	modelCount int
}

type staticWorkflowPolicyResolver struct {
	match func(core.WorkflowSelector) (*core.ResolvedWorkflowPolicy, error)
}

func (r *staticWorkflowPolicyResolver) Match(selector core.WorkflowSelector) (*core.ResolvedWorkflowPolicy, error) {
	if r == nil || r.match == nil {
		return nil, nil
	}
	return r.match(selector)
}

func (explodingValidationReadCloser) Read([]byte) (int, error) {
	return 0, errors.New("live request body should not be read")
}

func (explodingValidationReadCloser) Close() error {
	return nil
}

func (p *modelCountingValidationProvider) ModelCount() int {
	return p.modelCount
}

func TestModelValidation(t *testing.T) {
	provider := &mockProvider{
		supportedModels: []string{"gpt-4o-mini", "text-embedding-3-small", "openai/gpt-oss-120b"},
		providerTypes:   map[string]string{"groq/openai/gpt-oss-120b": "groq"},
	}

	tests := []struct {
		name           string
		method         string
		path           string
		body           string
		expectedStatus int
		expectedBody   string
		handlerCalled  bool
	}{
		{
			name:           "valid model on chat completions",
			method:         http.MethodPost,
			path:           "/v1/chat/completions",
			body:           `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`,
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
		{
			name:           "valid provider/model selector",
			method:         http.MethodPost,
			path:           "/v1/chat/completions",
			body:           `{"model":"openai/gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`,
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
		{
			name:           "valid model with provider field",
			method:         http.MethodPost,
			path:           "/v1/chat/completions",
			body:           `{"provider":"openai","model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`,
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
		{
			name:           "valid model on embeddings",
			method:         http.MethodPost,
			path:           "/v1/embeddings",
			body:           `{"model":"text-embedding-3-small","input":"hello"}`,
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
		{
			name:           "valid model on responses",
			method:         http.MethodPost,
			path:           "/v1/responses",
			body:           `{"model":"gpt-4o-mini","input":"hello"}`,
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
		{
			name:           "batch path skips root model validation",
			method:         http.MethodPost,
			path:           "/v1/batches",
			body:           `{"requests":[{"url":"/v1/chat/completions","body":{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}}]}`,
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
		{
			name:           "files path skips root model validation",
			method:         http.MethodPost,
			path:           "/v1/files",
			body:           "",
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
		{
			name:           "missing model returns 400",
			method:         http.MethodPost,
			path:           "/v1/chat/completions",
			body:           `{"messages":[{"role":"user","content":"hi"}]}`,
			expectedStatus: http.StatusBadRequest,
			expectedBody:   "model is required",
			handlerCalled:  false,
		},
		{
			name:           "empty model returns 400",
			method:         http.MethodPost,
			path:           "/v1/embeddings",
			body:           `{"model":"","input":"hello"}`,
			expectedStatus: http.StatusBadRequest,
			expectedBody:   "model is required",
			handlerCalled:  false,
		},
		{
			name:           "unsupported model returns 404 model_not_found",
			method:         http.MethodPost,
			path:           "/v1/chat/completions",
			body:           `{"model":"unsupported-model","messages":[{"role":"user","content":"hi"}]}`,
			expectedStatus: http.StatusNotFound,
			expectedBody:   "model_not_found",
			handlerCalled:  false,
		},
		{
			name:           "provider field keeps slash model raw",
			method:         http.MethodPost,
			path:           "/v1/chat/completions",
			body:           `{"provider":"groq","model":"openai/gpt-oss-120b","messages":[{"role":"user","content":"hi"}]}`,
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
		{
			name:           "non-model path skips validation",
			method:         http.MethodGet,
			path:           "/v1/models",
			body:           "",
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
		{
			name:           "health path skips validation",
			method:         http.MethodGet,
			path:           "/health",
			body:           "",
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
		{
			name:           "invalid JSON passes through to handler",
			method:         http.MethodPost,
			path:           "/v1/chat/completions",
			body:           `{invalid}`,
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handlerCalled := false

			middleware := WorkflowResolution(provider)
			handler := middleware(func(c *echo.Context) error {
				handlerCalled = true
				return c.String(http.StatusOK, "ok")
			})

			var body any
			if tt.body != "" {
				body = tt.body
			}
			c, rec := echotest.Request(t, tt.method, tt.path, body)

			err := handler(c)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedStatus, rec.Code)
			assert.Equal(t, tt.handlerCalled, handlerCalled)

			if tt.expectedBody != "" {
				assert.Contains(t, rec.Body.String(), tt.expectedBody)
			}
		})
	}
}

func TestModelValidation_SetsProviderType(t *testing.T) {
	provider := &mockProvider{supportedModels: []string{"gpt-4o-mini"}}
	var capturedProviderType string

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		capturedProviderType = GetProviderType(c)
		return c.String(http.StatusOK, "ok")
	})

	c, _ := echotest.Post(t, "/v1/chat/completions", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)

	err := handler(c)
	require.NoError(t, err)
	assert.Equal(t, "mock", capturedProviderType)
}

func TestModelValidation_StoresWorkflow(t *testing.T) {
	provider := &mockProvider{supportedModels: []string{"gpt-4o-mini"}}
	var capturedWorkflow *core.Workflow

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		capturedWorkflow = core.GetWorkflow(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	c, _ := echotest.Post(t, "/v1/chat/completions", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`, echotest.WithHeader("X-Request-ID", "workflow-req-123"))

	err := handler(c)
	require.NoError(t, err)

	if assert.NotNil(t, capturedWorkflow) {
		assert.Equal(t, "workflow-req-123", capturedWorkflow.RequestID)
		assert.Equal(t, core.ExecutionModeTranslated, capturedWorkflow.Mode)
		assert.Equal(t, "mock", capturedWorkflow.ProviderType)
		assert.True(t, capturedWorkflow.Capabilities.SemanticExtraction)
		assert.True(t, capturedWorkflow.Capabilities.AliasResolution)
		assert.True(t, capturedWorkflow.Capabilities.ResponseCaching)
		if assert.NotNil(t, capturedWorkflow.Resolution) {
			assert.Equal(t, "gpt-4o-mini", capturedWorkflow.Resolution.Requested.Model)
			assert.Equal(t, "gpt-4o-mini", capturedWorkflow.Resolution.ResolvedSelector.Model)
		}
	}
}

func TestModelValidation_StoresMatchedWorkflowPolicy(t *testing.T) {
	provider := &mockProvider{
		supportedModels: []string{"gpt-4o-mini"},
		providerNames:   map[string]string{"gpt-4o-mini": "mock"},
	}
	var capturedWorkflow *core.Workflow

	policyResolver := &staticWorkflowPolicyResolver{
		match: func(selector core.WorkflowSelector) (*core.ResolvedWorkflowPolicy, error) {
			if selector.Provider == "mock" && selector.Model == "gpt-4o-mini" {
				return &core.ResolvedWorkflowPolicy{
					VersionID:      "workflow-openai-gpt-4o-mini-v3",
					Version:        3,
					ScopeProvider:  "mock",
					ScopeModel:     "gpt-4o-mini",
					Name:           "provider-model",
					WorkflowHash:   "hash-123",
					Features:       core.DefaultWorkflowFeatures(),
					GuardrailsHash: "guardrails-123",
				}, nil
			}
			return &core.ResolvedWorkflowPolicy{
				VersionID: "workflow-global-v1",
				Version:   1,
				Name:      "global",
				Features:  core.DefaultWorkflowFeatures(),
			}, nil
		},
	}

	middleware := WorkflowResolutionWithResolverAndPolicy(provider, nil, policyResolver)
	handler := middleware(func(c *echo.Context) error {
		capturedWorkflow = core.GetWorkflow(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	c, _ := echotest.Post(t, "/v1/chat/completions", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)

	err := handler(c)
	require.NoError(t, err)

	if assert.NotNil(t, capturedWorkflow) && assert.NotNil(t, capturedWorkflow.Policy) {
		assert.Equal(t, "workflow-openai-gpt-4o-mini-v3", capturedWorkflow.Policy.VersionID)
		assert.Equal(t, "guardrails-123", capturedWorkflow.Policy.GuardrailsHash)
	}
}

func TestModelValidation_PassesUserPathToWorkflowPolicyResolver(t *testing.T) {
	provider := &mockProvider{
		supportedModels: []string{"gpt-4o-mini"},
		providerNames:   map[string]string{"gpt-4o-mini": "mock"},
	}
	var capturedSelector core.WorkflowSelector

	policyResolver := &staticWorkflowPolicyResolver{
		match: func(selector core.WorkflowSelector) (*core.ResolvedWorkflowPolicy, error) {
			capturedSelector = selector
			return &core.ResolvedWorkflowPolicy{
				VersionID: "workflow-global-v1",
				Version:   1,
				Name:      "global",
				Features:  core.DefaultWorkflowFeatures(),
			}, nil
		},
	}

	middleware := RequestSnapshotCapture()
	handler := middleware(WorkflowResolutionWithResolverAndPolicy(provider, nil, policyResolver)(func(c *echo.Context) error {
		return c.String(http.StatusOK, "ok")
	}))

	c, _ := echotest.Post(t, "/v1/chat/completions", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`, echotest.WithHeader(core.UserPathHeader, "/team/a/user"))

	err := handler(c)
	require.NoError(t, err)
	assert.Equal(t, "mock", capturedSelector.Provider)
	assert.Equal(t, "gpt-4o-mini", capturedSelector.Model)
	assert.Equal(t, "/team/a/user", capturedSelector.UserPath)
}

func TestWorkflowResolution_StoresPassthroughRouteInfo(t *testing.T) {
	provider := &mockProvider{}
	var capturedWorkflow *core.Workflow

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		capturedWorkflow = core.GetWorkflow(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	c, _ := echotest.Request(t, http.MethodPost, "/p/openai/responses", nil, echotest.WithHeader("X-Request-ID", "pass-req-123"))
	frame := core.NewRequestSnapshot(
		http.MethodPost,
		"/p/openai/responses",
		nil,
		nil,
		nil,
		"application/json",
		[]byte(`{"model":"gpt-5-mini"}`),
		false,
		"pass-req-123",
		nil,
	)
	c.SetRequest(withRequestSnapshotAndPrompt(c.Request(), frame))

	err := handler(c)
	require.NoError(t, err)

	if assert.NotNil(t, capturedWorkflow) {
		assert.Equal(t, "pass-req-123", capturedWorkflow.RequestID)
		assert.Equal(t, core.ExecutionModePassthrough, capturedWorkflow.Mode)
		assert.Equal(t, "openai", capturedWorkflow.ProviderType)
		if assert.NotNil(t, capturedWorkflow.Passthrough) {
			assert.Equal(t, "openai", capturedWorkflow.Passthrough.Provider)
			assert.Equal(t, "responses", capturedWorkflow.Passthrough.RawEndpoint)
			assert.Equal(t, "gpt-5-mini", capturedWorkflow.Passthrough.Model)
			assert.Equal(t, "/p/openai/responses", capturedWorkflow.Passthrough.RequestLogPath)
		}
	}
}

func TestWorkflowResolution_PassthroughProviderNameRouteUsesCanonicalProviderNameForPolicy(t *testing.T) {
	provider := &mockProvider{
		providerTypes: map[string]string{
			"openai_test/gpt-5-mini": "openai",
		},
		providerNames: map[string]string{
			"openai_test/gpt-5-mini": "openai_test",
		},
	}
	var capturedSelector core.WorkflowSelector
	var capturedWorkflow *core.Workflow

	policyResolver := &staticWorkflowPolicyResolver{
		match: func(selector core.WorkflowSelector) (*core.ResolvedWorkflowPolicy, error) {
			capturedSelector = selector
			return &core.ResolvedWorkflowPolicy{
				VersionID: "workflow-passthrough-v1",
				Version:   1,
				Name:      "passthrough",
				Features:  core.DefaultWorkflowFeatures(),
			}, nil
		},
	}

	handler := RequestSnapshotCapture()(RequestBodyCapture()(WorkflowResolutionWithResolverAndPolicy(provider, nil, policyResolver)(func(c *echo.Context) error {
		capturedWorkflow = core.GetWorkflow(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})))

	c, _ := echotest.Post(t, "/p/openai_test/responses", `{"model":"gpt-5-mini"}`)

	err := handler(c)
	require.NoError(t, err)
	assert.Equal(t, "openai_test", capturedSelector.Provider)
	assert.Equal(t, "gpt-5-mini", capturedSelector.Model)
	if assert.NotNil(t, capturedWorkflow) {
		assert.Equal(t, "openai", capturedWorkflow.ProviderType)
		if assert.NotNil(t, capturedWorkflow.Passthrough) {
			assert.Equal(t, "openai", capturedWorkflow.Passthrough.Provider)
		}
	}
}

func TestWorkflowResolution_PopulatesPassthroughProviderFromPathFallback(t *testing.T) {
	provider := &mockProvider{}
	var capturedWorkflow *core.Workflow

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		capturedWorkflow = core.GetWorkflow(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	c, _ := echotest.Request(t, http.MethodPost, "/p/openai/responses", nil, echotest.WithHeader("X-Request-ID", "pass-req-fallback-123"))
	frame := core.NewRequestSnapshot(
		http.MethodPost,
		"/p/openai/responses",
		nil,
		nil,
		nil,
		"application/json",
		[]byte(`{"model":"gpt-5-mini"}`),
		false,
		"pass-req-fallback-123",
		nil,
	)
	env := &core.WhiteBoxPrompt{
		RouteType:     "provider_passthrough",
		OperationType: string(core.OperationProviderPassthrough),
	}
	core.CachePassthroughRouteInfo(env, &core.PassthroughRouteInfo{
		RawEndpoint:    "responses",
		Model:          "gpt-5-mini",
		RequestLogPath: "/p/openai/responses",
	})
	ctx := core.WithRequestSnapshot(c.Request().Context(), frame)
	ctx = core.WithWhiteBoxPrompt(ctx, env)
	c.SetRequest(c.Request().WithContext(ctx))

	err := handler(c)
	require.NoError(t, err)

	if assert.NotNil(t, capturedWorkflow) {
		assert.Equal(t, core.ExecutionModePassthrough, capturedWorkflow.Mode)
		assert.Equal(t, "openai", capturedWorkflow.ProviderType)
		if assert.NotNil(t, capturedWorkflow.Passthrough) {
			assert.Equal(t, "openai", capturedWorkflow.Passthrough.Provider)
			assert.Equal(t, "responses", capturedWorkflow.Passthrough.RawEndpoint)
			assert.Equal(t, "gpt-5-mini", capturedWorkflow.Passthrough.Model)
		}
	}
}

func TestModelValidation_SetsRequestIDInContext(t *testing.T) {
	provider := &mockProvider{supportedModels: []string{"gpt-4o-mini"}}
	var capturedRequestID string

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		capturedRequestID = core.GetRequestID(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	c, _ := echotest.Post(t, "/v1/chat/completions", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`, echotest.WithHeader("X-Request-ID", "test-req-123"))

	err := handler(c)
	require.NoError(t, err)
	assert.Equal(t, "test-req-123", capturedRequestID)
}

func TestModelValidation_DoesNotTreatPrefixOvermatchAsBatchPath(t *testing.T) {
	provider := &mockProvider{supportedModels: []string{"gpt-4o-mini"}}
	var capturedRequestID string

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		capturedRequestID = core.GetRequestID(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	c, rec := echotest.Post(t, "/v1/batchesXYZ", `{"foo":"bar"}`, echotest.WithHeader("X-Request-ID", "test-req-123"))

	err := handler(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, capturedRequestID)
}

func TestModelValidation_BodyRewound(t *testing.T) {
	provider := &mockProvider{supportedModels: []string{"gpt-4o-mini"}}
	var boundReq core.ChatRequest

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		if err := c.Bind(&boundReq); err != nil {
			return err
		}
		return c.String(http.StatusOK, "ok")
	})

	reqBody := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`
	c, _ := echotest.Post(t, "/v1/chat/completions", reqBody)

	err := handler(c)
	require.NoError(t, err)
	assert.Equal(t, "gpt-4o-mini", boundReq.Model)
	assert.Len(t, boundReq.Messages, 1)
}

func TestModelValidation_DoesNotReadLiveBodyWhenSelectorHintsAlreadyExist(t *testing.T) {
	provider := &mockProvider{supportedModels: []string{"gpt-4o-mini"}}
	handlerCalled := false

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		handlerCalled = true
		return c.String(http.StatusOK, "ok")
	})

	c, rec := echotest.Post(t, "/v1/chat/completions", explodingValidationReadCloser{})

	frame := core.NewRequestSnapshot(http.MethodPost, "/v1/chat/completions", nil, nil, nil, "application/json", nil, false, "", nil)
	ctx := core.WithRequestSnapshot(c.Request().Context(), frame)
	ctx = core.WithWhiteBoxPrompt(ctx, &core.WhiteBoxPrompt{
		RouteType:      "openai_compat",
		OperationType:  "chat_completions",
		JSONBodyParsed: true,
		RouteHints: core.RouteHints{
			Model: "gpt-4o-mini",
		},
	})
	c.SetRequest(c.Request().WithContext(ctx))

	err := handler(c)
	require.NoError(t, err)
	assert.True(t, handlerCalled)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestModelValidation_UsesIngressBodyForMissingSelectorHints(t *testing.T) {
	provider := &mockProvider{supportedModels: []string{"gpt-4o-mini"}}
	handlerCalled := false

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		handlerCalled = true
		return c.String(http.StatusOK, "ok")
	})

	c, rec := echotest.Post(t, "/v1/chat/completions", explodingValidationReadCloser{})

	frame := core.NewRequestSnapshot(
		http.MethodPost,
		"/v1/chat/completions",
		nil,
		nil,
		nil,
		"application/json",
		[]byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`),
		false,
		"",
		nil,
	)
	c.SetRequest(withRequestSnapshotAndPrompt(c.Request(), frame))

	err := handler(c)
	require.NoError(t, err)
	assert.True(t, handlerCalled)
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestModelValidation_RegistryNotInitializedReturnsGatewayError(t *testing.T) {
	provider := &modelCountingValidationProvider{
		mockProvider: &mockProvider{},
		modelCount:   0,
	}
	handlerCalled := false

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		handlerCalled = true
		return c.String(http.StatusOK, "ok")
	})

	c, rec := echotest.Post(t, "/v1/chat/completions", `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)

	err := handler(c)
	require.NoError(t, err)
	assert.False(t, handlerCalled)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Contains(t, rec.Body.String(), "model registry not initialized")
}

func TestModelValidation_EnrichesRequestLogEntryWithRequestedModelOnResolutionError(t *testing.T) {
	store := newAliasesTestStore(redirectVM("smart", "gpt-4o", "openai", false))
	catalog := &aliasesTestCatalog{
		supported: map[string]bool{
			"openai/gpt-4o": true,
		},
		providerTypes: map[string]string{
			"openai/gpt-4o": "openai",
		},
		models: map[string]core.Model{
			"openai/gpt-4o": {ID: "gpt-4o", Object: "model"},
		},
	}
	service, err := virtualmodels.NewService(store, catalog, true)
	require.NoError(t, err)
	require.NoError(t, service.Refresh(context.Background()))

	inner := &mockProvider{
		supportedModels: []string{"gpt-4o"},
		providerTypes: map[string]string{
			"openai/gpt-4o": "openai",
		},
	}
	handlerCalled := false

	middleware := WorkflowResolutionWithResolver(inner, service)
	handler := middleware(func(c *echo.Context) error {
		handlerCalled = true
		return c.String(http.StatusOK, "ok")
	})

	c, rec := echotest.Post(t, "/v1/responses", `{"model":"smart","input":"hello"}`)
	entry := &requestlog.LogEntry{Data: &requestlog.LogData{}}
	c.Set(string(requestlog.LogEntryKey), entry)

	err = handler(c)
	require.NoError(t, err)
	assert.False(t, handlerCalled)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), "unsupported model: smart")
	assert.Equal(t, "smart", entry.RequestedModel)
	assert.Empty(t, entry.ResolvedModel)
	assert.Empty(t, entry.Provider)
	assert.Equal(t, "not_found_error", entry.ErrorType)
}

func TestModelValidation_DefersOversizedLiveBodyResolutionToHandler(t *testing.T) {
	provider := &mockProvider{
		supportedModels: []string{"gpt-4o-mini"},
		providerTypes: map[string]string{
			"openai/gpt-4o-mini": "openai",
		},
	}
	var capturedEnv *core.WhiteBoxPrompt
	var capturedProviderType string

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		capturedEnv = core.GetWhiteBoxPrompt(c.Request().Context())
		capturedProviderType = GetProviderType(c)
		return c.String(http.StatusOK, "ok")
	})

	c, rec := echotest.Post(t, "/v1/chat/completions", `{
		"provider":"openai",
		"model":"gpt-4o-mini",
		"messages":[{"role":"user","content":"hi"}]
	}`, echotest.WithHeader("X-Request-ID", "oversized-live-body"))

	frame := core.NewRequestSnapshot(http.MethodPost, "/v1/chat/completions", nil, nil, nil, "application/json", nil, true, "", nil)
	c.SetRequest(withRequestSnapshotAndPrompt(c.Request(), frame))

	err := handler(c)
	require.NoError(t, err)
	require.NotNil(t, capturedEnv)
	assert.Equal(t, "openai", capturedProviderType)
	assert.Nil(t, capturedEnv.CachedChatRequest())
	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestSelectorHintsForValidationFallsBackWhenPeekFindsModelOnly(t *testing.T) {
	largeContent := strings.Repeat("x", int(requestSelectorPeekLimit))
	reqBody := `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"` + largeContent + `"}],"provider":"openai"}`
	c, _ := echotest.Post(t, "/v1/chat/completions", reqBody)

	model, provider, parsed, err := selectorHintsForValidation(c)
	require.NoError(t, err)
	assert.True(t, parsed)
	assert.Equal(t, "gpt-4o-mini", model)
	assert.Equal(t, "openai", provider)
}

func TestModelValidation_DoesNotCacheCanonicalChatRequestWhenRouteHintsAlreadyExist(t *testing.T) {
	provider := &mockProvider{supportedModels: []string{"gpt-4o-mini"}}
	var capturedEnv *core.WhiteBoxPrompt

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		capturedEnv = core.GetWhiteBoxPrompt(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	c, _ := echotest.Post(t, "/v1/chat/completions", explodingValidationReadCloser{})

	frame := core.NewRequestSnapshot(
		http.MethodPost,
		"/v1/chat/completions",
		nil,
		nil,
		nil,
		"application/json",
		[]byte(`{
			"model":"gpt-4o-mini",
			"provider":"openai",
			"messages":[{"role":"user","content":"hi"}],
			"response_format":{"type":"json_schema"}
		}`),
		false,
		"",
		nil,
	)
	c.SetRequest(withRequestSnapshotAndPrompt(c.Request(), frame))

	err := handler(c)
	require.NoError(t, err)
	require.NotNil(t, capturedEnv)
	assert.Nil(t, capturedEnv.CachedChatRequest())
	assert.Equal(t, "gpt-4o-mini", capturedEnv.RouteHints.Model)
	assert.Equal(t, "openai", capturedEnv.RouteHints.Provider)
}

func TestModelValidation_DoesNotCacheCanonicalResponsesRequestWhenRouteHintsAlreadyExist(t *testing.T) {
	provider := &mockProvider{supportedModels: []string{"gpt-4o-mini"}}
	var capturedEnv *core.WhiteBoxPrompt

	middleware := WorkflowResolution(provider)
	handler := middleware(func(c *echo.Context) error {
		capturedEnv = core.GetWhiteBoxPrompt(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	c, _ := echotest.Post(t, "/v1/responses", explodingValidationReadCloser{})

	frame := core.NewRequestSnapshot(
		http.MethodPost,
		"/v1/responses",
		nil,
		nil,
		nil,
		"application/json",
		[]byte(`{
			"model":"gpt-4o-mini",
			"input":[{"type":"message","role":"user","content":"hi","x_trace":{"id":"trace-1"}}]
		}`),
		false,
		"",
		nil,
	)
	c.SetRequest(withRequestSnapshotAndPrompt(c.Request(), frame))

	err := handler(c)
	require.NoError(t, err)
	require.NotNil(t, capturedEnv)
	assert.Nil(t, capturedEnv.CachedResponsesRequest())
	assert.Equal(t, "gpt-4o-mini", capturedEnv.RouteHints.Model)
}

func TestSelectorHintsFromJSONGJSON_MatchesStdlibSemantics(t *testing.T) {
	tests := []struct {
		name         string
		body         string
		wantModel    string
		wantProvider string
		wantParsed   bool
	}{
		{name: "model and provider strings", body: `{"provider":"openai","model":"gpt-4o-mini"}`, wantModel: "gpt-4o-mini", wantProvider: "openai", wantParsed: true},
		{name: "duplicate selector fields use first occurrence", body: `{"provider":"openai","provider":"anthropic","model":"blocked","model":"gpt-4o-mini"}`, wantModel: "blocked", wantProvider: "openai", wantParsed: true},
		{name: "duplicate null selector keeps first string value", body: `{"provider":"openai","provider":null,"model":"gpt-4o-mini","model":null}`, wantModel: "gpt-4o-mini", wantProvider: "openai", wantParsed: true},
		{name: "duplicate invalid selector field keeps first value", body: `{"provider":"openai","provider":123}`, wantProvider: "openai", wantParsed: true},
		{name: "model only", body: `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`, wantModel: "gpt-4o-mini", wantParsed: true},
		{name: "null selector fields", body: `{"provider":null,"model":null}`, wantParsed: true},
		{name: "missing selector fields", body: `{"messages":[{"role":"user","content":"hi"}]}`, wantParsed: true},
		{name: "invalid json", body: `not json`, wantParsed: false},
		{name: "array root", body: `[]`, wantParsed: false},
		{name: "numeric model", body: `{"model":123}`, wantParsed: false},
		{name: "numeric provider", body: `{"provider":123}`, wantParsed: false},
		{name: "mixed valid and invalid selector", body: `{"model":"gpt-4o-mini","provider":123}`, wantParsed: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotModel, gotProvider, gotParsed := selectorHintsFromJSONGJSON([]byte(tt.body))
			assert.Equal(t, tt.wantModel, gotModel)
			assert.Equal(t, tt.wantProvider, gotProvider)
			assert.Equal(t, tt.wantParsed, gotParsed)
		})
	}
}

func BenchmarkSelectorHintsFromJSONGJSON(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		model, provider, parsed := selectorHintsFromJSONGJSON(benchmarkSelectorValidationBody)
		if !parsed || model != "gpt-4o-mini" || provider != "openai" {
			b.Fatalf("unexpected selector hints: parsed=%v model=%q provider=%q", parsed, model, provider)
		}
	}
}

func TestWorkflowResolutionWithResolver_UsesExplicitAliasResolverWithoutProviderDecorator(t *testing.T) {
	catalog := aliasesTestCatalog{
		supported: map[string]bool{
			"anthropic/claude-opus-4-6": true,
			"openai/gpt-5-nano":         true,
		},
		providerTypes: map[string]string{
			"anthropic/claude-opus-4-6": "anthropic",
			"openai/gpt-5-nano":         "openai",
		},
		models: map[string]core.Model{
			"anthropic/claude-opus-4-6": {ID: "claude-opus-4-6", Object: "model"},
			"openai/gpt-5-nano":         {ID: "gpt-5-nano", Object: "model"},
		},
	}

	service, err := virtualmodels.NewService(newAliasesTestStore(
		redirectVM("anthropic/claude-opus-4-6", "gpt-5-nano", "openai", true),
	), &catalog, true)
	require.NoError(t, err)
	err = service.Refresh(context.Background())
	require.NoError(t, err)

	provider := &mockProvider{
		supportedModels: []string{"gpt-5-nano"},
		providerTypes: map[string]string{
			"openai/gpt-5-nano": "openai",
		},
	}
	var capturedWorkflow *core.Workflow

	middleware := WorkflowResolutionWithResolver(provider, service)
	handler := middleware(func(c *echo.Context) error {
		capturedWorkflow = core.GetWorkflow(c.Request().Context())
		return c.String(http.StatusOK, "ok")
	})

	c, rec := echotest.Post(t, "/v1/chat/completions", `{"model":"anthropic/claude-opus-4-6","messages":[{"role":"user","content":"hi"}]}`)

	err = handler(c)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, rec.Code)
	if assert.NotNil(t, capturedWorkflow) && assert.NotNil(t, capturedWorkflow.Resolution) {
		assert.Equal(t, "openai", capturedWorkflow.ProviderType)
		assert.True(t, capturedWorkflow.Resolution.AliasApplied)
		assert.Equal(t, "anthropic/claude-opus-4-6", capturedWorkflow.RequestedQualifiedModel())
		assert.Equal(t, "openai/gpt-5-nano", capturedWorkflow.ResolvedQualifiedModel())
	}
}

func TestModelValidation_GeminiSmallAndOversizedPayloads(t *testing.T) {
	provider := &mockProvider{
		supportedModels: []string{
			"deepseek-v4.1-flash:free",
			"deepseek-v4.1-flash-1017",
		},
		providerTypes: map[string]string{
			"deepseek-v4.1-flash:free":             "openrouter",
			"tokenharbor/deepseek-v4.1-flash-1017": "tokenharbor",
		},
	}

	t.Run("small <64KB body retains path model and stream hint", func(t *testing.T) {
		e := echo.New()
		var capturedWorkflow *core.Workflow
		var capturedEnv *core.WhiteBoxPrompt

		handler := RequestSnapshotCapture()(RequestBodyCapture()(WorkflowResolution(provider)(func(c *echo.Context) error {
			capturedWorkflow = core.GetWorkflow(c.Request().Context())
			capturedEnv = core.GetWhiteBoxPrompt(c.Request().Context())
			return c.String(http.StatusOK, "ok")
		})))

		req := httptest.NewRequest(
			http.MethodPost,
			"/v1beta/models/deepseek-v4.1-flash:free:streamGenerateContent?alt=sse",
			strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`),
		)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		require.NoError(t, handler(e.NewContext(req, rec)))

		assert.Equal(t, http.StatusOK, rec.Code)
		require.NotNil(t, capturedEnv)
		assert.True(t, capturedEnv.JSONBodyParsed)
		assert.True(t, capturedEnv.StreamRequested)
		assert.Equal(t, "deepseek-v4.1-flash:free", capturedEnv.RouteHints.Model)
		require.NotNil(t, capturedWorkflow)
		require.NotNil(t, capturedWorkflow.Resolution)
		assert.Equal(t, "deepseek-v4.1-flash:free", capturedWorkflow.Resolution.Requested.Model)
	})

	t.Run("oversized >100KB body bypasses inline snapshot and resolves path model", func(t *testing.T) {
		e := echo.New()
		var preResolutionModel string
		var preResolutionParsed bool
		var postValidationParsed bool
		var capturedWorkflow *core.Workflow
		var capturedEnv *core.WhiteBoxPrompt
		var capturedLen int

		capturePreResolution := func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c *echo.Context) error {
				if env := core.GetWhiteBoxPrompt(c.Request().Context()); env != nil {
					preResolutionModel = env.RouteHints.Model
					preResolutionParsed = env.JSONBodyParsed
				}
				return next(c)
			}
		}

		handler := RequestSnapshotCapture()(capturePreResolution(RequestBodyCapture()(WorkflowResolution(provider)(func(c *echo.Context) error {
			capturedWorkflow = core.GetWorkflow(c.Request().Context())
			capturedEnv = core.GetWhiteBoxPrompt(c.Request().Context())
			postValidationParsed = capturedEnv != nil && capturedEnv.JSONBodyParsed
			body, err := requestBodyBytes(c)
			if err != nil {
				return err
			}
			capturedLen = len(body)
			return c.String(http.StatusOK, "ok")
		}))))

		largeText := strings.Repeat("a", 110*1024)
		rawBody := `{"contents":[{"role":"user","parts":[{"text":"` + largeText + `"}]}]}`
		req := httptest.NewRequest(
			http.MethodPost,
			"/v1beta/models/tokenharbor/deepseek-v4.1-flash-1017:generateContent",
			strings.NewReader(rawBody),
		)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		require.NoError(t, handler(e.NewContext(req, rec)))

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, len(rawBody), capturedLen)
		assert.Equal(t, "tokenharbor/deepseek-v4.1-flash-1017", preResolutionModel)
		assert.False(t, preResolutionParsed)
		assert.False(t, postValidationParsed)
		require.NotNil(t, capturedEnv)
		assert.False(t, capturedEnv.StreamRequested)
		assert.Equal(t, "deepseek-v4.1-flash-1017", capturedEnv.RouteHints.Model)
		assert.Equal(t, "tokenharbor", capturedEnv.RouteHints.Provider)
		require.NotNil(t, capturedWorkflow)
		assert.Equal(t, "tokenharbor", capturedWorkflow.ProviderType)
		require.NotNil(t, capturedWorkflow.Resolution)
		assert.Equal(t, "tokenharbor/deepseek-v4.1-flash-1017", capturedWorkflow.Resolution.Requested.Model)
		assert.Equal(t, "tokenharbor/deepseek-v4.1-flash-1017", capturedWorkflow.ResolvedQualifiedModel())
	})
}

func TestSelectorHintsForValidation_GeminiPathFallbackWithoutReadingBody(t *testing.T) {
	t.Run("without WhiteBoxPrompt uses path model without reading body", func(t *testing.T) {
		e := echo.New()
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash:free:generateContent", nil)
		req.Body = explodingValidationReadCloser{}
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		model, provider, parsed, err := selectorHintsForValidation(c)
		require.NoError(t, err)
		assert.True(t, parsed)
		assert.Equal(t, "deepseek-v4.1-flash:free", model)
		assert.Equal(t, "", provider)
	})

	t.Run("with parsed WhiteBoxPrompt missing model falls back to path model", func(t *testing.T) {
		e := echo.New()
		req := httptest.NewRequest(http.MethodPost, "/v1beta/models/deepseek-v4.1-flash-1017:streamGenerateContent?alt=sse", nil)
		req.Body = explodingValidationReadCloser{}
		ctx := core.WithWhiteBoxPrompt(req.Context(), &core.WhiteBoxPrompt{
			RouteType:      "gemini",
			OperationType:  string(core.OperationChatCompletions),
			JSONBodyParsed: true,
			RouteHints:     core.RouteHints{Provider: "google"},
		})
		req = req.WithContext(ctx)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		model, provider, parsed, err := selectorHintsForValidation(c)
		require.NoError(t, err)
		assert.True(t, parsed)
		assert.Equal(t, "deepseek-v4.1-flash-1017", model)
		assert.Equal(t, "google", provider)
	})
}
