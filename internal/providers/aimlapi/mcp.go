package aimlapi

import (
	"net/url"
	"strings"

	"github.com/enterpilot/gomodel/internal/providers"
)

const (
	apiHost = "api.aimlapi.com"
	mcpURL  = "https://mcp.aimlapi.com/mcp"
)

// mcpServers lists the remote MCP server AI/ML API hosts for its API keys
// (https://docs.aimlapi.com/quickstart/mcp). It lives on mcp.aimlapi.com
// rather than under the chat API's host, so it is only offered when the
// provider's base URL points exactly at https://api.aimlapi.com. A proxy or
// any other base URL gets no server, keeping that key off AI/ML API's MCP host.
func mcpServers(baseURL string) []providers.BuiltinMCPServer {
	u, err := url.Parse(strings.TrimSpace(providers.ResolveBaseURL(baseURL, defaultBaseURL)))
	if err != nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Host, apiHost) {
		return nil
	}
	return []providers.BuiltinMCPServer{
		{Suffix: "mcp", URL: mcpURL, Description: "AI/ML API: 10,000+ AI tools and models in one MCP server"},
	}
}
