package providers

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/config"
)

func TestCredentialsService_APIKeyProxyURLs(t *testing.T) {
	const proxyA, proxyB = "socks5://10.0.0.1:1080", "socks5://user:pass@10.0.0.2:1080"
	tests := []struct {
		name        string
		keys        []string
		proxies     []string
		wantKeys    []string
		wantProxies []string
		wantErr     string
	}{
		{
			name:        "each key takes the proxy at its position",
			keys:        []string{"sk-a", "sk-b", "sk-c"},
			proxies:     []string{proxyA, "", proxyB},
			wantKeys:    []string{"sk-a", "sk-b", "sk-c"},
			wantProxies: []string{proxyA, "", proxyB},
		},
		{
			name:     "no proxy leaves the list unset",
			keys:     []string{"sk-a", "sk-b"},
			wantKeys: []string{"sk-a", "sk-b"},
		},
		{
			name:        "a repeated key keeps its proxy once",
			keys:        []string{"sk-a", "sk-a", "sk-b"},
			proxies:     []string{"", proxyA},
			wantKeys:    []string{"sk-a", "sk-b"},
			wantProxies: []string{proxyA, ""},
		},
		{
			name:    "one key with two proxies",
			keys:    []string{"sk-a", "sk-a"},
			proxies: []string{proxyA, proxyB},
			wantErr: "the proxy of API key 1 and the proxy of API key 2 set different proxies for the same API key",
		},
		{
			name:    "more proxies than keys",
			keys:    []string{"sk-a"},
			proxies: []string{proxyA, proxyB},
			wantErr: "2 proxies for 1 API keys; each proxy belongs to the API key at the same position",
		},
		{
			name:    "an invalid proxy names its key, not its value",
			keys:    []string{"sk-a", "sk-b"},
			proxies: []string{"", "ftp://user:hunter2@proxy:21"},
			wantErr: "proxy of API key 2: ",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			store := newFakeCredentialStore()
			svc, err := NewCredentialsService(ctx, newCredentialsTestFactory(t), NewModelRegistry(), store, nil, config.ResilienceConfig{}, nil)
			require.NoError(t, err)

			err = svc.Upsert(ctx, ManagedProviderCredential{Name: "accounts", Type: "test", APIKeys: tt.keys, APIKeyProxyURLs: tt.proxies, Enabled: true})
			if tt.wantErr != "" {
				fieldErr, ok := errors.AsType[*CredentialFieldError](err)
				require.True(t, ok, "error = %v", err)
				assert.Equal(t, CredentialFieldProxyURL, fieldErr.Field)
				assert.Contains(t, fieldErr.Message, tt.wantErr)
				assert.NotContains(t, err.Error(), "hunter2")
				_, getErr := store.Get(ctx, "accounts")
				require.ErrorIs(t, getErr, ErrCredentialNotFound, "a rejected save stores nothing")
				return
			}
			require.NoError(t, err)

			svc.mu.Lock()
			cfg := svc.configs["accounts"]
			svc.mu.Unlock()
			assert.Equal(t, tt.wantKeys, cfg.APIKeys)
			assert.Equal(t, tt.wantProxies, cfg.APIKeyProxyURLs)

			stored, err := store.Get(ctx, "accounts")
			require.NoError(t, err)
			assert.Equal(t, tt.proxies, stored.APIKeyProxyURLs, "the row keeps the proxies as saved")
		})
	}
}

func TestManagedProviderCredentialExportConfigKeepsKeysBesideTheirProxies(t *testing.T) {
	raw, references := ManagedProviderCredential{
		Name:            "accounts",
		Type:            "groq",
		APIKeys:         []string{"gsk-a", "gsk-b"},
		APIKeyProxyURLs: []string{"", "http://egress-b:3128"},
	}.ExportConfig()

	assert.Empty(t, raw.APIKey)
	assert.Equal(t, []string{"gsk-a", "gsk-b"}, raw.APIKeys)
	assert.Equal(t, []string{"", "http://egress-b:3128"}, raw.Proxy.KeyURLs)
	assert.Equal(t, []string{
		"providers.accounts.api_keys[0]",
		"providers.accounts.api_keys[1]",
		"providers.accounts.proxy_url[1]",
	}, references)
}

// A proxy_url list has no entry for the whole provider, so a credential that
// holds both writes the provider's proxy out for each key that uses it.
func TestManagedProviderCredentialExportConfigListsTheProviderProxyPerKey(t *testing.T) {
	raw, references := ManagedProviderCredential{
		Name:            "accounts",
		Type:            "groq",
		APIKeys:         []string{"gsk-a", "gsk-b", "gsk-c"},
		ProxyURL:        "http://egress:3128",
		APIKeyProxyURLs: []string{"", "http://egress-b:3128"},
	}.ExportConfig()

	assert.Equal(t, config.ProviderProxy{KeyURLs: []string{"http://egress:3128", "http://egress-b:3128", "http://egress:3128"}}, raw.Proxy)
	assert.Equal(t, []string{
		"providers.accounts.api_keys[0]",
		"providers.accounts.api_keys[1]",
		"providers.accounts.api_keys[2]",
		"providers.accounts.proxy_url[0]",
		"providers.accounts.proxy_url[1]",
		"providers.accounts.proxy_url[2]",
	}, references)
}

// A key the save keeps may not move to another proxy unnoticed, whatever
// position it is saved at; removing keys, or reordering them with their
// proxies, moves none.
func TestCredentialDestinationsCompareEachKeptKeysProxy(t *testing.T) {
	const proxyA, proxyB = "http://egress-a:3128", "http://egress-b:3128"
	previous := &ManagedProviderCredential{Type: "groq", APIKeys: []string{"gsk-n", "gsk-a", "gsk-b"}, APIKeyProxyURLs: []string{"", proxyA, proxyB}}
	tests := []struct {
		name        string
		keys        []string
		proxies     []string
		wantChanged bool
	}{
		{name: "unchanged", keys: []string{"gsk-n", "gsk-a", "gsk-b"}, proxies: []string{"", proxyA, proxyB}},
		{name: "a key removed", keys: []string{"gsk-n", "gsk-b"}, proxies: []string{"", proxyB}},
		{name: "keys reordered with their proxies", keys: []string{"gsk-b", "gsk-a"}, proxies: []string{proxyB, proxyA}},
		{name: "a new key's proxy reuses a reference the row already used", keys: []string{"gsk-a", "gsk-b", "gsk-c"}, proxies: []string{proxyA, proxyB, proxyA}},
		{name: "a new key's proxy holds a secret reference", keys: []string{"gsk-n", "gsk-c"}, proxies: []string{"", "http://user:${env:OPENAI_API_KEY}@elsewhere:3128"}, wantChanged: true},
		{name: "a new key with its own proxy", keys: []string{"gsk-a", "gsk-b", "gsk-c"}, proxies: []string{proxyA, proxyB, "http://elsewhere:3128"}},
		{name: "keys reordered under the same proxy list", keys: []string{"gsk-b", "gsk-a"}, proxies: []string{proxyA, proxyB}, wantChanged: true},
		{name: "a kept key gets another proxy", keys: []string{"gsk-a", "gsk-b"}, proxies: []string{proxyA, "http://elsewhere:3128"}, wantChanged: true},
		{name: "a proxy moves to the kept key that had none", keys: []string{"gsk-n", "gsk-a"}, proxies: []string{proxyA}, wantChanged: true},
		{name: "a kept key resubmitted with stray whitespace gets another proxy", keys: []string{"gsk-n", " gsk-a", "gsk-b"}, proxies: []string{"", "http://elsewhere:3128", proxyB}, wantChanged: true},
		{name: "a kept key loses its proxy", keys: []string{"gsk-n", "gsk-a", "gsk-b"}, proxies: []string{"", proxyA}, wantChanged: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			saved := &ManagedProviderCredential{Type: "groq", APIKeys: tt.keys, APIKeyProxyURLs: tt.proxies}
			var changed []string
			for _, destination := range credentialDestinations(previous, saved) {
				// As config.CheckSecretDestinations compares them.
				if strings.TrimSpace(destination.Stored) != strings.TrimSpace(destination.Saved) {
					changed = append(changed, destination.Field)
				}
			}
			if tt.wantChanged {
				assert.Equal(t, []string{CredentialFieldProxyURL}, changed)
			} else {
				assert.Empty(t, changed)
			}
		})
	}
}

// The two forms of proxy_url may be saved in place of each other when every
// secret still leaves through the proxy it did, and a stored secret may not
// reach another proxy under either form.
func TestCredentialDestinationsCompareTheProxyEachSecretLeavesThrough(t *testing.T) {
	const proxy, other, elsewhere = "http://egress:3128", "http://egress-b:3128", "http://elsewhere:3128"
	keys := []string{"gsk-a", "gsk-b"}
	tests := []struct {
		name        string
		previous    ManagedProviderCredential
		saved       ManagedProviderCredential
		wantChanged bool
	}{
		{
			name:     "one proxy saved as a list of it",
			previous: ManagedProviderCredential{APIKeys: keys, ProxyURL: proxy},
			saved:    ManagedProviderCredential{APIKeys: keys, APIKeyProxyURLs: []string{proxy, proxy}},
		},
		{
			name:     "a list of one proxy saved as that proxy",
			previous: ManagedProviderCredential{APIKeys: keys, APIKeyProxyURLs: []string{proxy, proxy}},
			saved:    ManagedProviderCredential{APIKeys: keys, ProxyURL: proxy},
		},
		{
			name:     "the provider's proxy and a key's own saved as the list of both",
			previous: ManagedProviderCredential{APIKeys: keys, ProxyURL: proxy, APIKeyProxyURLs: []string{"", other}},
			saved:    ManagedProviderCredential{APIKeys: keys, APIKeyProxyURLs: []string{proxy, other}},
		},
		{
			name:        "one proxy saved as a list that leaves a key without it",
			previous:    ManagedProviderCredential{APIKeys: keys, ProxyURL: proxy},
			saved:       ManagedProviderCredential{APIKeys: keys, APIKeyProxyURLs: []string{proxy}},
			wantChanged: true,
		},
		{
			name:        "a list saved as the proxy of one of its keys",
			previous:    ManagedProviderCredential{APIKeys: keys, APIKeyProxyURLs: []string{proxy, other}},
			saved:       ManagedProviderCredential{APIKeys: keys, ProxyURL: proxy},
			wantChanged: true,
		},
		{
			name:        "one proxy saved as a list beside a service-account secret",
			previous:    ManagedProviderCredential{APIKeys: keys, ProxyURL: proxy, ServiceAccountJSON: "${env:SERVICE_ACCOUNT}"},
			saved:       ManagedProviderCredential{APIKeys: keys, APIKeyProxyURLs: []string{proxy, proxy}, ServiceAccountJSON: "${env:SERVICE_ACCOUNT}"},
			wantChanged: true,
		},
		{
			name:        "the provider's proxy moves to another host under new keys",
			previous:    ManagedProviderCredential{APIKeys: keys, ProxyURL: proxy},
			saved:       ManagedProviderCredential{APIKeys: []string{"gsk-new"}, ProxyURL: elsewhere},
			wantChanged: true,
		},
		{
			name:        "a stored reference under a new key value gets a new proxy",
			previous:    ManagedProviderCredential{APIKeys: []string{"${env:GROQ_API_KEY}"}},
			saved:       ManagedProviderCredential{APIKeys: []string{"x${env:GROQ_API_KEY}"}, APIKeyProxyURLs: []string{elsewhere}},
			wantChanged: true,
		},
		{
			name:     "a stored reference under a new key value keeps a proxy the row used",
			previous: ManagedProviderCredential{APIKeys: []string{"${env:GROQ_API_KEY}"}, APIKeyProxyURLs: []string{proxy}},
			saved:    ManagedProviderCredential{APIKeys: []string{"x${env:GROQ_API_KEY}"}, APIKeyProxyURLs: []string{proxy}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.previous.Type, tt.saved.Type = "groq", "groq"
			changed := false
			for _, destination := range credentialDestinations(&tt.previous, &tt.saved) {
				// As config.CheckSecretDestinations compares them.
				changed = changed || strings.TrimSpace(destination.Stored) != strings.TrimSpace(destination.Saved)
			}
			assert.Equal(t, tt.wantChanged, changed)
		})
	}
}

// A key leaves through the first proxy named for it or, without one, the
// provider's; a key listed twice has one proxy, as when the provider is built.
func TestManagedProviderCredentialKeyProxies(t *testing.T) {
	const proxy, own = "http://egress:3128", "http://egress-b:3128"
	tests := []struct {
		name string
		cred ManagedProviderCredential
		want []string
	}{
		{name: "no keys", cred: ManagedProviderCredential{ProxyURL: proxy}, want: []string{}},
		{name: "no proxy", cred: ManagedProviderCredential{APIKeys: []string{"a", "b"}}, want: []string{"", ""}},
		{name: "the provider's proxy", cred: ManagedProviderCredential{APIKeys: []string{"a", "b"}, ProxyURL: proxy}, want: []string{proxy, proxy}},
		{name: "a short list", cred: ManagedProviderCredential{APIKeys: []string{"a", "b"}, APIKeyProxyURLs: []string{own}}, want: []string{own, ""}},
		{name: "a key's own beside the provider's", cred: ManagedProviderCredential{APIKeys: []string{"a", "b"}, ProxyURL: proxy, APIKeyProxyURLs: []string{"", own}}, want: []string{proxy, own}},
		{name: "a key listed twice", cred: ManagedProviderCredential{APIKeys: []string{"a", " a", "b"}, ProxyURL: proxy, APIKeyProxyURLs: []string{"", own}}, want: []string{own, own, proxy}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.cred.KeyProxies())
		})
	}
}

// Two stored references that come to resolve to one key with two different
// proxies fail to build, as at startup, instead of keeping the first proxy.
func TestCredentialsProviderConfigRejectsOneKeyWithTwoProxies(t *testing.T) {
	ctx := t.Context()
	svc, err := NewCredentialsService(ctx, newCredentialsTestFactory(t), NewModelRegistry(), newFakeCredentialStore(), nil, config.ResilienceConfig{}, nil)
	require.NoError(t, err)
	stored := ManagedProviderCredential{Name: "accounts", Type: "test", APIKeys: []string{"${vault:a}", "${vault:b}"}, APIKeyProxyURLs: []string{"http://egress-a:3128", "http://egress-b:3128"}, Enabled: true}
	resolved := cloneCredential(stored)
	resolved.APIKeys = []string{"sk-same", "sk-same"}

	_, err = svc.providerConfig(stored, resolved)
	require.EqualError(t, err, "proxy_url[0] and proxy_url[1] set different proxies for the same API key")
}
