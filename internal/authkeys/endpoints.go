package authkeys

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// endpointMethods are the methods an allowed endpoint may name.
var endpointMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// NormalizeAllowedEndpoints validates and canonicalizes an endpoint allowlist.
// An entry is a path ("/v1/chat/completions"), optionally after a method
// ("POST /v1/chat/completions"); a path ending in "/*" allows every path
// under it. Entries are stored as "METHOD /path" or "/path", with the path in
// the escaped form requests are compared in. Duplicates collapse; order is
// preserved.
func NormalizeAllowedEndpoints(values []string) ([]string, error) {
	seen := make(map[string]struct{}, len(values))
	var result []string
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		entry, err := normalizeAllowedEndpoint(value)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[entry]; dup {
			continue
		}
		seen[entry] = struct{}{}
		result = append(result, entry)
	}
	return result, nil
}

func normalizeAllowedEndpoint(value string) (string, error) {
	invalid := func(reason string) error {
		return newValidationError("invalid allowed_endpoints entry "+value+": "+reason, nil)
	}
	method, path := "", value
	if fields := strings.Fields(value); len(fields) == 2 {
		method, path = strings.ToUpper(fields[0]), fields[1]
		if !slices.Contains(endpointMethods, method) {
			return "", invalid("unknown method " + fields[0])
		}
	} else if len(fields) != 1 {
		return "", invalid(`use "/path" or "METHOD /path"`)
	}
	// "//host/path" would parse as an authority and lose its first segment.
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return "", invalid("the path must start with a single /")
	}
	if strings.ContainsAny(path, "?#") {
		return "", invalid("the path cannot carry a query or fragment")
	}
	parsed, err := url.Parse(path)
	if err != nil {
		return "", invalid("the path is not a valid URL path")
	}
	if hasDotSegment(parsed.Path) {
		return "", invalid("the path cannot contain . or .. segments")
	}
	if i := strings.IndexByte(path, '*'); i != -1 && (i != len(path)-1 || !strings.HasSuffix(path, "/*")) {
		return "", invalid(`a wildcard is only allowed as a trailing "/*"`)
	}
	path = parsed.EscapedPath()
	if method == "" {
		return path, nil
	}
	return method + " " + path, nil
}

// EndpointAllowed reports whether a request for method and escapedPath, the
// path in the escaped form the router matches, may be made under allowed.
// An empty allowlist allows every endpoint.
func EndpointAllowed(allowed []string, method, escapedPath string) bool {
	if len(allowed) == 0 {
		return true
	}
	// A dot segment could climb out of an allowed prefix once something
	// downstream resolves it.
	if decoded, err := url.PathUnescape(escapedPath); err != nil || hasDotSegment(decoded) {
		return false
	}
	for _, entry := range allowed {
		entryMethod, entryPath := splitAllowedEndpoint(entry)
		if entryMethod != "" && entryMethod != method {
			continue
		}
		if pathWithin(entryPath, escapedPath) {
			return true
		}
	}
	return false
}

// EndpointsCover reports whether every request that the canonical entry
// allows is also allowed by allowed, so a credential limited to allowed may
// grant entry to another key. An empty allowlist covers everything.
func EndpointsCover(allowed []string, entry string) bool {
	if len(allowed) == 0 {
		return true
	}
	entryMethod, entryPath := splitAllowedEndpoint(entry)
	for _, candidate := range allowed {
		candidateMethod, candidatePath := splitAllowedEndpoint(candidate)
		if candidateMethod != "" && candidateMethod != entryMethod {
			continue
		}
		if pathCovers(candidatePath, entryPath) {
			return true
		}
	}
	return false
}

// EndpointListWithin reports whether a key holding the canonical list allows
// no request that allowed does not. An empty list is unrestricted, so it lies
// within an empty allowlist only.
func EndpointListWithin(allowed, list []string) bool {
	if len(allowed) == 0 {
		return true
	}
	if len(list) == 0 {
		return false
	}
	for _, entry := range list {
		if !EndpointsCover(allowed, entry) {
			return false
		}
	}
	return true
}

func splitAllowedEndpoint(entry string) (method, path string) {
	if method, path, ok := strings.Cut(entry, " "); ok {
		return method, path
	}
	return "", entry
}

// pathWithin reports whether path is the allowed path, or lies under it when
// the allowed path ends in "/*".
func pathWithin(allowedPath, path string) bool {
	if prefix, ok := strings.CutSuffix(allowedPath, "*"); ok {
		return strings.HasPrefix(path, prefix)
	}
	return path == allowedPath
}

// pathCovers reports whether allowedPath allows every path entryPath does. A
// prefix entry is covered only by a prefix at or above it: an exact path that
// spells the prefix allows none of the paths under it.
func pathCovers(allowedPath, entryPath string) bool {
	entryPrefix, ok := strings.CutSuffix(entryPath, "*")
	if !ok {
		return pathWithin(allowedPath, entryPath)
	}
	allowedPrefix, ok := strings.CutSuffix(allowedPath, "*")
	return ok && strings.HasPrefix(entryPrefix, allowedPrefix)
}

func hasDotSegment(path string) bool {
	for segment := range strings.SplitSeq(path, "/") {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}
