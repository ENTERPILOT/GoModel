package providers

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/httpclient"
)

// keySelector maps a request's key position to a proxy, as a selector that
// sends each account through its own egress does.
type keySelector struct {
	mu    sync.Mutex
	byKey map[int]*url.URL
	err   error
	seen  []ext.ProxyRequest
}

func (s *keySelector) Name() string { return "by-key" }

func (s *keySelector) SelectProxy(req ext.ProxyRequest) (*url.URL, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, req)
	return s.byKey[req.KeyPosition], s.err
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err)
	return u
}

// Each request leaves through the proxy the selector picks for it, although
// every request goes to one upstream host over HTTP/2, where a single
// transport would reuse the first request's connection for all of them.
func TestProviderFactory_SelectorRoutesEachRequestOverHTTP2(t *testing.T) {
	upstream := newHTTP2Upstream(t)
	proxyA, proxyB := newConnectProxy(t), newConnectProxy(t)
	selector := &keySelector{byKey: map[int]*url.URL{1: mustURL(t, proxyA.url), 2: mustURL(t, proxyB.url)}}
	factory, captured := captureOptionsFactory(t)
	factory.SetProxySelector(selector)
	_, err := factory.Create(ProviderConfig{Name: "groq", Type: "capture", APIKeys: []string{"sk-a", "sk-b"}})
	require.NoError(t, err)

	for _, key := range []string{"sk-a", "sk-b", "sk-a", "sk-b"} {
		require.NoError(t, sendWith(t, captured.HTTPClient, upstream, bearer(key)))
	}
	assert.EqualValues(t, 1, proxyA.connects.Load(), "sk-a tunnels through its proxy, once")
	assert.EqualValues(t, 1, proxyB.connects.Load(), "sk-b tunnels through its proxy, once")
	assert.Len(t, selector.seen, 4, "the selector is consulted for every request")
}

// "No opinion" sends the request the way it would go without a selector, and
// never over a connection opened through a selected proxy.
func TestProviderFactory_SelectorWithoutOpinionGoesDirectOverHTTP2(t *testing.T) {
	upstream := newHTTP2Upstream(t)
	proxyA := newConnectProxy(t)
	selector := &keySelector{byKey: map[int]*url.URL{1: mustURL(t, proxyA.url)}}
	factory, captured := captureOptionsFactory(t)
	factory.SetProxySelector(selector)
	_, err := factory.Create(ProviderConfig{Name: "groq", Type: "capture", APIKeys: []string{"sk-a", "sk-direct"}})
	require.NoError(t, err)

	// The process proxy environment never applies to 127.0.0.1, so the
	// fallback reaches the upstream directly.
	require.NoError(t, sendWith(t, captured.HTTPClient, upstream, bearer("sk-direct")))
	require.NoError(t, sendWith(t, captured.HTTPClient, upstream, bearer("sk-a")))
	require.NoError(t, sendWith(t, captured.HTTPClient, upstream, bearer("sk-direct")))
	assert.EqualValues(t, 1, proxyA.connects.Load())
	assert.Len(t, selector.seen, 3)
}

// A key's own proxy wins over the selector; the selector routes the rest of
// the provider's keys, each through its own pool.
func TestProviderFactory_SelectorComposesWithKeyProxiesOverHTTP2(t *testing.T) {
	upstream := newHTTP2Upstream(t)
	keyProxy, selectedB := newConnectProxy(t), newConnectProxy(t)
	selector := &keySelector{byKey: map[int]*url.URL{1: mustURL(t, selectedB.url), 2: mustURL(t, selectedB.url)}}
	factory, captured := captureOptionsFactory(t)
	factory.SetProxySelector(selector)
	_, err := factory.Create(ProviderConfig{
		Name: "groq", Type: "capture",
		APIKeys:         []string{"sk-a", "sk-b", "sk-direct"},
		APIKeyProxyURLs: []string{keyProxy.url, "", ""},
	})
	require.NoError(t, err)

	for _, key := range []string{"sk-a", "sk-b", "sk-direct", "sk-a", "sk-b", "sk-direct"} {
		require.NoError(t, sendWith(t, captured.HTTPClient, upstream, bearer(key)))
	}
	assert.EqualValues(t, 1, keyProxy.connects.Load(), "sk-a keeps its own proxy")
	assert.EqualValues(t, 1, selectedB.connects.Load(), "sk-b rides the selected proxy")
	positions := make([]int, 0, len(selector.seen))
	for _, seen := range selector.seen {
		positions = append(positions, seen.KeyPosition)
	}
	assert.Equal(t, []int{2, 3, 2, 3}, positions, "the selector is not asked about a key with its own proxy")
}

// A selector error fails the request before anything is sent, closes its
// body, and never names the key or the proxy's credentials.
func TestSelectorTransport_ErrorFailsTheRequest(t *testing.T) {
	fallback := &recordingTransport{}
	selector := &keySelector{err: errors.New("no healthy egress")}
	transport := newSelectorTransport(selector, "p", "capture", NewKeyring("sk-secret"), fallback)
	body := &closeRecorder{Reader: strings.NewReader("{}")}
	req, err := http.NewRequest(http.MethodPost, "https://api.example.com/v1/chat/completions", body)
	require.NoError(t, err)
	req.Header = bearer("sk-secret")

	_, err = transport.RoundTrip(req) //nolint:bodyclose // no response is returned.
	require.EqualError(t, err, `proxy selector "by-key": no healthy egress`)
	assert.True(t, body.closed)
	assert.Zero(t, fallback.calls)
}

// http.ProxyFromEnvironment reads the environment once per process, so the
// fallback is exercised through the seam rather than by setting HTTPS_PROXY.
func TestSelectorTransport_WithoutOpinionUsesTheFallback(t *testing.T) {
	fallback := &recordingTransport{}
	selector := &keySelector{}
	transport := newSelectorTransport(selector, "openai-eu", "openai", nil, fallback)
	req, err := http.NewRequest(http.MethodGet, "https://api.example.com/v1/models", nil)
	require.NoError(t, err)

	resp, err := transport.RoundTrip(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, 1, fallback.calls)
	assert.Empty(t, transport.byProxy)
}

// The cache keeps the most recently used proxies and closes the idle
// connections of the one it drops; CloseIdleConnections reaches every pool.
func TestSelectorTransport_EvictsTheLeastRecentlyUsedProxy(t *testing.T) {
	fallback := &recordingTransport{}
	transport := newSelectorTransport(&keySelector{}, "p", "capture", nil, fallback)
	built := map[string]*recordingTransport{}
	get := func(id string) http.RoundTripper {
		return transport.transportFor(id, func() http.RoundTripper {
			rt := &recordingTransport{}
			built[id] = rt
			return rt
		})
	}
	for i := range maxSelectedProxies {
		get(fmt.Sprintf("http://egress-%d:3128", i))
	}
	assert.Same(t, built["http://egress-0:3128"], get("http://egress-0:3128"), "a cached proxy keeps its transport")

	get("http://egress-new:3128")

	require.Len(t, transport.byProxy, maxSelectedProxies)
	assert.NotContains(t, transport.byProxy, "http://egress-1:3128", "the least recently used proxy is dropped")
	assert.Equal(t, 1, built["http://egress-1:3128"].idleClosed)
	assert.Contains(t, transport.byProxy, "http://egress-0:3128")
	assert.Zero(t, built["http://egress-0:3128"].idleClosed)

	transport.CloseIdleConnections()
	assert.Equal(t, 1, fallback.idleClosed)
	for id := range transport.byProxy {
		assert.Equal(t, 1, built[id].idleClosed, id)
	}
}

// recordingTransport answers every request with 204 and counts what it saw.
type recordingTransport struct {
	calls      int
	idleClosed int
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls++
	return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody, Request: req}, nil
}

func (r *recordingTransport) CloseIdleConnections() { r.idleClosed++ }

// A realtime websocket handshake goes through the provider's client with its
// credential already set, so the selector routes it by its key.
func TestProviderFactory_SelectorRoutesARealtimeHandshake(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}))
	t.Cleanup(upstream.Close)
	require.NoError(t, httpclient.SetConfiguredTLS(httpclient.TLSSettings{InsecureSkipVerify: true}))
	t.Cleanup(func() { _ = httpclient.SetConfiguredTLS(httpclient.TLSSettings{}) })
	proxyA, proxyB := newConnectProxy(t), newConnectProxy(t)
	selector := &keySelector{byKey: map[int]*url.URL{1: mustURL(t, proxyA.url), 2: mustURL(t, proxyB.url)}}
	factory, captured := captureOptionsFactory(t)
	factory.SetProxySelector(selector)
	_, err := factory.Create(ProviderConfig{Name: "openai", Type: "capture", APIKeys: []string{"sk-a", "sk-b"}})
	require.NoError(t, err)

	target := "wss" + strings.TrimPrefix(upstream.URL, "https") + "/v1/realtime"
	conn, _, err := websocket.Dial(t.Context(), target, &websocket.DialOptions{HTTPClient: captured.HTTPClient, HTTPHeader: bearer("sk-b")}) //nolint:bodyclose // the websocket owns the response body.
	require.NoError(t, err)
	_ = conn.CloseNow()

	assert.EqualValues(t, 1, proxyB.connects.Load())
	assert.Zero(t, proxyA.connects.Load())
	require.Len(t, selector.seen, 1)
	assert.Equal(t, 2, selector.seen[0].KeyPosition)
}
