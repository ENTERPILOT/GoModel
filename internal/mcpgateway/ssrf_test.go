package mcpgateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
)

func TestServiceUpsertGuardsDestinationsAgainstSSRF(t *testing.T) {
	restore := httpclient.SetLookupNetIPForTest(func(_ context.Context, _, host string) ([]netip.Addr, error) {
		switch host {
		case "imds.example.test":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		case "internal.example.test":
			return []netip.Addr{netip.MustParseAddr("10.0.0.12")}, nil
		case "public.example.test":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		default:
			return nil, errors.New("no such host")
		}
	})
	t.Cleanup(restore)

	db := sqlxtest.NewSQLite(t)
	store, err := NewSQLStore(t.Context(), db)
	require.NoError(t, err)
	service, err := NewService(t.Context(), Options{
		Store: store,
		HTTPClient: &http.Client{Transport: &http.Transport{
			Proxy: nil,
		}},
	})
	require.NoError(t, err)
	t.Cleanup(service.Close)

	masterCtx := t.Context()
	restrictedCtx := config.RestrictSecretReferences(t.Context())

	// Link-local / IMDS / unspecified targets are rejected even for master key.
	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://[fe80::1]/mcp",
		"http://0.0.0.0:8080/mcp",
		"http://imds.example.test/mcp",
	} {
		err := service.Upsert(masterCtx, ManagedServer{Name: "imds", URL: target, Enabled: false})
		require.Error(t, err, "master key must not save link-local target %s", target)
		assert.True(t, IsValidationError(err), "expected validation error for %s, got %T: %v", target, err, err)
	}

	// Non-master admin cannot introduce loopback, RFC1918, CGNAT, or link-local URLs.
	for _, target := range []string{
		"http://127.0.0.1:8080/mcp",
		"http://localhost:8080/mcp",
		"http://[::1]:8080/mcp",
		"http://10.0.0.5:8080/mcp",
		"http://172.16.0.5:8080/mcp",
		"http://192.168.1.5:8080/mcp",
		"http://100.100.100.200/mcp",
		"http://internal.example.test/mcp",
		"http://169.254.169.254/mcp",
	} {
		err := service.Upsert(restrictedCtx, ManagedServer{Name: "restricted", URL: target, Enabled: false})
		require.Error(t, err, "restricted caller must not save non-public target %s", target)
		assert.True(t, IsValidationError(err), "expected validation error for %s, got %T: %v", target, err, err)
	}

	// Master key can save loopback and private network targets, stored with PublicOnly=false.
	require.NoError(t, service.Upsert(masterCtx, ManagedServer{
		Name:    "internal-mcp",
		URL:     "http://10.0.0.5:8080/mcp",
		Enabled: false,
	}))
	stored, err := store.Get(masterCtx, "internal-mcp")
	require.NoError(t, err)
	assert.False(t, stored.PublicOnly)

	// Non-master admin may edit non-URL fields when URL stays unchanged,
	// preserving PublicOnly=false, but cannot change URL to another non-public target.
	require.NoError(t, service.Upsert(restrictedCtx, ManagedServer{
		Name:        "internal-mcp",
		URL:         "http://10.0.0.5:8080/mcp",
		Description: "updated description",
		Enabled:     false,
	}))
	stored, err = store.Get(masterCtx, "internal-mcp")
	require.NoError(t, err)
	assert.False(t, stored.PublicOnly)
	assert.Equal(t, "updated description", stored.Description)

	err = service.Upsert(restrictedCtx, ManagedServer{
		Name:    "internal-mcp",
		URL:     "http://127.0.0.1:9090/mcp",
		Enabled: false,
	})
	require.Error(t, err)
	assert.True(t, IsValidationError(err))

	// Non-master admin can save a public URL, which persists PublicOnly=true.
	require.NoError(t, service.Upsert(restrictedCtx, ManagedServer{
		Name:    "public-mcp",
		URL:     "https://public.example.test/mcp",
		Enabled: false,
	}))
	stored, err = store.Get(masterCtx, "public-mcp")
	require.NoError(t, err)
	assert.True(t, stored.PublicOnly)
}

func TestUpstreamDialGuardBlocksDNSRebindingForManagedServers(t *testing.T) {
	mcpServer := mcp.NewServer(&mcp.Implementation{Name: "upstream", Version: "test"}, nil)
	addEchoTool("echo")(mcpServer)
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return mcpServer },
		&mcp.StreamableHTTPOptions{Stateless: true, DisableLocalhostProtection: true},
	))
	t.Cleanup(ts.Close)

	parsed, err := url.Parse(ts.URL)
	require.NoError(t, err)
	port := parsed.Port()

	var targetIP atomic.Value
	targetIP.Store(netip.MustParseAddr("127.0.0.1"))
	restore := httpclient.SetLookupNetIPForTest(func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host == "rebind.example.test" {
			return []netip.Addr{targetIP.Load().(netip.Addr)}, nil
		}
		return nil, errors.New("no such host")
	})
	t.Cleanup(restore)

	// Master-saved admin upstream (Managed=false, PublicOnly=false) connects to
	// 127.0.0.1, but refuses a DNS rebind to 169.254.169.254.
	masterSpec := ServerSpec{
		Name:       "master-admin",
		URL:        "http://rebind.example.test:" + port,
		Transport:  config.MCPTransportHTTP,
		Enabled:    true,
		Managed:    false,
		PublicOnly: false,
	}
	masterUpstream := newUpstream(masterSpec, ts.Client())
	t.Cleanup(masterUpstream.close)
	require.NoError(t, masterUpstream.refresh(t.Context()))

	targetIP.Store(netip.MustParseAddr("169.254.169.254"))
	err = masterUpstream.reconnect(t.Context())
	require.ErrorContains(t, err, httpclient.ErrLinkLocalAddress.Error())

	// Restricted-admin upstream (Managed=false, PublicOnly=true) refuses a DNS
	// rebind to 127.0.0.1 at dial time.
	targetIP.Store(netip.MustParseAddr("127.0.0.1"))
	restrictedSpec := masterSpec
	restrictedSpec.Name = "restricted-admin"
	restrictedSpec.PublicOnly = true
	restrictedUpstream := newUpstream(restrictedSpec, ts.Client())
	t.Cleanup(restrictedUpstream.close)
	err = restrictedUpstream.refresh(t.Context())
	require.ErrorContains(t, err, httpclient.ErrNonPublicAddress.Error())
}
