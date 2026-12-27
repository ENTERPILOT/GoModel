package apiaccess

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// A pattern is "/path" or "METHOD /path". A "*" segment matches exactly one
// path segment, and a trailing "/*" everything below. Without a method it
// matches every method.

var patternMethods = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

const wildcard = "*"

// normalizePattern validates one pattern and returns its canonical spelling.
func normalizePattern(entry string) (string, error) {
	invalid := func(reason string) (string, error) {
		return "", fmt.Errorf("invalid API access pattern %q: %s", entry, reason)
	}
	method, path := "", entry
	switch fields := strings.Fields(entry); len(fields) {
	case 1:
	case 2:
		method, path = strings.ToUpper(fields[0]), fields[1]
		if !slices.Contains(patternMethods, method) {
			return invalid("unknown method " + fields[0])
		}
	default:
		return invalid(`expected "/path" or "METHOD /path"`)
	}
	if !strings.HasPrefix(path, "/") {
		return invalid("the path must start with /")
	}
	segments := strings.Split(path[1:], "/")
	for _, segment := range segments {
		switch {
		case segment == wildcard:
		case segment == "":
			return invalid("the path has an empty segment")
		case strings.Contains(segment, wildcard):
			return invalid("* must be a whole path segment")
		case !plainSegment(segment):
			return invalid("the path has a dot segment, an encoded slash or an invalid escape")
		case strings.ContainsFunc(segment, notPathChar):
			return invalid("percent-encode the characters a URL path does not take as written")
		}
	}
	first, _ := url.PathUnescape(segments[0])
	switch {
	case first == wildcard:
		return invalid("the first path segment must not be *")
	case strings.EqualFold(first, string(Admin)):
		return invalid(`admin routes take the "admin" group`)
	}
	if method == "" {
		return path, nil
	}
	return method + " " + path, nil
}

// notPathChar reports whether r cannot stand in a path segment as written:
// it is not an RFC 3986 pchar or the "%" of an escape.
func notPathChar(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return false
	}
	return !strings.ContainsRune("-._~!$&'()+,;=:@%", r)
}

// splitPattern returns the method and path of a pattern entry. An entry
// without a method has an empty one.
func splitPattern(entry string) (method, path string) {
	if method, path, ok := strings.Cut(entry, " "); ok {
		return method, path
	}
	return "", entry
}

func matchPattern(entry, method, escapedPath string) bool {
	wantMethod, pattern := splitPattern(entry)
	if wantMethod != "" && wantMethod != method {
		return false
	}
	if !strings.HasPrefix(pattern, "/") || !strings.HasPrefix(escapedPath, "/") {
		return false
	}
	pattern, path := pattern[1:], escapedPath[1:]
	for first := true; ; first = false {
		want, patternRest, patternMore := strings.Cut(pattern, "/")
		if want == wildcard && first {
			// Never canonical; a stored pattern like this opens nothing.
			return false
		}
		if want == wildcard && !patternMore {
			return plainSegments(path)
		}
		got, pathRest, pathMore := strings.Cut(path, "/")
		if !plainSegment(got) || (want != wildcard && want != got) || patternMore != pathMore {
			return false
		}
		if !patternMore {
			return true
		}
		pattern, path = patternRest, pathRest
	}
}

// plainSegments reports whether every segment of path, which has no leading
// slash, is plain.
func plainSegments(path string) bool {
	for {
		segment, rest, more := strings.Cut(path, "/")
		if !plainSegment(segment) {
			return false
		}
		if !more {
			return true
		}
		path = rest
	}
}

// plainSegment reports whether an escaped path segment names one thing. An
// empty segment, a dot segment, an invalid escape, and an escaped slash or
// dot segment do not: what such a path means depends on who resolves it, so
// no pattern matches it.
func plainSegment(segment string) bool {
	if segment == "" || segment == "." || segment == ".." {
		return false
	}
	if !strings.Contains(segment, "%") {
		return true
	}
	decoded, err := url.PathUnescape(segment)
	return err == nil && decoded != "." && decoded != ".." && !strings.Contains(decoded, "/")
}
