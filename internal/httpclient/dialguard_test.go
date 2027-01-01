package httpclient

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/egress"
)

func TestValidateEndpointURL(t *testing.T) {
	restore := SetLookupNetIPForTest(func(_ context.Context, _, host string) ([]netip.Addr, error) {
		switch host {
		case "imds.example.test":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		case "imds6.example.test":
			return []netip.Addr{netip.MustParseAddr("fe80::1")}, nil
		case "corp.example.test":
			return []netip.Addr{netip.MustParseAddr("10.10.1.5")}, nil
		case "cgnat.example.test":
			return []netip.Addr{netip.MustParseAddr("100.100.100.200")}, nil
		case "dual.example.test":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("127.0.0.1")}, nil
		case "public.example.test":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("2606:4700::1111")}, nil
		default:
			return nil, errors.New("no such host")
		}
	})
	t.Cleanup(restore)

	alwaysBlocked := []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://169.254.170.2/v2/credentials",
		"http://[fe80::1]/",
		"http://[fe80::1%25lo0]/",
		"http://[fd00:ec2::254]/latest/meta-data/",
		"http://[::ffff:169.254.169.254]/",
		"http://[64:ff9b::a9fe:a9fe]/",
		"http://0.0.0.0:8080/",
		"http://0.1.2.3:8080/",
		"http://[::]:8080/",
		"http://224.0.0.1/",
		"http://240.0.0.1/",
		"http://2852039166/", // 169.254.169.254 as decimal uint32
		"http://0xa9fea9fe/", // 169.254.169.254 as hex
		"http://169.254.43518/",
		"http://imds.example.test/",
		"http://imds6.example.test/",
	}
	for _, raw := range alwaysBlocked {
		t.Run("always_blocked/"+raw, func(t *testing.T) {
			err := ValidateEndpointURL(t.Context(), raw, false)
			require.ErrorIs(t, err, ErrLinkLocalAddress, "master-allowed policy must still block %s", raw)

			err = ValidateEndpointURL(t.Context(), raw, true)
			require.ErrorIs(t, err, ErrLinkLocalAddress, "public-only policy must block %s", raw)
		})
	}

	nonPublic := []string{
		"http://127.0.0.1:11434/v1",
		"http://127.0.0.2:8080/",
		"http://localhost:11434/v1",
		"http://localhost.:11434/v1",
		"http://api.localhost:8080/v1",
		"http://[::1]:8080/v1",
		"http://[::ffff:127.0.0.1]:8080/v1",
		"http://2130706433:8080/", // 127.0.0.1
		"http://0x7f000001:8080/", // 127.0.0.1
		"http://0177.0.0.1:8080/", // 127.0.0.1 in octal
		"http://127.1:8080/",      // 127.0.0.1 shorthand
		"http://10.0.0.5:8000/v1",
		"http://172.16.0.10:8000/v1",
		"http://192.168.1.20:8000/v1",
		"http://100.64.0.1/v1",
		"http://100.100.100.200/latest/meta-data/",
		"http://[fd00::1]:8000/v1",
		"http://corp.example.test/v1",
		"http://cgnat.example.test/v1",
		"http://dual.example.test/v1",
	}
	for _, raw := range nonPublic {
		t.Run("non_public/"+raw, func(t *testing.T) {
			require.NoError(t, ValidateEndpointURL(t.Context(), raw, false), "unrestricted policy allows %s", raw)
			err := ValidateEndpointURL(t.Context(), raw, true)
			require.ErrorIs(t, err, ErrNonPublicAddress, "public-only policy blocks %s", raw)
		})
	}

	require.NoError(t, ValidateEndpointURL(t.Context(), "https://93.184.216.34/v1", true))
	require.NoError(t, ValidateEndpointURL(t.Context(), "https://[2606:4700::1111]/v1", true))
	require.NoError(t, ValidateEndpointURL(t.Context(), "https://public.example.test/v1", true))
}

func TestDialGuardBlocksDNSRebindingAndLinkLocalAtDialTime(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	parsed, err := url.Parse(server.URL)
	require.NoError(t, err)
	port := parsed.Port()

	var rebindToLoopback atomic.Bool
	restore := SetLookupNetIPForTest(func(_ context.Context, _, host string) ([]netip.Addr, error) {
		switch host {
		case "rebind-imds.example.test":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		case "rebind-local.example.test":
			if rebindToLoopback.Load() {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		default:
			return nil, errors.New("no such host")
		}
	})
	t.Cleanup(restore)

	// PublicOnly=false (master-saved admin upstream): allows 127.0.0.1, blocks IMDS.
	linkLocalGuardCfg := DefaultConfig()
	linkLocalGuardCfg.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	linkLocalGuardCfg.DialGuard = &DialGuardPolicy{PublicOnly: false, TrustProxy: true}
	masterClient := NewHTTPClient(&linkLocalGuardCfg)

	resp, err := masterClient.Get(server.URL)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	_, err = masterClient.Get("http://169.254.169.254:" + port + "/")
	require.ErrorIs(t, err, ErrLinkLocalAddress)

	_, err = masterClient.Get("http://rebind-imds.example.test:" + port + "/")
	require.ErrorIs(t, err, ErrLinkLocalAddress)

	// PublicOnly=true (restricted admin upstream): passes save check before rebind,
	// then refuses connection once DNS rebounds to 127.0.0.1.
	require.NoError(t, ValidateEndpointURL(t.Context(), "http://rebind-local.example.test:"+port+"/v1", true))
	rebindToLoopback.Store(true)

	publicGuardCfg := DefaultConfig()
	publicGuardCfg.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	publicGuardCfg.DialGuard = &DialGuardPolicy{PublicOnly: true, TrustProxy: true}
	restrictedClient := NewHTTPClient(&publicGuardCfg)

	_, err = restrictedClient.Get("http://rebind-local.example.test:" + port + "/v1")
	require.ErrorIs(t, err, ErrNonPublicAddress)

	_, err = restrictedClient.Get(server.URL)
	require.ErrorIs(t, err, ErrNonPublicAddress)
}

func TestDialGuardChecksProxyTargetsAndUntrustedProxies(t *testing.T) {
	var mu sync.Mutex
	var proxiedHosts []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		proxiedHosts = append(proxiedHosts, r.Host)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)

	// Operator proxy (TrustProxy=true) on loopback forwards public targets,
	// but refuses non-public and link-local targets before contacting the proxy.
	operatorProxyCfg := DefaultConfig()
	operatorProxyCfg.Proxy = http.ProxyURL(proxyURL)
	operatorProxyCfg.DialGuard = &DialGuardPolicy{PublicOnly: true, TrustProxy: true}
	client := NewHTTPClient(&operatorProxyCfg)

	resp, err := client.Get("http://93.184.216.34/v1/models")
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	_, err = client.Get("http://169.254.169.254/latest/meta-data/")
	require.ErrorIs(t, err, ErrLinkLocalAddress)

	_, err = client.Get("http://10.0.0.1/internal")
	require.ErrorIs(t, err, ErrNonPublicAddress)

	// Untrusted user-supplied proxy (TrustProxy=false) on loopback is refused
	// even when the request's target URL is public.
	untrustedProxyCfg := DefaultConfig()
	untrustedProxyCfg.Proxy = http.ProxyURL(proxyURL)
	untrustedProxyCfg.DialGuard = &DialGuardPolicy{PublicOnly: true, TrustProxy: false}
	untrustedClient := NewHTTPClient(&untrustedProxyCfg)

	_, err = untrustedClient.Get("http://93.184.216.34/v1/models")
	require.ErrorIs(t, err, ErrNonPublicAddress)

	mu.Lock()
	assert.Equal(t, []string{"93.184.216.34"}, proxiedHosts)
	mu.Unlock()
}

func TestGuardClientHonorsEgressHookAfterCheckingSSRF(t *testing.T) {
	errAirGap := errors.New("egress hook reached")
	var dialed []string
	hook, err := egress.Install(func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return nil, errAirGap
	})
	require.NoError(t, err)
	t.Cleanup(hook.Uninstall)

	cfg := DefaultConfig()
	cfg.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	guarded := GuardClient(NewHTTPClient(&cfg), DialGuardPolicy{PublicOnly: true, TrustProxy: true})

	// SSRF targets are rejected before reaching the egress hook.
	_, err = guarded.Get("http://169.254.169.254/latest/meta-data/")
	require.ErrorIs(t, err, ErrLinkLocalAddress)
	_, err = guarded.Get("http://127.0.0.1:8080/")
	require.ErrorIs(t, err, ErrNonPublicAddress)
	assert.Empty(t, dialed)

	// Public targets pass the SSRF guard and route through the egress hook.
	_, err = guarded.Get("http://93.184.216.34/mcp")
	require.ErrorIs(t, err, errAirGap)
	assert.Equal(t, []string{"93.184.216.34:80"}, dialed)
}
