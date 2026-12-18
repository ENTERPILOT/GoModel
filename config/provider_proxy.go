package config

import (
	"encoding/json"
	"fmt"

	"go.yaml.in/yaml/v3"
)

// ProviderProxy is a provider's `proxy_url`: one outbound proxy
// ("http://proxy:3128", "socks5://user:pass@host:1080") for the provider's own
// connections, or a list that gives API keys their own, for a provider
// holding the keys of several accounts that must each leave through their own
// egress. It reads and writes as a string or as a list of strings, so its
// fields are inlined: a secret reference in one is named by the path it was
// written at, `proxy_url` or `proxy_url[1]`.
type ProviderProxy struct {
	// URL is the proxy of the whole provider. Set it via `proxy_url: <url>`
	// or `<PROVIDER>_PROXY_URL`.
	URL string `yaml:",inline"`
	// KeyURLs[i] is the proxy of `api_keys[i]` alone; a key with an empty or
	// missing entry, and `api_key`, use URL. Set it via `proxy_url: [...]` or
	// `<PROVIDER>_PROXY_URL_<n>` for `<PROVIDER>_API_KEY_<n>`.
	KeyURLs []string `yaml:",inline"`
}

// value is the proxy as it is written: the list when keys have their own
// proxy, otherwise the provider's URL.
func (p ProviderProxy) value() any {
	if len(p.KeyURLs) > 0 {
		return p.KeyURLs
	}
	return p.URL
}

// IsZero lets `omitempty` drop an unset proxy.
func (p ProviderProxy) IsZero() bool {
	return p.URL == "" && len(p.KeyURLs) == 0
}

// MarshalYAML writes the proxy as a string or a list.
func (p ProviderProxy) MarshalYAML() (any, error) {
	return p.value(), nil
}

// UnmarshalYAML reads one proxy URL, or a list with one per API key. A null
// entry is a key without a proxy of its own.
func (p *ProviderProxy) UnmarshalYAML(node *yaml.Node) error {
	*p = ProviderProxy{}
	switch node.Kind {
	case yaml.ScalarNode:
		return node.Decode(&p.URL)
	case yaml.SequenceNode:
		// Entry by entry: decoding the list as a whole drops a null entry,
		// which would move every later proxy to the key before its own.
		p.KeyURLs = make([]string, len(node.Content))
		for i, entry := range node.Content {
			if err := entry.Decode(&p.KeyURLs[i]); err != nil {
				return fmt.Errorf("proxy_url: entry %d must be a proxy URL", i+1)
			}
		}
		return nil
	default:
		return fmt.Errorf("proxy_url: expected a proxy URL or a list with one per API key")
	}
}

// MarshalJSON writes the proxy as a string or an array.
func (p ProviderProxy) MarshalJSON() ([]byte, error) {
	return json.Marshal(p.value())
}

// UnmarshalJSON reads one proxy URL, or an array with one per API key. A null
// entry is a key without a proxy of its own.
func (p *ProviderProxy) UnmarshalJSON(data []byte) error {
	*p = ProviderProxy{}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch value := value.(type) {
	case nil:
		return nil
	case string:
		p.URL = value
		return nil
	case []any:
		p.KeyURLs = make([]string, len(value))
		for i, entry := range value {
			switch entry := entry.(type) {
			case nil:
			case string:
				p.KeyURLs[i] = entry
			default:
				return fmt.Errorf("proxy_url: entry %d must be a string", i+1)
			}
		}
		return nil
	default:
		return fmt.Errorf("proxy_url: expected a proxy URL or an array with one per API key")
	}
}
