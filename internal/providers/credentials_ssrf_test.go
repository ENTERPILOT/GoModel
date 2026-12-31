package providers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/httpclient"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/storage/sqlx/sqlxtest"
)

func TestCredentialsService_GuardsDestinationsAgainstSSRF(t *testing.T) {
	restore := httpclient.SetLookupNetIPForTest(func(_ context.Context, _, host string) ([]netip.Addr, error) {
		switch host {
		case "imds.example.test":
			return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
		case "internal.example.test":
			return []netip.Addr{netip.MustParseAddr("192.168.10.20")}, nil
		case "public.example.test":
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		default:
			return nil, errors.New("no such host")
		}
	})
	t.Cleanup(restore)

	factory := NewProviderFactory()
	factory.Add(Registration{
		Type:      "openai",
		New:       func(ProviderConfig, ProviderOptions) core.Provider { return &registryMockProvider{modelsResponse: modelsList("gpt-4o")} },
		Discovery: DiscoveryConfig{DefaultBaseURL: "https://api.openai.com/v1"},
	})
	factory.Add(Registration{
		Type:      "ollama",
		New:       func(ProviderConfig, ProviderOptions) core.Provider { return &registryMockProvider{modelsResponse: modelsList("llama3")} },
		Discovery: DiscoveryConfig{DefaultBaseURL: "http://localhost:11434/v1", AllowAPIKeyless: true},
	})

	db := sqlxtest.NewSQLite(t)
	store, err := NewSQLCredentialStore(t.Context(), db)
	require.NoError(t, err)
	svc, err := NewCredentialsService(t.Context(), factory, NewModelRegistry(), store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	masterCtx := t.Context()
	restrictedCtx := config.RestrictSecretReferences(t.Context())

	// Link-local / IMDS / unspecified targets are rejected even for master key,
	// across base_url, proxy_url, and per-key proxy_url, without leaking proxy secrets.
	for _, target := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://[fe80::1]/v1",
		"http://0.0.0.0:8080/v1",
		"http://imds.example.test/v1",
	} {
		err := svc.Upsert(masterCtx, ManagedProviderCredential{
			Name: "imds-base", Type: "openai", APIKeys: []string{"sk-test"}, BaseURL: target,
		})
		assertCredentialField(t, err, CredentialFieldBaseURL)
	}

	err = svc.Upsert(masterCtx, ManagedProviderCredential{
		Name: "imds-proxy", Type: "openai", APIKeys: []string{"sk-test"},
		ProxyURL: "http://user:proxy-s3cret@169.254.169.254:3128",
	})
	assertCredentialField(t, err, CredentialFieldProxyURL)
	assert.NotContains(t, err.Error(), "proxy-s3cret")

	err = svc.Upsert(masterCtx, ManagedProviderCredential{
		Name: "imds-key-proxy", Type: "openai", APIKeys: []string{"sk-a", "sk-b"},
		APIKeyProxyURLs: []string{"", "socks5://user:key-s3cret@imds.example.test:1080"},
	})
	assertCredentialField(t, err, CredentialFieldProxyURL)
	assert.NotContains(t, err.Error(), "key-s3cret")

	// Non-master admin cannot target loopback, RFC1918, CGNAT, or link-local
	// via base_url, proxy_url, per-key proxy_url, or a localhost default base_url.
	for _, target := range []string{
		"http://127.0.0.1:11434/v1",
		"http://localhost:11434/v1",
		"http://[::1]:11434/v1",
		"http://10.0.0.5:8000/v1",
		"http://172.16.0.5:8000/v1",
		"http://192.168.1.5:8000/v1",
		"http://100.100.100.200/v1",
		"http://internal.example.test/v1",
		"http://169.254.169.254/v1",
	} {
		err := svc.Upsert(restrictedCtx, ManagedProviderCredential{
			Name: "bad-base", Type: "openai", APIKeys: []string{"sk-test"}, BaseURL: target,
		})
		assertCredentialField(t, err, CredentialFieldBaseURL)
	}

	// DefaultBaseURL pointing to localhost (ollama) requires an explicit public base_url for non-master admins.
	err = svc.Upsert(restrictedCtx, ManagedProviderCredential{Name: "local-ollama", Type: "ollama"})
	assertCredentialField(t, err, CredentialFieldBaseURL)

	for _, proxy := range []string{
		"http://127.0.0.1:3128",
		"http://localhost:3128",
		"socks5://user:secret-pass@10.0.0.2:1080",
		"http://100.100.100.200:3128",
		"http://internal.example.test:3128",
	} {
		err := svc.Upsert(restrictedCtx, ManagedProviderCredential{
			Name: "bad-proxy", Type: "openai", APIKeys: []string{"sk-test"}, ProxyURL: proxy,
		})
		assertCredentialField(t, err, CredentialFieldProxyURL)
		assert.NotContains(t, err.Error(), "secret-pass")
	}

	err = svc.Upsert(restrictedCtx, ManagedProviderCredential{
		Name: "bad-key-proxy", Type: "openai", APIKeys: []string{"sk-1"},
		APIKeyProxyURLs: []string{"http://192.168.1.1:3128"},
	})
	assertCredentialField(t, err, CredentialFieldProxyURL)

	// Master key CAN save localhost and RFC1918 providers/proxies (stored with PublicOnly=false).
	require.NoError(t, svc.Upsert(masterCtx, ManagedProviderCredential{
		Name:     "corp-ollama",
		Type:     "ollama",
		BaseURL:  "http://127.0.0.1:11434/v1",
		ProxyURL: "http://10.0.0.2:3128",
		Enabled:  true,
	}))
	stored, err := store.Get(masterCtx, "corp-ollama")
	require.NoError(t, err)
	assert.False(t, stored.PublicOnly)

	// Non-master admin can edit non-endpoint fields (e.g. models) when endpoints stay unchanged.
	require.NoError(t, svc.Upsert(restrictedCtx, ManagedProviderCredential{
		Name:     "corp-ollama",
		Type:     "ollama",
		BaseURL:  "http://127.0.0.1:11434/v1",
		ProxyURL: "http://10.0.0.2:3128",
		Models:   []string{"llama3"},
		Enabled:  true,
	}))
	stored, err = store.Get(masterCtx, "corp-ollama")
	require.NoError(t, err)
	assert.False(t, stored.PublicOnly)

	// Non-master admin can save a public provider, persisted with PublicOnly=true.
	require.NoError(t, svc.Upsert(restrictedCtx, ManagedProviderCredential{
		Name:    "public-ollama",
		Type:    "ollama",
		BaseURL: "https://public.example.test/v1",
		Enabled: true,
	}))
	stored, err = store.Get(masterCtx, "public-ollama")
	require.NoError(t, err)
	assert.True(t, stored.PublicOnly)
}

type httpProbeProvider struct {
	registryMockProvider
	client *llmclient.Client
}

func (p *httpProbeProvider) ListModels(ctx context.Context) (*core.ModelsResponse, error) {
	var out core.ModelsResponse
	err := p.client.Do(ctx, llmclient.Request{Method: http.MethodGet, Endpoint: "/models"}, &out)
	return &out, err
}

func TestCredentialsService_DialGuardBlocksDNSRebindingAtRuntime(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Connection", "close")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"m1","object":"model"}]}`))
	}))
	defer upstream.Close()
	parsed, err := url.Parse(upstream.URL)
	require.NoError(t, err)
	port := parsed.Port()

	oldRefreshTimeout := credentialSaveRefreshTimeout
	credentialSaveRefreshTimeout = 50 * time.Millisecond
	t.Cleanup(func() { credentialSaveRefreshTimeout = oldRefreshTimeout })

	var resolvedIP atomic.Value
	resolvedIP.Store(netip.MustParseAddr("93.184.216.34"))
	restore := httpclient.SetLookupNetIPForTest(func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host == "rebind-llm.example.test" {
			return []netip.Addr{resolvedIP.Load().(netip.Addr)}, nil
		}
		return nil, errors.New("no such host")
	})
	t.Cleanup(restore)

	var lastClient *http.Client
	factory := NewProviderFactory()
	factory.Add(Registration{
		Type: "probe",
		New: func(cfg ProviderConfig, opts ProviderOptions) core.Provider {
			lastClient = opts.HTTPClient
			return &httpProbeProvider{
				client: llmclient.NewWithOptionalHTTPClient(opts.HTTPClient, llmclient.Config{
					ProviderName: "probe",
					BaseURL:      cfg.BaseURL,
					Retry:        cfg.Resilience.Retry,
				}, nil),
			}
		},
		Discovery: DiscoveryConfig{AllowAPIKeyless: true},
	})

	registry := NewModelRegistry()
	store := newFakeCredentialStore()
	svc, err := NewCredentialsService(t.Context(), factory, registry, store, nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)

	// Save under restricted context while rebind-llm.example.test resolves to a public IP.
	restrictedCtx := config.RestrictSecretReferences(t.Context())
	require.NoError(t, svc.Upsert(restrictedCtx, ManagedProviderCredential{
		Name:    "rebound",
		Type:    "probe",
		BaseURL: "http://rebind-llm.example.test:" + port,
		Enabled: true,
	}))
	t.Cleanup(func() {
		if c := lastClient; c != nil {
			c.CloseIdleConnections()
		}
	})

	provider := registry.ProviderByName("rebound")
	require.NotNil(t, provider)

	// Rebind hostname to 127.0.0.1 and verify runtime requests are blocked at dial time.
	resolvedIP.Store(netip.MustParseAddr("127.0.0.1"))
	_, err = provider.ListModels(t.Context())
	require.ErrorIs(t, err, httpclient.ErrNonPublicAddress)

	// Master-saved provider can reach 127.0.0.1, but still refuses rebinding to 169.254.169.254.
	require.NoError(t, svc.Upsert(t.Context(), ManagedProviderCredential{
		Name:    "master-local",
		Type:    "probe",
		BaseURL: "http://rebind-llm.example.test:" + port,
		Enabled: true,
	}))
	masterProvider := registry.ProviderByName("master-local")
	require.NotNil(t, masterProvider)
	models, err := masterProvider.ListModels(t.Context())
	require.NoError(t, err)
	require.Len(t, models.Data, 1)

	resolvedIP.Store(netip.MustParseAddr("169.254.169.254"))
	_, err = masterProvider.ListModels(t.Context())
	require.ErrorIs(t, err, httpclient.ErrLinkLocalAddress)
}
