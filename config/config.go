// Package config provides configuration management for the application.
package config

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/enterpilot/gomodel/internal/authkeys"
	"github.com/enterpilot/gomodel/internal/storage"
)

// Config holds the application configuration.
type Config struct {
	Server        ServerConfig        `yaml:"server"`
	Models        ModelsConfig        `yaml:"models"`
	Cache         CacheConfig         `yaml:"cache"`
	Storage       StorageConfig       `yaml:"storage"`
	Logging       LogConfig           `yaml:"logging"`
	Media         MediaConfig         `yaml:"media"`
	Usage         UsageConfig         `yaml:"usage"`
	Pricing       PricingConfig       `yaml:"pricing"`
	Budgets       BudgetsConfig       `yaml:"budgets"`
	RateLimits    RateLimitsConfig    `yaml:"rate_limits"`
	Metrics       MetricsConfig       `yaml:"metrics"`
	OpenTelemetry OpenTelemetryConfig `yaml:"opentelemetry"`
	HTTP          HTTPConfig          `yaml:"http"`
	Admin         AdminConfig         `yaml:"admin"`
	Guardrails    GuardrailsConfig    `yaml:"guardrails"`
	Failover      FailoverConfig      `yaml:"failover"`
	Workflows     WorkflowsConfig     `yaml:"workflows"`
	Resilience    ResilienceConfig    `yaml:"resilience"`
	Tagging       TaggingConfig       `yaml:"tagging"`
	Session       SessionConfig       `yaml:"session"`
	MCP           MCPConfig           `yaml:"mcp"`

	// Plugins controls which plugin shared objects (.so) are loaded at startup.
	Plugins PluginsConfig `yaml:"plugins"`

	// VersionCheck controls the daily update check against the public
	// release manifest. See VersionCheckConfig for what it sends.
	VersionCheck VersionCheckConfig `yaml:"version_check"`

	// Offline is the one switch for air-gapped installs. It turns off every
	// outbound call the gateway makes on its own: the update check, the
	// remote model catalog download, and the /models call allowlist providers
	// make only for metadata. Inference calls to configured providers and to
	// anything else the operator declared (OTLP, MCP upstreams, vector
	// stores) are untouched. A catalog served from a local file keeps working.
	// Default: false
	Offline bool `yaml:"offline" env:"GOMODEL_OFFLINE"`

	// Extensions holds configuration owned by custom distributions. Core keeps
	// the values opaque; an extension decodes its named section with
	// LoadResult.DecodeExtension.
	Extensions map[string]yaml.Node `yaml:"extensions,omitempty"`

	// VirtualModels declares redirects, load balancers, and access policies as
	// infrastructure-as-code. They override admin-store rows of the same source.
	VirtualModels []VirtualModelConfig `yaml:"virtual_models"`

	// Users declares per-user-path model access policies as
	// infrastructure-as-code. They shadow admin-store rows of the same path.
	Users []UserConfig `yaml:"users"`
}

// LoadResult is returned by Load and bundles the application config with the raw
// provider map parsed from YAML. Provider env vars and resolution are handled by
// the providers package.
type LoadResult struct {
	Config       *Config
	RawProviders map[string]RawProviderConfig

	// Secrets resolves ${scheme:reference} secret references for this
	// generation. Load leaves references in place; a distribution may Register
	// more schemes in its configuration hook before ResolveSecrets runs.
	Secrets *Secrets

	// expanded holds the config file strings environment expansion rewrote,
	// as written, for ExportYAML. expandedUnknown names a config file that
	// parses only once expanded, so they are not known.
	expanded        map[string]writtenScalar
	expandedUnknown string

	secretsResolved bool
	secretsErr      error

	keyWrapper          KeyWrapper
	previousKeyWrappers []KeyWrapper
}

// DecodeExtension strictly decodes one named extensions: section into target.
// It returns false when the section is absent. Core deliberately does not know
// any extension's schema, while each extension still gets unknown-key safety.
// Secret references in the section are resolved with the schemes registered
// on Secrets at the time of the call.
func (r *LoadResult) DecodeExtension(name string, target any) (bool, error) {
	if r == nil || r.Config == nil || target == nil {
		return false, nil
	}
	name = strings.TrimSpace(name)
	stored, ok := r.Config.Extensions[name]
	if !ok {
		return false, nil
	}
	node := cloneYAMLNode(&stored)
	if err := r.Secrets.resolveYAMLNode(context.Background(), "extensions."+name, node); err != nil {
		return false, err
	}
	data, err := yaml.Marshal(node)
	if err != nil {
		return false, fmt.Errorf("encode extensions.%s: %w", name, err)
	}
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(target); err != nil {
		return false, fmt.Errorf("decode extensions.%s: %w", name, err)
	}
	return true, nil
}

// buildDefaultConfig returns the single source of truth for all configuration defaults.
func buildDefaultConfig() *Config {
	return &Config{
		Server: ServerConfig{
			Port:                    "8080",
			BasePath:                "/",
			UserPathHeader:          "X-GoModel-User-Path",
			SwaggerEnabled:          false,
			PprofEnabled:            false,
			AccessLogEnabled:        false,
			PIDFile:                 DefaultPIDFilePath(),
			EnablePassthroughRoutes: true,
			AllowPassthroughV1Alias: true,
			RealtimeEnabled:         true,
			AuthVerifyEnabled:       false,
			AuthKeyPrefix:           authkeys.DefaultTokenPrefix,
			APIKeyDeletionPolicy:    string(authkeys.DeletionPolicySoft),
			StreamStallTimeout:      DefaultStreamStallTimeoutSeconds,
			EnabledPassthroughProviders: []string{
				"openai",
				"anthropic",
				"openrouter",
				"kilo",
				"zai",
				"sglang",
				"vllm",
				"llamacpp",
				"llmd",
				"deepseek",
				"hetzner",
				"edenai",
				"jev",
			},
		},
		Models: ModelsConfig{
			EnabledByDefault:                    true,
			KeepOnlyAliasesAtModelsEndpoint:     false,
			VLLMDiscoveryCompat:                 false,
			UnqualifiedModelIDsAtModelsEndpoint: false,
			ConfiguredProviderModelsMode:        DefaultConfiguredProviderModelsMode,
			AllowlistUpstreamMetadata:           true,
		},
		Cache: CacheConfig{
			Model: ModelCacheConfig{
				RefreshInterval: 3600,
				RecheckInterval: 60,
				ModelList: ModelListConfig{
					URL: "https://raw.githubusercontent.com/ENTERPILOT/ai-model-list/refs/heads/main/models.min.json",
				},
				Local: nil,
				Redis: nil,
			},
			Response: ResponseCacheConfig{},
		},
		Storage: StorageConfig{
			Type: "sqlite",
			SQLite: SQLiteStorageConfig{
				Path: storage.DefaultSQLitePath(),
			},
			PostgreSQL: PostgreSQLStorageConfig{
				MaxConns: 10,
			},
		},
		Media: MediaConfig{
			Storage: MediaStorageConfig{
				Type: MediaStorageFilesystem,
				Path: DefaultMediaPath(),
			},
		},
		Logging: LogConfig{
			Enabled:               true,
			LogBodies:             true,
			LogEmbeddingBodies:    true,
			LogImageBodiesScope:   ImageBodyScopeAll,
			LogRevisionBodies:     true,
			LogGuardrailSteps:     true,
			LogHeaders:            true,
			BufferSize:            1000,
			FlushInterval:         5,
			RetentionDays:         30,
			OnlyModelInteractions: true,
		},
		Usage: UsageConfig{
			Enabled:                     true,
			EnforceReturningUsageData:   true,
			PricingRecalculationEnabled: true,
			BufferSize:                  1000,
			FlushInterval:               5,
			RetentionDays:               90,
		},
		Pricing: PricingConfig{
			BillCacheHits: true,
		},
		Budgets: BudgetsConfig{
			Enabled:                 true,
			ProviderBilledCacheHits: true,
			Alerts:                  defaultBudgetAlertsConfig(),
		},
		RateLimits: RateLimitsConfig{
			Enabled:       true,
			FlushInterval: 1,
		},
		Metrics: MetricsConfig{
			Endpoint: "/metrics",
			CallerDimensions: MetricsCallerDimensionsConfig{
				UserPathDepth: DefaultMetricsUserPathDepth,
				MaxValues:     DefaultMetricsCallerMaxValues,
			},
		},
		HTTP: HTTPConfig{
			Timeout:               600,
			ResponseHeaderTimeout: 600,
			StreamIdleTimeout:     300,
			MaxIdleConnsPerHost:   512,
		},
		Failover: FailoverConfig{
			Enabled:     true,
			DefaultMode: FailoverModeManual,
		},
		Workflows: WorkflowsConfig{
			RefreshInterval: time.Minute,
		},
		Resilience: ResilienceConfig{
			Retry:          DefaultRetryConfig(),
			CircuitBreaker: DefaultCircuitBreakerConfig(),
		},
		Admin: AdminConfig{
			EndpointsEnabled:         true,
			UIEnabled:                true,
			LiveLogsEnabled:          true,
			LiveLogsBufferSize:       10000,
			LiveLogsReplayLimit:      1000,
			LiveLogsHeartbeatSeconds: 15,
		},
		Guardrails: GuardrailsConfig{},
		Tagging: TaggingConfig{
			LiteLLMTagsEnabled: true,
		},
		Session: SessionConfig{
			Enabled:      true,
			AutoDetect:   true,
			BuiltinRules: true,
		},
		MCP: MCPConfig{
			Enabled:       true,
			ToolDiscovery: MCPToolDiscoveryOff,
		},
		VersionCheck: VersionCheckConfig{
			Enabled:        true,
			URL:            DefaultVersionCheckURL,
			IntervalHours:  24,
			TimeoutSeconds: 5,
			MaxDailyChecks: 500,
		},
	}
}

// Load reads configuration from file and environment using a three-layer pipeline:
//
//	defaults (code) → config.yaml (optional overlay) → env vars (always win)
//
// The returned LoadResult contains the resolved application Config and the raw
// provider map parsed from YAML. Provider env var discovery, credential filtering,
// and resilience merging are handled by the providers package.
func Load() (*LoadResult, error) {
	cfg := buildDefaultConfig()

	strict, err := resolveConfigStrict()
	if err != nil {
		return nil, err
	}
	if err := rejectParsedEnvReferences(os.Environ()); err != nil {
		return nil, err
	}

	layer, err := applyYAML(cfg, strict)
	if err != nil {
		return nil, err
	}
	rawProviders := layer.providers
	yamlMasterKey := cfg.Server.MasterKey

	if err := applyResponseSimpleEnv(&cfg.Cache.Response); err != nil {
		return nil, err
	}
	if err := applyResponseSemanticEnv(&cfg.Cache.Response); err != nil {
		return nil, err
	}
	mergeSemanticResponseDefaults(cfg.Cache.Response.Semantic)

	if err := applyEnvOverrides(cfg); err != nil {
		return nil, err
	}
	if err := applyVirtualModelsEnv(cfg, strict); err != nil {
		return nil, err
	}
	if err := applyUsersEnv(cfg, strict); err != nil {
		return nil, err
	}
	if err := applyTaggingEnv(cfg); err != nil {
		return nil, err
	}
	if err := normalizeTaggingConfig(&cfg.Tagging); err != nil {
		return nil, err
	}
	if err := applySessionEnv(cfg); err != nil {
		return nil, err
	}
	if err := normalizeSessionConfig(&cfg.Session); err != nil {
		return nil, err
	}
	if err := applyMCPEnv(cfg); err != nil {
		return nil, err
	}
	if err := applyMCPVirtualEnv(cfg); err != nil {
		return nil, err
	}
	if err := normalizeMCPConfig(&cfg.MCP); err != nil {
		return nil, err
	}
	if err := validatePricingConfig(&cfg.Pricing); err != nil {
		return nil, err
	}
	applyBudgetDependencies(cfg)
	applyPluginDependencies(cfg)
	if err := applyBudgetEnv(cfg, strict); err != nil {
		return nil, err
	}
	if err := validateBudgetConfig(&cfg.Budgets); err != nil {
		return nil, err
	}
	if err := applyRateLimitEnv(cfg, strict); err != nil {
		return nil, err
	}
	if err := validateRateLimitConfig(&cfg.RateLimits); err != nil {
		return nil, err
	}
	// A disabled master key is forgotten outright, so no part of the gateway —
	// the auth middleware, /v1/auth/verify, the version-check identity — can
	// accept or derive anything from a key the operator turned off.
	if cfg.Server.MasterKeyDisabled {
		cfg.Server.MasterKey = ""
	}
	// Expansion leaves an unset ${NAME} in config.yaml verbatim. As a master
	// key, that text would be a password anyone who reads the file knows. A
	// key from GOMODEL_MASTER_KEY replaces it and is used as-is.
	if layer.masterKeyUnresolved && cfg.Server.MasterKey != "" && cfg.Server.MasterKey == yamlMasterKey {
		return nil, errors.New("server.master_key reads an environment variable that is not set; set it or remove server.master_key")
	}
	cfg.Server.BasePath = NormalizeBasePath(cfg.Server.BasePath)
	cfg.Server.UserPathHeader, err = NormalizeHeaderName(cfg.Server.UserPathHeader, "X-GoModel-User-Path")
	if err != nil {
		return nil, fmt.Errorf("invalid server.user_path_header: %w", err)
	}
	cfg.Server.AuthKeyPrefix, err = authkeys.NormalizeTokenPrefix(cfg.Server.AuthKeyPrefix)
	if err != nil {
		return nil, fmt.Errorf("invalid server.auth_key_prefix (AUTH_KEY_PREFIX): %w", err)
	}
	deletionPolicy, err := authkeys.ParseDeletionPolicy(cfg.Server.APIKeyDeletionPolicy)
	if err != nil {
		return nil, fmt.Errorf("invalid server.api_key_deletion_policy (API_KEY_DELETION_POLICY): %w", err)
	}
	cfg.Server.APIKeyDeletionPolicy = string(deletionPolicy)
	cfg.Models.ConfiguredProviderModelsMode = ResolveConfiguredProviderModelsMode(cfg.Models.ConfiguredProviderModelsMode)
	if !cfg.Models.ConfiguredProviderModelsMode.Valid() {
		return nil, fmt.Errorf("models.configured_provider_models_mode must be one of: fallback, allowlist, merge")
	}

	cfg.Resilience.CircuitBreaker.Scope = NormalizeBreakerScope(cfg.Resilience.CircuitBreaker.Scope)
	if err := validateResilienceConfig(cfg.Resilience, rawProviders); err != nil {
		return nil, err
	}

	if err := loadFailoverConfig(&cfg.Failover); err != nil {
		return nil, err
	}

	// When no model cache backend was specified at all, default to local.
	if cfg.Cache.Model.Local == nil && cfg.Cache.Model.Redis == nil {
		cfg.Cache.Model.Local = &LocalCacheConfig{}
	}

	if cfg.Server.BodySizeLimit != "" {
		if err := ValidateBodySizeLimit(cfg.Server.BodySizeLimit); err != nil {
			return nil, fmt.Errorf("invalid BODY_SIZE_LIMIT: %w", err)
		}
	}
	if cfg.Server.StreamStallTimeout < 0 {
		return nil, fmt.Errorf("server.stream_stall_timeout must be 0 or a positive number of seconds; got %d", cfg.Server.StreamStallTimeout)
	}

	if err := ValidateCacheConfig(&cfg.Cache); err != nil {
		return nil, err
	}

	cfg.Logging.LogImageBodiesScope = ResolveImageBodyScope(cfg.Logging.LogImageBodiesScope)
	if !cfg.Logging.LogImageBodiesScope.Valid() {
		return nil, fmt.Errorf("logging.log_image_bodies_scope must be one of: all, input, output; got %q", cfg.Logging.LogImageBodiesScope)
	}
	if err := ResolveMediaConfig(&cfg.Media); err != nil {
		return nil, err
	}
	if err := ResolveClientIPPolicy(&cfg.Server); err != nil {
		return nil, err
	}
	if err := ValidateServerTLS(cfg.Server); err != nil {
		return nil, err
	}

	return &LoadResult{
		Config:          cfg,
		RawProviders:    rawProviders,
		Secrets:         NewSecrets(),
		expanded:        layer.expanded,
		expandedUnknown: layer.expandedUnknown,
	}, nil
}

// configFilePaths are searched in order; the first readable file wins.
var configFilePaths = []string{
	"config/config.yaml",
	"config.yaml",
}

// IsConfigFile reports whether info describes one of the config files Load
// searches for, or a file the one it reads includes.
func IsConfigFile(info os.FileInfo) bool {
	paths := slices.Clone(configFilePaths)
	if path, data, err := readConfigFile(); err == nil && data != nil {
		var doc struct {
			Include []string `yaml:"include"`
		}
		// A file that does not parse includes nothing Load would read.
		if yaml.Unmarshal([]byte(expandString(string(data))), &doc) == nil {
			included, _ := includedFiles(path, doc.Include)
			paths = append(paths, included...)
		}
	}
	for _, path := range paths {
		if candidate, err := os.Stat(path); err == nil && os.SameFile(info, candidate) {
			return true
		}
	}
	return false
}

const envConfigStrict = "CONFIG_STRICT"

// resolveConfigStrict reads CONFIG_STRICT, which defaults to true: an unknown key
// in declarative config aborts startup rather than being ignored, because a
// dropped providers, rate_limits, budgets, or guardrails entry silently changes
// routing, cost, or security. Set it to false to downgrade unknown keys to
// warnings — useful when rolling a binary back under a newer config file.
//
// It is read directly from the environment because it governs the parse of the
// YAML layer, which runs before the env-tag overrides are applied.
func resolveConfigStrict() (bool, error) {
	raw := strings.TrimSpace(os.Getenv(envConfigStrict))
	if raw == "" {
		return true, nil
	}
	strict, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid %s: %q is not a boolean", envConfigStrict, raw)
	}
	if !strict {
		slog.Warn("CONFIG_STRICT=false: unknown config keys are ignored with a warning instead of aborting startup")
	}
	return strict, nil
}

// yamlLayer is what applyYAML read besides the settings it overlaid.
type yamlLayer struct {
	// providers is the raw provider map parsed from the providers: section.
	providers map[string]RawProviderConfig
	// masterKeyUnresolved reports whether server.master_key reads an unset
	// variable.
	masterKeyUnresolved bool
	// expanded holds the strings environment expansion rewrote, as written;
	// expandedUnknown names a file that does not parse unexpanded.
	expanded        map[string]writtenScalar
	expandedUnknown string
}

// yamlDocument mirrors Config for YAML unmarshaling, using RawProviderConfig
// for providers so nullable resilience overrides are preserved.
type yamlDocument struct {
	*Config      `yaml:",inline"`
	RawProviders map[string]RawProviderConfig `yaml:"providers"`
	// Include lists further files merged into the config file, by path or
	// glob pattern. Only the config file itself may set it.
	Include []string `yaml:"include"`
}

// applyYAML reads an optional config file, and the files it includes, and
// overlays them onto cfg. If no config file is found, this is a no-op (not an
// error).
//
// When strict, an unknown key is an error rather than a silently ignored one. A
// misindented section — the classic `providers:` followed by entries at column
// zero — otherwise parses as a null section plus unknown top-level keys, and the
// gateway boots with none of the operator's providers. CONFIG_STRICT=false
// downgrades unknown keys to warnings; malformed values stay fatal either way.
func applyYAML(cfg *Config, strict bool) (yamlLayer, error) {
	path, data, err := readConfigFile()
	if err != nil {
		return yamlLayer{}, err
	}
	if data == nil {
		slog.Info("no config file found; using defaults and environment", "searched", configFilePaths)
		return yamlLayer{providers: map[string]RawProviderConfig{}}, nil
	}

	files, err := readConfigFiles(path, data, strict)
	if err != nil {
		return yamlLayer{}, err
	}
	merged, err := mergeConfigFiles(files)
	if err != nil {
		return yamlLayer{}, err
	}
	// Each file passed the strict decode by itself, which reports a problem
	// against the file and line that holds it; this decode applies them merged.
	target := yamlDocument{Config: cfg}
	if merged != nil {
		if err := merged.Decode(&target); err != nil {
			return yamlLayer{}, formatYAMLError(path, err)
		}
	}
	if target.RawProviders == nil {
		target.RawProviders = map[string]RawProviderConfig{}
	}

	layer := yamlLayer{providers: target.RawProviders, expanded: map[string]writtenScalar{}}
	for _, file := range files {
		layer.masterKeyUnresolved = layer.masterKeyUnresolved || masterKeyReadsUnsetVariable(file.data, cfg.Server.MasterKey)
		expanded, ok := expandedScalars(file.data)
		maps.Copy(layer.expanded, expanded)
		if !ok && layer.expandedUnknown == "" {
			layer.expandedUnknown = file.path
		}
	}

	included := make([]string, 0, len(files)-1)
	for _, file := range files[1:] {
		included = append(included, file.path)
	}
	slog.Info("config file loaded", "path", path, "included", included, "providers", len(target.RawProviders))
	return layer, nil
}

// decodeConfigFile checks one config file, with environment variables
// expanded, by decoding it strictly. Unknown keys are always detected: whether
// they are fatal is decided by reportYAMLDecodeError, so the lax mode can still
// name each one instead of dropping it in silence.
func decodeConfigFile(path, text string, strict bool) (yamlDocument, error) {
	doc := yamlDocument{Config: &Config{}}
	decoder := yaml.NewDecoder(strings.NewReader(text))
	decoder.KnownFields(true)
	// A file holding only comments decodes to nothing; that is an empty overlay,
	// not a failure.
	decodeErr := decoder.Decode(&doc)
	if decodeErr != nil && !errors.Is(decodeErr, io.EOF) {
		if err := reportYAMLDecodeError(path, decodeErr, strict); err != nil {
			return yamlDocument{}, err
		}
	}
	if err := ensureSingleDocument(path, decoder); err != nil {
		return yamlDocument{}, err
	}
	return doc, nil
}

// masterKeyReadsUnsetVariable reports whether the master key decoded from
// data holds a reference expansion left unresolved. It expands data again with
// a random marker in place of each unresolved reference, so field names expand
// exactly as in the real decode and a key that merely contains "${" passes.
func masterKeyReadsUnsetVariable(data []byte, expandedKey string) bool {
	marker := "gomodel-unset-" + rand.Text()
	var marked struct {
		Server struct {
			MasterKey string `yaml:"master_key"`
		} `yaml:"server"`
	}
	if err := yaml.Unmarshal([]byte(expandWith(string(data), func(string) string { return marker })), &marked); err != nil {
		// Unreachable when the real decode succeeded, since a marker parses
		// wherever "${...}" does; stay closed regardless.
		return strings.Contains(expandedKey, "${")
	}
	return strings.Contains(marked.Server.MasterKey, marker)
}

// ensureSingleDocument rejects a config file holding more than one YAML document.
// The decoder reads only the first, so everything after a `---` separator would be
// applied nowhere — the same silent loss a misindented section causes. Decoding into
// a yaml.Node accepts any shape, so this detects a second document without
// re-triggering the unknown-key check. A structural fault, fatal regardless of
// CONFIG_STRICT.
func ensureSingleDocument(path string, decoder *yaml.Decoder) error {
	var extra yaml.Node
	err := decoder.Decode(&extra)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return formatYAMLError(path, err)
	}
	return fmt.Errorf("failed to parse %s: only one YAML document is supported, found another after a '---' separator", path)
}

// reportYAMLDecodeError decides the fate of a decode error. Unknown keys are fatal
// when strict and warnings otherwise; every other problem — a malformed value, a
// syntax error — is fatal regardless, because CONFIG_STRICT relaxes what the schema
// accepts, not whether the file makes sense. Returns nil when nothing is fatal.
func reportYAMLDecodeError(path string, err error, strict bool) error {
	var typeErr *yaml.TypeError
	if strict || !errors.As(err, &typeErr) {
		return formatYAMLError(path, err)
	}

	var fatal []string
	for _, message := range typeErr.Errors {
		line, field, ok := parseUnknownFieldMessage(message)
		if !ok {
			fatal = append(fatal, message)
			continue
		}
		slog.Warn("unknown config key ignored; it has no effect",
			"path", path, "line", line, "field", field)
	}
	if len(fatal) > 0 {
		return formatYAMLError(path, &yaml.TypeError{Errors: fatal})
	}
	return nil
}

// unknownFieldMessage matches yaml.v3's unknown-key message, the only decode error
// CONFIG_STRICT=false is allowed to downgrade.
var unknownFieldMessage = regexp.MustCompile(`^line (\d+): field (\S+) not found in type \S+$`)

func parseUnknownFieldMessage(message string) (line int, field string, ok bool) {
	match := unknownFieldMessage.FindStringSubmatch(message)
	if match == nil {
		return 0, "", false
	}
	line, err := strconv.Atoi(match[1])
	if err != nil {
		return 0, "", false
	}
	return line, match[2], true
}

// readConfigFile returns the first config file that exists and its contents, or an
// empty path and nil contents when none does. A file that exists but cannot be read
// — wrong permissions, or a directory mounted where a file was expected — is an
// error, not a missing file: silently falling back to defaults is how a
// misconfigured deployment boots with no providers.
func readConfigFile() (string, []byte, error) {
	for _, path := range configFilePaths {
		data, err := os.ReadFile(path)
		switch {
		case err == nil:
			return path, data, nil
		case errors.Is(err, fs.ErrNotExist):
			continue
		default:
			return "", nil, fmt.Errorf("failed to read %s: %w", path, err)
		}
	}
	return "", nil, nil
}

// yamlTypeSuffix matches the Go type name yaml.v3 appends to unknown-field errors
// ("field foo not found in type config.yamlDocument"). It names an internal struct
// the operator cannot act on, so it is stripped.
var yamlTypeSuffix = regexp.MustCompile(` in type \S+`)

// formatYAMLError rewrites a yaml.v3 decode error into a single actionable line
// prefixed with the offending file.
func formatYAMLError(path string, err error) error {
	msg := yamlTypeSuffix.ReplaceAllString(err.Error(), "")
	msg = strings.TrimPrefix(msg, "yaml: unmarshal errors:\n")
	msg = strings.TrimPrefix(msg, "yaml: ")
	msg = strings.ReplaceAll(msg, "\n  ", "; ")
	return fmt.Errorf("failed to parse %s: %s", path, strings.TrimSpace(msg))
}
