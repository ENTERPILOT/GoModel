package providers

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/enterpilot/gomodel/config"
	"github.com/enterpilot/gomodel/internal/core"
)

func TestProviderMCPServers(t *testing.T) {
	factory := NewProviderFactory()
	newProvider := func(ProviderConfig, ProviderOptions) core.Provider { return &registryMockProvider{} }
	factory.Add(Registration{
		Type: "hosted",
		New:  newProvider,
		MCPServers: func(baseURL string) []BuiltinMCPServer {
			return []BuiltinMCPServer{{Suffix: "search", URL: baseURL + "/mcp", Description: "Search"}}
		},
	})
	factory.Add(Registration{Type: "plain", New: newProvider})

	resolved := map[string]config.RawProviderConfig{
		"Hosted EU": {Type: "hosted", APIKey: "key-eu", BaseURL: "https://eu.example.com"},
		"plain":     {Type: "plain", APIKey: "key-plain"},
		"keyless":   {Type: "hosted", BaseURL: "https://local.example.com"},
		"hosted_eu": {Type: "hosted", APIKey: "key-other", BaseURL: "https://other.example.com"},
	}

	hostedEU := map[string]config.MCPServerConfig{
		"hosted-eu-search": {
			URL:         "https://eu.example.com/mcp",
			Transport:   config.MCPTransportHTTP,
			Headers:     map[string]string{"Authorization": "Bearer key-eu"},
			Description: "Search",
			ToolTimeout: config.DefaultMCPToolTimeout,
		},
	}

	tests := []struct {
		name  string
		names []string
		want  map[string]config.MCPServerConfig
	}{
		{name: "none requested", names: nil, want: map[string]config.MCPServerConfig{}},
		{name: "unknown provider is skipped", names: []string{"missing"}, want: map[string]config.MCPServerConfig{}},
		{name: "type without hosted servers is skipped", names: []string{"plain"}, want: map[string]config.MCPServerConfig{}},
		{name: "provider without a key is skipped", names: []string{"keyless"}, want: map[string]config.MCPServerConfig{}},
		{name: "hosted servers use the provider key and a derived slug", names: []string{"Hosted EU", "plain"}, want: hostedEU},
		{name: "slug clash keeps the first listed provider", names: []string{"Hosted EU", "hosted_eu"}, want: hostedEU},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, providerMCPServers(factory, resolved, tt.names))
		})
	}
}

// Built-in MCP traffic does not route through the provider's proxies, so a
// provider that has any gets a warning that names it but no proxy or key.
func TestProviderMCPServersWarnsWhenTheProviderHasAProxy(t *testing.T) {
	factory := NewProviderFactory()
	factory.Add(Registration{
		Type: "hosted",
		New:  func(ProviderConfig, ProviderOptions) core.Provider { return &registryMockProvider{} },
		MCPServers: func(baseURL string) []BuiltinMCPServer {
			return []BuiltinMCPServer{{Suffix: "search", URL: baseURL + "/mcp"}}
		},
	})
	const proxy = "http://user:proxy-pass@proxy:3128"
	resolved := map[string]config.RawProviderConfig{
		"direct":    {Type: "hosted", APIKey: "sk-direct", BaseURL: "https://direct.example.com"},
		"proxied":   {Type: "hosted", APIKey: "sk-proxied", BaseURL: "https://proxied.example.com", Proxy: config.ProviderProxy{URL: proxy}},
		"key-proxy": {Type: "hosted", APIKey: "sk-a", APIKeys: []string{"sk-a"}, Proxy: config.ProviderProxy{KeyURLs: []string{proxy}}, BaseURL: "https://keys.example.com"},
	}

	logs := captureSlog(t)
	providerMCPServers(factory, resolved, []string{"direct"})
	assert.Empty(t, logs.String())

	for _, name := range []string{"proxied", "key-proxy"} {
		logs.Reset()
		servers := providerMCPServers(factory, resolved, []string{name})
		assert.Len(t, servers, 1, "the server is still exposed")
		assert.Contains(t, logs.String(), "does not use the provider's proxy_url or API-key proxies", name)
		assert.Contains(t, logs.String(), `"provider":"`+name+`"`, name)
		assert.NotContains(t, logs.String(), "proxy-pass", name)
		assert.NotContains(t, logs.String(), "proxy:3128", name)
		assert.NotContains(t, logs.String(), "sk-", name)
	}
}

func TestInitResultProviderMCPServersWithoutProviders(t *testing.T) {
	var result *InitResult
	assert.Nil(t, result.ProviderMCPServers([]string{"zai"}))
}

func TestAddWithoutMCPServersClearsPreviousRegistration(t *testing.T) {
	factory := NewProviderFactory()
	newProvider := func(ProviderConfig, ProviderOptions) core.Provider { return &registryMockProvider{} }
	factory.Add(Registration{Type: "hosted", New: newProvider, MCPServers: func(string) []BuiltinMCPServer {
		return []BuiltinMCPServer{{Suffix: "search", URL: "https://example.com/mcp"}}
	}})
	factory.Add(Registration{Type: "hosted", New: newProvider})
	assert.Empty(t, factory.builtinMCPServers("hosted", ""))
}
