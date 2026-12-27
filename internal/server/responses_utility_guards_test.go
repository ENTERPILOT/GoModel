package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/budget"
	"github.com/enterpilot/gomodel/internal/conversationstore"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/plugins"
	"github.com/enterpilot/gomodel/internal/ratelimit"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/usage"
	"github.com/enterpilot/gomodel/internal/users"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
	"github.com/enterpilot/gomodel/pluginapi"
)

var responsesUtilityPaths = []string{"/v1/responses/input_tokens", "/v1/responses/compact"}

func utilityTestProvider() *mockProvider {
	return &mockProvider{
		supportedModels: []string{"gpt-5-mini"},
		providerTypes:   map[string]string{"gpt-5-mini": "mock"},
	}
}

func postUtility(t *testing.T, srv *Server, path, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// The utility endpoints forward the prompt upstream, so a caller denied the
// model is refused before anything reaches the provider.
func TestResponsesUtility_EnforcesModelAccess(t *testing.T) {
	for _, path := range responsesUtilityPaths {
		t.Run(path, func(t *testing.T) {
			provider := utilityTestProvider()
			authorizer := &recordingModelAuthorizer{err: core.NewInvalidRequestError("model access denied", nil)}
			srv := New(provider, &Config{ModelAuthorizer: authorizer})

			rec := postUtility(t, srv, path, `{"model":"gpt-5-mini","input":"hello"}`)

			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, "gpt-5-mini", authorizer.lastSelector.Model)
			assert.Empty(t, provider.capturedResponseUtilityReqs)
		})
	}
}

// Prompt guardrails see the input the utility endpoints forward, as they do
// for /v1/responses, so a redacting guardrail cannot be bypassed by counting
// or compacting instead of generating.
func TestResponsesUtility_AppliesPromptGuardrails(t *testing.T) {
	for _, path := range responsesUtilityPaths {
		t.Run(path, func(t *testing.T) {
			provider := utilityTestProvider()
			patcher := &redactingPatcher{}
			srv := New(provider, &Config{TranslatedRequestPatcher: patcher})

			rec := postUtility(t, srv, path, `{"model":"gpt-5-mini","input":"my pet is a zebra"}`)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Len(t, patcher.seen, 1)
			require.Len(t, provider.capturedResponseUtilityReqs, 1)
			forwarded, err := json.Marshal(provider.capturedResponseUtilityReqs[0].Input)
			require.NoError(t, err)
			assert.NotContains(t, string(forwarded), "zebra")
			assert.Contains(t, string(forwarded), "[animal]")
		})
	}
}

type shortCircuitPatcher struct{}

func (shortCircuitPatcher) PatchChatRequest(_ context.Context, req *core.ChatRequest) (*core.ChatRequest, error) {
	return req, nil
}

func (shortCircuitPatcher) PatchResponsesRequest(_ context.Context, req *core.ResponsesRequest) (*core.ResponsesRequest, error) {
	return req, &plugins.ShortCircuit{
		Instance: "canned",
		Decision: pluginapi.Decision{Action: pluginapi.ActionRespond, Message: "blocked by policy"},
	}
}

// A prompt plugin configured with ActionRespond cannot synthesize a token
// count or encrypted compaction block; the request must be rejected cleanly
// with 400 rather than leaking an unhandled ShortCircuit as a 500.
func TestResponsesUtility_ShortCircuitBlocksWith400(t *testing.T) {
	for _, path := range responsesUtilityPaths {
		t.Run(path, func(t *testing.T) {
			provider := utilityTestProvider()
			srv := New(provider, &Config{TranslatedRequestPatcher: shortCircuitPatcher{}})

			rec := postUtility(t, srv, path, `{"model":"gpt-5-mini","input":"hello"}`)

			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "blocked by policy")
			assert.Empty(t, provider.capturedResponseUtilityReqs)
		})
	}
}

// User-path ceilings, virtual-model overrides, and user-path default_model
// apply to /v1/responses/compact and /v1/responses/input_tokens identically to
// /v1/responses, clamping max_output_tokens and reasoning.effort and dropping
// vendor-specific extra reasoning controls before the body reaches upstream.
func TestResponsesUtility_EnforcesCeilingsOverridesAndDefaultModel(t *testing.T) {
	rows := []users.User{
		{
			UserPath:           "/team",
			DefaultModel:       "team-gpt",
			MaxOutputTokens:    1000,
			MaxReasoningEffort: "low",
		},
	}
	vms := []virtualmodels.VirtualModel{
		{
			Source:  "team-gpt",
			Enabled: true,
			Targets: []virtualmodels.Target{
				{Provider: "openai", Model: "gpt-5", Weight: 1},
			},
		},
	}

	for _, path := range responsesUtilityPaths {
		t.Run(path, func(t *testing.T) {
			f := newUpstreamFixture(t, rows, vms)

			rec := f.post(t, "/team", path, `{"input":"hello","max_output_tokens":32000,"reasoning":{"effort":"high"},"thinking_budget":16000,"reasoning_effort":"max"}`)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			sent := f.sent(t, "openai")
			assert.Equal(t, "gpt-5", sent["model"])
			assert.Equal(t, 1000, number(t, sent, "max_output_tokens"))
			assert.Equal(t, "low", object(t, sent, "reasoning")["effort"])
			assert.NotContains(t, sent, "thinking_budget")
			assert.NotContains(t, sent, "reasoning_effort")
		})
	}
}

// Request rate limits gate both /v1/responses/compact and
// /v1/responses/input_tokens so a rate-limited key cannot burn upstream quota.
func TestResponsesUtility_EnforcesRateLimit(t *testing.T) {
	for _, path := range responsesUtilityPaths {
		t.Run(path, func(t *testing.T) {
			provider := utilityTestProvider()
			limiter := newTestRateLimitService(t, rateLimitRuleWithRequests("/team", 1))
			srv := New(provider, &Config{RateLimiter: limiter})

			first := postUtility(t, srv, path, `{"model":"gpt-5-mini","input":"hello"}`, "X-GoModel-User-Path", "/team")
			require.Equal(t, http.StatusOK, first.Code, first.Body.String())
			assert.Equal(t, "1", first.Header().Get("X-Ratelimit-Limit-Requests"))
			assert.Equal(t, "0", first.Header().Get("X-Ratelimit-Remaining-Requests"))

			second := postUtility(t, srv, path, `{"model":"gpt-5-mini","input":"hello"}`, "X-GoModel-User-Path", "/team")
			require.Equal(t, http.StatusTooManyRequests, second.Code, second.Body.String())
			assert.Contains(t, second.Body.String(), "rate_limit_exceeded")
			assert.NotEmpty(t, second.Header().Get("Retry-After"))
			assert.Len(t, provider.capturedResponseUtilityReqs, 1)
		})
	}
}

// POST /v1/responses/compact is a billed model call: an exhausted spend budget
// rejects it with 429 budget_exceeded (while unbilled /v1/responses/input_tokens
// stays usable), and a successful compaction logs priced usage, charges token
// rate-limit windows via UsageTap, and reports X-GoModel-Cost + usage.cost when
// ResponseCostEnabled is active.
func TestCompactResponse_EnforcesBudgetMetersUsageAndReportsCost(t *testing.T) {
	t.Run("budget exceeded blocks compact but not input_tokens", func(t *testing.T) {
		provider := utilityTestProvider()
		srv := New(provider, &Config{
			BudgetChecker: exceededBudgetChecker{scope: budget.ScopeUserPath},
		})

		compactRec := postUtility(t, srv, "/v1/responses/compact", `{"model":"gpt-5-mini","input":"hello"}`, "X-GoModel-User-Path", "/team")
		require.Equal(t, http.StatusTooManyRequests, compactRec.Code, compactRec.Body.String())
		assert.Contains(t, compactRec.Body.String(), "budget_exceeded")
		assert.Empty(t, provider.capturedResponseUtilityReqs)

		countRec := postUtility(t, srv, "/v1/responses/input_tokens", `{"model":"gpt-5-mini","input":"hello"}`, "X-GoModel-User-Path", "/team")
		require.Equal(t, http.StatusOK, countRec.Code, countRec.Body.String())
		assert.Len(t, provider.capturedResponseUtilityReqs, 1)
	})

	t.Run("records priced usage, charges token rate-limit window, and returns response cost", func(t *testing.T) {
		provider := &mockProvider{
			supportedModels: []string{"gpt-5-mini"},
			providerTypes:   map[string]string{"openai-eu/gpt-5-mini": "openai"},
			providerNames:   map[string]string{"openai-eu/gpt-5-mini": "openai-eu"},
			responseCompactResponse: &core.ResponseCompactResponse{
				ID:     "cmp_priced_1",
				Object: "response.compaction",
				Usage: &core.ResponsesUsage{
					InputTokens:  1000,
					OutputTokens: 500,
					TotalTokens:  1500,
				},
			},
		}
		maxTokens := int64(1000)
		limiter := newTestRateLimitService(t, ratelimit.Rule{
			Subject:       "/team",
			PeriodSeconds: ratelimit.PeriodMinuteSeconds,
			MaxTokens:     &maxTokens,
		})
		usageLogger := &collectingUsageLogger{config: usage.Config{Enabled: true}}
		tappedLogger := ratelimit.NewUsageTap(usageLogger, limiter)
		inRate, outRate := 2.0, 8.0
		pricing := &mockPricingResolver{
			pricing: &core.ModelPricing{InputPerMtok: &inRate, OutputPerMtok: &outRate},
		}

		srv := New(provider, &Config{
			RateLimiter:         limiter,
			UsageLogger:         tappedLogger,
			PricingResolver:     pricing,
			ResponseCostEnabled: true,
		})

		first := postUtility(t, srv, "/v1/responses/compact", `{"model":"openai-eu/gpt-5-mini","input":"hello"}`, "X-GoModel-User-Path", "/team")
		require.Equal(t, http.StatusOK, first.Code, first.Body.String())

		// 1000 * $2/1M ($0.002) + 500 * $8/1M ($0.004) = $0.006
		assert.Equal(t, "0.006", first.Header().Get(responseCostHeader))
		assert.Equal(t, "USD", first.Header().Get(responseCostCurrencyHeader))

		var decoded map[string]any
		require.NoError(t, json.Unmarshal(first.Body.Bytes(), &decoded))
		assert.Equal(t, "openai-eu", decoded["provider"])
		usageObj := object(t, decoded, "usage")
		assert.InDelta(t, 0.006, usageObj["cost"].(float64), 1e-12)

		require.Len(t, usageLogger.entries, 1)
		entry := usageLogger.entries[0]
		assert.Equal(t, "gpt-5-mini", entry.Model)
		assert.Equal(t, "openai", entry.Provider)
		assert.Equal(t, "openai-eu", entry.ProviderName)
		assert.Equal(t, "/v1/responses/compact", entry.Endpoint)
		assert.Equal(t, "/team", entry.UserPath)
		assert.Equal(t, 1000, entry.InputTokens)
		assert.Equal(t, 500, entry.OutputTokens)
		assert.Equal(t, 1500, entry.TotalTokens)
		require.NotNil(t, entry.TotalCost)
		assert.InDelta(t, 0.006, *entry.TotalCost, 1e-12)

		// The 1500 consumed tokens saturated the 1000-token/min window via UsageTap,
		// so the next call is rejected with 429 rate_limit_exceeded.
		second := postUtility(t, srv, "/v1/responses/compact", `{"model":"openai-eu/gpt-5-mini","input":"again"}`, "X-GoModel-User-Path", "/team")
		require.Equal(t, http.StatusTooManyRequests, second.Code, second.Body.String())
		assert.Contains(t, second.Body.String(), "rate_limit_exceeded")
	})
}

// Multi-instance routing sends utility calls to the configured provider
// instance name (e.g. "openai-b") rather than the generic provider type
// ("openai"), and stamps the resolved model + route onto the request log.
func TestResponsesUtility_RoutesToConfiguredProviderInstance(t *testing.T) {
	for _, path := range responsesUtilityPaths {
		t.Run(path, func(t *testing.T) {
			provider := &mockProvider{
				supportedModels: []string{"gpt-5-mini"},
				providerTypes: map[string]string{
					"openai-a/gpt-5-mini": "openai",
					"openai-b/gpt-5-mini": "openai",
				},
				providerNames: map[string]string{
					"openai-a/gpt-5-mini": "openai-a",
					"openai-b/gpt-5-mini": "openai-b",
				},
			}
			handler := newHandlerWithAuthorizer(provider, nil, nil, nil, nil, nil, nil, nil, nil)
			logEntry := &requestlog.LogEntry{Data: &requestlog.LogData{}}
			c, rec := echotest.Post(t, path, `{"model":"openai-b/gpt-5-mini","input":"hello"}`,
				echotest.WithValue(string(requestlog.LogEntryKey), logEntry),
			)

			var err error
			if path == "/v1/responses/compact" {
				err = handler.CompactResponse(c)
			} else {
				err = handler.ResponseInputTokens(c)
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

			require.Len(t, provider.capturedResponseUtility, 1)
			assert.Equal(t, "openai-b", provider.capturedResponseUtility[0].provider)
			assert.Equal(t, "openai-b/gpt-5-mini", logEntry.ResolvedModel)
			assert.Equal(t, "openai", logEntry.Provider)
			assert.Equal(t, "openai-b", logEntry.ProviderName)
		})
	}
}

// Scoped callers cannot pass another tenant's previous_response_id or
// conversation to /v1/responses/compact or /v1/responses/input_tokens to have
// the provider resolve foreign history under the gateway's shared credential.
func TestResponsesUtility_EnforcesPreviousResponseAndConversationScope(t *testing.T) {
	for _, path := range responsesUtilityPaths {
		t.Run(path+"/previous_response_id", func(t *testing.T) {
			provider := previousResponseTestProvider(t, "openai")
			srv := New(provider, nil)
			storeChainedResponse(t, srv.handler.currentResponseStore(), "resp_tenant_b", "openai", "/tenant-b")

			callScoped := func(scopePath string) *httptest.ResponseRecorder {
				c, rec := echotest.Post(t, path, `{"model":"gpt-5-mini","input":"next","previous_response_id":"resp_tenant_b"}`)
				c.SetRequest(c.Request().WithContext(core.WithAccessScope(c.Request().Context(), core.AccessScope{UserPath: scopePath})))
				var err error
				if path == "/v1/responses/compact" {
					err = srv.handler.CompactResponse(c)
				} else {
					err = srv.handler.ResponseInputTokens(c)
				}
				require.NoError(t, err)
				return rec
			}

			foreignRec := callScoped("/tenant-a")
			require.Equal(t, http.StatusNotFound, foreignRec.Code, foreignRec.Body.String())
			assert.Empty(t, provider.capturedResponseUtilityReqs)

			ownerRec := callScoped("/tenant-b")
			require.Equal(t, http.StatusOK, ownerRec.Code, ownerRec.Body.String())
			require.Len(t, provider.capturedResponseUtilityReqs, 1)
			assert.Equal(t, "resp_tenant_b", provider.capturedResponseUtilityReqs[0].PreviousResponseID)
		})

		t.Run(path+"/conversation", func(t *testing.T) {
			provider := utilityTestProvider()
			srv := New(provider, nil)
			convStore := srv.handler.conversations().conversationStore
			require.NoError(t, convStore.Create(context.Background(), &conversationstore.StoredConversation{
				Conversation: &core.Conversation{ID: "conv_b", Object: "conversation"},
				Items:        []json.RawMessage{json.RawMessage(`{"id":"item_1","type":"message","role":"user","content":[{"type":"input_text","text":"secret turn"}]}`)},
				UserPath:     "/tenant-b",
			}))

			callScoped := func(scopePath string) *httptest.ResponseRecorder {
				c, rec := echotest.Post(t, path, `{"model":"gpt-5-mini","input":"follow up","conversation":"conv_b"}`)
				c.SetRequest(c.Request().WithContext(core.WithAccessScope(c.Request().Context(), core.AccessScope{UserPath: scopePath})))
				var err error
				if path == "/v1/responses/compact" {
					err = srv.handler.CompactResponse(c)
				} else {
					err = srv.handler.ResponseInputTokens(c)
				}
				require.NoError(t, err)
				return rec
			}

			foreignRec := callScoped("/tenant-a")
			require.Equal(t, http.StatusNotFound, foreignRec.Code, foreignRec.Body.String())
			assert.Empty(t, provider.capturedResponseUtilityReqs)

			ownerRec := callScoped("/tenant-b")
			require.Equal(t, http.StatusOK, ownerRec.Code, ownerRec.Body.String())
			require.Len(t, provider.capturedResponseUtilityReqs, 1)
			forwarded := provider.capturedResponseUtilityReqs[0]
			assert.Nil(t, forwarded.Conversation, "gateway conversation id is expanded locally before forwarding")
			items, ok := forwarded.Input.([]any)
			require.True(t, ok, "forwarded input = %#v, want []any", forwarded.Input)
			require.Len(t, items, 2)
			firstTurn, err := json.Marshal(items[0])
			require.NoError(t, err)
			assert.Contains(t, string(firstTurn), "secret turn")
			assert.NotContains(t, string(firstTurn), "item_1", "gateway conversation item id is stripped before forwarding")
			secondTurn, err := json.Marshal(items[1])
			require.NoError(t, err)
			assert.Contains(t, string(secondTurn), "follow up")

			stored, err := convStore.Get(context.Background(), "conv_b")
			require.NoError(t, err)
			assert.Len(t, stored.Items, 1, "utility routes must not append a turn to the conversation store")
		})
	}
}

// Failover on /v1/responses/compact and /v1/responses/input_tokens skips
// non-native targets (e.g. anthropic), sweeps to eligible native failover
// targets when the primary fails or is rate-saturated, strips foreign
// extra_content before sending upstream, and enforces ceilings on the failover
// target.
func TestResponsesUtility_FailoverAndForeignExtraContentSanitization(t *testing.T) {
	vms := []virtualmodels.VirtualModel{
		{
			Source:   "resilient-gpt",
			Strategy: virtualmodels.StrategyFailover,
			Enabled:  true,
			Targets: []virtualmodels.Target{
				{Provider: "anthropic", Model: "claude-sonnet-4-5"},
				{Provider: "openai", Model: "gpt-5"},
			},
		},
	}

	t.Run("saturated primary defers to eligible native failover and strips foreign extra_content", func(t *testing.T) {
		for _, path := range responsesUtilityPaths {
			t.Run(path, func(t *testing.T) {
				f := newUpstreamFixture(t, cappedRows, vms)
				// Saturate primary provider "anthropic" with a 1-request provider rule.
				one := int64(1)
				limiter := newTestRateLimitService(t, ratelimit.Rule{
					Scope:         ratelimit.ScopeProvider,
					Subject:       "anthropic",
					PeriodSeconds: ratelimit.PeriodMinuteSeconds,
					MaxRequests:   &one,
				})
				_, err := limiter.Acquire(ratelimit.Subjects{UserPath: "/capped", Provider: "anthropic", Model: "anthropic/claude-sonnet-4-5"}, ratelimitTestTime())
				require.NoError(t, err)
				f.handler.rateLimiter = limiter

				body := `{"model":"resilient-gpt","input":[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"gAAA-primary"},{"type":"message","role":"user","content":"hi","extra_content":{"google":{"thought_signature":"sig"}}}],"max_output_tokens":32000,"reasoning":{"effort":"high"}}`
				rec := f.post(t, "/capped", path, body)
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

				sent := f.sent(t, "openai")
				assert.Equal(t, "gpt-5", sent["model"])
				assert.Equal(t, 1000, number(t, sent, "max_output_tokens"))
				assert.Equal(t, "low", object(t, sent, "reasoning")["effort"])
				items, ok := sent["input"].([]any)
				require.True(t, ok)
				require.Len(t, items, 2)
				reasoningItem, ok := items[0].(map[string]any)
				require.True(t, ok)
				assert.NotContains(t, reasoningItem, "encrypted_content", "cross-provider utility failover must strip foreign encrypted_content")
				assert.Contains(t, reasoningItem, "summary")
				messageItem, ok := items[1].(map[string]any)
				require.True(t, ok)
				assert.NotContains(t, messageItem, "extra_content")
			})
		}
	})

	t.Run("exhausted backup spend budget skips compaction failover but allows free input_tokens failover", func(t *testing.T) {
		for _, tt := range []struct {
			path       string
			wantStatus int
		}{
			{path: "/v1/responses/input_tokens", wantStatus: http.StatusOK},
			{path: "/v1/responses/compact", wantStatus: http.StatusTooManyRequests},
		} {
			t.Run(tt.path, func(t *testing.T) {
				f := newUpstreamFixture(t, cappedRows, vms)
				// Saturate primary provider "anthropic" so failover sweeps to "openai".
				one := int64(1)
				limiter := newTestRateLimitService(t, ratelimit.Rule{
					Scope:         ratelimit.ScopeProvider,
					Subject:       "anthropic",
					PeriodSeconds: ratelimit.PeriodMinuteSeconds,
					MaxRequests:   &one,
				})
				_, err := limiter.Acquire(ratelimit.Subjects{UserPath: "/capped", Provider: "anthropic", Model: "anthropic/claude-sonnet-4-5"}, ratelimitTestTime())
				require.NoError(t, err)
				f.handler.rateLimiter = limiter
				// Exhaust the backup provider's spend budget (primary "anthropic" stays within budget).
				f.handler.budgetChecker = providerExhaustedBudgetChecker{exhaustedProvider: "openai"}

				rec := f.post(t, "/capped", tt.path, `{"model":"resilient-gpt","input":"hi"}`)
				require.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			})
		}
	})
}

type providerExhaustedBudgetChecker struct {
	exhaustedProvider string
}

func (c providerExhaustedBudgetChecker) Check(_ context.Context, subjects budget.Subjects, _ time.Time) error {
	if subjects.Provider == c.exhaustedProvider {
		return &budget.ExceededError{Result: budget.CheckResult{
			Budget:    budget.Budget{Scope: budget.ScopeProvider, Subject: subjects.Provider, PeriodSeconds: budget.PeriodDailySeconds, Amount: 1},
			PeriodEnd: time.Now().UTC().Add(time.Hour),
			Spent:     2,
			HasUsage:  true,
		}}
	}
	return nil
}

func (c providerExhaustedBudgetChecker) ProviderWithinBudget(_ context.Context, providerName string) bool {
	return providerName != c.exhaustedProvider
}

func (c providerExhaustedBudgetChecker) FailoverWithinBudget(_ context.Context, _, target string) bool {
	return target != c.exhaustedProvider
}

func ratelimitTestTime() (now time.Time) {
	return time.Now().UTC()
}

type nonUtilityProvider struct {
	core.RoutableProvider
}

type nilUtilityResponseProvider struct {
	*mockProvider
}

func (nilUtilityResponseProvider) CountResponseInputTokens(context.Context, string, *core.ResponsesRequest) (*core.ResponseInputTokensResponse, error) {
	return nil, nil
}

func (nilUtilityResponseProvider) CompactResponse(context.Context, string, *core.ResponsesRequest) (*core.ResponseCompactResponse, error) {
	return nil, nil
}

func TestResponsesUtility_ErrorHandlingBranches(t *testing.T) {
	for _, path := range responsesUtilityPaths {
		t.Run(path, func(t *testing.T) {
			// Invalid JSON body -> 400.
			srv := New(utilityTestProvider(), nil)
			badJSON := postUtility(t, srv, path, `{"model":`)
			assert.Equal(t, http.StatusBadRequest, badJSON.Code)

			// Router without NativeResponseUtilityRoutableProvider -> 501.
			noRouterSrv := New(&nonUtilityProvider{RoutableProvider: utilityTestProvider()}, nil)
			noRouterRec := postUtility(t, noRouterSrv, path, `{"model":"gpt-5-mini","input":"hi"}`)
			assert.Equal(t, http.StatusNotImplemented, noRouterRec.Code)
			assert.Contains(t, noRouterRec.Body.String(), "unsupported_response_operation")

			// Provider returning unsupported_response_operation -> 501.
			unsupportedProvider := utilityTestProvider()
			unsupportedProvider.responseUtilityErr = unsupportedResponseOperation("not supported")
			unsupportedSrv := New(unsupportedProvider, nil)
			unsupportedRec := postUtility(t, unsupportedSrv, path, `{"model":"gpt-5-mini","input":"hi"}`)
			assert.Equal(t, http.StatusNotImplemented, unsupportedRec.Code)

			// Provider returning nil response without error -> 502.
			nilSrv := New(&nilUtilityResponseProvider{mockProvider: utilityTestProvider()}, nil)
			nilRec := postUtility(t, nilSrv, path, `{"model":"gpt-5-mini","input":"hi"}`)
			assert.Equal(t, http.StatusBadGateway, nilRec.Code)
		})
	}
}
