package aimlapi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMCPServersOnTheAIMLAPIHost(t *testing.T) {
	for _, baseURL := range []string{"", "https://api.aimlapi.com/v1", "https://API.aimlapi.com/v1/", "https://api.aimlapi.com", "https://api.aimlapi.com:443/v1"} {
		servers := mcpServers(baseURL)
		require.Len(t, servers, 1, baseURL)
		assert.Equal(t, "mcp", servers[0].Suffix)
		assert.Equal(t, "https://mcp.aimlapi.com/mcp", servers[0].URL)
		assert.NotEmpty(t, servers[0].Description)
	}
}

// The MCP endpoint is on another host than the chat API, so a base URL that
// points anywhere else (a proxy, a look-alike host, plain HTTP, a different
// port) must not get the server: its key would otherwise reach mcp.aimlapi.com.
func TestMCPServersRejectOtherBaseURLs(t *testing.T) {
	for _, baseURL := range []string{
		"http://api.aimlapi.com/v1",
		"https://proxy.internal/aimlapi/v1",
		"https://api.aimlapi.com.evil.example/v1",
		"https://evil.example/api.aimlapi.com/v1",
		"https://api.aimlapi.com:8443/v1",
		"https://api.aimlapi.com:80/v1",
		"https://user:pass@api.aimlapi.com/v1",
		"https://aimlapi.com/v1",
		"api.aimlapi.com/v1",
		"://bad",
	} {
		assert.Empty(t, mcpServers(baseURL), baseURL)
	}
}

func TestRegistrationExposesMCPServers(t *testing.T) {
	require.NotNil(t, Registration.MCPServers)
	servers := Registration.MCPServers("")
	require.Len(t, servers, 1)
	assert.Equal(t, "mcp", servers[0].Suffix)
	assert.Equal(t, "https://mcp.aimlapi.com/mcp", servers[0].URL)
	assert.Empty(t, Registration.MCPServers("https://proxy.internal/aimlapi/v1"))
}
