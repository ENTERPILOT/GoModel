package edenai

import (
	"net/http"
	"strings"
)

// costOnlyFilter allows successful synchronous Universal AI calls billed by
// page or image. Async results can be read repeatedly and need job attribution.
func costOnlyFilter(method, endpoint string) func(map[string]any) bool {
	path, _, _ := strings.Cut(endpoint, "?")
	if method != http.MethodPost || strings.Trim(path, "/") != "universal-ai" {
		return nil
	}
	return func(body map[string]any) bool {
		return body["status"] == "success"
	}
}
