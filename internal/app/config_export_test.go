package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/budget"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/mcpgateway"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/openai"
	"github.com/enterpilot/gomodel/internal/ratelimit"
	"github.com/enterpilot/gomodel/internal/requestparams"
	"github.com/enterpilot/gomodel/internal/storage"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
	"github.com/enterpilot/gomodel/internal/tagging"
	"github.com/enterpilot/gomodel/internal/users"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

const exportTestConfig = `
server:
  master_key: ${env:EXPORT_TEST_MASTER_KEY}
providers:
  openai:
    type: openai
    api_key: ${env:EXPORT_TEST_OPENAI_KEY}
    workload_identity:
      identity_token: wi-literal-do-not-leak
users:
  - path: /declared
    description: from config.yaml
budgets:
  enabled: true
  provider_billed_cache_hits: false
  user_paths:
    - path: /team
      limits:
        - period: daily
          amount: 10
tagging:
  headers:
    - header: X-Team
`

// loadExportConfig loads exportTestConfig from a fresh directory, with a
// fresh SQLite database.
func loadExportConfig(t *testing.T, data string) *config.LoadResult {
	t.Helper()
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("config", 0o755))
	require.NoError(t, os.WriteFile("config/config.yaml", []byte(data), 0o600))
	t.Setenv("STORAGE_TYPE", "sqlite")
	t.Setenv("SQLITE_PATH", filepath.Join(t.TempDir(), "export.db"))
	loaded, err := config.Load()
	require.NoError(t, err, data)
	return loaded
}

// isolateEnv unsets every environment variable but those the OS and test
// runner need, so a developer's OPENAI_API_KEY or GOMODEL_MASTER_KEY does
// not change what the test loads. They are restored when the test ends.
func isolateEnv(t *testing.T) {
	t.Helper()
	keep := map[string]bool{"PATH": true, "HOME": true, "TMPDIR": true, "TMP": true, "TEMP": true, "SYSTEMROOT": true}
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		if name == "" || keep[strings.ToUpper(name)] {
			continue
		}
		t.Setenv(name, value)
		require.NoError(t, os.Unsetenv(name))
	}
}

func exportTestFactory() *providers.ProviderFactory {
	factory := providers.NewProviderFactory()
	factory.Add(openai.Registration)
	return factory
}

// seedDashboardObjects saves the objects a dashboard user would: some with
// literal secrets, one holding a reference, some shadowed by config.yaml,
// and a user description written to read the master key once reloaded.
func seedDashboardObjects(t *testing.T, db sqlx.DB) {
	t.Helper()
	ctx := context.Background()
	creds, err := providers.NewSQLCredentialStore(ctx, db)
	require.NoError(t, err)
	for _, cred := range []providers.ManagedProviderCredential{
		{Name: "groq", Type: "groq", APIKeys: []string{"gsk-literal-do-not-leak", "${env:EXPORT_TEST_GROQ_SECOND}"}, Enabled: true},
		{Name: "old", Type: "openai", APIKeys: []string{"sk-old-do-not-leak"}},
		{Name: "openai", Type: "openai", APIKeys: []string{"sk-shadowed-do-not-leak"}, Enabled: true},
	} {
		require.NoError(t, creds.Upsert(ctx, cred))
	}
	servers, err := mcpgateway.NewSQLStore(ctx, db)
	require.NoError(t, err)
	require.NoError(t, servers.Upsert(ctx, mcpgateway.ManagedServer{
		Name: "linear", URL: "https://mcp.linear.app/mcp", Transport: "http", Enabled: true,
		Headers: map[string]string{"Authorization": "Bearer lin-literal-do-not-leak", "X-Org": "${env:EXPORT_TEST_LINEAR_ORG}"},
	}))
	userStore, err := users.NewSQLStore(ctx, db)
	require.NoError(t, err)
	require.NoError(t, userStore.Upsert(ctx, users.User{UserPath: "/declared", Description: "shadowed"}))
	require.NoError(t, userStore.Upsert(ctx, users.User{UserPath: "/tenant", Description: "${env:EXPORT_TEST_MASTER_KEY}"}))
	models, err := virtualmodels.NewSQLStore(ctx, db)
	require.NoError(t, err)
	require.NoError(t, models.Upsert(ctx, virtualmodels.VirtualModel{Source: "smart", Targets: []virtualmodels.Target{{Provider: "openai", Model: "gpt-4o", ReasoningEffort: "low"}}, ReasoningEffort: "high", ContextWindow: new(128000), MaxOutputTokens: new(16000), Enabled: true}))
	rules, err := tagging.NewSQLStore(ctx, db)
	require.NoError(t, err)
	require.NoError(t, rules.SaveRules(ctx, []tagging.Rule{{Header: "X-Cost-Center", Prefix: "cc-", Delimiter: ","}, {Header: "x-team"}}))
	budgets, err := budget.NewSQLStore(ctx, db)
	require.NoError(t, err)
	require.NoError(t, budgets.UpsertBudgets(ctx, []budget.Budget{
		{Scope: budget.ScopeUserPath, Subject: "/team", PeriodSeconds: budget.PeriodDailySeconds, Amount: 99, Source: budget.SourceManual},
		{Scope: budget.ScopeLabel, Subject: "mobile", PeriodSeconds: 7200, Amount: 3, CostBasis: budget.CostBasisBilled, Source: budget.SourceManual},
	}))
}

func TestExportConfig(t *testing.T) {
	isolateEnv(t)
	t.Setenv("EXPORT_TEST_MASTER_KEY", "mk-do-not-leak")
	t.Setenv("EXPORT_TEST_OPENAI_KEY", "sk-env-do-not-leak")
	t.Setenv("GOMODEL_ENCRYPTION_KEY", "export-test-key")
	loaded := loadExportConfig(t, exportTestConfig)
	withSQL(t, loaded, func(db sqlx.DB) { seedDashboardObjects(t, db) })
	ctx := context.Background()
	// Sealed at rest, as the dashboard stores them.
	_, err := ReencryptSecrets(ctx, ReencryptOptions{Config: loaded})
	require.NoError(t, err)

	out, err := ExportConfig(ctx, ConfigExportOptions{Config: loaded, Factory: exportTestFactory(), Now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)})
	require.NoError(t, err)
	body := string(out)

	for _, secret := range []string{"mk-do-not-leak", "sk-env-do-not-leak", "gsk-literal", "sk-old", "sk-shadowed", "lin-literal", "wi-literal", "export-test-key"} {
		assert.NotContains(t, body, secret)
	}
	assert.True(t, strings.HasPrefix(body, "# GoModel configuration exported 2026-01-02T03:04:05Z"), body)

	var doc struct {
		*config.Config `yaml:",inline"`
		Providers      map[string]config.RawProviderConfig `yaml:"providers"`
	}
	doc.Config = &config.Config{}
	decoder := yaml.NewDecoder(strings.NewReader(body))
	decoder.KnownFields(true)
	require.NoError(t, decoder.Decode(&doc), body)

	assert.Equal(t, "${env:EXPORT_TEST_MASTER_KEY}", doc.Server.MasterKey)
	assert.Equal(t, "${env:EXPORT_TEST_OPENAI_KEY}", doc.Providers["openai"].APIKey)
	assert.Equal(t, "${env:GOMODEL_PROVIDERS_GROQ_API_KEY}", doc.Providers["groq"].APIKey)
	assert.Equal(t, []string{"${env:EXPORT_TEST_GROQ_SECOND}"}, doc.Providers["groq"].APIKeys)
	assert.Equal(t, "${env:GOMODEL_PROVIDERS_OPENAI_WORKLOAD_IDENTITY_IDENTITY_TOKEN}", doc.Providers["openai"].WorkloadIdentity.IdentityToken)
	assert.NotContains(t, doc.Providers, "old")
	linear := doc.MCP.Servers["linear"]
	assert.Equal(t, "Bearer ${env:GOMODEL_MCP_SERVERS_LINEAR_HEADERS_AUTHORIZATION}", linear.Headers["Authorization"])
	assert.Equal(t, "${env:EXPORT_TEST_LINEAR_ORG}", linear.Headers["X-Org"])
	assert.Equal(t, []config.UserConfig{
		{Path: "/declared", Description: "from config.yaml"},
		{Path: "/tenant", Description: "$${env:EXPORT_TEST_MASTER_KEY}"},
	}, doc.Users)
	require.Len(t, doc.VirtualModels, 1)
	assert.Equal(t, "smart", doc.VirtualModels[0].Source)
	assert.Equal(t, "high", doc.VirtualModels[0].ReasoningEffort)
	assert.Equal(t, new(128000), doc.VirtualModels[0].ContextWindow)
	assert.Equal(t, new(16000), doc.VirtualModels[0].MaxOutputTokens)
	assert.Equal(t, []config.VirtualModelTargetConfig{{Provider: "openai", Model: "gpt-4o", ReasoningEffort: "low"}}, doc.VirtualModels[0].Targets)
	assert.Equal(t, []config.TaggingHeaderConfig{{Header: "X-Team", Delimiter: ","}, {Header: "X-Cost-Center", Prefix: "cc-", Delimiter: ","}}, doc.Tagging.Headers)
	// The amount edited in the dashboard wins over config.yaml's, as at start.
	assert.Equal(t, []config.BudgetUserPathConfig{{Path: "/team", Limits: []config.BudgetLimitConfig{{Period: "daily", PeriodSeconds: budget.PeriodDailySeconds, Amount: 99, CostBasis: "provider"}}}}, doc.Budgets.UserPaths)
	// Without billed budgets, enforced on provider cost; see TestExportBudgets.
	assert.Equal(t, []config.BudgetLabelConfig{{Label: "mobile", Limits: []config.BudgetLimitConfig{{PeriodSeconds: 7200, Amount: 3, CostBasis: "provider"}}}}, doc.Budgets.Labels)

	// Loaded as config.yaml, the export runs the same gateway, and the
	// description reads back as text, not the master key.
	t.Setenv("GOMODEL_PROVIDERS_GROQ_API_KEY", "gsk-new")
	t.Setenv("GOMODEL_MCP_SERVERS_LINEAR_HEADERS_AUTHORIZATION", "lin-new")
	t.Setenv("EXPORT_TEST_GROQ_SECOND", "gsk-second")
	t.Setenv("EXPORT_TEST_LINEAR_ORG", "acme")
	reloaded := loadExportConfig(t, body)
	require.NoError(t, reloaded.ResolveSecrets(ctx))
	assert.Equal(t, "mk-do-not-leak", reloaded.Config.Server.MasterKey)
	assert.Equal(t, "${env:EXPORT_TEST_MASTER_KEY}", reloaded.Config.Users[1].Description)
	assert.Equal(t, "Bearer lin-new", reloaded.Config.MCP.Servers["linear"].Headers["Authorization"])
	assert.False(t, reloaded.Config.Budgets.ProviderBilledCacheHits, "settings beside the budgets keep their value")
}

func TestExportConfigKeepsVirtualModelParams(t *testing.T) {
	// A gateway rebuilt from an export must force and default the same
	// parameters as the one exported: a token cap, store: false, and a null
	// that strips a key are controls, whether declared or saved in the
	// dashboard.
	isolateEnv(t)
	loaded := loadExportConfig(t, `
virtual_models:
  - source: declared
    target: openai/gpt-4o
    params:
      max_tokens: 128
      stop: null
    default_params:
      temperature: 0.7
`)
	sets := func(values map[string]any) requestparams.Set {
		set, err := requestparams.FromAny(values)
		require.NoError(t, err)
		return set
	}
	saved := virtualmodels.VirtualModel{
		Source:  "capped",
		Targets: []virtualmodels.Target{{Provider: "openai", Model: "gpt-4o", Meta: map[string]any{"tier": "premium"}}},
		Params: sets(map[string]any{
			"max_tokens":           256,
			"store":                false,
			"seed":                 int64(9007199254740993),
			"service_tier":         "flex",
			"chat_template_kwargs": map[string]any{"enable_thinking": false},
			"stop":                 nil,
		}),
		DefaultParams: sets(map[string]any{"temperature": 0.2, "metadata": map[string]any{"team": "platform"}}),
		Enabled:       true,
	}
	secret := virtualmodels.VirtualModel{
		Source:  "signed",
		Targets: []virtualmodels.Target{{Provider: "openai", Model: "gpt-4o"}},
		Params:  sets(map[string]any{"extra_body": map[string]any{"api_key": "param-key-do-not-leak"}}),
		Enabled: true,
	}
	ctx := context.Background()
	withSQL(t, loaded, func(db sqlx.DB) {
		models, err := virtualmodels.NewSQLStore(ctx, db)
		require.NoError(t, err)
		require.NoError(t, models.Upsert(ctx, saved))
		require.NoError(t, models.Upsert(ctx, secret))
	})

	out, err := ExportConfig(ctx, ConfigExportOptions{Config: loaded, Factory: exportTestFactory()})
	require.NoError(t, err)
	assert.NotContains(t, string(out), "param-key-do-not-leak")

	reloaded := loadExportConfig(t, string(out))
	models, err := virtualmodels.ConfigModels(reloaded.Config.VirtualModels)
	require.NoError(t, err)
	bySource := make(map[string]virtualmodels.VirtualModel, len(models))
	for _, model := range models {
		bySource[model.Source] = model
	}
	require.Len(t, bySource, 3)

	assertParams := func(want, got requestparams.Set) {
		t.Helper()
		require.Len(t, got, len(want))
		for key, value := range want {
			require.Contains(t, got, key)
			if value == nil {
				assert.Nil(t, got[key], key)
				continue
			}
			// Both sides are encoded by FromAny, so equal values are equal
			// text; JSONEq reads numbers as float64 and would miss a
			// rounded integer.
			assert.Equal(t, string(value), string(got[key]), key)
		}
	}
	assertParams(sets(map[string]any{"max_tokens": 128, "stop": nil}), bySource["declared"].Params)
	assertParams(sets(map[string]any{"temperature": 0.7}), bySource["declared"].DefaultParams)
	assertParams(saved.Params, bySource["capped"].Params)
	assertParams(saved.DefaultParams, bySource["capped"].DefaultParams)
	require.Len(t, bySource["capped"].Targets, 1)
	assert.Equal(t, map[string]any{"tier": "premium"}, bySource["capped"].Targets[0].Meta)
	// A secret in a parameter is written as a reference, like any other.
	assert.Contains(t, string(bySource["signed"].Params["extra_body"]), "${env:")
}

func TestExportConfigKeepsAccessPoliciesLoadable(t *testing.T) {
	// An access policy has no targets: its source selects the models it
	// gates. Written with its own model as a target, it would read back as a
	// redirect to itself and stop the gateway started from the export.
	isolateEnv(t)
	ctx := context.Background()
	registry := providers.NewModelRegistry()
	registry.RegisterProviderWithNameAndType(catalogProvider(core.Model{ID: "gpt-4.1-mini", Object: "model"}), "openai", "openai")
	require.NoError(t, registry.Initialize(ctx))
	// start loads the virtual models as the gateway does when it starts.
	start := func(loaded *config.LoadResult) (*virtualmodels.Service, func()) {
		shared, err := storage.New(ctx, loaded.Config.Storage.BackendConfig())
		require.NoError(t, err)
		result, err := virtualmodels.New(ctx, loaded.Config, shared, registry, []string{"openai"})
		if err != nil {
			_ = shared.Close()
		}
		require.NoError(t, err)
		return result.Service, func() {
			_ = result.Close()
			_ = shared.Close()
		}
	}

	policies := []virtualmodels.VirtualModel{
		{Source: "openai/gpt-4.1-mini", UserPaths: []string{"/team/b"}, Enabled: true},
		{Source: "gpt-4.1-mini", UserPaths: []string{"/team/c"}, Enabled: true},
		{Source: "openai/", UserPaths: []string{"/team"}, Enabled: true},
	}
	loaded := loadExportConfig(t, "providers:\n  openai:\n    type: openai\n")
	saved, stop := start(loaded)
	for _, policy := range policies {
		require.NoError(t, saved.Upsert(ctx, policy), policy.Source)
	}
	stop()

	out, err := ExportConfig(ctx, ConfigExportOptions{Config: loaded, Factory: exportTestFactory()})
	require.NoError(t, err)

	exported, stop := start(loadExportConfig(t, string(out)))
	defer stop()
	bySource := make(map[string]virtualmodels.VirtualModel, len(policies))
	for _, model := range exported.List() {
		bySource[model.Source] = model
	}
	require.Len(t, bySource, len(policies), string(out))
	for _, policy := range policies {
		require.Contains(t, bySource, policy.Source)
		got := bySource[policy.Source]
		assert.Equal(t, virtualmodels.KindPolicy, got.Kind(), policy.Source)
		assert.Equal(t, policy.UserPaths, got.UserPaths, policy.Source)
	}
}

func TestExportRateLimitsPrefersDashboardEdits(t *testing.T) {
	ten, five, three := int64(10), int64(5), int64(3)
	declared := config.RateLimitsConfig{
		Enabled: true, FlushInterval: 7,
		UserPaths: []config.RateLimitUserPathConfig{
			{Path: "/team", Limits: []config.RateLimitRuleConfig{{Period: "minute", MaxRequests: &ten}}},
			{Path: "/other", Limits: []config.RateLimitRuleConfig{{Period: "minute", MaxRequests: &three}}},
		},
	}
	stored := []ratelimit.Rule{
		{Scope: ratelimit.ScopeUserPath, Subject: "/team", PeriodSeconds: 60, MaxRequests: &five, Source: ratelimit.SourceManual},
		{Scope: ratelimit.ScopeUserPath, Subject: "/other", PeriodSeconds: 60, MaxRequests: &ten, Source: ratelimit.SourceConfig},
	}

	got, err := exportRateLimits(declared, stored)
	require.NoError(t, err)

	assert.Equal(t, 7, got.FlushInterval)
	require.Len(t, got.UserPaths, 2)
	limits := map[string]int64{}
	for _, entry := range got.UserPaths {
		require.Len(t, entry.Limits, 1)
		limits[entry.Path] = *entry.Limits[0].MaxRequests
	}
	assert.Equal(t, map[string]int64{"/team": 5, "/other": 3}, limits, "a dashboard edit wins; a stale config row does not")
}

func TestExportConfigKeepsInactiveProvidersAndHidesKeyCopies(t *testing.T) {
	isolateEnv(t)
	t.Setenv("OPENAI_API_KEY", "sk-env-literal-do-not-leak")
	loaded := loadExportConfig(t, `
providers:
  openai:
    type: openai
  backup:
    type: openai
    api_key: ${EXPORT_TEST_UNSET_KEY}
    base_url: https://${EXPORT_TEST_UNSET_HOST}/v1
users:
  - path: /pasted
    description: sk-env-literal-do-not-leak
virtual_models:
  - source: fallback
    targets:
      - provider: backup
        model: gpt-4o-mini
`)
	ctx := context.Background()

	out, err := ExportConfig(ctx, ConfigExportOptions{Config: loaded, Factory: exportTestFactory()})
	require.NoError(t, err)
	body := string(out)

	assert.NotContains(t, body, "sk-env-literal-do-not-leak", "a copy of a key a variable supplied is redacted too")
	var doc struct {
		Providers map[string]config.RawProviderConfig `yaml:"providers"`
	}
	require.NoError(t, yaml.Unmarshal(out, &doc), body)
	assert.Equal(t, "${env:OPENAI_API_KEY}", doc.Providers["openai"].APIKey)
	assert.Contains(t, doc.Providers, "backup", "a declared provider without credentials stays declared")

	// Loaded back, the virtual model still finds its target provider.
	reloaded := loadExportConfig(t, body)
	assert.Contains(t, reloaded.RawProviders, "backup")
	assert.Contains(t, body, `api_key: "${EXPORT_TEST_UNSET_KEY}"`, "written as config.yaml held it")
	assert.Contains(t, body, `base_url: "https://${EXPORT_TEST_UNSET_HOST}/v1"`, "an unset variable inside a value too")
}
