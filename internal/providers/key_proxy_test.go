package providers

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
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
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a", "sk-b"}, Proxy: config.ProviderProxy{KeyURLs: []string{proxyA, proxyB}}},
			wantKeys:    []string{"sk-a", "sk-b"},
			wantProxies: []string{proxyA, proxyB},
		},
		{
			name:        "api_key and a key without an entry use the provider proxy",
			raw:         config.RawProviderConfig{Type: "openai", APIKey: "sk-first", APIKeys: []string{"sk-a", "sk-b", "sk-c"}, Proxy: config.ProviderProxy{KeyURLs: []string{"", proxyB}}},
			wantKeys:    []string{"sk-first", "sk-a", "sk-b", "sk-c"},
			wantProxies: []string{"", "", proxyB, ""},
		},
		{
			name:     "no key proxy leaves the list unset",
			raw:      config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a", "sk-b"}},
			wantKeys: []string{"sk-a", "sk-b"},
		},
		{
			// Kept as written, so the factory rejects it as an invalid proxy
			// rather than sending the key without one.
			name:        "an unset placeholder is kept for the factory to reject",
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a"}, Proxy: config.ProviderProxy{KeyURLs: []string{"${GOMODEL_TEST_UNSET}"}}},
			wantKeys:    []string{"sk-a"},
			wantProxies: []string{"${GOMODEL_TEST_UNSET}"},
		},
		{
			name:        "an unset placeholder in a numbered env proxy is kept for the factory to reject",
			env:         map[string]string{"OPENAI_API_KEY_1": "sk-a", "OPENAI_PROXY_URL_1": "${GOMODEL_TEST_UNSET}"},
			raw:         config.RawProviderConfig{Type: "openai"},
			wantKeys:    []string{"sk-a"},
			wantProxies: []string{"${GOMODEL_TEST_UNSET}"},
		},
		{
			name:        "a proxy follows its key when an earlier key is dropped",
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"${GOMODEL_TEST_UNSET}", "sk-b"}, Proxy: config.ProviderProxy{KeyURLs: []string{proxyA, proxyB}}},
			wantKeys:    []string{"sk-b"},
			wantProxies: []string{proxyB},
		},
		{
			name:        "a repeated key keeps the proxy either entry names",
			raw:         config.RawProviderConfig{Type: "openai", APIKey: "sk-a", APIKeys: []string{"sk-a", "sk-b"}, Proxy: config.ProviderProxy{KeyURLs: []string{proxyA}}},
			wantKeys:    []string{"sk-a", "sk-b"},
			wantProxies: []string{proxyA, ""},
		},
		{
			name:        "a secret reference in a proxy is resolved",
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a"}, Proxy: config.ProviderProxy{KeyURLs: []string{"${vault:proxy}"}}},
			wantKeys:    []string{"sk-a"},
			wantProxies: []string{proxyA},
		},
		{
			name:    "more proxies than api_keys",
			raw:     config.RawProviderConfig{Type: "openai", APIKey: "sk-first", APIKeys: []string{"sk-a"}, Proxy: config.ProviderProxy{KeyURLs: []string{proxyA, proxyB}}},
			wantErr: "providers.openai.proxy_url: 2 proxies for 1 api_keys; each entry of the list is the proxy of the api_keys entry at the same position",
		},
		{
			name:    "one key with two proxies",
			raw:     config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a", "sk-a"}, Proxy: config.ProviderProxy{KeyURLs: []string{proxyA, proxyB}}},
			wantErr: "providers.openai.proxy_url[0] and providers.openai.proxy_url[1] set different proxies for the same API key",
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
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-b", "sk-a"}, Proxy: config.ProviderProxy{KeyURLs: []string{proxyB, proxyA}}},
			wantKeys:    []string{"sk-a", "sk-b"},
			wantProxies: []string{proxyA, proxyB},
		},
		{
			name:        "an env proxy wins over the one config.yaml sets for the key",
			env:         map[string]string{"OPENAI_API_KEY_1": "sk-a", "OPENAI_PROXY_URL_1": proxyB},
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a"}, Proxy: config.ProviderProxy{KeyURLs: []string{proxyA}}},
			wantKeys:    []string{"sk-a"},
			wantProxies: []string{proxyB},
		},
		{
			name:        "the config.yaml proxy an env proxy replaces is not resolved",
			env:         map[string]string{"OPENAI_API_KEY_1": "sk-a", "OPENAI_PROXY_URL_1": proxyB},
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a"}, Proxy: config.ProviderProxy{KeyURLs: []string{"${vault:removed}"}}},
			wantKeys:    []string{"sk-a"},
			wantProxies: []string{proxyB},
		},
		{
			name:        "an env key matches the config.yaml key written as a secret reference",
			env:         map[string]string{"OPENAI_API_KEY": "sk-a"},
			raw:         config.RawProviderConfig{Type: "openai", APIKeys: []string{"${vault:key}"}, Proxy: config.ProviderProxy{KeyURLs: []string{"${vault:proxy}"}}},
			wantKeys:    []string{"sk-a"},
			wantProxies: []string{proxyA},
		},
		{
			name:    "config.yaml sets two proxies for the key the environment supplies",
			env:     map[string]string{"OPENAI_API_KEY": "sk-a"},
			raw:     config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a", "sk-a"}, Proxy: config.ProviderProxy{KeyURLs: []string{proxyA, proxyB}}},
			wantErr: "providers.openai.proxy_url[0] and providers.openai.proxy_url[1] set different proxies for the same API key",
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
			raw:     config.RawProviderConfig{Type: "openai", APIKeys: []string{"sk-a"}, Proxy: config.ProviderProxy{KeyURLs: []string{proxyA}}},
			wantErr: "providers.openai.proxy_url[0]: environment variables replace this provider's API keys and none of them is the key this proxy is set for; set the proxy with <PROVIDER>_PROXY_URL_<n> or remove the keys from the environment",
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
			assert.Equal(t, tt.wantProxies, filtered["openai"].Proxy.KeyURLs)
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

// connectProxy is a local HTTP CONNECT proxy that counts the tunnels it opens.
type connectProxy struct {
	url      string
	connects atomic.Int32
}

func newConnectProxy(t *testing.T) *connectProxy {
	t.Helper()
	proxy := &connectProxy{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
			return
		}
		upstream, err := net.Dial("tcp", r.Host)
		if err != nil {
			http.Error(w, "dial failed", http.StatusBadGateway)
			return
		}
		client, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		proxy.connects.Add(1)
		_, _ = client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
		go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close() }()
		go func() { _, _ = io.Copy(client, upstream); _ = client.Close() }()
	}))
	t.Cleanup(server.Close)
	proxy.url = server.URL
	return proxy
}

// newHTTP2Upstream starts a TLS upstream that speaks HTTP/2, as real providers
// do, and makes the gateway's clients trust it for the test.
func newHTTP2Upstream(t *testing.T) string {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Proto", r.Proto)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	require.NoError(t, httpclient.SetConfiguredTLS(httpclient.TLSSettings{InsecureSkipVerify: true}))
	t.Cleanup(func() { _ = httpclient.SetConfiguredTLS(httpclient.TLSSettings{}) })
	return server.URL
}

// sendWith sends one request carrying header through client and returns the
// transport error, if any.
func sendWith(t *testing.T, client *http.Client, target string, header http.Header) error {
	t.Helper()
	require.NotNil(t, client)
	req, err := http.NewRequest(http.MethodGet, target+"/v1/models", nil)
	require.NoError(t, err)
	req.Header = header
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, "HTTP/2.0", resp.Header.Get("X-Proto"), "the upstream must be reached over HTTP/2 for the test to mean anything")
	return nil
}

func bearer(key string) http.Header { return http.Header{"Authorization": {"Bearer " + key}} }

// Each key's requests leave through that key's proxy even though every request
// goes to one upstream host over HTTP/2, where a single transport would reuse
// the first key's connection for all of them.
func TestProviderFactory_KeyProxyRoutesEachRequestOverHTTP2(t *testing.T) {
	upstream := newHTTP2Upstream(t)
	proxyA, proxyB, provider := newConnectProxy(t), newConnectProxy(t), newConnectProxy(t)
	factory, captured := captureOptionsFactory(t)
	_, err := factory.Create(ProviderConfig{
		Name: "groq", Type: "capture", ProxyURL: provider.url,
		APIKeys:         []string{"sk-a", "sk-b", "sk-plain"},
		APIKeyProxyURLs: []string{proxyA.url, proxyB.url, ""},
	})
	require.NoError(t, err)
	client := captured.HTTPClient

	for _, key := range []string{"sk-a", "sk-b", "sk-a", "sk-b"} {
		require.NoError(t, sendWith(t, client, upstream, bearer(key)))
	}
	assert.EqualValues(t, 1, proxyA.connects.Load(), "sk-a tunnels through its own proxy, once")
	assert.EqualValues(t, 1, proxyB.connects.Load(), "sk-b tunnels through its own proxy, once")
	assert.Zero(t, provider.connects.Load(), "a key with its own proxy does not use the provider proxy")

	// A key without a proxy, and a request without a credential, use the
	// provider proxy, also now that connections through the key proxies exist.
	require.NoError(t, sendWith(t, client, upstream, http.Header{"X-Api-Key": {"sk-plain"}}))
	require.NoError(t, sendWith(t, client, upstream, http.Header{"Accept": {"application/json"}}))
	assert.EqualValues(t, 1, provider.connects.Load())
	assert.EqualValues(t, 1, proxyA.connects.Load())
	assert.EqualValues(t, 1, proxyB.connects.Load())

	// A credential that cannot be placed fails although open connections to
	// the upstream exist; it never rides one of them.
	for name, header := range map[string]http.Header{
		"not a current key":            bearer("sk-rotated-out"),
		"two keys of the provider":     {"Authorization": {"Bearer sk-a"}, "X-Goog-Api-Key": {"sk-b"}},
		"an unrelated credential only": {"Helicone-Auth": {"Bearer other"}},
	} {
		err := sendWith(t, client, upstream, header)
		require.ErrorIs(t, err, errUnplacedKey, name)
		assert.NotContains(t, err.Error(), "sk-", name)
	}
}

// Without a provider proxy, a key that has no proxy of its own goes direct and
// a key that has one never reuses that direct connection.
func TestProviderFactory_KeyProxyIsNotBypassedByADirectConnection(t *testing.T) {
	upstream := newHTTP2Upstream(t)
	proxyA := newConnectProxy(t)
	factory, captured := captureOptionsFactory(t)
	_, err := factory.Create(ProviderConfig{Name: "groq", Type: "capture", APIKeys: []string{"sk-direct", "sk-a"}, APIKeyProxyURLs: []string{"", proxyA.url}})
	require.NoError(t, err)

	require.NoError(t, sendWith(t, captured.HTTPClient, upstream, bearer("sk-direct")))
	assert.Zero(t, proxyA.connects.Load())
	require.NoError(t, sendWith(t, captured.HTTPClient, upstream, bearer("sk-a")))
	assert.EqualValues(t, 1, proxyA.connects.Load())
}

// A request that is refused still has its body closed, as a RoundTripper must.
func TestKeyProxyTransport_ClosesTheBodyOfARefusedRequest(t *testing.T) {
	proxy, err := url.Parse("http://127.0.0.1:1")
	require.NoError(t, err)
	transport := newKeyProxyTransport(NewKeyring("sk-a"), []*url.URL{proxy}, http.DefaultTransport)
	body := &closeRecorder{Reader: strings.NewReader("{}")}
	req, err := http.NewRequest(http.MethodPost, "https://upstream.invalid/v1/chat/completions", body)
	require.NoError(t, err)
	req.Header = bearer("sk-rotated-out")

	_, err = transport.RoundTrip(req) //nolint:bodyclose // no response is returned.
	require.ErrorIs(t, err, errUnplacedKey)
	assert.True(t, body.closed)
}

type closeRecorder struct {
	io.Reader
	closed bool
}

func (c *closeRecorder) Close() error {
	c.closed = true
	return nil
}

// A key swapped in place keeps the proxy of the position it took.
func TestProviderFactory_KeyProxyFollowsARotatedKey(t *testing.T) {
	upstream := newHTTP2Upstream(t)
	proxyA, proxyB := newConnectProxy(t), newConnectProxy(t)
	factory, captured := captureOptionsFactory(t)
	_, err := factory.Create(ProviderConfig{Name: "groq", Type: "capture", APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{proxyA.url, proxyB.url}})
	require.NoError(t, err)
	require.True(t, captured.Keys.Replace("sk-a", "sk-b-new"))

	require.NoError(t, sendWith(t, captured.HTTPClient, upstream, bearer("sk-b-new")))
	assert.EqualValues(t, 1, proxyB.connects.Load(), "the new key rides the proxy of its position")
	assert.Zero(t, proxyA.connects.Load())
	require.ErrorIs(t, sendWith(t, captured.HTTPClient, upstream, bearer("sk-b")), errUnplacedKey)
}

func TestProviderFactory_KeyProxyDefersToTheSelector(t *testing.T) {
	upstream := newHTTP2Upstream(t)
	proxyA, selected := newConnectProxy(t), newConnectProxy(t)
	selectedURL, err := url.Parse(selected.url)
	require.NoError(t, err)
	factory, captured := captureOptionsFactory(t)
	selector := &fakeProxySelector{proxy: selectedURL}
	factory.SetProxySelector(selector)
	_, err = factory.Create(ProviderConfig{Name: "groq", Type: "capture", APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{proxyA.url, ""}})
	require.NoError(t, err)

	require.NoError(t, sendWith(t, captured.HTTPClient, upstream, bearer("sk-a")))
	assert.EqualValues(t, 1, proxyA.connects.Load())
	assert.Zero(t, selector.calls.Load(), "a key with its own proxy does not consult the selector")

	require.NoError(t, sendWith(t, captured.HTTPClient, upstream, bearer("sk-b")))
	assert.EqualValues(t, 1, selected.connects.Load())
	last := selector.last.Load()
	require.NotNil(t, last)
	assert.Equal(t, 2, last.KeyPosition)
}

// Keys that name the same proxy share its connections.
func TestNewKeyProxyTransport_SharesATransportPerProxy(t *testing.T) {
	proxyA := &url.URL{Scheme: "http", Host: "egress-a:3128"}
	transport := newKeyProxyTransport(NewKeyring("sk-a", "sk-b", "sk-c"), []*url.URL{proxyA, nil, {Scheme: "http", Host: "egress-a:3128"}}, http.DefaultTransport)

	require.Len(t, transport.proxied, 3)
	assert.Same(t, transport.proxied[0], transport.proxied[2])
	assert.Nil(t, transport.proxied[1])
}

func TestProviderFactory_InvalidKeyProxyIsRejected(t *testing.T) {
	factory, _ := captureOptionsFactory(t)
	_, err := factory.Create(ProviderConfig{Name: "groq", Type: "capture", APIKeys: []string{"sk-a", "sk-b"}, APIKeyProxyURLs: []string{"", "ftp://user:pass@proxy:21"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid proxy of API key 2")
	assert.NotContains(t, err.Error(), "pass")
}

// A key proxy left as an unset ${VAR} fails closed, like proxy_url.
func TestProviderFactory_UnsetKeyProxyPlaceholderIsRejected(t *testing.T) {
	factory, _ := captureOptionsFactory(t)
	_, err := factory.Create(ProviderConfig{Name: "groq", Type: "capture", APIKeys: []string{"sk-a"}, APIKeyProxyURLs: []string{"${GROQ_A_PROXY}"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid proxy of API key 1")
}

// A proxy written as a reference is exported as that reference at the position
// its key ends up at, which is not where config.yaml had it once api_key and
// api_keys are listed together.
func TestExportProvidersRestoresProxyReferencesAtTheirKey(t *testing.T) {
	secrets, _ := countingVault(t, map[string]string{"proxy": "socks5://user:pass@10.0.0.2:1080"})
	t.Setenv("GROQ_API_KEY_1", "gsk-env")
	t.Setenv("GROQ_PROXY_URL_1", "http://egress-env:3128")
	raw := map[string]config.RawProviderConfig{
		"openai": {Type: "openai", APIKey: "sk-a", APIKeys: []string{"sk-b"}, Proxy: config.ProviderProxy{KeyURLs: []string{"${vault:proxy}"}}},
	}
	sources, err := mergeProviderSources(t.Context(), secrets, raw, testDiscoveryConfigs)
	require.NoError(t, err)
	providerMap, resolved := finishProviders(sources, globalResilience, testDiscoveryConfigs)

	exported := exportProviders(secrets, providerMap, resolved)

	openai := exported.Providers["openai"]
	assert.Equal(t, []string{"sk-a", "sk-b"}, openai.APIKeys)
	assert.Equal(t, []string{"", "${vault:proxy}"}, openai.Proxy.KeyURLs)
	assert.Contains(t, exported.References, "providers.openai.proxy_url[1]")
	assert.Equal(t, []string{"${env:GROQ_PROXY_URL_1}"}, exported.Providers["groq"].Proxy.KeyURLs)
	assert.Contains(t, exported.References, "providers.groq.proxy_url[0]")
}

func TestExportProvidersKeepsKeysBesideTheirProxies(t *testing.T) {
	resolved := map[string]config.RawProviderConfig{
		"groq": {Type: "groq", APIKey: "sk-a", APIKeys: []string{"sk-a", "sk-b"}, Proxy: config.ProviderProxy{KeyURLs: []string{"", "http://egress-b:3128"}}},
	}
	providerMap := map[string]ProviderConfig{
		"groq": {APIKeySources: [][]string{{"GROQ_API_KEY"}, {"GROQ_API_KEY_2"}}},
	}

	exported := exportProviders(config.NewSecrets(), providerMap, resolved)

	groq := exported.Providers["groq"]
	assert.Empty(t, groq.APIKey)
	assert.Equal(t, []string{"${env:GROQ_API_KEY}", "${env:GROQ_API_KEY_2}"}, groq.APIKeys)
	assert.Equal(t, []string{"", "http://egress-b:3128"}, groq.Proxy.KeyURLs)
	assert.Equal(t, []string{"providers.groq.api_keys[0]", "providers.groq.api_keys[1]"}, exported.References)
}

// A proxy_url list has no entry for the whole provider. When environment
// variables set both, the export writes the provider's proxy out for each key
// without its own, as the reference config.yaml held.
func TestExportProvidersListsTheProviderProxyPerKey(t *testing.T) {
	secrets, _ := countingVault(t, map[string]string{"proxy": "http://user:pass@egress:3128"})
	t.Setenv("OPENAI_API_KEY_1", "sk-a")
	t.Setenv("OPENAI_API_KEY_2", "sk-b")
	t.Setenv("OPENAI_PROXY_URL_2", "http://egress-b:3128")
	raw := map[string]config.RawProviderConfig{
		"openai": {Type: "openai", Proxy: config.ProviderProxy{URL: "${vault:proxy}"}},
	}
	sources, err := mergeProviderSources(t.Context(), secrets, raw, testDiscoveryConfigs)
	require.NoError(t, err)
	providerMap, resolved := finishProviders(sources, globalResilience, testDiscoveryConfigs)

	exported := exportProviders(secrets, providerMap, resolved)

	assert.Equal(t, config.ProviderProxy{KeyURLs: []string{"${vault:proxy}", "${env:OPENAI_PROXY_URL_2}"}}, exported.Providers["openai"].Proxy)
	assert.Contains(t, exported.References, "providers.openai.proxy_url[0]")
	assert.Contains(t, exported.References, "providers.openai.proxy_url[1]")
}
