package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/enterpilot/gomodel/internal/providers"
)

// ProviderCredentialsAdmin is the narrow surface of *providers.CredentialsService
// the admin API needs, kept as an interface so handler tests can stub it.
type ProviderCredentialsAdmin interface {
	List(ctx context.Context) ([]providers.ManagedProviderCredential, error)
	Get(ctx context.Context, name string) (*providers.ManagedProviderCredential, error)
	Upsert(ctx context.Context, cred providers.ManagedProviderCredential) error
	Delete(ctx context.Context, name string) error
	IsManaged(name string) bool
	RegisteredTypes() []string
	CredentialSchemas() []providers.CredentialSchema
	// ConfiguredProviders returns the effective, admin-safe configuration of
	// every credential currently installed in the registry.
	ConfiguredProviders() []providers.SanitizedProviderConfig
}

// redactedCredentialValue replaces secret values (API keys, service account
// JSON) in admin views. An all-asterisk value of at least three characters is
// accepted on upsert to keep the currently stored value, so older dashboard
// clients that send "***" remain compatible. A value made of secret
// references alone (${scheme:reference}) is shown as stored: it names where
// the secret lives and is not secret itself.
const redactedCredentialValue = "***********"

// optionalBoolField distinguishes an omitted boolean field (keep the stored
// value) from an explicit null (clear the override).
type optionalBoolField struct {
	Set   bool
	Value *bool
}

func (f *optionalBoolField) UnmarshalJSON(data []byte) error {
	f.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		f.Value = nil
		return nil
	}
	var value bool
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	f.Value = &value
	return nil
}

// upsertProviderCredentialRequest is the admin upsert contract for one
// provider credential. A value containing only three or more asterisks in the
// service-account fields preserves the stored value; api_keys entries follow
// mergeRedactedAPIKeys.
type upsertProviderCredentialRequest struct {
	Name              string   `json:"name"`
	Type              string   `json:"type"`
	APIKeys           []string `json:"api_keys,omitempty"`
	SessionStickyKeys *bool    `json:"session_sticky_keys,omitempty"`
	// Billable false marks a provider whose cost the caller does not owe the
	// operator, such as a customer's own key. Omitted keeps the stored value
	// (true for a new provider).
	Billable                 *bool  `json:"billable,omitempty"`
	BaseURL                  string `json:"base_url,omitempty"`
	APIVersion               string `json:"api_version,omitempty"`
	Backend                  string `json:"backend,omitempty"`
	AuthType                 string `json:"auth_type,omitempty"`
	APIMode                  string `json:"api_mode,omitempty"`
	VertexProject            string `json:"vertex_project,omitempty"`
	VertexLocation           string `json:"vertex_location,omitempty"`
	ServiceAccountFile       string `json:"service_account_file,omitempty"`
	ServiceAccountJSON       string `json:"service_account_json,omitempty"`
	ServiceAccountJSONBase64 string `json:"service_account_json_base64,omitempty"`
	GCPScope                 string `json:"gcp_scope,omitempty"`
	// ProxyURL is the outbound proxy of the provider, or an array that gives
	// API keys their own: entry i is the proxy of api_keys entry i, and an
	// empty or missing entry leaves that key without one. A proxy may be sent
	// back with the password masked, as the view rendered it, to keep the
	// stored password, also when the rest of the URL is edited; in an array it
	// is kept from the proxy stored for the same key.
	ProxyURL config.ProviderProxy `json:"proxy_url,omitzero" swaggertype:"string"`
	// RemovedAPIKeyProxyURLs catches api_key_proxy_urls, which proxy_url
	// replaced before any release. A request still sending proxies there is
	// refused: ignoring them would clear the stored ones and send those keys
	// out without a proxy.
	RemovedAPIKeyProxyURLs []any    `json:"api_key_proxy_urls,omitempty" swaggerignore:"true"`
	Models                 []string `json:"models,omitempty"`
	// ModelsMode overrides the global configured provider models mode for
	// this provider: fallback, allowlist, or merge. Empty uses the global mode.
	ModelsMode string `json:"models_mode,omitempty"`
	// ModelFilter narrows the provider's routable models. Omitted keeps the
	// stored filter; an explicit empty object clears it. The dashboard omits
	// the field when the credential schema did not load, so treating omission
	// as "clear" would silently drop a stored filter on an unrelated edit.
	ModelFilter *config.ModelFilter `json:"model_filter,omitempty"`
	// CircuitBreakerEnabled overrides the global circuit breaker for this
	// provider. Null clears the override; omitted keeps the stored value.
	CircuitBreakerEnabled optionalBoolField `json:"circuit_breaker_enabled,omitempty" swaggertype:"boolean" extensions:"x-nullable"`
	Enabled               *bool             `json:"enabled,omitempty"`
}

// providerCredentialFieldResponse describes one credential field a provider
// type accepts. `name` doubles as the upsert payload key and as the `param` of
// a validation error about that field.
type providerCredentialFieldResponse struct {
	Name     string `json:"name"`
	Required bool   `json:"required"`
	// Advanced marks a field most operators leave at its default for this
	// provider type.
	Advanced bool `json:"advanced"`
	// Options are an enumerated field's canonical values, for a client to
	// offer as a choice. It is not a whitelist — providers accept further
	// spellings of each, and upserts are not rejected for using one. An empty
	// value always means "provider default", so it is never listed.
	Options []string `json:"options,omitempty"`
}

// providerCredentialTypeResponse is one constructible provider type and the
// credential form it accepts.
type providerCredentialTypeResponse struct {
	Type           string                            `json:"type"`
	DefaultBaseURL string                            `json:"default_base_url,omitempty"`
	Fields         []providerCredentialFieldResponse `json:"fields"`
}

// providerCredentialViewResponse is the admin view of one provider
// credential: its definition (secrets redacted) plus whether it is read-only
// (config/env-declared).
type providerCredentialViewResponse struct {
	Name                     string   `json:"name"`
	Type                     string   `json:"type"`
	APIKeys                  []string `json:"api_keys,omitempty"`
	SessionStickyKeys        bool     `json:"session_sticky_keys"`
	Billable                 bool     `json:"billable"`
	BaseURL                  string   `json:"base_url,omitempty"`
	APIVersion               string   `json:"api_version,omitempty"`
	Backend                  string   `json:"backend,omitempty"`
	AuthType                 string   `json:"auth_type,omitempty"`
	APIMode                  string   `json:"api_mode,omitempty"`
	VertexProject            string   `json:"vertex_project,omitempty"`
	VertexLocation           string   `json:"vertex_location,omitempty"`
	ServiceAccountFile       string   `json:"service_account_file,omitempty"`
	ServiceAccountJSON       string   `json:"service_account_json,omitempty"`
	ServiceAccountJSONBase64 string   `json:"service_account_json_base64,omitempty"`
	GCPScope                 string   `json:"gcp_scope,omitempty"`
	// ProxyURL is the provider's outbound proxy, or an array with the proxy
	// of each API key, entry i for api_keys entry i. Passwords are masked.
	ProxyURL    config.ProviderProxy `json:"proxy_url,omitzero" swaggertype:"string"`
	Models      []string             `json:"models,omitempty"`
	ModelsMode  string               `json:"models_mode,omitempty"`
	ModelFilter config.ModelFilter   `json:"model_filter,omitempty"`
	// CircuitBreakerEnabled is nil when the provider inherits the global
	// circuit breaker setting.
	CircuitBreakerEnabled *bool      `json:"circuit_breaker_enabled" extensions:"x-nullable"`
	Enabled               bool       `json:"enabled"`
	Managed               bool       `json:"managed"`
	CreatedAt             *time.Time `json:"created_at,omitempty"`
	UpdatedAt             *time.Time `json:"updated_at,omitempty"`
}

// ListProviderCredentials handles GET /admin/provider-credentials.
//
// @Summary      List admin-managed model provider credentials
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Success      200  {array}   providerCredentialViewResponse
// @Failure      401  {object}  core.GatewayError
// @Failure      503  {object}  core.GatewayError
// @Router       /admin/provider-credentials [get]
func (h *Handler) ListProviderCredentials(c *echo.Context) error {
	if h.providerCredentials == nil {
		return handleError(c, featureUnavailableError("provider credentials feature is unavailable"))
	}
	rows, err := h.providerCredentials.List(c.Request().Context())
	if err != nil {
		return handleError(c, providerCredentialWriteError(err))
	}

	byName := make(map[string]providerCredentialViewResponse, len(rows)+len(h.configuredProviders))
	// Declarative (config.yaml/env) providers first: always read-only, and
	// take priority over any same-named store row that config/env now
	// shadows (CredentialsService.Reload skips those rows for registration,
	// so surfacing them here too would show a confusing duplicate/dead row).
	for _, cfg := range h.configuredProviders {
		view := h.declaredProviderCredentialView(cfg)
		byName[view.Name] = view
	}
	for _, row := range rows {
		if h.providerCredentials.IsManaged(row.Name) {
			continue
		}
		byName[row.Name] = h.providerCredentialView(row)
	}

	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	result := make([]providerCredentialViewResponse, 0, len(names))
	for _, name := range names {
		result = append(result, byName[name])
	}
	return c.JSON(http.StatusOK, result)
}

// ProviderCredentialTypes handles GET /admin/provider-credentials/types.
//
// @Summary      List provider types the gateway can construct, with their credential forms
// @Description  Each entry names a constructible provider type and the credential fields it accepts, so a client offers only the fields that type uses.
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Success      200  {array}   providerCredentialTypeResponse
// @Failure      401  {object}  core.GatewayError
// @Failure      503  {object}  core.GatewayError
// @Router       /admin/provider-credentials/types [get]
func (h *Handler) ProviderCredentialTypes(c *echo.Context) error {
	if h.providerCredentials == nil {
		return handleError(c, featureUnavailableError("provider credentials feature is unavailable"))
	}
	schemas := h.providerCredentials.CredentialSchemas()
	result := make([]providerCredentialTypeResponse, 0, len(schemas))
	for _, schema := range schemas {
		fields := make([]providerCredentialFieldResponse, 0, len(schema.Fields))
		for _, field := range schema.Fields {
			fields = append(fields, providerCredentialFieldResponse{
				Name:     field.Name,
				Required: field.Required,
				Advanced: field.Advanced,
				Options:  field.Options,
			})
		}
		result = append(result, providerCredentialTypeResponse{
			Type:           schema.Type,
			DefaultBaseURL: schema.DefaultBaseURL,
			Fields:         fields,
		})
	}
	return c.JSON(http.StatusOK, result)
}

// UpsertProviderCredential handles PUT /admin/provider-credentials.
//
// @Summary      Create or update one admin-managed provider credential
// @Description  Registers (or re-registers) the provider into the running gateway immediately, without a restart.
// @Tags         admin
// @Accept       json
// @Produce      json
// @Security     BearerAuth
// @Param        provider  body      upsertProviderCredentialRequest  true  "Provider credential definition"
// @Success      200       {object}  providerCredentialViewResponse
// @Failure      400       {object}  core.GatewayError
// @Failure      401       {object}  core.GatewayError
// @Failure      502       {object}  core.GatewayError
// @Failure      503       {object}  core.GatewayError
// @Router       /admin/provider-credentials [put]
func (h *Handler) UpsertProviderCredential(c *echo.Context) error {
	if h.providerCredentials == nil {
		return handleError(c, featureUnavailableError("provider credentials feature is unavailable"))
	}

	var req upsertProviderCredentialRequest
	if err := c.Bind(&req); err != nil {
		return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return handleError(c, core.NewInvalidRequestError("name is required", nil).WithParam("name"))
	}
	// "/" is the model-selector qualifier delimiter ("name/model"); a name
	// containing one would make the provider unreachable or ambiguous
	// through that syntax. CredentialsService.Upsert enforces this too, but
	// checking here gets a clean 400 instead of a 502-wrapped service error.
	if strings.Contains(name, "/") {
		return handleError(c, core.NewInvalidRequestError("name must not contain '/'", nil).WithParam("name"))
	}
	providerType := strings.TrimSpace(req.Type)
	if providerType == "" {
		return handleError(c, core.NewInvalidRequestError("type is required", nil).WithParam("type"))
	}
	if !slices.Contains(h.providerCredentials.RegisteredTypes(), providerType) {
		return handleError(c, core.NewInvalidRequestError("unknown provider type: "+providerType, nil).WithParam("type"))
	}
	if h.providerCredentials.IsManaged(name) {
		return handleError(c, core.NewInvalidRequestError("provider "+name+" is managed by config/env and is read-only", nil).WithParam("name"))
	}

	// Serialize provider-credential mutations: buildProviderCredentialUpsert
	// reads the current stored row (to resolve redacted placeholders) and then
	// writes it back, so two concurrent edits of the same name could
	// otherwise interleave and leave the store and registry inconsistent.
	h.mutationMu.Lock()
	defer h.mutationMu.Unlock()

	cred, kept, err := h.buildProviderCredentialUpsert(c.Request().Context(), name, req)
	if err != nil {
		return handleError(c, err)
	}
	if err := h.providerCredentials.Upsert(config.WithKeptSecrets(c.Request().Context(), kept...), cred); err != nil {
		return handleError(c, providerCredentialWriteError(err))
	}

	stored, err := h.providerCredentials.Get(c.Request().Context(), name)
	if err != nil {
		return c.NoContent(http.StatusNoContent)
	}
	return c.JSON(http.StatusOK, h.providerCredentialView(*stored))
}

// DeleteProviderCredential handles DELETE /admin/provider-credentials/:name.
//
// @Summary      Delete one admin-managed provider credential
// @Tags         admin
// @Produce      json
// @Security     BearerAuth
// @Param        name  path  string  true  "Provider name"
// @Success      204   "No Content"
// @Failure      400   {object}  core.GatewayError
// @Failure      401   {object}  core.GatewayError
// @Failure      404   {object}  core.GatewayError
// @Failure      502   {object}  core.GatewayError
// @Failure      503   {object}  core.GatewayError
// @Router       /admin/provider-credentials/{name} [delete]
func (h *Handler) DeleteProviderCredential(c *echo.Context) error {
	if h.providerCredentials == nil {
		return handleError(c, featureUnavailableError("provider credentials feature is unavailable"))
	}
	h.mutationMu.Lock()
	defer h.mutationMu.Unlock()
	return deleteManagedResource(c, "provider", h.providerCredentials.IsManaged, h.providerCredentials.Delete, providers.ErrCredentialNotFound, providerCredentialWriteError)
}

// buildProviderCredentialUpsert maps the request onto a validated
// ManagedProviderCredential, resolving redacted placeholders against the
// stored row so the dashboard never has to re-submit real secrets on every
// edit. It also returns the secret values that were resolved that way: the
// caller did not supply them, so the save may not repoint the credential
// (config.WithKeptSecrets).
func (h *Handler) buildProviderCredentialUpsert(ctx context.Context, name string, req upsertProviderCredentialRequest) (providers.ManagedProviderCredential, []string, error) {
	if len(req.RemovedAPIKeyProxyURLs) > 0 {
		return providers.ManagedProviderCredential{}, nil, core.NewInvalidRequestError("api_key_proxy_urls was replaced by proxy_url; send the proxy of each API key as an array there", nil).
			WithParam("api_key_proxy_urls")
	}
	current, err := h.providerCredentials.Get(ctx, name)
	if err != nil && !errors.Is(err, providers.ErrCredentialNotFound) {
		return providers.ManagedProviderCredential{}, nil, providerCredentialWriteError(err)
	}

	apiKeys, kept, err := mergeRedactedAPIKeys(req.APIKeys, currentAPIKeys(current))
	if err != nil {
		return providers.ManagedProviderCredential{}, nil, err
	}
	serviceAccountJSON, err := mergeRedactedValue(providers.CredentialFieldServiceAccountJSON, req.ServiceAccountJSON, currentField(current, func(c providers.ManagedProviderCredential) string { return c.ServiceAccountJSON }))
	if err != nil {
		return providers.ManagedProviderCredential{}, nil, err
	}
	if isRedactedCredentialValue(req.ServiceAccountJSON) {
		kept = append(kept, serviceAccountJSON)
	}
	serviceAccountJSONBase64, err := mergeRedactedValue(providers.CredentialFieldServiceAccountJSONBase64, req.ServiceAccountJSONBase64, currentField(current, func(c providers.ManagedProviderCredential) string { return c.ServiceAccountJSONBase64 }))
	if err != nil {
		return providers.ManagedProviderCredential{}, nil, err
	}
	if isRedactedCredentialValue(req.ServiceAccountJSONBase64) {
		kept = append(kept, serviceAccountJSONBase64)
	}
	proxy, keptProxies, err := mergeRedactedProxy(req.ProxyURL, req.APIKeys, current)
	if err != nil {
		return providers.ManagedProviderCredential{}, nil, err
	}
	kept = append(kept, keptProxies...)

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	} else if current != nil {
		enabled = current.Enabled
	}

	var modelFilter config.ModelFilter
	if req.ModelFilter != nil {
		modelFilter = req.ModelFilter.Normalize()
	}

	cred := providers.ManagedProviderCredential{
		Name:                     name,
		Type:                     strings.TrimSpace(req.Type),
		APIKeys:                  apiKeys,
		SessionStickyKeys:        req.SessionStickyKeys,
		Billable:                 req.Billable,
		BaseURL:                  strings.TrimSpace(req.BaseURL),
		APIVersion:               strings.TrimSpace(req.APIVersion),
		Backend:                  strings.TrimSpace(req.Backend),
		AuthType:                 strings.TrimSpace(req.AuthType),
		APIMode:                  strings.TrimSpace(req.APIMode),
		VertexProject:            strings.TrimSpace(req.VertexProject),
		VertexLocation:           strings.TrimSpace(req.VertexLocation),
		ServiceAccountFile:       strings.TrimSpace(req.ServiceAccountFile),
		ServiceAccountJSON:       serviceAccountJSON,
		ServiceAccountJSONBase64: serviceAccountJSONBase64,
		GCPScope:                 strings.TrimSpace(req.GCPScope),
		ProxyURL:                 proxy.URL,
		APIKeyProxyURLs:          proxy.KeyURLs,
		Models:                   req.Models,
		ModelsMode:               string(config.NormalizeConfiguredProviderModelsMode(config.ConfiguredProviderModelsMode(req.ModelsMode))),
		ModelFilter:              modelFilter.Normalize(),
		CircuitBreakerEnabled:    req.CircuitBreakerEnabled.Value,
		Enabled:                  enabled,
	}
	if current != nil {
		cred.CreatedAt = current.CreatedAt
		if req.SessionStickyKeys == nil {
			cred.SessionStickyKeys = current.SessionStickyKeys
		}
		if req.Billable == nil {
			cred.Billable = current.Billable
		}
		if !req.CircuitBreakerEnabled.Set {
			cred.CircuitBreakerEnabled = current.CircuitBreakerEnabled
		}
		if req.ModelFilter == nil {
			cred.ModelFilter = current.ModelFilter.Normalize()
		}
	}
	return cred, kept, nil
}

func currentAPIKeys(current *providers.ManagedProviderCredential) []string {
	if current == nil {
		return nil
	}
	return current.APIKeys
}

func currentField(current *providers.ManagedProviderCredential, get func(providers.ManagedProviderCredential) string) string {
	if current == nil {
		return ""
	}
	return get(*current)
}

// mergeRedactedValue resolves a single all-asterisk placeholder against the
// stored value. field names the credential field for the error's `param`.
func mergeRedactedValue(field, incoming, stored string) (string, error) {
	if !isRedactedCredentialValue(incoming) {
		return incoming, nil
	}
	if stored == "" {
		return "", core.NewInvalidRequestError(field+" is redacted but has no stored value to preserve; provide the real value", nil).
			WithParam(field)
	}
	return stored, nil
}

// mergeRedactedProxyURL keeps the stored proxy password when the client echoes
// the masked form the view rendered ("socks5://user:xxxxx@host:1080"), even if
// it changes another part of the same URL such as the scheme, host, port, or
// username. A masked password with no stored one behind it is rejected, so the
// mask is never saved as the password. Any other value replaces the stored URL
// as sent.
func mergeRedactedProxyURL(incoming, stored string) (string, error) {
	incoming = strings.TrimSpace(incoming)
	if incoming != "" && stored != "" && incoming == redactProxyURL(stored) {
		return stored, nil
	}
	inURL, err := httpclient.ParseProxyURL(incoming)
	if err != nil || !isMaskedProxyPassword(inURL.User) {
		return incoming, nil
	}
	// url.URL.Redacted masks a password that is present but empty too, so
	// only an absent one leaves nothing to restore. A stored URL holding a
	// secret reference does not parse, and its password was never masked.
	password, ok := "", false
	if storedURL, err := httpclient.ParseProxyURL(stored); err == nil {
		password, ok = storedURL.User.Password()
	}
	if !ok {
		return "", core.NewInvalidRequestError(providers.CredentialFieldProxyURL+" password is redacted but has no stored value to preserve; provide the real value", nil).
			WithParam(providers.CredentialFieldProxyURL)
	}
	inURL.User = url.UserPassword(inURL.User.Username(), password)
	return inURL.String(), nil
}

// mergeRedactedProxy is mergeRedactedProxyURL for proxy_url in either form,
// and also returns the stored proxies it restored. A list with no proxy in it
// is no proxy at all.
//
// A masked password is restored so that it only reaches the user and host it
// was stored for:
//
//   - a proxy sent back as the view masked it keeps the password of the one
//     stored proxy of that masked form, whichever key or form it is saved
//     under;
//   - an edited proxy keeps the password of the proxy stored for the same
//     key, which a masked key ("sk-pr***********7Qa#2") names by its number
//     and a key sent in full by its value, or of the provider's proxy when
//     proxy_url is one proxy;
//   - an edited proxy of a key that is new or was typed in again has no
//     stored password to keep.
//
// The proxy stored for a key is the one it leaves through
// (ManagedProviderCredential.KeyProxies), so the two forms can be saved in
// place of each other.
func mergeRedactedProxy(incoming config.ProviderProxy, incomingKeys []string, current *providers.ManagedProviderCredential) (merged config.ProviderProxy, kept []string, err error) {
	var stored providers.ManagedProviderCredential
	if current != nil {
		stored = *current
	}
	keyProxies := stored.KeyProxies()
	storedProxies := append(slices.Clone(keyProxies), stored.ProxyURL)
	restore := func(value, fallback string) (string, error) {
		storedProxy := uniqueMaskedProxy(value, storedProxies)
		if storedProxy == "" {
			storedProxy = fallback
		}
		restored, err := mergeRedactedProxyURL(value, storedProxy)
		if err == nil && restored != strings.TrimSpace(value) {
			kept = append(kept, restored)
		}
		return restored, err
	}
	if len(incoming.KeyURLs) == 0 {
		if merged.URL, err = restore(incoming.URL, stored.ProxyURL); err != nil {
			return config.ProviderProxy{}, nil, err
		}
		return merged, kept, nil
	}
	merged.KeyURLs = make([]string, len(incoming.KeyURLs))
	for i, value := range incoming.KeyURLs {
		ofKey := ""
		if slot := storedAPIKeySlot(incomingKeys, i, stored.APIKeys); slot >= 0 {
			ofKey = keyProxies[slot]
		}
		if merged.KeyURLs[i], err = restore(value, ofKey); err != nil {
			return config.ProviderProxy{}, nil, err
		}
	}
	for len(merged.KeyURLs) > 0 && merged.KeyURLs[len(merged.KeyURLs)-1] == "" {
		merged.KeyURLs = merged.KeyURLs[:len(merged.KeyURLs)-1]
	}
	if len(merged.KeyURLs) == 0 {
		merged.KeyURLs = nil
	}
	return merged, kept, nil
}

// storedAPIKeySlot returns the index of the stored key that incoming key i
// stands for: the one its mask names, or the first of the same value. It
// returns -1 for a key that is not stored.
func storedAPIKeySlot(incomingKeys []string, i int, storedKeys []string) int {
	if i >= len(incomingKeys) {
		return -1
	}
	if slot, masked := maskedAPIKeySlot(incomingKeys[i], i); masked {
		if slot >= len(storedKeys) {
			return -1
		}
		return slot
	}
	// Trimmed, as the provider compares keys when it is built.
	return slices.IndexFunc(storedKeys, func(key string) bool {
		return strings.TrimSpace(key) == strings.TrimSpace(incomingKeys[i])
	})
}

// uniqueMaskedProxy returns the stored proxy whose masked form is incoming,
// or "" when none or more than one different proxy is.
func uniqueMaskedProxy(incoming string, stored []string) string {
	incoming = strings.TrimSpace(incoming)
	match := ""
	for _, proxy := range stored {
		if proxy == "" || proxy == match || redactProxyURL(proxy) != incoming {
			continue
		}
		if match != "" {
			return ""
		}
		match = proxy
	}
	return match
}

// proxyPasswordMask is what url.URL.Redacted replaces a password with, and
// therefore what the dashboard echoes back in a masked proxy URL.
const proxyPasswordMask = "xxxxx"

// isMaskedProxyPassword reports whether the userinfo carries the display mask
// instead of a real password.
func isMaskedProxyPassword(user *url.Userinfo) bool {
	if user == nil {
		return false
	}
	password, ok := user.Password()
	if !ok {
		return false
	}
	return password == proxyPasswordMask || isRedactedCredentialValue(password)
}

// isRedactedCredentialValue recognizes both the current display mask and
// legacy masks emitted by older dashboard versions. Requiring at least three
// asterisks avoids treating a stray single character as an intentional
// preserve-secret sentinel.
func isRedactedCredentialValue(value string) bool {
	return len(value) >= 3 && strings.Trim(value, "*") == ""
}

// providerCredentialView converts one stored row into the admin response
// shape, redacting secrets.
func (h *Handler) providerCredentialView(cred providers.ManagedProviderCredential) providerCredentialViewResponse {
	resp := providerCredentialViewResponse{
		Name:                  cred.Name,
		Type:                  cred.Type,
		APIKeys:               redactAPIKeys(cred.APIKeys),
		SessionStickyKeys:     cred.SessionStickyKeys == nil || *cred.SessionStickyKeys,
		Billable:              cred.Billable == nil || *cred.Billable,
		BaseURL:               cred.BaseURL,
		APIVersion:            cred.APIVersion,
		Backend:               cred.Backend,
		AuthType:              cred.AuthType,
		APIMode:               cred.APIMode,
		VertexProject:         cred.VertexProject,
		VertexLocation:        cred.VertexLocation,
		ServiceAccountFile:    cred.ServiceAccountFile,
		GCPScope:              cred.GCPScope,
		ProxyURL:              redactProxy(cred),
		Models:                cred.Models,
		ModelsMode:            cred.ModelsMode,
		ModelFilter:           cred.ModelFilter.Normalize(),
		CircuitBreakerEnabled: cred.CircuitBreakerEnabled,
		Enabled:               cred.Enabled,
		Managed:               h.providerCredentials.IsManaged(cred.Name),
		CreatedAt:             nonZeroTime(cred.CreatedAt),
		UpdatedAt:             nonZeroTime(cred.UpdatedAt),
	}
	resp.ServiceAccountJSON = redactCredentialValue(cred.ServiceAccountJSON)
	resp.ServiceAccountJSONBase64 = redactCredentialValue(cred.ServiceAccountJSONBase64)
	return resp
}

// redactCredentialValue masks a secret field unless it is made of secret
// references alone (see secretValueShown). Empty stays empty.
func redactCredentialValue(value string) string {
	if value == "" || secretValueShown(value) {
		return value
	}
	return redactedCredentialValue
}

// declaredProviderCredentialView builds a read-only view row for one
// declarative (config.yaml/env) provider, so operators see the full picture
// of what is routable without config/env providers ever passing through the
// admin API's secret storage. SanitizedProviderConfig never carries API keys
// or service-account secrets, so those fields stay empty here by design —
// there is nothing to redact because nothing sensitive was ever loaded.
func (h *Handler) declaredProviderCredentialView(cfg providers.SanitizedProviderConfig) providerCredentialViewResponse {
	return providerCredentialViewResponse{
		Name:                  cfg.Name,
		Type:                  cfg.Type,
		BaseURL:               cfg.BaseURL,
		APIVersion:            cfg.APIVersion,
		Models:                cfg.Models,
		ModelsMode:            cfg.ModelsMode,
		ModelFilter:           cfg.ModelFilter.Normalize(),
		CircuitBreakerEnabled: cfg.CircuitBreakerEnabled,
		SessionStickyKeys:     cfg.SessionStickyKeys,
		Billable:              cfg.Billable,
		ProxyURL:              cfg.ProxyURL,
		Enabled:               true,
		Managed:               true,
	}
}

// nonZeroTime returns nil for a zero time.Time so the JSON response omits
// created_at/updated_at instead of encoding "0001-01-01T00:00:00Z".
func nonZeroTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// providerCredentialWriteError surfaces store/registry failures as 502,
// mirroring mcpServerWriteError. A credential the operator can fix is a 400
// instead, carrying the offending field as `param` so a client can point at
// that input rather than at the form as a whole.
func providerCredentialWriteError(err error) error {
	if err == nil {
		return nil
	}
	if restricted := secretReferenceRestrictedError(err); restricted != nil {
		return restricted
	}
	if fieldErr, ok := errors.AsType[*providers.CredentialFieldError](err); ok {
		invalid := core.NewInvalidRequestError(fieldErr.Message, err)
		if fieldErr.Field == "" {
			// Bad input the form cannot pin on one input; still a 400.
			return invalid
		}
		return invalid.WithParam(fieldErr.Field)
	}
	return core.NewProviderError("provider_credentials", http.StatusBadGateway, err.Error(), err)
}
