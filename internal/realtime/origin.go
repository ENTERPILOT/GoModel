package realtime

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
)

var errDisallowedOrigin = errors.New("cross-origin realtime websocket request is not allowed")

// ValidateOrigin checks the browser Origin header of a websocket upgrade
// request when the session was not authenticated by an explicit non-ambient
// credential (such as a bearer token or API-key subprotocol).
//
// Non-browser clients omit Origin and are allowed. When Origin is present, it
// must parse as a bare http or https origin that either matches the request's
// Host (same-origin) or matches an explicit non-wildcard entry in
// allowedOrigins. Wildcard entries ("*") are ignored so ambient-cookie and
// unauthenticated sessions remain protected against cross-site websocket
// hijacking.
func ValidateOrigin(r *http.Request, allowedOrigins []string) error {
	if r == nil {
		return errDisallowedOrigin
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return nil
	}
	if len(origins) > 1 {
		return errDisallowedOrigin
	}
	rawOrigin := strings.TrimSpace(origins[0])
	if rawOrigin == "" {
		return nil
	}

	scheme, originHost, err := parseHTTPOrigin(rawOrigin)
	if err != nil {
		return errDisallowedOrigin
	}

	if isSameOriginRequest(r, scheme, originHost) {
		return nil
	}

	for _, rawAllowed := range allowedOrigins {
		entry := strings.TrimSpace(rawAllowed)
		if entry == "" || strings.Contains(entry, "*") {
			continue
		}
		allowedScheme, allowedHost, err := parseHTTPOrigin(entry)
		if err != nil {
			continue
		}
		if scheme == allowedScheme && originHost == allowedHost {
			return nil
		}
	}

	return errDisallowedOrigin
}

func parseHTTPOrigin(raw string) (scheme, host string, err error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", "", err
	}
	if parsed.Host == "" || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", "", errDisallowedOrigin
	}
	scheme = strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", errDisallowedOrigin
	}
	host = canonicalOriginHost(scheme, parsed.Host)
	if host == "" {
		return "", "", errDisallowedOrigin
	}
	return scheme, host, nil
}

func isSameOriginRequest(r *http.Request, originScheme, originHost string) bool {
	if r.TLS != nil && originScheme != "https" {
		return false
	}
	rawHost := strings.TrimSpace(r.Host)
	if rawHost == "" && r.URL != nil {
		rawHost = strings.TrimSpace(r.URL.Host)
	}
	reqHost, ok := parseRequestHost(originScheme, rawHost)
	return ok && reqHost == originHost
}

func parseRequestHost(scheme, rawHost string) (string, bool) {
	if rawHost == "" {
		return "", false
	}
	parsed, err := url.Parse(scheme + "://" + rawHost)
	if err != nil || parsed.Host != rawHost || parsed.Hostname() == "" ||
		parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false
	}
	return canonicalOriginHost(scheme, parsed.Host), true
}

// canonicalOriginHost lowercases host and strips a port that is the default for
// scheme. Trimming a suffix is safe for bracketed IPv6 hosts ("[::1]:443").
func canonicalOriginHost(scheme, host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	switch scheme {
	case "http":
		return strings.TrimSuffix(host, ":80")
	case "https":
		return strings.TrimSuffix(host, ":443")
	default:
		return host
	}
}
