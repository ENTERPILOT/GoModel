package providers

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/enterpilot/gomodel/config"
)

// applyProviderEnvVars overlays well-known provider env vars, given as
// os.Environ-style KEY=value entries, onto the raw YAML map. Env var values
// always win over YAML values for the same provider name.
//
// A setting holding "${" (models, model filters, booleans, backend, ...) is
// resolved with secrets, under its variable name, only when the overlay
// applies its group, so a variable the overlay ignores is never looked up.
// Credentials (see credentialEnvFields) are left for resolveProviders.
//
// The second result holds, per provider, the key set env vars supplied, each
// key labelled with its variable name. A provider without an entry kept its
// config.yaml keys.
func applyProviderEnvVars(ctx context.Context, secrets *config.Secrets, raw map[string]config.RawProviderConfig, discovery map[string]DiscoveryConfig, environ []string) (map[string]config.RawProviderConfig, map[string][]sourcedKey, error) {
	overlay := &providerOverlay{
		providers: make(map[string]config.RawProviderConfig, len(raw)),
		envKeys:   make(map[string][]sourcedKey),
		resolve: func(name, value string) (string, error) {
			return resolveSetting(ctx, secrets, name, value)
		},
	}
	maps.Copy(overlay.providers, raw)

	for _, providerType := range sortedDiscoveryTypes(discovery) {
		spec := discovery[providerType]
		for _, source := range providerEnvSources(providerType, spec) {
			envGroups := collectProviderEnvValues(source.Prefix, spec, environ)

			if values, ok := envGroups[""]; ok {
				if err := applyUnsuffixedProviderEnvVars(overlay, providerType, spec, source, values); err != nil {
					return nil, nil, err
				}
			}

			for _, suffix := range sortedProviderEnvSuffixes(envGroups) {
				if suffix == "" {
					continue
				}
				if err := applySuffixedProviderEnvVars(overlay, providerType, spec, source, suffix, envGroups[suffix]); err != nil {
					return nil, nil, err
				}
			}
		}
	}

	return overlay.providers, overlay.envKeys, nil
}

// providerOverlay is the provider map being built by applyProviderEnvVars and
// the env-supplied key sets written into it.
type providerOverlay struct {
	providers map[string]config.RawProviderConfig
	envKeys   map[string][]sourcedKey
	// resolve resolves one setting, labelled with its variable name.
	resolve func(name, value string) (string, error)
}

// apply resolves the pending settings of values and, unless the group is then
// empty, stores build(values) under name and records the env keys values
// supplied, if any.
func (o *providerOverlay) apply(name string, values providerEnvValues, build func(providerEnvValues) config.RawProviderConfig) error {
	values, err := values.resolveSettings(o.resolve)
	if err != nil {
		return err
	}
	if values.invalid != nil {
		return values.invalid
	}
	if err := values.checkSlotProxies(); err != nil {
		return err
	}
	if values.empty() {
		return nil
	}
	o.providers[name] = build(values)
	if keys := values.sourcedAPIKeys(); len(keys) > 0 {
		o.envKeys[name] = keys
	}
	return nil
}

type providerEnvField int

const (
	providerEnvFieldAPIKey providerEnvField = iota
	providerEnvFieldBaseURL
	providerEnvFieldAPIVersion
	providerEnvFieldModels
	providerEnvFieldBackend
	providerEnvFieldAuthType
	providerEnvFieldAPIMode
	providerEnvFieldVertexProject
	providerEnvFieldVertexLocation
	providerEnvFieldVertexLabels
	providerEnvFieldServiceAccountFile
	providerEnvFieldServiceAccountJSON
	providerEnvFieldServiceAccountJSONBase64
	providerEnvFieldGCPScope
	providerEnvFieldProxyURL
	providerEnvFieldSessionStickyKeys
	providerEnvFieldBillable
	providerEnvFieldCircuitBreakerEnabled
	providerEnvFieldInferenceObjective
	providerEnvFieldFairnessFromUserPath
	providerEnvFieldModelFilterInclude
	providerEnvFieldModelFilterExclude
	providerEnvFieldModelFilterMaxPrice
	providerEnvFieldModelsMode
	providerEnvFieldIdentityTokenFile
	providerEnvFieldIdentityToken
	providerEnvFieldTokenEndpoint
	providerEnvFieldServiceAccountID
	providerEnvFieldIdentityProviderID
	providerEnvFieldFederationRuleID
	providerEnvFieldOrganizationID
	providerEnvFieldWorkspaceID
)

type providerEnvSource struct {
	Prefix        string
	DefaultName   string
	NameSeparator string
	OverlayByType bool
}

type providerEnvValues struct {
	APIKey string
	// APIKeysByIndex holds `<PROVIDER>_API_KEY_<n>` values keyed by n. The
	// unsuffixed `<PROVIDER>_API_KEY` is kept apart in APIKey so it can claim
	// slot 1 regardless of the order os.Environ happens to return.
	APIKeysByIndex map[int]string
	// APIKeyVar and APIKeyVarsByIndex name the variables APIKey and
	// APIKeysByIndex came from, so errors and request log records can name them.
	APIKeyVar         string
	APIKeyVarsByIndex map[int]string
	// ProxyURLsByIndex holds `<PROVIDER>_PROXY_URL_<n>` values keyed by n: the
	// proxy of the key in slot n alone. ProxyURLVarsByIndex names the
	// variables they came from.
	ProxyURLsByIndex         map[int]string
	ProxyURLVarsByIndex      map[int]string
	BaseURL                  string
	APIVersion               string
	Backend                  string
	AuthType                 string
	APIMode                  string
	VertexProject            string
	VertexLocation           string
	ServiceAccountFile       string
	ServiceAccountJSON       string
	ServiceAccountJSONBase64 string
	GCPScope                 string
	ProxyURL                 string
	InferenceObjective       string
	Models                   []string
	ModelsMode               string
	ModelFilterInclude       []string
	ModelFilterExclude       []string
	ModelFilterMaxPrice      *float64
	SessionStickyKeys        *bool
	Billable                 *bool
	CircuitBreakerEnabled    *bool
	FairnessFromUserPath     *bool
	WorkloadIdentity         config.WorkloadIdentityConfig
	// VertexLabels is VERTEX_LABELS parsed; it replaces vertex_labels whole.
	VertexLabels map[string]string
	// pending holds the settings whose value contains "${", unparsed, until
	// resolveSettings resolves them. A pending field counts as set.
	pending map[providerEnvField]envVar
	// invalid is the first malformed value of a setting that must not fall
	// back to its default silently; apply fails with it.
	invalid error
}

// envVar is one environment variable.
type envVar struct {
	name, value string
}

// modelFilter assembles the filter this env group declares.
func (v providerEnvValues) modelFilter() config.ModelFilter {
	return config.ModelFilter{
		Include:         v.ModelFilterInclude,
		Exclude:         v.ModelFilterExclude,
		MaxPricePerMtok: v.ModelFilterMaxPrice,
	}
}

// apiKeys returns the ordered key set this env group declares: the unsuffixed
// key leads, then the numbered keys in ascending index order. Gaps are ignored,
// so setting only `_API_KEY` and `_API_KEY_3` yields two keys, and a key
// repeated across `_API_KEY` and `_API_KEY_1` is de-duplicated to one.
func (v providerEnvValues) apiKeys() []string {
	_, keys := keyValues(dedupeKeys(v.sourcedAPIKeys(), providerValueSet))
	return keys
}

// sourcedAPIKeys is apiKeys with each key labelled by its variable name, one
// entry per variable: repeats are kept, so each is resolved under its own
// name, and collapsed by resolveSecretKeys.
func (v providerEnvValues) sourcedAPIKeys() []sourcedKey {
	if strings.TrimSpace(v.APIKey) == "" && len(v.APIKeysByIndex) == 0 {
		return nil
	}

	// The unsuffixed key sorts ahead of every numbered slot, which are 1-based.
	byIndex := make(map[int]sourcedKey, len(v.APIKeysByIndex)+1)
	for index, key := range v.APIKeysByIndex {
		byIndex[index] = v.withSlotProxy(sourcedKey{Value: key, Sources: []string{v.APIKeyVarsByIndex[index]}}, index)
	}
	if strings.TrimSpace(v.APIKey) != "" {
		key := sourcedKey{Value: v.APIKey, Sources: []string{v.APIKeyVar}}
		// The unsuffixed key is slot 1 unless `_API_KEY_1` holds a key as
		// well; a blank one is dropped and leaves the slot to this key.
		if !providerValueSet(v.APIKeysByIndex[1]) {
			key = v.withSlotProxy(key, 1)
		}
		byIndex[0] = key
	}

	indexes := make([]int, 0, len(byIndex))
	for index := range byIndex {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)

	keys := make([]sourcedKey, 0, len(indexes))
	for _, index := range indexes {
		keys = append(keys, byIndex[index])
	}
	return usableKeys(keys)
}

// withSlotProxy returns key with the proxy `<PROVIDER>_PROXY_URL_<slot>` sets
// for it, if any. An unresolved ${VAR} placeholder is kept, so it fails as an
// invalid proxy instead of leaving the key without one.
func (v providerEnvValues) withSlotProxy(key sourcedKey, slot int) sourcedKey {
	if proxy := v.ProxyURLsByIndex[slot]; strings.TrimSpace(proxy) != "" {
		key.ProxyURL, key.ProxySource = strings.TrimSpace(proxy), v.ProxyURLVarsByIndex[slot]
	}
	return key
}

// checkSlotProxies rejects a `<PROVIDER>_PROXY_URL_<n>` with no API key in
// slot n to route: it would be ignored, and the account it was meant for
// would leave through another address without notice. The unsuffixed key
// fills slot 1.
func (v providerEnvValues) checkSlotProxies() error {
	for _, slot := range slices.Sorted(maps.Keys(v.ProxyURLsByIndex)) {
		if strings.TrimSpace(v.ProxyURLsByIndex[slot]) == "" || providerValueSet(v.APIKeysByIndex[slot]) {
			continue
		}
		if slot == 1 && providerValueSet(v.APIKey) {
			continue
		}
		name := v.ProxyURLVarsByIndex[slot]
		return fmt.Errorf("%s: no API key is set in slot %d; it is the proxy of %s alone", name, slot, strings.Replace(name, "PROXY_URL", "API_KEY", 1))
	}
	return nil
}

// hasAPIKey reports whether this env group carries any credential, numbered or
// not. Base-URL defaulting keys off it, so a provider configured only through
// `<PROVIDER>_API_KEY_2` still resolves its default endpoint.
//
// It probes the fields directly rather than calling apiKeys: empty() asks this
// question for every env group, and ordering the keys to then discard them
// costs a map, a sort, and two slices. Both spellings agree because a key that
// fails providerValueSet -- blank, whitespace, or an unresolved `${VAR}` --
// is one that apiKeys would drop.
func (v providerEnvValues) hasAPIKey() bool {
	if providerValueSet(v.APIKey) {
		return true
	}
	for _, key := range v.APIKeysByIndex {
		if providerValueSet(key) {
			return true
		}
	}
	return false
}

// hasCredential reports whether this env group authenticates the provider,
// with an API key or workload identity.
func (v providerEnvValues) hasCredential() bool {
	return v.hasAPIKey() || v.WorkloadIdentity.Configured()
}

func (v providerEnvValues) empty() bool {
	return !v.hasCredential() &&
		strings.TrimSpace(v.BaseURL) == "" &&
		strings.TrimSpace(v.APIVersion) == "" &&
		strings.TrimSpace(v.Backend) == "" &&
		strings.TrimSpace(v.AuthType) == "" &&
		strings.TrimSpace(v.APIMode) == "" &&
		strings.TrimSpace(v.VertexProject) == "" &&
		strings.TrimSpace(v.VertexLocation) == "" &&
		strings.TrimSpace(v.ServiceAccountFile) == "" &&
		strings.TrimSpace(v.ServiceAccountJSON) == "" &&
		strings.TrimSpace(v.ServiceAccountJSONBase64) == "" &&
		strings.TrimSpace(v.GCPScope) == "" &&
		strings.TrimSpace(v.ProxyURL) == "" &&
		strings.TrimSpace(v.InferenceObjective) == "" &&
		len(v.VertexLabels) == 0 &&
		v.SessionStickyKeys == nil &&
		v.Billable == nil &&
		v.CircuitBreakerEnabled == nil &&
		v.FairnessFromUserPath == nil &&
		len(v.Models) == 0 &&
		strings.TrimSpace(v.ModelsMode) == "" &&
		v.modelFilter().Empty() &&
		len(v.ProxyURLsByIndex) == 0 &&
		len(v.pending) == 0 &&
		// A malformed value counts as set so the group is not dropped
		// before apply can fail on it.
		v.invalid == nil
}

// breakerOnly reports whether the group carries no provider-defining settings
// other than the circuit-breaker override. It recognizes an unresolved
// breaker reference so a vacant provider target does not resolve or create it.
func (v providerEnvValues) breakerOnly() bool {
	for field := range v.pending {
		if field != providerEnvFieldCircuitBreakerEnabled {
			return false
		}
	}
	withoutBreaker := v
	withoutBreaker.CircuitBreakerEnabled = nil
	withoutBreaker.pending = nil
	return withoutBreaker.empty()
}

func providerEnvSources(providerType string, spec DiscoveryConfig) []providerEnvSource {
	separator := spec.NameSeparator
	if separator == "" {
		separator = "-"
	}
	return []providerEnvSource{{
		Prefix:        envPrefix(providerType),
		DefaultName:   providerType,
		NameSeparator: separator,
		OverlayByType: true,
	}}
}

func collectProviderEnvValues(prefix string, spec DiscoveryConfig, environ []string) map[string]providerEnvValues {
	groups := make(map[string]providerEnvValues)
	prefixWithSeparator := prefix + "_"

	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || value == "" || !strings.HasPrefix(key, prefixWithSeparator) {
			continue
		}

		suffix, field, index, ok := parseProviderEnvKey(prefix, key, spec)
		if !ok {
			continue
		}

		values := groups[suffix]
		if strings.Contains(value, "${") && !credentialEnvFields[field] {
			if values.pending == nil {
				values.pending = make(map[providerEnvField]envVar)
			}
			values.pending[field] = envVar{name: key, value: value}
		} else {
			values.setField(field, index, key, value)
		}
		groups[suffix] = values
	}

	for suffix, values := range groups {
		if values.empty() {
			delete(groups, suffix)
		}
	}

	return groups
}

// setField parses value, read from variable key, into field. index is the
// rotation slot of an API key or of a key's own proxy (0 for the unsuffixed
// variable).
func (v *providerEnvValues) setField(field providerEnvField, index int, key, value string) {
	switch field {
	case providerEnvFieldAPIKey:
		if index == 0 {
			v.APIKey = value
			v.APIKeyVar = key
			break
		}
		if v.APIKeysByIndex == nil {
			v.APIKeysByIndex = make(map[int]string)
			v.APIKeyVarsByIndex = make(map[int]string)
		}
		v.APIKeysByIndex[index] = value
		v.APIKeyVarsByIndex[index] = key
	case providerEnvFieldBaseURL:
		v.BaseURL = normalizeResolvedBaseURL(value)
	case providerEnvFieldAPIVersion:
		v.APIVersion = value
	case providerEnvFieldModels:
		v.Models = parseCSVEnvList(value)
	case providerEnvFieldModelsMode:
		v.ModelsMode = strings.TrimSpace(value)
	case providerEnvFieldModelFilterInclude:
		v.ModelFilterInclude = parseCSVEnvList(value)
	case providerEnvFieldModelFilterExclude:
		v.ModelFilterExclude = parseCSVEnvList(value)
	case providerEnvFieldModelFilterMaxPrice:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			// A price cap is a cost control: a malformed value must fail
			// validation, not quietly leave the cap unset and let every
			// model through. NaN carries "not a number" to the validator,
			// which rejects it the same way it rejects a literal NaN.
			parsed = math.NaN()
		}
		v.ModelFilterMaxPrice = &parsed
	case providerEnvFieldBackend:
		v.Backend = value
	case providerEnvFieldAuthType:
		v.AuthType = value
	case providerEnvFieldAPIMode:
		v.APIMode = value
	case providerEnvFieldVertexProject:
		v.VertexProject = value
	case providerEnvFieldVertexLocation:
		v.VertexLocation = value
	case providerEnvFieldVertexLabels:
		// Billing attribution: a malformed list must fail loading, not leave
		// calls unlabeled.
		labels, err := parseLabelList(value)
		if err != nil {
			if v.invalid == nil {
				v.invalid = fmt.Errorf("%s: %w", key, err)
			}
			break
		}
		v.VertexLabels = labels
	case providerEnvFieldServiceAccountFile:
		v.ServiceAccountFile = value
	case providerEnvFieldServiceAccountJSON:
		v.ServiceAccountJSON = value
	case providerEnvFieldServiceAccountJSONBase64:
		v.ServiceAccountJSONBase64 = value
	case providerEnvFieldGCPScope:
		v.GCPScope = value
	case providerEnvFieldProxyURL:
		if index == 0 {
			v.ProxyURL = value
			break
		}
		if v.ProxyURLsByIndex == nil {
			v.ProxyURLsByIndex = make(map[int]string)
			v.ProxyURLVarsByIndex = make(map[int]string)
		}
		v.ProxyURLsByIndex[index] = value
		v.ProxyURLVarsByIndex[index] = key
	case providerEnvFieldSessionStickyKeys:
		if parsed, err := strconv.ParseBool(strings.TrimSpace(value)); err == nil {
			v.SessionStickyKeys = &parsed
		}
	case providerEnvFieldBillable:
		// Billable is a cost control: a typo must not quietly leave the
		// provider billable and charge a customer for their own key.
		if parsed, err := strconv.ParseBool(strings.TrimSpace(value)); err == nil {
			v.Billable = &parsed
		} else if v.invalid == nil {
			// The value is left out: it may have come from a secret reference.
			v.invalid = fmt.Errorf("%s: value is not a boolean", key)
		}
	case providerEnvFieldCircuitBreakerEnabled:
		if parsed, err := strconv.ParseBool(strings.TrimSpace(value)); err == nil {
			v.CircuitBreakerEnabled = &parsed
		} else if v.invalid == nil {
			// The value is left out: it may have come from a secret reference.
			v.invalid = fmt.Errorf("%s: value is not a boolean", key)
		}
	case providerEnvFieldInferenceObjective:
		v.InferenceObjective = value
	case providerEnvFieldFairnessFromUserPath:
		if parsed, err := strconv.ParseBool(strings.TrimSpace(value)); err == nil {
			v.FairnessFromUserPath = &parsed
		}
	default:
		if setting := workloadIdentitySetting(&v.WorkloadIdentity, field); setting != nil {
			*setting = value
		}
	}
}

// resolveSettings resolves the pending settings and parses them into v.
func (v providerEnvValues) resolveSettings(resolve func(name, value string) (string, error)) (providerEnvValues, error) {
	for _, field := range slices.Sorted(maps.Keys(v.pending)) {
		setting := v.pending[field]
		value, err := resolve(setting.name, setting.value)
		if err != nil {
			return v, err
		}
		v.setField(field, 0, setting.name, value)
	}
	v.pending = nil
	return v, nil
}

// parseProviderEnvKey splits a provider env var into the provider-name suffix,
// the field it sets, and (for API keys and their proxies) the 1-based rotation
// index. An index of 0 means the unsuffixed `<PREFIX>_API_KEY` or
// `<PREFIX>_PROXY_URL`.
func parseProviderEnvKey(prefix, key string, spec DiscoveryConfig) (string, providerEnvField, int, bool) {
	rest, ok := strings.CutPrefix(key, prefix+"_")
	if !ok {
		return "", 0, 0, false
	}

	// A trailing `_<n>` on an API key names a rotation slot, so check it before
	// the field table: `OPENAI_API_KEY_2` is key 2 of provider `openai`, and
	// `OPENAI_EU_API_KEY_2` is key 2 of provider `openai-eu`. A suffix that
	// merely ends in a number is unambiguous the other way -- in
	// `OPENAI_REGION_2_API_KEY` the digits do not trail the key, so it stays
	// provider `openai-region-2`.
	//
	// `OPENAI_PROXY_URL_2` is read the same way: the proxy of key 2.
	for _, indexed := range []struct {
		name  string
		field providerEnvField
	}{
		{"API_KEY", providerEnvFieldAPIKey},
		{"PROXY_URL", providerEnvFieldProxyURL},
	} {
		base, index, isIndexed := cutSlotIndex(rest, indexed.name)
		if !isIndexed {
			continue
		}
		if base == indexed.name {
			return "", indexed.field, index, true
		}
		if suffix, found := strings.CutSuffix(base, "_"+indexed.name); found && validProviderEnvSuffix(suffix) {
			return suffix, indexed.field, index, true
		}
		return "", 0, 0, false
	}

	// Match field names from the right so suffixes can contain underscores.
	// Keep longer field tokens before their shorter overlapping forms; for
	// example, API_VERSION must be checked before a future VERSION-like token.
	fields := []struct {
		name  string
		field providerEnvField
	}{
		{name: "SESSION_STICKY_KEYS", field: providerEnvFieldSessionStickyKeys},
		{name: "BILLABLE", field: providerEnvFieldBillable},
		{name: "CIRCUIT_BREAKER_ENABLED", field: providerEnvFieldCircuitBreakerEnabled},
		{name: "PROXY_URL", field: providerEnvFieldProxyURL},
		{name: "API_VERSION", field: providerEnvFieldAPIVersion},
		{name: "BASE_URL", field: providerEnvFieldBaseURL},
		{name: "AUTH_TYPE", field: providerEnvFieldAuthType},
		{name: "API_MODE", field: providerEnvFieldAPIMode},
		{name: "BACKEND", field: providerEnvFieldBackend},
		{name: "API_KEY", field: providerEnvFieldAPIKey},
		{name: "MODEL_FILTER_MAX_PRICE_PER_MTOK", field: providerEnvFieldModelFilterMaxPrice},
		{name: "MODEL_FILTER_INCLUDE", field: providerEnvFieldModelFilterInclude},
		{name: "MODEL_FILTER_EXCLUDE", field: providerEnvFieldModelFilterExclude},
		{name: "MODELS_MODE", field: providerEnvFieldModelsMode},
		{name: "MODELS", field: providerEnvFieldModels},
	}
	if strings.EqualFold(prefix, "VERTEX") {
		fields = append([]struct {
			name  string
			field providerEnvField
		}{
			{name: "SERVICE_ACCOUNT_JSON_BASE64", field: providerEnvFieldServiceAccountJSONBase64},
			{name: "SERVICE_ACCOUNT_JSON", field: providerEnvFieldServiceAccountJSON},
			{name: "SERVICE_ACCOUNT_FILE", field: providerEnvFieldServiceAccountFile},
			{name: "VERTEX_PROJECT", field: providerEnvFieldVertexProject},
			{name: "VERTEX_LOCATION", field: providerEnvFieldVertexLocation},
			{name: "PROJECT", field: providerEnvFieldVertexProject},
			{name: "LOCATION", field: providerEnvFieldVertexLocation},
			{name: "GCP_SCOPE", field: providerEnvFieldGCPScope},
			{name: "LABELS", field: providerEnvFieldVertexLabels},
		}, fields...)
	}
	fields = append(workloadIdentityEnvNames(spec.WorkloadIdentity), fields...)
	if strings.EqualFold(prefix, "LLMD") {
		fields = append([]struct {
			name  string
			field providerEnvField
		}{
			{name: "FAIRNESS_FROM_USER_PATH", field: providerEnvFieldFairnessFromUserPath},
			{name: "INFERENCE_OBJECTIVE", field: providerEnvFieldInferenceObjective},
		}, fields...)
	}

	for _, candidate := range fields {
		if candidate.field == providerEnvFieldAPIVersion && !spec.SupportsAPIVersion {
			continue
		}
		if rest == candidate.name {
			return "", candidate.field, 0, true
		}
		suffix, found := strings.CutSuffix(rest, "_"+candidate.name)
		if found && validProviderEnvSuffix(suffix) {
			return suffix, candidate.field, 0, true
		}
	}

	return "", 0, 0, false
}

// cutSlotIndex splits a trailing rotation index off an env var of the given
// field (API_KEY or PROXY_URL), reporting the remaining base and the 1-based
// index. `_1` is accepted as well as `_2` and up: operators who spell every
// slot out (`_1`, `_2`, `_3`) get the keys they configured rather than a
// silently dropped first one.
func cutSlotIndex(rest, field string) (string, int, bool) {
	base, digits, found := lastCut(rest, "_")
	if !found || !strings.HasSuffix(base, field) {
		return "", 0, false
	}
	index, err := strconv.Atoi(digits)
	if err != nil || index < 1 {
		return "", 0, false
	}
	return base, index, true
}

// lastCut is strings.Cut anchored at the final separator.
func lastCut(s, sep string) (string, string, bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}

func validProviderEnvSuffix(suffix string) bool {
	suffix = strings.TrimSpace(suffix)
	if suffix == "" || strings.HasPrefix(suffix, "_") || strings.HasSuffix(suffix, "_") {
		return false
	}

	lastUnderscore := false
	hasAlnum := false
	for _, r := range suffix {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			hasAlnum = true
			lastUnderscore = false
		case r == '_' && !lastUnderscore:
			lastUnderscore = true
		default:
			return false
		}
	}
	return hasAlnum
}

func sortedProviderEnvSuffixes(groups map[string]providerEnvValues) []string {
	suffixes := make([]string, 0, len(groups))
	for suffix := range groups {
		suffixes = append(suffixes, suffix)
	}
	sort.Strings(suffixes)
	return suffixes
}

func applyUnsuffixedProviderEnvVars(overlay *providerOverlay, providerType string, spec DiscoveryConfig, source providerEnvSource, values providerEnvValues) error {
	if values.empty() {
		return nil
	}
	if values.invalid != nil {
		return values.invalid
	}

	result := overlay.providers
	candidates := envOverlayCandidates(result, providerType, source)
	switch len(candidates) {
	case 0:
		if existing, exists := result[source.DefaultName]; exists &&
			!rawProviderMatchesType(existing, providerType) {
			slog.Warn("provider env vars ignored: a provider with the type name already uses another type",
				"env_prefix", source.Prefix,
				"provider", source.DefaultName,
				"configured_type", existing.Type,
				"expected_type", providerType)
			return nil
		}
		if spec.RequireBaseURL && values.BaseURL == "" {
			return nil
		}
		if values.breakerOnly() {
			return nil
		}
		return overlay.apply(source.DefaultName, values, func(v providerEnvValues) config.RawProviderConfig {
			return v.rawConfig(providerType, spec)
		})
	case 1:
		targetKey := candidates[0]
		existing := result[targetKey]
		overlayExisting := func(v providerEnvValues) config.RawProviderConfig {
			return overlayProviderEnvValues(existing, v, spec)
		}
		if targetKey == source.DefaultName {
			return overlay.apply(targetKey, values, overlayExisting)
		}
		// A config provider that merely shares the type may borrow the bare env
		// values for fields it left empty, but its explicit settings win: a stray
		// OPENAI_API_KEY must never be sent to whatever base_url "alpha" points at.
		fill, ignored := values.withoutFieldsSetBy(existing)
		if len(ignored) > 0 {
			slog.Warn("provider env vars ignored: a differently named config provider of this type already sets these fields",
				"env_prefix", source.Prefix,
				"provider", targetKey,
				"fields", ignored,
				"hint", "name the provider after its type or add another instance with "+source.Prefix+"_<SUFFIX>_*")
		}
		if !fill.empty() {
			return overlay.apply(targetKey, fill, overlayExisting)
		}
	default:
		slog.Warn("provider env vars ignored: several config providers share this type and none is named after it",
			"env_prefix", source.Prefix,
			"providers", candidates,
			"hint", "name one provider after its type or add another instance with "+source.Prefix+"_<SUFFIX>_*")
	}
	return nil
}

func applySuffixedProviderEnvVars(overlay *providerOverlay, providerType string, spec DiscoveryConfig, source providerEnvSource, suffix string, values providerEnvValues) error {
	if values.empty() {
		return nil
	}
	if values.invalid != nil {
		return values.invalid
	}

	targetKey := providerNameForEnvSuffix(source, suffix)
	if targetKey == "" {
		return nil
	}

	if existing, ok := overlay.providers[targetKey]; ok {
		if !rawProviderMatchesType(existing, providerType) {
			return nil
		}
		return overlay.apply(targetKey, values, func(v providerEnvValues) config.RawProviderConfig {
			return overlayProviderEnvValues(existing, v, spec)
		})
	}

	if spec.RequireBaseURL && values.BaseURL == "" {
		return nil
	}
	if values.breakerOnly() {
		return nil
	}

	return overlay.apply(targetKey, values, func(v providerEnvValues) config.RawProviderConfig {
		return v.rawConfig(providerType, spec)
	})
}

func (v providerEnvValues) rawConfig(providerType string, spec DiscoveryConfig) config.RawProviderConfig {
	backend := v.Backend
	keys := v.apiKeys()
	primary := ""
	if len(keys) > 0 {
		primary = keys[0]
	}
	var resilience *config.RawResilienceConfig
	if v.CircuitBreakerEnabled != nil {
		resilience = &config.RawResilienceConfig{
			CircuitBreaker: &config.RawCircuitBreakerConfig{Enabled: v.CircuitBreakerEnabled},
		}
	}
	return config.RawProviderConfig{
		Type:                     providerType,
		APIKey:                   primary,
		APIKeys:                  keys,
		BaseURL:                  v.resolvedBaseURL(spec),
		APIVersion:               v.APIVersion,
		Backend:                  backend,
		AuthType:                 v.AuthType,
		APIMode:                  v.APIMode,
		VertexProject:            v.VertexProject,
		VertexLocation:           v.VertexLocation,
		VertexLabels:             v.VertexLabels,
		ServiceAccountFile:       v.ServiceAccountFile,
		ServiceAccountJSON:       v.ServiceAccountJSON,
		ServiceAccountJSONBase64: v.ServiceAccountJSONBase64,
		GCPScope:                 v.GCPScope,
		Proxy:                    config.ProviderProxy{URL: v.ProxyURL},
		InferenceObjective:       v.InferenceObjective,
		FairnessFromUserPath:     v.FairnessFromUserPath,
		Models:                   rawProviderModelsFromIDs(v.Models),
		ModelsMode:               config.ConfiguredProviderModelsMode(v.ModelsMode),
		ModelFilter:              v.modelFilter(),
		SessionStickyKeys:        v.SessionStickyKeys,
		Billable:                 v.Billable,
		Resilience:               resilience,
		WorkloadIdentity:         v.WorkloadIdentity,
	}
}

func (v providerEnvValues) resolvedBaseURL(spec DiscoveryConfig) string {
	baseURL := strings.TrimSpace(v.BaseURL)
	if baseURL == "" && v.hasCredential() && spec.DefaultBaseURL != "" {
		return spec.DefaultBaseURL
	}
	return baseURL
}

func overlayProviderEnvValues(existing config.RawProviderConfig, values providerEnvValues, spec DiscoveryConfig) config.RawProviderConfig {
	// Env replaces the provider's whole key set rather than merging into it, so
	// dropping `OPENAI_API_KEY_2` from the environment removes that key instead
	// of leaving a stale YAML entry rotating behind it.
	if keys := values.apiKeys(); len(keys) > 0 {
		existing.APIKey = keys[0]
		existing.APIKeys = keys
	}
	if values.BaseURL != "" {
		existing.BaseURL = values.BaseURL
	} else if normalizeResolvedBaseURL(existing.BaseURL) == "" && values.hasCredential() && spec.DefaultBaseURL != "" {
		existing.BaseURL = spec.DefaultBaseURL
	}
	if values.APIVersion != "" {
		existing.APIVersion = values.APIVersion
	}
	if values.Backend != "" {
		existing.Backend = values.Backend
	}
	if values.AuthType != "" {
		existing.AuthType = values.AuthType
	}
	if values.APIMode != "" {
		existing.APIMode = values.APIMode
	}
	if values.VertexProject != "" {
		existing.VertexProject = values.VertexProject
	}
	if values.VertexLocation != "" {
		existing.VertexLocation = values.VertexLocation
	}
	if len(values.VertexLabels) > 0 {
		existing.VertexLabels = values.VertexLabels
	}
	if values.ServiceAccountFile != "" {
		existing.ServiceAccountFile = values.ServiceAccountFile
	}
	if values.ServiceAccountJSON != "" {
		existing.ServiceAccountJSON = values.ServiceAccountJSON
	}
	if values.ServiceAccountJSONBase64 != "" {
		existing.ServiceAccountJSONBase64 = values.ServiceAccountJSONBase64
	}
	if values.GCPScope != "" {
		existing.GCPScope = values.GCPScope
	}
	if values.ProxyURL != "" {
		existing.Proxy.URL = values.ProxyURL
	}
	if values.InferenceObjective != "" {
		existing.InferenceObjective = values.InferenceObjective
	}
	if values.FairnessFromUserPath != nil {
		existing.FairnessFromUserPath = values.FairnessFromUserPath
	}
	if values.SessionStickyKeys != nil {
		existing.SessionStickyKeys = values.SessionStickyKeys
	}
	if values.Billable != nil {
		existing.Billable = values.Billable
	}
	if values.CircuitBreakerEnabled != nil {
		if existing.Resilience == nil {
			existing.Resilience = &config.RawResilienceConfig{}
		} else {
			resilience := *existing.Resilience
			existing.Resilience = &resilience
		}
		if existing.Resilience.CircuitBreaker == nil {
			existing.Resilience.CircuitBreaker = &config.RawCircuitBreakerConfig{}
		} else {
			circuitBreaker := *existing.Resilience.CircuitBreaker
			existing.Resilience.CircuitBreaker = &circuitBreaker
		}
		existing.Resilience.CircuitBreaker.Enabled = values.CircuitBreakerEnabled
	}
	if len(values.Models) > 0 {
		existing.Models = rawProviderModelsFromIDs(values.Models)
	}
	if values.ModelsMode != "" {
		existing.ModelsMode = config.ConfiguredProviderModelsMode(values.ModelsMode)
	}
	// Each filter rule overlays independently, so an env price cap can narrow a
	// YAML pattern filter (and vice versa) without restating the other rule.
	if len(values.ModelFilterInclude) > 0 {
		existing.ModelFilter.Include = values.ModelFilterInclude
	}
	if len(values.ModelFilterExclude) > 0 {
		existing.ModelFilter.Exclude = values.ModelFilterExclude
	}
	if values.ModelFilterMaxPrice != nil {
		existing.ModelFilter.MaxPricePerMtok = values.ModelFilterMaxPrice
	}
	overlayWorkloadIdentity(&existing.WorkloadIdentity, values.WorkloadIdentity)
	return existing
}

// withoutFieldsSetBy drops every env value whose field the config provider
// already sets explicitly, so the remainder only fills gaps. It returns the
// YAML names of the dropped fields for logging; values are never returned.
func (v providerEnvValues) withoutFieldsSetBy(existing config.RawProviderConfig) (providerEnvValues, []string) {
	var ignored []string
	v.pending = maps.Clone(v.pending) // shared with the group v was copied from
	drop := func(name string, field providerEnvField, envSet, cfgSet bool, clear func()) {
		if _, pending := v.pending[field]; pending {
			envSet = true
		}
		if envSet && cfgSet {
			clear()
			delete(v.pending, field)
			ignored = append(ignored, name)
		}
	}

	// Workload identity in the config provider counts as its credential, so
	// a stray bare key never shadows it.
	hasCredential := rawProviderHasAPIKey(existing) || workloadIdentitySet(existing.WorkloadIdentity, providerValueSet)
	drop("api_key", providerEnvFieldAPIKey, v.hasAPIKey(), hasCredential, func() {
		v.APIKey, v.APIKeyVar = "", ""
		v.APIKeysByIndex, v.APIKeyVarsByIndex = nil, nil
		v.ProxyURLsByIndex, v.ProxyURLVarsByIndex = nil, nil
	})

	stringFields := []struct {
		name  string
		field providerEnvField
		env   *string
		cfg   string
	}{
		{"base_url", providerEnvFieldBaseURL, &v.BaseURL, existing.BaseURL},
		{"api_version", providerEnvFieldAPIVersion, &v.APIVersion, existing.APIVersion},
		{"backend", providerEnvFieldBackend, &v.Backend, existing.Backend},
		{"auth_type", providerEnvFieldAuthType, &v.AuthType, existing.AuthType},
		{"api_mode", providerEnvFieldAPIMode, &v.APIMode, existing.APIMode},
		{"vertex_project", providerEnvFieldVertexProject, &v.VertexProject, existing.VertexProject},
		{"vertex_location", providerEnvFieldVertexLocation, &v.VertexLocation, existing.VertexLocation},
		{"service_account_file", providerEnvFieldServiceAccountFile, &v.ServiceAccountFile, existing.ServiceAccountFile},
		{"service_account_json", providerEnvFieldServiceAccountJSON, &v.ServiceAccountJSON, existing.ServiceAccountJSON},
		{"service_account_json_base64", providerEnvFieldServiceAccountJSONBase64, &v.ServiceAccountJSONBase64, existing.ServiceAccountJSONBase64},
		{"gcp_scope", providerEnvFieldGCPScope, &v.GCPScope, existing.GCPScope},
		{"proxy_url", providerEnvFieldProxyURL, &v.ProxyURL, existing.Proxy.URL},
		{"inference_objective", providerEnvFieldInferenceObjective, &v.InferenceObjective, existing.InferenceObjective},
		{"models_mode", providerEnvFieldModelsMode, &v.ModelsMode, string(existing.ModelsMode)},
	}
	for _, f := range stringFields {
		env := f.env
		drop(f.name, f.field, strings.TrimSpace(*env) != "", providerValueSet(f.cfg), func() { *env = "" })
	}
	for _, f := range workloadIdentityEnvFields {
		env := workloadIdentitySetting(&v.WorkloadIdentity, f.field)
		cfg := *workloadIdentitySetting(&existing.WorkloadIdentity, f.field)
		drop("workload_identity."+f.yaml, f.field, strings.TrimSpace(*env) != "", providerValueSet(cfg), func() { *env = "" })
	}

	drop("session_sticky_keys", providerEnvFieldSessionStickyKeys, v.SessionStickyKeys != nil, existing.SessionStickyKeys != nil, func() { v.SessionStickyKeys = nil })
	drop("billable", providerEnvFieldBillable, v.Billable != nil, existing.Billable != nil, func() { v.Billable = nil })
	drop("resilience.circuit_breaker.enabled", providerEnvFieldCircuitBreakerEnabled, v.CircuitBreakerEnabled != nil, rawProviderCircuitBreakerEnabledSet(existing), func() { v.CircuitBreakerEnabled = nil })
	drop("fairness_from_user_path", providerEnvFieldFairnessFromUserPath, v.FairnessFromUserPath != nil, existing.FairnessFromUserPath != nil, func() { v.FairnessFromUserPath = nil })
	drop("vertex_labels", providerEnvFieldVertexLabels, len(v.VertexLabels) > 0, len(existing.VertexLabels) > 0, func() { v.VertexLabels = nil })
	drop("models", providerEnvFieldModels, len(v.Models) > 0, rawProviderHasResolvedModel(existing), func() { v.Models = nil })
	drop("model_filter.include", providerEnvFieldModelFilterInclude, len(v.ModelFilterInclude) > 0, len(existing.ModelFilter.Include) > 0, func() { v.ModelFilterInclude = nil })
	drop("model_filter.exclude", providerEnvFieldModelFilterExclude, len(v.ModelFilterExclude) > 0, len(existing.ModelFilter.Exclude) > 0, func() { v.ModelFilterExclude = nil })
	drop("model_filter.max_price_per_mtok", providerEnvFieldModelFilterMaxPrice, v.ModelFilterMaxPrice != nil, existing.ModelFilter.MaxPricePerMtok != nil, func() { v.ModelFilterMaxPrice = nil })

	return v, ignored
}

// rawProviderHasResolvedModel reports whether the config provider declares at
// least one model ID that is not an unresolved ${VAR} placeholder, so a list
// left to the environment does not block the bare <PROVIDER>_MODELS fill.
func rawProviderHasResolvedModel(cfg config.RawProviderConfig) bool {
	return slices.ContainsFunc(cfg.Models, func(m config.RawProviderModel) bool { return providerValueSet(m.ID) })
}

func rawProviderHasAPIKey(cfg config.RawProviderConfig) bool {
	return providerValueSet(cfg.APIKey) || slices.ContainsFunc(cfg.APIKeys, providerValueSet)
}

func rawProviderCircuitBreakerEnabledSet(cfg config.RawProviderConfig) bool {
	return cfg.Resilience != nil && cfg.Resilience.CircuitBreaker != nil && cfg.Resilience.CircuitBreaker.Enabled != nil
}

func providerNameForEnvSuffix(source providerEnvSource, suffix string) string {
	baseName := strings.TrimSpace(source.DefaultName)
	suffixName := normalizeEnvSuffixForProviderName(suffix, source.NameSeparator)
	if suffixName == "" {
		return baseName
	}
	if baseName == "" {
		return suffixName
	}
	return baseName + source.NameSeparator + suffixName
}

func normalizeEnvSuffixForProviderName(suffix, separator string) string {
	if separator == "" {
		separator = "-"
	}
	var b strings.Builder
	lastHyphen := false
	for _, r := range strings.TrimSpace(suffix) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
			lastHyphen = false
		case r == '_' && !lastHyphen:
			b.WriteString(separator)
			lastHyphen = true
		}
	}
	return strings.Trim(b.String(), separator)
}

// envOverlayCandidates returns the config providers the bare (unsuffixed) env
// vars of a type may apply to: the provider named after the type when it
// exists, otherwise every provider of that type. An empty result means the env
// vars register a new provider named after the type.
func envOverlayCandidates(raw map[string]config.RawProviderConfig, providerType string, source providerEnvSource) []string {
	if existing, ok := raw[source.DefaultName]; ok && rawProviderMatchesType(existing, providerType) {
		return []string{source.DefaultName}
	}
	if !source.OverlayByType {
		return nil
	}

	var candidates []string
	for name, cfg := range raw {
		if rawProviderMatchesType(cfg, providerType) {
			candidates = append(candidates, name)
		}
	}
	sort.Strings(candidates)
	return candidates
}

func rawProviderMatchesType(cfg config.RawProviderConfig, providerType string) bool {
	if strings.EqualFold(strings.TrimSpace(providerType), "vertex") {
		return isVertexProviderConfig(cfg)
	}
	return strings.TrimSpace(cfg.Type) == strings.TrimSpace(providerType)
}

func envPrefix(providerType string) string {
	var b strings.Builder
	b.Grow(len(providerType))
	lastUnderscore := false
	for _, r := range providerType {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToUpper(r))
			lastUnderscore = false
		case !lastUnderscore:
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	return strings.Trim(b.String(), "_")
}

func sortedDiscoveryTypes(discovery map[string]DiscoveryConfig) []string {
	types := make([]string, 0, len(discovery))
	for providerType := range discovery {
		types = append(types, providerType)
	}
	// A registered prefix can also look like a suffixed instance of a shorter
	// provider (BEDROCK_MANTLE_* vs BEDROCK_*). Apply the more specific prefix
	// first; the shorter provider will then see an existing, differently typed
	// target and leave it alone. Keep lexical order as the deterministic tie
	// breaker.
	sort.Slice(types, func(i, j int) bool {
		left, right := envPrefix(types[i]), envPrefix(types[j])
		if len(left) != len(right) {
			return len(left) > len(right)
		}
		return types[i] < types[j]
	})
	return types
}

func normalizeResolvedBaseURL(value string) string {
	trimmed := strings.TrimSpace(value)
	if isUnresolvedEnvPlaceholder(trimmed) {
		return ""
	}
	return trimmed
}

func parseCSVEnvList(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}

	items := strings.Split(value, ",")
	values := make([]string, 0, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		values = append(values, trimmed)
	}
	if len(values) == 0 {
		return nil
	}
	return values
}

func isUnresolvedEnvPlaceholder(value string) bool {
	if !strings.HasPrefix(value, "${") || !strings.HasSuffix(value, "}") || len(value) <= 3 {
		return false
	}
	if config.HasSecretReference(value) {
		return false // resolved after the overlay
	}
	inner := value[2 : len(value)-1]
	return inner != "" && !strings.ContainsAny(inner, "{}")
}
