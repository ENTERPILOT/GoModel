package providers

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/enterpilot/gomodel/config"
)

// sourcedKey is one API key together with every place the operator wrote it.
//
// A source is the YAML path of a config.yaml value ("providers.openai.api_key",
// "providers.openai.api_keys[1]") or the name of the environment variable that
// supplied it ("OPENAI_API_KEY_2"). Until its references are resolved a key
// has exactly one source, and is resolved, and its errors reported, under it:
// a resolver may return different values for the same reference in two
// fields. Sources has more than one entry only after resolution, when keys
// that resolved to the same value were collapsed into one.
type sourcedKey struct {
	Value   string
	Sources []string
	// ProxyURL is the key's own outbound proxy; empty uses the provider's.
	// ProxySource names where it was configured, as a source names a key:
	// "providers.openai.api_key_proxy_urls[1]" or "OPENAI_PROXY_URL_2".
	ProxyURL    string
	ProxySource string
}

// yamlAPIKeys lists a config.yaml provider's keys under their YAML paths:
// api_key first, then api_keys in order.
func yamlAPIKeys(name string, p config.RawProviderConfig) []sourcedKey {
	prefix := "providers." + name
	keys := make([]sourcedKey, 0, len(p.APIKeys)+1)
	keys = append(keys, sourcedKey{Value: p.APIKey, Sources: []string{prefix + ".api_key"}})
	for i, key := range p.APIKeys {
		sourced := sourcedKey{Value: key, Sources: []string{prefix + ".api_keys[" + strconv.Itoa(i) + "]"}}
		// An unresolved ${VAR} is kept, so it fails as an invalid proxy and
		// the provider is skipped, as with proxy_url, rather than sending
		// the key's traffic without its proxy.
		if i < len(p.APIKeyProxyURLs) && strings.TrimSpace(p.APIKeyProxyURLs[i]) != "" {
			sourced.ProxyURL = strings.TrimSpace(p.APIKeyProxyURLs[i])
			sourced.ProxySource = prefix + ".api_key_proxy_urls[" + strconv.Itoa(i) + "]"
		}
		keys = append(keys, sourced)
	}
	return keys
}

// adoptDeclaredKeyProxies gives environment-supplied keys the proxies
// config.yaml declares. Env replaces a provider's whole key set, so a proxy
// follows its key by value rather than by position: `api_keys:
// ["${env:GROQ_API_KEY_2}"]` and GROQ_API_KEY_2 are one key written twice.
// The declared keys are resolved here, so a key written as a secret reference
// matches the key it resolves to. A proxy set for the key itself
// (`<PROVIDER>_PROXY_URL_<n>`) wins, and the declared proxy it replaces is
// not resolved: a secret nothing uses must not stop startup.
//
// A declared proxy whose key the environment did not supply is an error: the
// account would otherwise leave through another egress without notice. So is
// one key declared with two different proxies.
func adoptDeclaredKeyProxies(ctx context.Context, secrets *config.Secrets, keys, declared []sourcedKey) error {
	var adopted []sourcedKey
	for _, yamlKey := range declared {
		if err := secrets.ResolveFields(ctx, yamlKey.Sources[0], &yamlKey.Value); err != nil {
			return err
		}
		if !resolvedValueSet(yamlKey.Value) {
			continue
		}
		matched, needed := false, false
		for _, key := range keys {
			if strings.TrimSpace(key.Value) == strings.TrimSpace(yamlKey.Value) {
				matched = true
				needed = needed || key.ProxyURL == ""
			}
		}
		if matched && !needed {
			continue
		}
		if err := resolveKeyProxy(ctx, secrets, &yamlKey); err != nil {
			return err
		}
		if yamlKey.ProxyURL == "" {
			continue
		}
		if !matched {
			return fmt.Errorf("%s: environment variables replace this provider's API keys and none of them is the key this proxy is set for; set the proxy with <PROVIDER>_PROXY_URL_<n> or remove the keys from the environment", yamlKey.ProxySource)
		}
		adopted = append(adopted, yamlKey)
	}
	if err := checkKeyProxies(adopted); err != nil {
		return err
	}
	for _, yamlKey := range adopted {
		for i := range keys {
			if keys[i].ProxyURL == "" && strings.TrimSpace(keys[i].Value) == strings.TrimSpace(yamlKey.Value) {
				keys[i].ProxyURL, keys[i].ProxySource = yamlKey.ProxyURL, yamlKey.ProxySource
			}
		}
	}
	return nil
}

// declaredProxiedKeys lists the config.yaml keys of a provider that name a
// proxy of their own.
func declaredProxiedKeys(name string, declared config.RawProviderConfig) []sourcedKey {
	var keys []sourcedKey
	for _, key := range usableKeys(yamlAPIKeys(name, declared)) {
		if key.ProxyURL != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// checkKeyProxies rejects a key that is configured twice with two different
// proxies, before the two are collapsed into one.
func checkKeyProxies(keys []sourcedKey) error {
	first := make(map[string]sourcedKey, len(keys))
	for _, key := range keys {
		if key.ProxyURL == "" || !resolvedValueSet(key.Value) {
			continue
		}
		value := strings.TrimSpace(key.Value)
		seen, ok := first[value]
		if !ok {
			first[value] = key
			continue
		}
		if seen.ProxyURL != key.ProxyURL {
			return fmt.Errorf("%s and %s set different proxies for the same API key", seen.ProxySource, key.ProxySource)
		}
	}
	return nil
}

// usableKeys trims each key and drops the ones that carry no value or still
// hold a legacy ${VAR} placeholder. Unlike dedupeKeys it keeps repeats, so
// every source is resolved on its own.
func usableKeys(keys []sourcedKey) []sourcedKey {
	result := make([]sourcedKey, 0, len(keys))
	for _, key := range keys {
		key.Value = strings.TrimSpace(key.Value)
		if providerValueSet(key.Value) {
			result = append(result, key)
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// dedupeKeys trims each key, drops the ones usable rejects, and collapses
// repeats into the first occurrence, keeping every source. Order is preserved.
func dedupeKeys(keys []sourcedKey, usable func(string) bool) []sourcedKey {
	result := make([]sourcedKey, 0, len(keys))
	index := make(map[string]int, len(keys))
	for _, key := range keys {
		value := strings.TrimSpace(key.Value)
		if !usable(value) {
			continue
		}
		if i, dup := index[value]; dup {
			result[i].Sources = append(result[i].Sources, key.Sources...)
			// A repeat may be the only one that names the key's proxy.
			if result[i].ProxyURL == "" {
				result[i].ProxyURL, result[i].ProxySource = key.ProxyURL, key.ProxySource
			}
			continue
		}
		index[value] = len(result)
		key.Value, key.Sources = value, append([]string(nil), key.Sources...)
		result = append(result, key)
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// resolveKeySources resolves the secret references in keys, each under its
// own source (see usableKeys), keeping one entry per source. Empty results
// and keys that resolved to the same value are collapsed later, by dedupeKeys
// in finishProviders, so key rotation can patch an entry by its source.
func resolveKeySources(ctx context.Context, secrets *config.Secrets, keys []sourcedKey) ([]sourcedKey, error) {
	resolved := make([]sourcedKey, len(keys))
	for i, key := range keys {
		value := key.Value
		if err := secrets.ResolveFields(ctx, key.Sources[0], &value); err != nil {
			return nil, err
		}
		key.Value = value
		if err := resolveKeyProxy(ctx, secrets, &key); err != nil {
			return nil, err
		}
		resolved[i] = key
	}
	return resolved, nil
}

// resolveKeyProxy resolves the secret references in a key's proxy, under the
// proxy's own source.
func resolveKeyProxy(ctx context.Context, secrets *config.Secrets, key *sourcedKey) error {
	if key.ProxyURL == "" {
		return nil
	}
	if err := secrets.ResolveFields(ctx, key.ProxySource, &key.ProxyURL); err != nil {
		return err
	}
	key.ProxyURL = strings.TrimSpace(key.ProxyURL)
	return nil
}

// keyValues returns the primary key and the full ordered key set.
func keyValues(keys []sourcedKey) (string, []string) {
	if len(keys) == 0 {
		return "", nil
	}
	values := make([]string, len(keys))
	for i, key := range keys {
		values[i] = key.Value
	}
	return values[0], values
}

// keyProxyURLs returns the proxy of each key, aligned with keyValues and ""
// for a key without one; nil when no key has its own proxy.
func keyProxyURLs(keys []sourcedKey) []string {
	if !slices.ContainsFunc(keys, func(key sourcedKey) bool { return key.ProxyURL != "" }) {
		return nil
	}
	proxies := make([]string, len(keys))
	for i, key := range keys {
		proxies[i] = key.ProxyURL
	}
	return proxies
}

// keyProxySources returns where each key's proxy was configured, aligned with
// keyProxyURLs.
func keyProxySources(keys []sourcedKey) []string {
	if keyProxyURLs(keys) == nil {
		return nil
	}
	sources := make([]string, len(keys))
	for i, key := range keys {
		sources[i] = key.ProxySource
	}
	return sources
}

// keySources returns the sources of each key, aligned with keyValues.
func keySources(keys []sourcedKey) [][]string {
	if len(keys) == 0 {
		return nil
	}
	sources := make([][]string, len(keys))
	for i, key := range keys {
		sources[i] = key.Sources
	}
	return sources
}
