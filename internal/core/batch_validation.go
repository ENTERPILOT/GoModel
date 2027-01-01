package core

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	neturl "net/url"
	"strings"
	"unicode"

	"github.com/tidwall/gjson"
)

// batchItemURLs are the paths a batch item may target, and the canonical
// endpoint of each: the subrequests whose model access and guardrails the
// gateway checks before the provider runs them. Azure OpenAI batch files use
// the unversioned forms.
var batchItemURLs = map[string]string{
	"/v1/chat/completions": "/v1/chat/completions",
	"/chat/completions":    "/v1/chat/completions",
	"/v1/responses":        "/v1/responses",
	"/responses":           "/v1/responses",
	"/v1/embeddings":       "/v1/embeddings",
	"/embeddings":          "/v1/embeddings",
}

// batchItemFields are the keys of a batch item, which a case variant must not
// shadow.
var batchItemFields = []string{"custom_id", "method", "url", "body"}

// batchItemMethod is the method a batch item is forwarded with. Only POST
// items pass validation and an item may omit its method, so it is always POST:
// OpenAI rejects a batch line without one.
func batchItemMethod(string) string {
	return http.MethodPost
}

// batchItemEndpoint returns the canonical endpoint for a batch item URL. The
// URL is accepted generously (a full URL, a query, or a trailing slash), but
// its path must then be one of batchItemURLs exactly, and the item is
// forwarded with that path (BatchItemPath): any other spelling could be
// checked as one endpoint and run upstream as another.
func batchItemEndpoint(url string) (string, bool) {
	endpoint, ok := batchItemURLs[BatchItemPath(url)]
	return endpoint, ok
}

// BatchItemPath is the path a batch item URL is forwarded with.
func BatchItemPath(url string) string {
	return NormalizeOperationPath(url)
}

// ValidateBatchEndpoint checks a batch's default endpoint, which items without
// their own url target.
func ValidateBatchEndpoint(endpoint string) error {
	if endpoint == "" {
		return nil
	}
	if _, ok := batchItemEndpoint(endpoint); !ok {
		return NewInvalidRequestError(unsupportedBatchURLMessage("endpoint", endpoint), nil)
	}
	return nil
}

// validateBatchItem checks that a batch item is a request the gateway can
// check before the provider runs it, and that its JSON reads the same to
// every parser: no key is repeated, and none differs from another, or from a
// batch item field, only in case. It returns the item's canonical endpoint.
func validateBatchItem(defaultEndpoint string, item BatchRequestItem) (string, error) {
	if method := strings.TrimSpace(item.Method); method != "" && !strings.EqualFold(method, http.MethodPost) {
		return "", fmt.Errorf("method %s is not supported; batch items must use POST", method)
	}
	url := ResolveBatchItemEndpoint(defaultEndpoint, item.URL)
	if url == "" {
		return "", errors.New("url is required")
	}
	endpoint, ok := batchItemEndpoint(url)
	if !ok {
		return "", errors.New(unsupportedBatchURLMessage("url", url))
	}
	if len(strings.TrimSpace(string(item.Body))) == 0 {
		return "", errors.New("body is required")
	}
	if respelled := item.ExtraFields.Respelled(batchItemFields...); len(respelled) > 0 {
		return "", fmt.Errorf("key %q is not a batch item field; use lowercase keys", respelled[0])
	}
	return endpoint, checkBatchJSONKeys(item.Body)
}

// checkBatchJSONKeys rejects a JSON object that repeats a key at any depth, or
// whose top-level keys differ only in case. Parsers disagree on which of two
// such keys wins, so the body could be checked as one request and run
// upstream as another. Nested keys may differ in case, as a tool schema's
// properties legitimately can.
func checkBatchJSONKeys(data []byte) error {
	root := parseJSONInPlace(bytes.TrimSpace(data))
	if !root.IsObject() {
		return errors.New("expected a JSON object")
	}
	if err := checkRepeatedJSONKeys(data); err != nil {
		return err
	}
	seen := map[string]string{}
	var first, second string
	found := false
	root.ForEach(func(key, _ gjson.Result) bool {
		name := key.String()
		folded := FoldJSONKey(name)
		if prior, ok := seen[folded]; ok {
			first, second, found = prior, name, true
			return false
		}
		seen[folded] = name
		return true
	})
	if found {
		return fmt.Errorf("keys %q and %q differ only in case", first, second)
	}
	return nil
}

// FoldJSONKey maps name to the lowercase canonical representative of its
// strings.EqualFold equivalence class, so every spelling Go's JSON decoders
// match to one struct field folds to the same lowercase string.
func FoldJSONKey(name string) string {
	hasFoldable := false
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b >= 0x80 || (b >= 'A' && b <= 'Z') {
			hasFoldable = true
			break
		}
	}
	if !hasFoldable {
		return name
	}
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		lowest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next >= 'a' && next <= 'z' {
				return next
			}
			lowest = min(lowest, next)
		}
		return lowest
	}, name)
}

// checkRepeatedJSONKeys rejects JSON in which an object repeats a key, at any
// depth. Keys are compared unescaped, so "model" repeats "mo\u0064el". It
// reads data once however deep the value nests, and reads it strictly: JSON
// the request decoder accepted but this reader cannot follow is refused too,
// as a repeated key could hide behind it.
func checkRepeatedJSONKeys(data []byte) error {
	lenient := jsontext.AllowInvalidUTF8(true)
	if jsontext.Value(data).IsValid(lenient) {
		return nil
	}
	_, err := jsontext.NewDecoder(bytes.NewBuffer(data), lenient).ReadValue()
	if syntactic, ok := errors.AsType[*jsontext.SyntacticError](err); ok && syntactic.Err == jsontext.ErrDuplicateName {
		return fmt.Errorf("key %q is repeated", syntactic.JSONPointer.LastToken())
	}
	return errors.New("invalid JSON")
}

// unsupportedBatchURLMessage names the path of the refused URL only: its query
// can carry a credential, as Azure's api-key does.
func unsupportedBatchURLMessage(field, url string) string {
	path := ""
	if parsed, err := neturl.Parse(strings.TrimSpace(url)); err == nil {
		path = parsed.Path
	}
	return fmt.Sprintf("unsupported batch %s %q; use /v1/chat/completions, /v1/responses, or /v1/embeddings", field, path)
}
