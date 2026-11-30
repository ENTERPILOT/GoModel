package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/users"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

// A user path whose allowlist names only a virtual model may call it by
// name, in every dialect and across its failover targets, but not the models
// behind it directly.
func TestAllowlistNamingVirtualModel(t *testing.T) {
	rows := []users.User{{UserPath: "/eng", AllowedModels: []string{"team-model"}}}
	bodies := map[string]string{
		"/v1/chat/completions":      `{"model":"%s","messages":[{"role":"user","content":"hi"}]}`,
		"/v1/responses":             `{"model":"%s","input":"hi"}`,
		"/v1/messages":              `{"model":"%s","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
		"/v1/messages/count_tokens": `{"model":"%s","messages":[{"role":"user","content":"hi"}]}`,
	}
	body := func(path, model string) string {
		return strings.Replace(bodies[path], "%s", model, 1)
	}

	for path := range bodies {
		t.Run(path+" by name", func(t *testing.T) {
			f := newPolicyFixture(t, rows...)
			rec := f.post(t, "/eng", path, body(path, "team-model"))
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		})
		t.Run(path+" target requested directly", func(t *testing.T) {
			f := newPolicyFixture(t, rows...)
			rec := f.post(t, "/eng", path, body(path, "openai/gpt-5"))
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "not available for this API key")
			assert.Empty(t, f.provider.chatCalls)
			assert.Empty(t, f.provider.responsesCalls)
		})
	}

	t.Run("failover reaches the second target", func(t *testing.T) {
		f := newPolicyFixture(t, rows...)
		f.failPrimary()
		rec := f.post(t, "/eng", "/v1/chat/completions", body("/v1/chat/completions", "team-model"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, []string{"openai/gpt-5", "openai/gpt-5-mini"}, f.provider.chatCalls)
	})

	t.Run("a path without the name is still denied", func(t *testing.T) {
		f := newPolicyFixture(t, users.User{UserPath: "/eng", AllowedModels: []string{"other-model"}})
		rec := f.post(t, "/eng", "/v1/chat/completions", body("/v1/chat/completions", "team-model"))
		require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "not available for this API key")
	})
}

// GET /v1/models lists a virtual model the caller's allowlist names, without
// the model behind it, whether the list is the key's or the user path's.
func TestListModels_AllowlistNamingVirtualModel(t *testing.T) {
	named := []string{"smart"}
	tests := []struct {
		name string
		rows []users.User
		ctx  func(context.Context) context.Context
	}{
		{
			name: "key allowlist",
			ctx:  func(ctx context.Context) context.Context { return core.WithCredentialAllowedModels(ctx, named) },
		},
		{
			name: "user path allowlist",
			rows: []users.User{{UserPath: "/eng", AllowedModels: named}},
			ctx:  func(ctx context.Context) context.Context { return core.WithEffectiveUserPath(ctx, "/eng/alice") },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			catalog := &aliasesTestCatalog{
				supported:     map[string]bool{"openai/gpt-4o": true},
				providerTypes: map[string]string{"openai/gpt-4o": "openai"},
				models:        map[string]core.Model{"openai/gpt-4o": {ID: "gpt-4o", Object: "model", OwnedBy: "openai"}},
			}
			service, err := virtualmodels.NewService(newAliasesTestStore(
				redirectVM("smart", "gpt-4o", "openai", true),
				redirectVM("other", "gpt-4o", "openai", true),
			), catalog, true)
			require.NoError(t, err)
			require.NoError(t, service.Refresh(ctx))
			userService, err := users.NewService(&policyTestUserStore{rows: tt.rows}, catalog)
			require.NoError(t, err)
			require.NoError(t, userService.Refresh(ctx))
			service.SetAccessPolicy(userService)

			handler := NewHandler(&mockProvider{modelsResponse: &core.ModelsResponse{
				Object: "list",
				Data:   []core.Model{{ID: "gpt-4o", Object: "model", OwnedBy: "openai"}},
			}}, nil, nil, nil)
			handler.exposedModelLister = service
			handler.modelAuthorizer = service

			c, rec := echotest.Get(t, "/v1/models")
			c.SetRequest(c.Request().WithContext(tt.ctx(c.Request().Context())))
			require.NoError(t, handler.ListModels(c))

			ids := []string{}
			for _, model := range echotest.Decode[core.ModelsResponse](t, rec).Data {
				ids = append(ids, model.ID)
			}
			assert.Equal(t, []string{"smart"}, ids)
		})
	}
}
