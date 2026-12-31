package providers

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
)

// CredentialSecretEntity is the SecretKey.Entity of dashboard-managed provider
// credentials and the first segment of their secret field paths, for example
// "provider_credentials.openai.api_keys[0]" (ADR-0014 §4).
const CredentialSecretEntity = "provider_credentials"

// ErrServiceAccountFileRestricted reports a save, in a context from
// config.RestrictSecretReferences, that sets or changes service_account_file.
var ErrServiceAccountFileRestricted = errors.New("only the master key can set or change service_account_file")

// checkRestrictedServiceAccountFile rejects setting or changing
// service_account_file when secret references are restricted. Like a
// ${file:...} reference, service_account_file reads a path on the gateway
// host; a non-master caller may only keep the exact path already stored on the
// row.
func checkRestrictedServiceAccountFile(ctx context.Context, previous, cred *ManagedProviderCredential) error {
	if !config.SecretReferencesRestricted(ctx) {
		return nil
	}
	saved := strings.TrimSpace(cred.ServiceAccountFile)
	if saved == "" {
		return nil
	}
	if previous != nil && saved == strings.TrimSpace(previous.ServiceAccountFile) {
		return nil
	}
	return &CredentialFieldError{
		Field:   CredentialFieldServiceAccountFile,
		Message: ErrServiceAccountFileRestricted.Error(),
		Err:     ErrServiceAccountFileRestricted,
	}
}

// credentialDestinationCheck returns the context and secret values to pass to
// config.CheckSecretDestinations for cred replacing previous. A kept
// service_account_file is a host credential the restricted caller could not
// supply itself, so keeping it pins the provider's destinations (including
// proxy_url) just like a stored secret reference or masked secret does.
func credentialDestinationCheck(ctx context.Context, previous, cred *ManagedProviderCredential) (context.Context, []string) {
	values := credentialSecretValues(cred)
	if previous == nil {
		return ctx, values
	}
	if saFile := strings.TrimSpace(cred.ServiceAccountFile); saFile != "" && saFile == strings.TrimSpace(previous.ServiceAccountFile) {
		ctx = config.WithKeptSecrets(ctx, saFile)
		values = append(values, saFile)
	}
	return ctx, values
}

// credentialReferenceField is one field of a credential row that accepts a
// secret reference: API keys, the service-account JSON forms, and the proxy
// URLs.
type credentialReferenceField struct {
	name  string // within the entity: "api_keys[0]", "proxy_url", "proxy_url[0]"
	value *string
	// unused marks an API key, or the proxy of one, that holds a legacy ${VAR}
	// placeholder. Such a value is dropped before resolution, as providers.Init drops it from
	// config.yaml, so it is neither resolved nor written to a SecretWriter.
	unused bool
}

// credentialReferenceFields returns the secret fields of cred, pointing into it.
// The caller owns cred, APIKeys included.
func credentialReferenceFields(cred *ManagedProviderCredential) []credentialReferenceField {
	fields := make([]credentialReferenceField, 0, len(cred.APIKeys)+len(cred.APIKeyProxyURLs)+3)
	for i := range cred.APIKeys {
		fields = append(fields, credentialReferenceField{
			name:   CredentialFieldAPIKeys + "[" + strconv.Itoa(i) + "]",
			value:  &cred.APIKeys[i],
			unused: config.HasUnresolvedPlaceholder(cred.APIKeys[i]),
		})
	}
	for i := range cred.APIKeyProxyURLs {
		fields = append(fields, credentialReferenceField{
			name:   CredentialFieldProxyURL + "[" + strconv.Itoa(i) + "]",
			value:  &cred.APIKeyProxyURLs[i],
			unused: config.HasUnresolvedPlaceholder(cred.APIKeyProxyURLs[i]),
		})
	}
	return append(fields,
		credentialReferenceField{name: CredentialFieldServiceAccountJSON, value: &cred.ServiceAccountJSON},
		credentialReferenceField{name: CredentialFieldServiceAccountJSONBase64, value: &cred.ServiceAccountJSONBase64},
		credentialReferenceField{name: CredentialFieldProxyURL, value: &cred.ProxyURL},
	)
}

// credentialDestinations lists the fields of cred that decide where it sends
// its secrets, against previous, the row it replaces, for
// config.CheckSecretDestinations: the type, whose adapter has its own default
// host; the base URL, which also carries the host-forming region or endpoint
// of Azure and Bedrock; the backend, which switches Gemini between hosts; the
// provider's proxy (providerProxyDestination); and the proxy of each API key
// (keyProxyDestination). A new credential has none.
func credentialDestinations(previous, cred *ManagedProviderCredential) []config.SecretDestination {
	if previous == nil {
		return nil
	}
	return []config.SecretDestination{
		{Field: "type", Stored: strings.ToLower(previous.Type), Saved: strings.ToLower(cred.Type)},
		{Field: CredentialFieldBaseURL, Stored: previous.BaseURL, Saved: cred.BaseURL},
		{Field: CredentialFieldBackend, Stored: previous.Backend, Saved: cred.Backend},
		providerProxyDestination(previous, cred),
		keyProxyDestination(previous, cred),
	}
}

// providerProxyDestination compares the provider's own proxy: where the
// service-account secret goes, and the credentials the proxy URL carries.
// API keys are compared one by one (keyProxyDestination), so without a
// service-account secret, dropping the provider's proxy, or naming one a
// stored key already left through, is no new destination. That is what saving
// one proxy as a list, or a list of one proxy as one, does.
func providerProxyDestination(previous, cred *ManagedProviderCredential) config.SecretDestination {
	stored, saved := strings.TrimSpace(previous.ProxyURL), strings.TrimSpace(cred.ProxyURL)
	if strings.TrimSpace(cred.ServiceAccountFile) == "" &&
		cred.ServiceAccountJSON == "" && cred.ServiceAccountJSONBase64 == "" &&
		(saved == "" || slices.Contains(previous.KeyProxies(), saved)) {
		stored = saved
	}
	return config.SecretDestination{Field: CredentialFieldProxyURL, Stored: stored, Saved: saved}
}

// keyProxyDestination compares, for every API key the save keeps, the proxy
// that key left through with the one it gets: its own or, without one, the
// provider's. Keys are matched by value, so removing or reordering keys
// changes nothing, and moving a kept key to another proxy does, whatever
// position it is saved at and whichever of the two forms names the proxy.
//
// A key the save adds has no stored destination, but it can still carry a
// held secret: in its proxy, as in `http://user:${env:OPENAI_API_KEY}@elsewhere:3128`,
// or in the key itself, as in `x${env:OPENAI_API_KEY}`, a stored reference
// under a new value. Such a key counts as a new destination unless the row
// already used its proxy.
func keyProxyDestination(previous, cred *ManagedProviderCredential) config.SecretDestination {
	before, after := proxiesByKey(previous), proxiesByKey(cred)
	var stored, saved []string
	seen := make(map[string]bool, len(previous.APIKeys))
	for _, key := range previous.APIKeys {
		key = strings.TrimSpace(key)
		proxy, kept := after[key]
		if !kept || seen[key] {
			continue
		}
		seen[key] = true
		// Quoted, so a key without a proxy still takes its place in the
		// comparison, which trims blank ends.
		stored = append(stored, strconv.Quote(before[key]))
		saved = append(saved, strconv.Quote(proxy))
	}
	used := make(map[string]bool, len(before)+1)
	used[strings.TrimSpace(previous.ProxyURL)] = true
	for _, proxy := range before {
		used[proxy] = true
	}
	for key, proxy := range after {
		if _, kept := before[key]; kept || used[proxy] {
			continue
		}
		if !config.HasSecretReference(proxy) && !config.HasSecretReference(key) {
			continue
		}
		stored = append(stored, strconv.Quote(""))
		saved = append(saved, strconv.Quote(proxy))
	}
	return config.SecretDestination{
		Field:  CredentialFieldProxyURL,
		Stored: strings.Join(stored, "\n"),
		Saved:  strings.Join(saved, "\n"),
	}
}

// proxiesByKey maps each API key of cred to the proxy it leaves through, ""
// for none. Keys are trimmed, as they are when the provider is built, so a
// key resubmitted with stray whitespace is still the stored key.
func proxiesByKey(cred *ManagedProviderCredential) map[string]string {
	proxies := make(map[string]string, len(cred.APIKeys))
	for i, proxy := range cred.KeyProxies() {
		proxies[strings.TrimSpace(cred.APIKeys[i])] = proxy
	}
	return proxies
}

// credentialSecretValues lists the non-empty secret values of cred, for
// releasing writer-owned references it no longer holds.
func credentialSecretValues(cred *ManagedProviderCredential) []string {
	if cred == nil {
		return nil
	}
	clone := cloneCredential(*cred)
	var values []string
	for _, field := range credentialReferenceFields(&clone) {
		if *field.value != "" {
			values = append(values, *field.value)
		}
	}
	return values
}

func cloneCredential(cred ManagedProviderCredential) ManagedProviderCredential {
	cred.APIKeys = slices.Clone(cred.APIKeys)
	cred.APIKeyProxyURLs = slices.Clone(cred.APIKeyProxyURLs)
	return cred
}

func credentialSecretEntity(name string) string {
	return CredentialSecretEntity + "." + name
}

// resolveCredential returns a copy of cred with every secret reference
// resolved, and the resolution to record once the provider is installed. A
// reference that does not resolve is a field-scoped error naming the field
// and scheme, never the value.
func (s *CredentialsService) resolveCredential(ctx context.Context, cred ManagedProviderCredential) (ManagedProviderCredential, *config.ResolvedEntity, error) {
	resolved := cloneCredential(cred)
	entity := credentialSecretEntity(cred.Name)
	fields := credentialReferenceFields(&resolved)
	values := make(map[string]string, len(fields))
	for _, field := range fields {
		if *field.value != "" && !field.unused {
			values[entity+"."+field.name] = *field.value
		}
	}
	result, err := s.secrets.ResolveEntity(ctx, entity, values)
	if err != nil {
		return ManagedProviderCredential{}, nil, credentialSecretError(entity, err)
	}
	for _, field := range fields {
		if *field.value != "" && !field.unused {
			*field.value = result.Value(entity + "." + field.name)
		}
	}
	return resolved, result, nil
}

// credentialSecretError turns a resolution failure into a 400 against the
// credential field holding the reference.
func credentialSecretError(entity string, err error) error {
	secretErr, ok := errors.AsType[*config.SecretError](err)
	if !ok {
		return err
	}
	field := strings.TrimPrefix(secretErr.Field, entity+".")
	if base, _, indexed := strings.Cut(field, "["); indexed {
		field = base
	}
	return &CredentialFieldError{Field: field, Message: err.Error(), Err: err}
}

// storeCredentialSecrets writes every literal secret of cred through the
// generation's SecretWriter, when one is registered, replacing it with the
// returned reference. It returns the references it created, which the caller
// releases if the save then fails. keep holds the values of the row still
// stored: a writer-owned reference it does not hold is rejected, and if a
// write fails the references already created are released, except those in
// keep, which a writer that reuses a reference may have returned again.
func (s *CredentialsService) storeCredentialSecrets(ctx context.Context, cred *ManagedProviderCredential, keep []string) ([]string, error) {
	cred.APIKeys = slices.Clone(cred.APIKeys)
	cred.APIKeyProxyURLs = slices.Clone(cred.APIKeyProxyURLs)
	var written []string
	for _, field := range credentialReferenceFields(cred) {
		if field.unused {
			continue
		}
		key := config.SecretKey{Entity: CredentialSecretEntity, ID: cred.Name, Field: field.name}
		stored, err := s.secrets.StoreSecret(ctx, key, *field.value, keep)
		if err != nil {
			s.releaseSecrets(ctx, cred.Name, written, keep)
			return nil, credentialSecretError(credentialSecretEntity(cred.Name), err)
		}
		if stored != *field.value {
			written = append(written, stored)
			*field.value = stored
		}
	}
	return written, nil
}

// releaseSecrets deletes the writer-owned references of previous that current
// no longer holds. It is best effort: the change it follows is committed.
func (s *CredentialsService) releaseSecrets(ctx context.Context, name string, previous, current []string) {
	if err := s.secrets.ReleaseSecrets(ctx, previous, current); err != nil {
		slog.Warn("failed to delete secrets of a provider credential from the secret store", "provider", core.LogText(name), "error", err)
	}
}
