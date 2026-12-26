package config

import (
	"context"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// exportYAML resolves cfg with secrets, as Load and ResolveSecrets do, and
// exports it with providers.
func exportYAML(t *testing.T, secrets *Secrets, cfg *Config, providers map[string]RawProviderConfig, environ []string, secretFields ...string) string {
	t.Helper()
	require.NoError(t, secrets.ResolveFields(context.Background(), "", cfg))
	require.NoError(t, secrets.ResolveFields(context.Background(), "providers", &providers))
	out, err := (&LoadResult{Secrets: secrets}).ExportYAML(ExportDocument{Config: cfg, Providers: providers, SecretFields: secretFields}, environ)
	require.NoError(t, err)
	return string(out)
}

// exportedValue decodes out and returns the string at path.
func exportedValue(t *testing.T, out string, path ...string) string {
	t.Helper()
	var doc map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(out), &doc))
	var node any = doc
	for _, key := range path {
		if list, ok := node.([]any); ok {
			i, err := strconv.Atoi(key)
			require.NoError(t, err)
			require.Less(t, i, len(list))
			node = list[i]
			continue
		}
		m, ok := node.(map[string]any)
		require.True(t, ok, "%s is not a mapping in:\n%s", key, out)
		node = m[key]
	}
	value, ok := node.(string)
	require.True(t, ok, "%v is %T, not a string", path, node)
	return value
}

func TestExportYAMLWritesSecretsAsReferences(t *testing.T) {
	secrets := vaultSecrets(t, map[string]string{"master": "mk-from-vault", "pg": "pg-pass"})
	cfg := buildDefaultConfig()
	cfg.Server.MasterKey = "${vault:master}"
	cfg.Storage.PostgreSQL.URL = "postgres://app:${vault:pg}@db:5432/gomodel"
	cfg.Storage.EncryptionKey = "enc-from-env"
	cfg.Storage.MongoDB.URL = "mongodb://root:literal-pass@mongo:27017"
	cfg.Cache.Model.ModelList.URL = "https://example.com/models.json"
	cfg.MCP.Servers = map[string]MCPServerConfig{
		"github": {URL: "https://mcp.example.com", Headers: map[string]string{
			"Authorization": "Bearer gh-from-env",
			"X-Team":        "literal-team",
		}},
	}
	environ := []string{"GOMODEL_ENCRYPTION_KEY=enc-from-env", "GITHUB_PAT=gh-from-env"}

	out := exportYAML(t, secrets, cfg, nil, environ)

	assert.Equal(t, "${vault:master}", exportedValue(t, out, "server", "master_key"))
	assert.Equal(t, "postgres://app:${vault:pg}@db:5432/gomodel", exportedValue(t, out, "storage", "postgresql", "url"))
	assert.Equal(t, "${env:GOMODEL_ENCRYPTION_KEY}", exportedValue(t, out, "storage", "encryption_key"))
	assert.Equal(t, "${env:MONGODB_URL}", exportedValue(t, out, "storage", "mongodb", "url"))
	assert.Contains(t, out, "# secret not exported: set MONGODB_URL")
	assert.Equal(t, "https://example.com/models.json", exportedValue(t, out, "cache", "model", "model_list", "url"))
	assert.Equal(t, "Bearer ${env:GITHUB_PAT}", exportedValue(t, out, "mcp", "servers", "github", "headers", "Authorization"))
	assert.Equal(t, "${env:GOMODEL_MCP_SERVERS_GITHUB_HEADERS_X_TEAM}", exportedValue(t, out, "mcp", "servers", "github", "headers", "X-Team"))
	for _, secret := range []string{"mk-from-vault", "pg-pass", "enc-from-env", "literal-pass", "gh-from-env", "literal-team"} {
		assert.NotContains(t, out, secret)
	}
}

func TestExportYAMLProviders(t *testing.T) {
	secrets := vaultSecrets(t, map[string]string{"openai": "sk-vault"})
	providers := map[string]RawProviderConfig{
		"openai": {Type: "openai", APIKey: "${vault:openai}", APIKeys: []string{"sk-literal"}, BaseURL: "https://api.openai.com/v1"},
		"proxied": {
			Type:   "anthropic",
			APIKey: "sk-ant-env",
			Proxy:  ProviderProxy{URL: "socks5://user:proxy-pass@10.0.0.1:1080"},
		},
		"accounts": {
			Type:    "groq",
			APIKeys: []string{"${vault:openai}", "sk-second-account"},
			Proxy:   ProviderProxy{KeyURLs: []string{"http://egress-a:3128", "socks5://user:key-proxy-pass@10.0.0.2:1080"}},
		},
	}

	out := exportYAML(t, secrets, buildDefaultConfig(), providers, []string{"ANTHROPIC_API_KEY=sk-ant-env"})

	assert.Equal(t, "${vault:openai}", exportedValue(t, out, "providers", "openai", "api_key"))
	assert.Contains(t, out, `- "${env:GOMODEL_PROVIDERS_OPENAI_API_KEYS_0}" # secret not exported: set GOMODEL_PROVIDERS_OPENAI_API_KEYS_0`)
	assert.Equal(t, "https://api.openai.com/v1", exportedValue(t, out, "providers", "openai", "base_url"))
	assert.Equal(t, "${env:ANTHROPIC_API_KEY}", exportedValue(t, out, "providers", "proxied", "api_key"))
	assert.Equal(t, "${env:GOMODEL_PROVIDERS_PROXIED_PROXY_URL}", exportedValue(t, out, "providers", "proxied", "proxy_url"))
	assert.Contains(t, out, "- http://egress-a:3128")
	assert.Contains(t, out, `- "${env:GOMODEL_PROVIDERS_ACCOUNTS_PROXY_URL_1}"`)
	for _, secret := range []string{"sk-vault", "sk-literal", "sk-ant-env", "proxy-pass", "key-proxy-pass", "sk-second-account"} {
		assert.NotContains(t, out, secret)
	}
}

func TestExportYAMLUntypedSettings(t *testing.T) {
	var ext yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte("address: https://vault.example.com\ntoken: hvs-literal\nrole_id: ${env:VAULT_ROLE}\nnested:\n  clientSecret: cs-literal\n"), &ext))
	cfg := buildDefaultConfig()
	cfg.Extensions = map[string]yaml.Node{"vaults": *ext.Content[0]}
	cfg.Guardrails.Rules = []GuardrailRuleConfig{{
		Name: "scan", Type: "presidio",
		Config: map[string]any{"endpoint": "https://presidio", "subscription": "sub-literal", "max_tokens": 10},
	}}

	out := exportYAML(t, NewSecrets(), cfg, nil, nil, "guardrails.rules[0].config.subscription")

	assert.Equal(t, "https://vault.example.com", exportedValue(t, out, "extensions", "vaults", "address"))
	assert.Equal(t, "${env:GOMODEL_EXTENSIONS_VAULTS_TOKEN}", exportedValue(t, out, "extensions", "vaults", "token"))
	assert.Equal(t, "${env:VAULT_ROLE}", exportedValue(t, out, "extensions", "vaults", "role_id"))
	assert.Equal(t, "${env:GOMODEL_EXTENSIONS_VAULTS_NESTED_CLIENTSECRET}", exportedValue(t, out, "extensions", "vaults", "nested", "clientSecret"))
	assert.Contains(t, out, "endpoint: https://presidio")
	assert.Contains(t, out, "max_tokens: 10")
	assert.NotContains(t, out, "hvs-literal")
	assert.NotContains(t, out, "cs-literal")
	assert.NotContains(t, out, "sub-literal")
}

func TestExportYAMLRedactsSecretsUnderUnknownNames(t *testing.T) {
	// A credential under a setting name no rule recognizes is still caught
	// when it equals a resolved secret or is a URL carrying a password.
	secrets := vaultSecrets(t, map[string]string{"mail": "mail-secret"})
	cfg := buildDefaultConfig()
	cfg.Server.MasterKey = "${vault:mail}"
	cfg.Guardrails.Rules = []GuardrailRuleConfig{{
		Name: "notify", Type: "mailer",
		Config: map[string]any{"smtp_pw": "mail-secret", "relay": "smtp://bot:relay-pass@mail.example.com:587", "server": "smtp://mail.example.com"},
	}}

	out := exportYAML(t, secrets, cfg, nil, nil)

	assert.Equal(t, "${env:GOMODEL_GUARDRAILS_RULES_0_CONFIG_SMTP_PW}", exportedValue(t, out, "guardrails", "rules", "0", "config", "smtp_pw"))
	assert.NotContains(t, out, "mail-secret")
	assert.NotContains(t, out, "relay-pass")
	assert.Contains(t, out, "server: smtp://mail.example.com")
}

func TestExportYAMLSkipsMovedValue(t *testing.T) {
	// A reference resolved at a path whose value has since changed is not
	// written back there: it no longer describes what the path holds.
	secrets := vaultSecrets(t, map[string]string{"a": "key-a"})
	cfg := buildDefaultConfig()
	cfg.Server.MasterKey = "${vault:a}"
	require.NoError(t, secrets.ResolveFields(context.Background(), "", cfg))
	cfg.Server.MasterKey = "moved-literal"

	out, err := (&LoadResult{Secrets: secrets}).ExportYAML(ExportDocument{Config: cfg}, nil)
	require.NoError(t, err)

	assert.Equal(t, "${env:GOMODEL_MASTER_KEY}", exportedValue(t, string(out), "server", "master_key"))
	assert.NotContains(t, string(out), "moved-literal")
}

func TestExportYAMLHeaderAndNulls(t *testing.T) {
	out, err := (&LoadResult{Secrets: NewSecrets()}).ExportYAML(ExportDocument{Config: buildDefaultConfig(), Header: "Exported for review."}, nil)
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(string(out), "# Exported for review.\n"), string(out))
	assert.NotContains(t, string(out), "null")
	assert.NotContains(t, string(out), "\nproviders:")
	assert.NotContains(t, string(out), "virtual_models:", "a nil list is left out")
}

func TestExportYAMLRoundTrips(t *testing.T) {
	clearAllConfigEnvVars(t)
	t.Setenv("GOMODEL_TEST_MASTER", "mk-round-trip")
	configYAML := `
server:
  master_key: ${env:GOMODEL_TEST_MASTER}
  body_size_limit: 20M
  enable_passthrough_routes: false
cache:
  model:
    redis:
      url: redis://cache:6379
      key: gomodel:models
storage:
  type: postgresql
  postgresql:
    url: postgres://db/gomodel
budgets:
  user_paths:
    - path: /team
      limits:
        - period: daily
          amount: 5
virtual_models:
  - source: smart
    targets:
      - { model: openai/gpt-4o, weight: 2 }
      - { model: anthropic/claude-sonnet-4-6 }
mcp:
  servers:
    github:
      url: https://mcp.example.com/mcp
      tool_timeout: 45s
workflows:
  refresh_interval: 2m
extensions:
  sample:
    address: https://example.com
`
	var first *LoadResult
	withTempDir(t, func(dir string) {
		require.NoError(t, os.Mkdir("config", 0o755))
		require.NoError(t, os.WriteFile("config/config.yaml", []byte(configYAML), 0o600))
		var err error
		first, err = Load()
		require.NoError(t, err)
	})
	require.NoError(t, first.ResolveSecrets(context.Background()))
	exported, err := first.ExportYAML(ExportDocument{Config: first.Config}, os.Environ())
	require.NoError(t, err)
	assert.Contains(t, string(exported), `master_key: "${env:GOMODEL_TEST_MASTER}"`)

	var second *LoadResult
	withTempDir(t, func(dir string) {
		require.NoError(t, os.Mkdir("config", 0o755))
		require.NoError(t, os.WriteFile("config/config.yaml", exported, 0o600))
		second, err = Load()
		require.NoError(t, err, string(exported))
	})
	require.NoError(t, second.ResolveSecrets(context.Background()))
	// Decoded YAML nodes record their line, so extensions are compared as YAML.
	firstExt, err := yaml.Marshal(first.Config.Extensions)
	require.NoError(t, err)
	secondExt, err := yaml.Marshal(second.Config.Extensions)
	require.NoError(t, err)
	assert.Equal(t, string(firstExt), string(secondExt))
	first.Config.Extensions, second.Config.Extensions = nil, nil
	assert.Equal(t, first.Config, second.Config)
}

func TestCredentialKey(t *testing.T) {
	for key, want := range map[string]bool{
		"api_key":         true,
		"apiKey":          true,
		"APIKey":          true,
		"X-Api-Key":       true,
		"Authorization":   true,
		"access_token":    true,
		"client-secret":   true,
		"password":        true,
		"dsn":             true,
		"max_tokens":      false,
		"tokenizer":       false,
		"auth_type":       true,
		"smtp_pw":         true,
		"session_cookie":  true,
		"X-Amz-Signature": true,
		"address":         false,
		"key_prefix":      true,
		"monkey":          false,
		"service.secret":  true,
		"token2":          true,
		"apiKey2":         true,
		"password1":       true,
		"gpt4":            false,
		// Written without separators.
		"passphrase":    true,
		"privatekey":    true,
		"secretkey":     true,
		"accesskey":     true,
		"clientsecret":  true,
		"license":       true,
		"licensekey":    true,
		"apitoken":      true,
		"dbpassword":    true,
		"sslkey":        true,
		"sessioncookie": true,
		"APIKEYS":       true,
		"api_keys":      true,
		"api_tokens":    true,
		"tokens":        true,
		// The tokens of a model.
		"maxTokens":             false,
		"MAX_TOKENS":            false,
		"maxtokens":             false,
		"max_completion_tokens": false,
		"prompt_tokens":         false,
		"budget_tokens":         false,
		"skip_special_tokens":   false,
		"stop_token_ids":        false,
		"token_limit":           false,
		"token_count":           false,
		"tokens_per_minute":     false,
		"detokenize":            false,
		"max_token_secret":      true,
		"max_new_tokens":        false,
		"new_access_token":      true,
		"cached_access_token":   true,
		"new_token":             true,
		"cached_token":          true,
		"cached_tokens":         false,
		"prompt_cached_tokens":  false,
		"cached_token_count":    false,
		// Words holding a credential word without naming a credential.
		"keyword":      false,
		"keywords":     false,
		"keyword_list": false,
		"keyboard":     false,
		"keyspace":     false,
		"keycloak_url": false,
		// Short credential words match whole words only.
		"user_path":   false,
		"pattern":     false,
		"passthrough": false,
		"bypass":      false,
		"author":      false,
		"design":      false,
	} {
		assert.Equal(t, want, credentialKey(key), key)
	}
}

func TestAuthCredential(t *testing.T) {
	for value, want := range map[string]bool{
		"Bearer abc123":              true,
		"bearer   abc123":            true,
		"Basic dXNlcjpwYXNz":         true, // user:pass
		"basic dXNlcjpwYXNzd29yZA==": true, // user:password
		"Basic dXNlcjpwYXNzd29yZA":   true, // the same, unpadded
		"Basic ${env:BASIC_AUTH}":    false,
		"Bearer ${env:TOKEN}":        false,
		"Bearer of good news":        false,
		"Basic plan":                 false,
		"Basic settings":             false,
		"Basic tier pricing":         false,
		"Basic":                      false,
		"Basically dXNlcjpwYXNz":     false,
	} {
		assert.Equal(t, want, authCredential(value), value)
	}
}

func TestSchemelessPassword(t *testing.T) {
	for value, want := range map[string]string{
		"app:s3cret@tcp(db:3306)/gomodel":              "s3cret",
		"app:s3cret@db:5432/gomodel?sslmode=disable":   "s3cret",
		"app:p/w+x@tcp(db:3306)/gomodel":               "p/w+x",
		"app:p@ss@db/gomodel":                          "p@ss",
		"app:s3cret@proxy:8080":                        "s3cret",
		"app:s3cret@db/gomodel?notify=ops@example.com": "s3cret",
		"app:s3cret@db:5432#primary":                   "s3cret",
		// A URL with a scheme is parsed as one.
		"postgres://app:s3cret@db/gomodel":      "",
		"app@db/gomodel":                        "",
		"app:@db/gomodel":                       "",
		"ops@example.com":                       "",
		"mailto:ops@example.com":                "",
		"owner:ops@example.com":                 "",
		"git@github.com:org/repo.git":           "",
		"registry:5000/gomodel@sha256:0123abcd": "",
		"db:5432":                               "",
		"note: mail ops@example.com":            "",
		"":                                      "",
	} {
		got, ok := schemelessPassword(value)
		assert.Equal(t, want, got, value)
		assert.Equal(t, want != "", ok, value)
	}
}

func TestURLSettingHasSecret(t *testing.T) {
	for value, want := range map[string]bool{
		"https://example.openai.azure.com/openai?api-version=2024-10-21":             false,
		"postgres://db/gomodel?sslmode=disable&connect_timeout=5":                    false,
		"mongodb://mongo:27017/gomodel?replicaSet=rs0&retryWrites=true":              false,
		"redis://cache:6379/0?protocol=3":                                            false,
		"https://models.example.com/models.json":                                     false,
		"https://models.example.com/models.json#latest":                              false,
		"https://models.example.com/models.json?debug":                               false,
		"https://models.example.com/models.json?v=2":                                 false,
		"https://mcp.example.com/mcp?code=${env:MCP_CODE}":                           false,
		"app:${env:DB_PASSWORD}@tcp(db:3306)/gomodel":                                false,
		"https://mcp.example.com/mcp?code=abc123":                                    true,
		"https://mcp.example.com/mcp?api-version=1&workspace=acme":                   true,
		"https://mcp.example.com/mcp#session=abc123":                                 true,
		"https://mcp.example.com/mcp?exaApiKey=abc123":                               true,
		"postgres://app:s3cret@db/gomodel?sslmode=disable":                           true,
		"app:s3cret@tcp(db:3306)/gomodel":                                            true,
		"mongodb://mongo:27017/gomodel?authSource=admin&authMechanism=SCRAM-SHA-256": false,
		"https://mcp.example.com/mcp?api-version=1&code=%zz":                         true,
		"https://mcp.example.com/mcp?api-version=1;code=abc123":                      true,
	} {
		assert.Equal(t, want, urlSettingHasSecret(value), value)
	}
}

func TestURLHasLiteralCredential(t *testing.T) {
	for value, want := range map[string]bool{
		"https://api.example.com/v1":                   false,
		"redis://cache:6379":                           false,
		"postgres://db/gomodel":                        false,
		"mongodb://token-as-user@db/gomodel":           true,
		"postgres://app:pass@db/gomodel":               true,
		"postgres://app:${env:PG_PASS}@db/x":           false,
		"postgres://app:x${env:PG_PASS}@db/x":          true,
		"https://example.com/m.json?token=abc":         true,
		"https://example.com/m.json?v=2":               false,
		"https://s3.example.com/o?X-Amz-Signature=abc": true,
		"https://example.com/?api_key=${env:K}":        false,
		"://bad@url":                                   true,
		"https://token-as-user:@host/v1":               true,
		"https://host/callback#access_token=abc":       true,
		"https://host/cb#access_token=abc%3Bdef":       true,
		"https://host/docs#section-2":                  false,
	} {
		assert.Equal(t, want, urlHasLiteralCredential(value), value)
	}
}

// credentialFieldName matches a setting name that suggests a credential or a
// value that may embed one.
var credentialFieldName = regexp.MustCompile(`(?i)(key|token|secret|password|credential|url|dsn|header|env|json|host|endpoint)`)

// plainCredentialLookalikes are reviewed settings whose names look like a
// credential but whose values are not secrets.
var plainCredentialLookalikes = map[string]bool{
	"server.user_path_header":                           true,
	"server.auth_key_prefix":                            true,
	"server.api_key_deletion_policy":                    true,
	"server.client_ip_header":                           true,
	"cache.model.redis.key":                             true,
	"cache.response.simple.redis.key":                   true,
	"metrics.endpoint":                                  true,
	"failover.rules_json":                               true,
	"failover.disabled_models_json":                     true,
	"tagging.headers.header":                            true,
	"session.headers.header":                            true,
	"version_check.url":                                 true,
	"providers.*.service_account_file":                  true,
	"providers.*.workload_identity.identity_token_file": true,
	"server.tls_key_file":                               true,
	"http.tls.client_key_file":                          true,
}

// TestExportTagsCoverCredentialFields fails when a string setting whose name
// suggests a credential has no `export` tag and was not reviewed as plain, so
// a new credential field cannot reach an export unredacted by omission.
func TestExportTagsCoverCredentialFields(t *testing.T) {
	var untagged []string
	var visit func(path string, t reflect.Type)
	visit = func(path string, t reflect.Type) {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
			if t.Kind() == reflect.Map {
				path += ".*"
			}
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || t == yamlNodeType {
			return
		}
		for field := range t.Fields() {
			name, inline := yamlFieldName(field)
			if !field.IsExported() || name == "-" || field.Tag.Get("yaml") == "-" {
				continue
			}
			fieldPath := path
			if !inline {
				fieldPath = joinSecretPath(path, name)
			}
			if stringish(field.Type) && credentialFieldName.MatchString(name) &&
				field.Tag.Get("export") == "" && !plainCredentialLookalikes[fieldPath] {
				untagged = append(untagged, fieldPath)
			}
			visit(fieldPath, field.Type)
		}
	}
	visit("", reflect.TypeFor[exportRoot]())
	assert.Empty(t, untagged, "tag each field export:\"secret\", export:\"url\", or export:\"args\", or add it to plainCredentialLookalikes")
}

// stringish reports whether t holds strings: a string, or a slice or map of
// them.
func stringish(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	return t.Kind() == reflect.String
}

func TestExportYAMLSkipsDefaults(t *testing.T) {
	cfg := buildDefaultConfig()
	cfg.Server.Port = "9090"
	cfg.Server.EnablePassthroughRoutes = false
	cfg.Guardrails.Rules = []GuardrailRuleConfig{{Name: "safety", Type: "system_prompt"}}
	providers := map[string]RawProviderConfig{"ollama": {Type: "ollama", BaseURL: "http://localhost:11434/v1"}}

	out := exportYAML(t, NewSecrets(), cfg, providers, nil)

	assert.Equal(t, `server:
  port: "9090"
  enable_passthrough_routes: false
guardrails:
  rules:
    - name: safety
      type: system_prompt
providers:
  ollama:
    type: ollama
    base_url: http://localhost:11434/v1
`, out)
}

func TestExportYAMLOfDefaultsIsEmpty(t *testing.T) {
	clearAllConfigEnvVars(t)
	loaded := loadYAML(t, nil)

	out, err := loaded.ExportYAML(ExportDocument{Config: loaded.Config}, nil)

	require.NoError(t, err)
	assert.Equal(t, "{}\n", string(out))
	assert.Equal(t, loaded.Config, loadYAML(t, out).Config)
}

func TestExportYAMLKeepsLocalModelCacheBesideRedis(t *testing.T) {
	clearAllConfigEnvVars(t)
	// The local cache is the default only when no Redis cache is set: left
	// out beside one, it would not load back.
	loaded := loadYAML(t, []byte("cache:\n  model:\n    local: {}\n    redis:\n      url: redis://cache:6379\n"))

	out, err := loaded.ExportYAML(ExportDocument{Config: loaded.Config}, nil)

	require.NoError(t, err)
	assert.Contains(t, string(out), "local: {}")
	assert.Equal(t, loaded.Config, loadYAML(t, out).Config)
}

func TestExportYAMLIncludeDefaults(t *testing.T) {
	cfg := buildDefaultConfig()
	cfg.Server.EnablePassthroughRoutes = false
	cfg.Guardrails.Rules = []GuardrailRuleConfig{{Name: "safety", Type: "system_prompt"}}

	exported, err := (&LoadResult{Secrets: NewSecrets()}).ExportYAML(ExportDocument{Config: cfg, IncludeDefaults: true}, nil)
	require.NoError(t, err)
	out := string(exported)

	assert.Equal(t, "8080", exportedValue(t, out, "server", "port"), "a default that is not empty is kept")
	assert.Contains(t, out, "retention_days: 30")
	assert.Contains(t, out, "enable_passthrough_routes: false")
	assert.Equal(t, "safety", exportedValue(t, out, "guardrails", "rules", "0", "name"))
	// Those empty by default are left out all the same.
	for _, empty := range []string{`: ""`, ": 0\n", ": {}", "master_key_disabled:", "body_size_limit:", "opentelemetry:", "mongodb:", "api_key:", "workload_identity:", "order:"} {
		assert.NotContains(t, out, empty)
	}
}

func TestExportYAMLKeepsExplicitEmptyLists(t *testing.T) {
	// An empty list disables the statuses a nil list inherits.
	providers := map[string]RawProviderConfig{"openai": {Type: "openai", Resilience: &RawResilienceConfig{
		Retry:          &RawRetryConfig{RetryOnStatuses: []string{}},
		CircuitBreaker: &RawCircuitBreakerConfig{FailureOnStatuses: []string{}},
	}}}

	out := exportYAML(t, NewSecrets(), buildDefaultConfig(), providers, nil)

	var doc struct {
		Providers map[string]RawProviderConfig `yaml:"providers"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(out), &doc), out)
	resilience := doc.Providers["openai"].Resilience
	require.NotNil(t, resilience, out)
	require.NotNil(t, resilience.Retry, out)
	require.NotNil(t, resilience.CircuitBreaker, out)
	assert.NotNil(t, resilience.Retry.RetryOnStatuses, out)
	assert.Empty(t, resilience.Retry.RetryOnStatuses)
	assert.NotNil(t, resilience.CircuitBreaker.FailureOnStatuses, out)
	assert.Empty(t, resilience.CircuitBreaker.FailureOnStatuses)
}
