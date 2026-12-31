package providers

import (
	"fmt"
	"net/http"
	"sync"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/httpclient"
)

// maxSelectedProxies bounds the transports a selectorTransport keeps, one per
// distinct proxy URL the selector returned. It covers a fixed set of egresses
// with room to spare; a selector rotating through a larger pool still works,
// at the cost of opening a fresh connection more often.
const maxSelectedProxies = 64

// selectorTransport sends each request of one provider instance through the
// proxy the extension selector picks for it. The selector is called with the
// request as it goes on the wire, so the key is read from the headers it
// carries (see Keyring.Position) rather than tracked from where it was
// picked: header hooks, pinned multi-request operations, SDK clients and
// realtime handshakes all set their credential before the request reaches
// this transport.
//
// Every proxy URL has a transport, and so a connection pool, of its own:
// HTTP/2 reuses a connection to the upstream host without asking for a proxy
// again, so a single transport would send every request through the proxy of
// the first one. "No opinion" (nil, nil) uses fallback, the provider's
// transport with the process proxy environment. A selector error fails the
// request before it is sent.
//
// At most maxSelectedProxies transports are kept. When a new proxy URL would
// exceed that, the least recently used one is dropped and its idle
// connections closed; its requests in flight finish, and their connections
// close once idle for IdleConnTimeout.
type selectorTransport struct {
	selector     ext.ProxySelector
	provider     string
	providerType string
	keys         *Keyring
	fallback     http.RoundTripper
	guard        *httpclient.DialGuardPolicy

	mu      sync.Mutex
	clock   uint64
	byProxy map[string]*selectedRoute
}

type selectedRoute struct {
	rt       http.RoundTripper
	lastUsed uint64
}

func newSelectorTransport(selector ext.ProxySelector, provider, providerType string, keys *Keyring, fallback http.RoundTripper) *selectorTransport {
	return newSelectorTransportWithGuard(selector, provider, providerType, keys, fallback, nil)
}

func newSelectorTransportWithGuard(selector ext.ProxySelector, provider, providerType string, keys *Keyring, fallback http.RoundTripper, guard *httpclient.DialGuardPolicy) *selectorTransport {
	return &selectorTransport{
		selector:     selector,
		provider:     provider,
		providerType: providerType,
		keys:         keys,
		fallback:     fallback,
		guard:        guard,
		byProxy:      make(map[string]*selectedRoute),
	}
}

func (t *selectorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	proxy, err := t.selector.SelectProxy(ext.ProxyRequest{
		Provider:     t.provider,
		ProviderType: t.providerType,
		URL:          req.URL,
		KeyPosition:  t.keys.Position(req.Header),
	})
	if err != nil {
		// A RoundTripper closes the body even when it does not send it.
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("proxy selector %q: %w", t.selector.Name(), err)
	}
	if proxy == nil {
		return t.fallback.RoundTrip(req)
	}
	return t.transportFor(proxy.String(), func() http.RoundTripper {
		own := *proxy
		return proxiedTransport(&own, t.guard)
	}).RoundTrip(req)
}

// transportFor returns the transport of the proxy identified by id, building
// it with build and evicting the least recently used one when the cache is
// full. The id carries the proxy's credentials, so it is never logged.
func (t *selectorTransport) transportFor(id string, build func() http.RoundTripper) http.RoundTripper {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.clock++
	if route, ok := t.byProxy[id]; ok {
		route.lastUsed = t.clock
		return route.rt
	}
	if len(t.byProxy) >= maxSelectedProxies {
		t.evictLeastRecentlyUsed()
	}
	route := &selectedRoute{rt: build(), lastUsed: t.clock}
	t.byProxy[id] = route
	return route.rt
}

func (t *selectorTransport) evictLeastRecentlyUsed() {
	var oldestID string
	var oldest *selectedRoute
	for id, route := range t.byProxy {
		if oldest == nil || route.lastUsed < oldest.lastUsed {
			oldestID, oldest = id, route
		}
	}
	if oldest != nil {
		delete(t.byProxy, oldestID)
		closeIdle(oldest.rt)
	}
}

// CloseIdleConnections lets http.Client.CloseIdleConnections reach every pool.
func (t *selectorTransport) CloseIdleConnections() {
	closeIdle(t.fallback)
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, route := range t.byProxy {
		closeIdle(route.rt)
	}
}
