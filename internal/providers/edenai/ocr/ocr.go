// Package ocr identifies Eden AI's synchronous text detection models.
// Multipage and table extraction use a different asynchronous protocol.
package ocr

import "strings"

const Endpoint = "universal-ai"

// Supports matches ocr/ocr/{provider}[/{model}] on an Eden AI instance.
func Supports(providerType, model string) bool {
	if providerType != "edenai" {
		return false
	}
	suffix, ok := strings.CutPrefix(model, "ocr/ocr/")
	if !ok || strings.ContainsAny(suffix, " \t\r\n?#") {
		return false
	}
	vendor, version, hasVersion := strings.Cut(suffix, "/")
	return vendor != "" && (!hasVersion || version != "" && !strings.Contains(version, "/"))
}
