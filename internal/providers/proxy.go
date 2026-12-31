package providers

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/httpclient"
)

// SetProxySelector installs the extension selector consulted for the outbound
// proxy of providers that set no `proxy_url` of their own. It affects
// providers created after the call, so app startup installs it before the
// first provider exists. A nil selector clears it.
func (f *ProviderFactory) SetProxySelector(selector ext.ProxySelector) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.proxySelector = selector
}

// providerHTTPClient builds the client a provider's adapters share when a
// proxy applies to it: the provider's own proxy_url, the extension selector
// consulted per request, or a proxy of one of its API keys. It returns nil
// when none applies, so providers keep constructing their own default client
// and behaviour is unchanged for deployments without proxies.
//
// A key's own proxy wins over all of them for the requests that key
// authenticates; the rest of the provider's traffic is routed as before.
func providerHTTPClient(cfg ProviderConfig, selector ext.ProxySelector, keys *Keyring) (*http.Client, error) {
	keyProxies, err := parseKeyProxies(cfg.APIKeyProxyURLs)
	if err != nil {
		return nil, err
	}
	clientCfg := httpclient.DefaultConfig()
	switch {
	case cfg.ProxyURL != "":
		proxy, err := httpclient.ParseProxyURL(cfg.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy_url: %w", err)
		}
		clientCfg.Proxy = http.ProxyURL(proxy)
		if cfg.Managed {
			clientCfg.DialGuard = &httpclient.DialGuardPolicy{
				PublicOnly: cfg.PublicOnly,
				TrustProxy: !cfg.PublicOnly,
			}
		}
	case selector == nil && keyProxies == nil && !cfg.Managed:
		return nil, nil
	default:
		if cfg.Managed {
			clientCfg.DialGuard = &httpclient.DialGuardPolicy{
				PublicOnly: cfg.PublicOnly,
				TrustProxy: true,
			}
		}
	}
	client := httpclient.NewHTTPClient(&clientCfg)
	if cfg.ProxyURL == "" && selector != nil {
		var selectorGuard *httpclient.DialGuardPolicy
		if cfg.Managed {
			selectorGuard = &httpclient.DialGuardPolicy{
				PublicOnly: cfg.PublicOnly,
				TrustProxy: true,
			}
		}
		client.Transport = newSelectorTransportWithGuard(selector, strings.TrimSpace(cfg.Name), cfg.Type, keys, client.Transport, selectorGuard)
	}
	if keyProxies != nil {
		var keyGuard *httpclient.DialGuardPolicy
		if cfg.Managed {
			keyGuard = &httpclient.DialGuardPolicy{
				PublicOnly: cfg.PublicOnly,
				TrustProxy: !cfg.PublicOnly,
			}
		}
		client.Transport = newKeyProxyTransportWithGuard(keys, keyProxies, client.Transport, keyGuard)
	}
	return client, nil
}

// parseKeyProxies validates the proxies of a provider's API keys, keeping nil
// for a key without one. It returns nil when no key has its own proxy.
func parseKeyProxies(raw []string) ([]*url.URL, error) {
	var proxies []*url.URL
	for i, value := range raw {
		if value == "" {
			continue
		}
		proxy, err := httpclient.ParseProxyURL(value)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy of API key %d: %w", i+1, err)
		}
		if proxies == nil {
			proxies = make([]*url.URL, len(raw))
		}
		proxies[i] = proxy
	}
	return proxies, nil
}

// errUnplacedKey fails a request whose credential cannot be matched to one of
// the provider's keys. It never names the credential.
var errUnplacedKey = errors.New("the request's credential is not one of the provider's current API keys, so its proxy is unknown")

// proxiedTransport builds a transport, with a connection pool of its own,
// that sends every request through proxy.
func proxiedTransport(proxy *url.URL, guard *httpclient.DialGuardPolicy) http.RoundTripper {
	cfg := httpclient.DefaultConfig()
	cfg.Proxy = http.ProxyURL(proxy)
	cfg.DialGuard = guard
	return httpclient.NewHTTPClient(&cfg).Transport
}

// keyProxyTransport sends each request through the proxy of the API key it
// carries (see Keyring.Position). A key without a proxy of its own, and a
// request that carries no credential at all, use route, the provider's
// transport.
//
// Every proxy has a transport, and so a connection pool, of its own. One
// transport choosing the proxy per request would not do: HTTP/2 reuses a
// connection to the upstream host without asking for a proxy again, so the
// first key to connect would carry every other key's requests through its
// proxy.
//
// A request whose credential cannot be placed fails instead of being sent:
// its key was rotated out while it was in flight, or it carries two of the
// provider's keys. Sending it through the provider's route could show one
// account's traffic at another account's address.
type keyProxyTransport struct {
	keys  *Keyring
	route http.RoundTripper
	// proxied is aligned with the key list; nil for a key without a proxy.
	// Keys sharing a proxy share its transport.
	proxied []http.RoundTripper
}

func newKeyProxyTransport(keys *Keyring, proxies []*url.URL, route http.RoundTripper) *keyProxyTransport {
	return newKeyProxyTransportWithGuard(keys, proxies, route, nil)
}

func newKeyProxyTransportWithGuard(keys *Keyring, proxies []*url.URL, route http.RoundTripper, guard *httpclient.DialGuardPolicy) *keyProxyTransport {
	t := &keyProxyTransport{keys: keys, route: route, proxied: make([]http.RoundTripper, len(proxies))}
	byProxy := make(map[string]http.RoundTripper, len(proxies))
	for i, proxy := range proxies {
		if proxy == nil {
			continue
		}
		id := proxy.String()
		if byProxy[id] == nil {
			byProxy[id] = proxiedTransport(proxy, guard)
		}
		t.proxied[i] = byProxy[id]
	}
	return t
}

func (t *keyProxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt, err := t.transportFor(req.Header)
	if err != nil {
		// A RoundTripper closes the body even when it does not send it.
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return rt.RoundTrip(req)
}

func (t *keyProxyTransport) transportFor(header http.Header) (http.RoundTripper, error) {
	position := t.keys.Position(header)
	switch {
	case position == 0 && !hasCredentialHeader(header):
		return t.route, nil
	case position == 0 || position > len(t.proxied):
		return nil, errUnplacedKey
	case t.proxied[position-1] != nil:
		return t.proxied[position-1], nil
	}
	return t.route, nil
}

// CloseIdleConnections lets http.Client.CloseIdleConnections reach every pool.
func (t *keyProxyTransport) CloseIdleConnections() {
	closeIdle(t.route)
	for _, rt := range t.proxied {
		if rt != nil {
			closeIdle(rt)
		}
	}
}

func closeIdle(rt http.RoundTripper) {
	if closer, ok := rt.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func hasCredentialHeader(header http.Header) bool {
	for name := range header {
		if core.IsCredentialHeader(name) {
			return true
		}
	}
	return false
}
