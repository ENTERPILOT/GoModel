package requestlog

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Limits on the caller-controlled text one request log entry stores. The
// server reads up to 1 MiB of request line and headers, and an entry is
// written before authentication is known to have passed, so without them a
// caller with no credentials decides how much each entry stores. Every limit
// counts the marker of a cut value, so it is the most a stored value holds.
const (
	// MaxHeaderValueCapture is the most bytes kept of one header value, of
	// the user agent and of an error message. It matches the 8 KiB that
	// common proxies allow for a whole header line, so ordinary traffic is
	// never clipped.
	MaxHeaderValueCapture = 8 * 1024

	// MaxHeadersCapture is the most bytes of names and values kept in one
	// stored header map. Credentials and cookies are redacted before they are
	// counted, so real header sets stay far below it.
	MaxHeadersCapture = 32 * 1024

	// MaxIndexedTextCapture is the most bytes kept of a value stored in an
	// indexed column: the request path, user path, request ID and client IP.
	// PostgreSQL rejects a row whose btree index entry passes about 2.7 KiB,
	// and one rejected row fails the whole batch it is written in.
	MaxIndexedTextCapture = 2 * 1024

	// MaxMethodCapture is the most bytes kept of the HTTP method. A server
	// accepts any token as a method, so its length is the caller's choice.
	MaxMethodCapture = 32

	// captureTruncationMarker ends a value that was cut short. It is ASCII so
	// a stored header value stays one a browser accepts.
	captureTruncationMarker = "... [truncated]"

	// TruncatedHeadersKey names the entry that reports how many headers a
	// stored map left out. "[" cannot appear in a header name, so it never
	// collides with a real header.
	TruncatedHeadersKey = "[truncated]"
)

// boundedText returns value as the stores can hold it: without NUL bytes,
// with invalid UTF-8 replaced, and cut to limit bytes with the cut marked.
// PostgreSQL rejects a NUL byte or an invalid sequence in a text column. A
// value that is already clean and short is returned as it is.
func boundedText(value string, limit int) string {
	if len(value) <= limit && isStorableText(value) {
		return value
	}
	truncated := len(value) > limit
	if truncated {
		// Cut before cleaning so the work is bounded by the limit and not by
		// the request.
		value = value[:runeCut(value, limit)]
	}
	if !isStorableText(value) {
		value = strings.ReplaceAll(strings.ToValidUTF8(value, "\uFFFD"), "\x00", "")
	}
	// Replacing an invalid byte can lengthen the value past the limit.
	if !truncated && len(value) <= limit {
		return value
	}
	return value[:runeCut(value, limit-len(captureTruncationMarker))] + captureTruncationMarker
}

func isStorableText(value string) bool {
	return strings.IndexByte(value, 0) < 0 && utf8.ValidString(value)
}

// runeCut returns where to cut value so that at most limit bytes remain and
// no rune is split. A rune is at most utf8.UTFMax bytes, so it steps back at
// most three: bytes that are not valid UTF-8 never make it give up more.
func runeCut(value string, limit int) int {
	if limit >= len(value) {
		return len(value)
	}
	if limit <= 0 {
		return 0
	}
	for back := range utf8.UTFMax {
		if cut := limit - back; cut <= 0 || utf8.RuneStart(value[cut]) {
			return max(cut, 0)
		}
	}
	return limit
}

// boundedHeaderValue is boundedText at the header value limit. It also bounds
// the user agent and error messages.
func boundedHeaderValue(value string) string {
	return boundedText(value, MaxHeaderValueCapture)
}

// boundedIndexedText is boundedText at the indexed column limit.
func boundedIndexedText(value string) string {
	return boundedText(value, MaxIndexedTextCapture)
}

// trimHeadersToBudget drops headers until the map fits MaxHeadersCapture and
// records how many it dropped. The smallest headers are kept first, so the
// ordinary ones survive and the oversized ones are the ones left out.
func trimHeadersToBudget(headers map[string]string) map[string]string {
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		if c := cmp.Compare(len(a)+len(headers[a]), len(b)+len(headers[b])); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})

	kept := make(map[string]string)
	used := 0
	for i, key := range keys {
		used += len(key) + len(headers[key])
		if used > MaxHeadersCapture {
			kept[TruncatedHeadersKey] = strconv.Itoa(len(keys)-i) + " headers omitted"
			break
		}
		kept[key] = headers[key]
	}
	return kept
}
