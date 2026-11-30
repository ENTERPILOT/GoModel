package providers

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/httpclient"
)

func TestResolveProviders_APIKeyProxyURLs(t *testing.T) {
	const proxyA, proxyB = "socks5://10.0.0.1:1080", "socks5://10.0.0.2:1080"
	tests := []struct {
		name        string
		env         map[string]string
		raw         config.RawProviderConfig
		wantKeys    []string
		wantProxies []string
		wantErr     string
	}{
		{
			name:        "each api_keys entry takes the proxy at its position",
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{proxyA, proxyB}},
			wantKeys:    []string{"sk-a", "sk-b"},
			wantProxies: []string{proxyA, proxyB},
		},
		{
			name:        "api_key and a key without an entry use the provider proxy",
			raw:         config.RawProviderConfig{Type: "openai", APIKey: "sk-first", APIKeys: []string{"sk-a", "sk-b", "sk-c"}, APIKeyProxyURLs: []string{"", proxyB}},
			wantKeys:    []string{"sk-first", "sk-a", "sk-b", "sk-c"},
			wantProxies: []string{"", "", proxyB, ""},
		},
		{
			name:     "no key proxy leaves the list unset",
			raw:      config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a", "sk-b"}},
			wantKeys: []string{"sk-a", "sk-b"},
		},
		{
			name:     "an unset placeholder is no proxy",
			raw:      config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a"}, APIKeyProxyURLs: []string{"${GOMODEL_TEST_UNSET}"}},
			wantKeys: []string{"sk-a"},
		},
		{
			name:        "a proxy follows its key when an earlier key is dropped",
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"${GOMODEL_TEST_UNSET}", "sk-b"}, APIKeyProxyURLs: []string{proxyA, proxyB}},
			wantKeys:    []string{"sk-b"},
			wantProxies: []string{proxyB},
		},
		{
			name:        "a repeated key keeps the proxy either entry names",
			raw:         config.RawProviderConfig{Type: "openai", APIKey: "sk-a", APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{proxyA}},
			wantKeys:    []string{"sk-a", "sk-b"},
			wantProxies: []string{proxyA, ""},
		},
		{
			name:        "a secret reference in a proxy is resolved",
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a"}, APIKeyProxyURLs: []string{"${vault:proxy}"}},
			wantKeys:    []string{"sk-a"},
			wantProxies: []string{proxyA},
		},
		{
			name:    "more proxies than api_keys",
			raw:     config.RawProviderConfig{Type: "openai", APIKey: "sk-first", APIKeys: []string{"sk-a"}, APIKeyProxyURLs: []string{proxyA, proxyB}},
			wantErr: "providers.openai.api_key_proxy_urls: 2 proxies for 1 api_keys; each entry is the proxy of the api_keys entry at the same position",
		},
		{
			name:    "one key with two proxies",
			raw:     config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a", "sk-a"}, APIKeyProxyURLs: []string{proxyA, proxyB}},
			wantErr: "providers.openai.api_key_proxy_urls[0] and providers.openai.api_key_proxy_urls[1] set different proxies for the same API key",
		},
		{
			name:        "numbered env proxies pair with numbered env keys",
			env:         map[string]string{"OPENAI_API_KEY": "sk-a", "OPENAI_API_KEY_2": "sk-b", "OPENAI_API_KEY_3": "sk-c", "OPENAI_PROXY_URL_3": proxyB},
			wantKeys:    []string{"sk-a", "sk-b", "sk-c"},
			wantProxies: []string{"", "", proxyB},
		},
		{
			name:        "slot 1 is the unsuffixed env key",
			env:         map[string]string{"OPENAI_API_KEY": "sk-a", "OPENAI_API_KEY_2": "sk-b", "OPENAI_PROXY_URL_1": proxyA, "OPENAI_PROXY_URL_2": proxyB},
			wantKeys:    []string{"sk-a", "sk-b"},
			wantProxies: []string{proxyA, proxyB},
		},
		{
			name:        "a blank numbered key leaves slot 1 to the unsuffixed env key",
			env:         map[string]string{"OPENAI_API_KEY": "sk-a", "OPENAI_API_KEY_1": "  ", "OPENAI_PROXY_URL_1": proxyA},
			wantKeys:    []string{"sk-a"},
			wantProxies: []string{proxyA},
		},
		{
			name:        "env keys keep the proxies config.yaml sets for the same keys",
			env:         map[string]string{"OPENAI_API_KEY": "sk-a", "OPENAI_API_KEY_2": "sk-b"},
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-b", "sk-a"}, APIKeyProxyURLs: []string{proxyB, proxyA}},
			wantKeys:    []string{"sk-a", "sk-b"},
			wantProxies: []string{proxyA, proxyB},
		},
		{
			name:        "an env proxy wins over the one config.yaml sets for the key",
			env:         map[string]string{"OPENAI_API_KEY_1": "sk-a", "OPENAI_PROXY_URL_1": proxyB},
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a"}, APIKeyProxyURLs: []string{proxyA}},
			wantKeys:    []string{"sk-a"},
			wantProxies: []string{proxyB},
		},
		{
			name:        "an env key matches the config.yaml key written as a secret reference",
			env:         map[string]string{"OPENAI_API_KEY": "sk-a"},
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"${vault:key}"}, APIKeyProxyURLs: []string{"${vault:proxy}"}},
			wantKeys:    []string{"sk-a"},
			wantProxies: []string{proxyA},
		},
		{
			name:    "config.yaml sets two proxies for the key the environment supplies",
			env:     map[string]string{"OPENAI_API_KEY": "sk-a"},
			raw:     config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a", "sk-a"}, APIKeyProxyURLs: []string{proxyA, proxyB}},
			wantErr: "providers.openai.api_key_proxy_urls[0] and providers.openai.api_key_proxy_urls[1] set different proxies for the same API key",
		},
		{
			name:    "a numbered env proxy without a key in its slot",
			env:     map[string]string{"OPENAI_API_KEY": "sk-a", "OPENAI_PROXY_URL_2": proxyB},
			wantErr: "OPENAI_PROXY_URL_2: no API key is set in slot 2; it is the proxy of OPENAI_API_KEY_2 alone",
		},
		{
			name:    "a numbered env proxy for a provider whose keys are in config.yaml",
			env:     map[string]string{"OPENAI_PROXY_URL_1": proxyA},
			raw:     config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a"}},
			wantErr: "OPENAI_PROXY_URL_1: no API key is set in slot 1; it is the proxy of OPENAI_API_KEY_1 alone",
		},
		{
			name:    "a config.yaml proxy whose key the environment replaced",
			env:     map[string]string{"OPENAI_API_KEY": "sk-other"},
			raw:     config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a"}, APIKeyProxyURLs: []string{proxyA}},
			wantErr: "providers.openai.api_key_proxy_urls[0]: environment variables replace this provider's API keys and none of them is the key this proxy is set for; set the proxy with <PROVIDER>_PROXY_URL_<n> or remove the keys from the environment",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			secrets, _ := countingVault(t, map[string]string{"proxy": proxyA, "key": "sk-a"})
			raw := map[string]config.RawProviderConfig{}
			if tt.raw.Type != "" {
				raw["openai"] = tt.raw
			}

			got, filtered, err := resolveProviders(t.Context(), secrets, raw, globalResilience, testDiscoveryConfigs)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Contains(t, got, "openai")
			assert.Equal(t, tt.wantKeys, got["openai"].APIKeys)
			assert.Equal(t, tt.wantProxies, got["openai"].APIKeyProxyURLs)
			assert.Equal(t, tt.wantProxies, filtered["openai"].APIKeyProxyURLs)
		})
	}
}

func TestApplyProviderEnvVars_SuffixedProviderKeyProxy(t *testing.T) {
	t.Setenv("OPENAI_EU_API_KEY", "sk-a")
	t.Setenv("OPENAI_EU_API_KEY_2", "sk-b")
	t.Setenv("OPENAI_EU_PROXY_URL_2", "http://egress-b:3128")
	// The digits do not trail PROXY_URL, so this names provider openai-region-2.
	t.Setenv("OPENAI_REGION_2_API_KEY", "sk-r")
	t.Setenv("OPENAI_REGION_2_PROXY_URL", "http://egress-r:3128")

	got, _, err := resolveProviders(t.Context(), config.NewSecrets(), map[string]config.RawProviderConfig{}, globalResilience, testDiscoveryConfigs)
	require.NoError(t, err)

	require.Contains(t, got, "openai-eu")
	assert.Equal(t, []string{"", "http://egress-b:3128"}, got["openai-eu"].APIKeyProxyURLs)
	assert.Empty(t, got["openai-eu"].ProxyURL)
	require.Contains(t, got, "openai-region-2")
	assert.Equal(t, "http://egress-r:3128", got["openai-region-2"].ProxyURL)
	assert.Nil(t, got["openai-region-2"].APIKeyProxyURLs)
}

// keyProxyOf asks the transport which proxy it would use for a request
// carrying header.
func keyProxyOf(t *testing.T, client *http.Client, header http.Header) (string, error) {
	t.Helper()
	require.NotNil(t, client)
	transport, ok := httpclient.CurrentTransport(client)
	require.True(t, ok)
	req, err := http.NewRequest(http.MethodGet, "https://api.example.com/v1/models", nil)
	require.NoError(t, err)
	req.Header = header
	proxy, err := transport.Proxy(req)
	if err != nil || proxy == nil {
		return "", err
	}
	return proxy.String(), nil
}

func TestProviderFactory_KeyProxy(t *testing.T) {
	bearer := func(key string) http.Header { return http.Header{"Authorization": {"Bearer " + key}} }
	tests := []struct {
		name      string
		cfg       ProviderConfig
		header    http.Header
		want      string
		wantErrIs error
	}{
		{
			name:   "a key leaves through its own proxy",
			cfg:    ProviderConfig{APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{"http://egress-a:3128", "http://egress-b:3128"}},
			header: bearer("sk-b"),
			want:   "http://egress-b:3128",
		},
		{
			name:   "a key's proxy wins over the provider proxy",
			cfg:    ProviderConfig{ProxyURL: "http://provider:3128", APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{"http://egress-a:3128", ""}},
			header: http.Header{"X-Api-Key": {"sk-a"}},
			want:   "http://egress-a:3128",
		},
		{
			name:   "a key without a proxy uses the provider proxy",
			cfg:    ProviderConfig{ProxyURL: "http://provider:3128", APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{"http://egress-a:3128", ""}},
			header: bearer("sk-b"),
			want:   "http://provider:3128",
		},
		{
			name:   "a request without a credential uses the provider proxy",
			cfg:    ProviderConfig{ProxyURL: "http://provider:3128", APIKeys: []string{"sk-a"}, APIKeyProxyURLs: []string{"http://egress-a:3128"}},
			header: http.Header{"Accept": {"application/json"}},
			want:   "http://provider:3128",
		},
		{
			name:      "a credential that is not a current key fails",
			cfg:       ProviderConfig{ProxyURL: "http://provider:3128", APIKeys: []string{"sk-a"}, APIKeyProxyURLs: []string{"http://egress-a:3128"}},
			header:    bearer("sk-rotated-out"),
			wantErrIs: errUnplacedKey,
		},
		{
			name:      "two keys of the provider in one request fail",
			cfg:       ProviderConfig{APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{"http://egress-a:3128", ""}},
			header:    http.Header{"Authorization": {"Bearer sk-a"}, "X-Goog-Api-Key": {"sk-b"}},
			wantErrIs: errUnplacedKey,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			factory, captured := captureOptionsFactory(t)
			tt.cfg.Name, tt.cfg.Type = "groq", "capture"
			_, err := factory.Create(tt.cfg)
			require.NoError(t, err)

			got, err := keyProxyOf(t, captured.HTTPClient, tt.header)
			if tt.wantErrIs != nil {
				require.ErrorIs(t, err, tt.wantErrIs)
				assert.NotContains(t, err.Error(), "sk-")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// A key swapped in place keeps the proxy of the position it took.
func TestProviderFactory_KeyProxyFollowsARotatedKey(t *testing.T) {
	factory, captured := captureOptionsFactory(t)
	_, err := factory.Create(ProviderConfig{Name: "groq", Type: "capture", APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{"http://egress-a:3128", "http://egress-b:3128"}})
	require.NoError(t, err)
	require.True(t, captured.Keys.Replace("sk-a", "sk-b-new"))

	got, err := keyProxyOf(t, captured.HTTPClient, http.Header{"Authorization": {"Bearer sk-b-new"}})
	require.NoError(t, err)
	assert.Equal(t, "http://egress-b:3128", got)

	_, err = keyProxyOf(t, captured.HTTPClient, http.Header{"Authorization": {"Bearer sk-b"}})
	require.ErrorIs(t, err, errUnplacedKey)
}

func TestProviderFactory_KeyProxyDefersToTheSelector(t *testing.T) {
	factory, captured := captureOptionsFactory(t)
	selector := &fakeProxySelector{}
	factory.SetProxySelector(selector)
	_, err := factory.Create(ProviderConfig{Name: "groq", Type: "capture", APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{"http://egress-a:3128", ""}})
	require.NoError(t, err)

	got, err := keyProxyOf(t, captured.HTTPClient, http.Header{"Authorization": {"Bearer sk-a"}})
	require.NoError(t, err)
	assert.Equal(t, "http://egress-a:3128", got)
	assert.Zero(t, selector.calls.Load(), "a key with its own proxy does not consult the selector")

	_, err = keyProxyOf(t, captured.HTTPClient, http.Header{"Authorization": {"Bearer sk-b"}})
	require.NoError(t, err)
	last := selector.last.Load()
	require.NotNil(t, last)
	assert.Equal(t, 2, last.KeyPosition)
}

func TestProviderFactory_InvalidKeyProxyIsRejected(t *testing.T) {
	factory, _ := captureOptionsFactory(t)
	_, err := factory.Create(ProviderConfig{Name: "groq", Type: "capture", APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{"", "ftp://user:pass@proxy:21"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid proxy of API key 2")
	assert.NotContains(t, err.Error(), "pass")
}

// A proxy written as a reference is exported as that reference at the position
// its key ends up at, which is not where config.yaml had it once api_key and
// api_keys are listed together.
func TestExportProvidersRestoresProxyReferencesAtTheirKey(t *testing.T) {
	secrets, _ := countingVault(t, map[string]string{"proxy": "socks5://user:pass@10.0.0.2:1080"})
	t.Setenv("GROQ_API_KEY_1", "gsk-env")
	t.Setenv("GROQ_PROXY_URL_1", "http://egress-env:3128")
	raw := map[string]config.RawProviderConfig{
		"openai": {Type: "openai", APIKey: "sk-a", APIKeys: []string{"sk-b"}, APIKeyProxyURLs: []string{"${vault:proxy}"}},
	}
	sources, err := mergeProviderSources(t.Context(), secrets, raw, testDiscoveryConfigs)
	require.NoError(t, err)
	providerMap, resolved := finishProviders(sources, globalResilience, testDiscoveryConfigs)

	exported := exportProviders(secrets, providerMap, resolved)

	openai := exported.Providers["openai"]
	assert.Equal(t, []string{"sk-a", "sk-b"}, openai.APIKeys)
	assert.Equal(t, []string{"", "${vault:proxy}"}, openai.APIKeyProxyURLs)
	assert.Contains(t, exported.References, "providers.openai.api_key_proxy_urls[1]")
	assert.Equal(t, []string{"${env:GROQ_PROXY_URL_1}"}, exported.Providers["groq"].APIKeyProxyURLs)
	assert.Contains(t, exported.References, "providers.groq.api_key_proxy_urls[0]")
}

func TestExportProvidersKeepsKeysBesideTheirProxies(t *testing.T) {
	resolved := map[string]config.RawProviderConfig{
		"groq": {Type: "groq", APIKey: "sk-a", APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{"", "http://egress-b:3128"}},
	}
	providerMap := map[string]ProviderConfig{
		"groq": {APIKeySources: [][]string{{"GROQ_API_KEY"}, {"GROQ_API_KEY_2"}}},
	}

	exported := exportProviders(config.NewSecrets(), providerMap, resolved)

	groq := exported.Providers["groq"]
	assert.Empty(t, groq.APIKey)
	assert.Equal(t, []string{"${env:GROQ_API_KEY}", "${env:GROQ_API_KEY_2}"}, groq.APIKeys)
	assert.Equal(t, []string{"", "http://egress-b:3128"}, groq.APIKeyProxyURLs)
	assert.Equal(t, []string{"providers.groq.api_keys[0]", "providers.groq.api_keys[1]"}, exported.References)
}
