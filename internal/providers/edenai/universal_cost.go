package edenai

import (
	"net/http"
	"strings"
)

// CostOnlyFilter allows successful synchronous Universal AI calls billed by
// page or image. Async results can be read repeatedly and need job attribution.
func CostOnlyFilter(provider, method, endpoint string) func(map[string]any) bool {
	path, _, _ := strings.Cut(endpoint, "?")
	if !strings.EqualFold(strings.TrimSpace(provider), providerType) || method != http.MethodPost || strings.Trim(path, "/") != "universal-ai" {
		return nil
	}
	return func(body map[string]any) bool {
		return body["status"] == "success"
	}
}
