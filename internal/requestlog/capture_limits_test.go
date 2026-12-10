package requestlog

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/goccy/go-json"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/storage/sqlx"
)

func TestExtractHeadersBoundsStoredValues(t *testing.T) {
	oversized := strings.Repeat("a", 225000)
	tests := []struct {
		name string
		in   http.Header
		want map[string]string
	}{
		{
			name: "ordinary headers are stored unchanged",
			in: http.Header{
				"Accept":       {"application/json"},
				"Content-Type": {"application/json"},
				"User-Agent":   {"OpenAI/Python 1.99.0"},
				"Baggage":      {strings.Repeat("k=v,", MaxHeaderValueCapture/4)},
			},
			want: map[string]string{
				"Accept":       "application/json",
				"Content-Type": "application/json",
				"User-Agent":   "OpenAI/Python 1.99.0",
				"Baggage":      strings.Repeat("k=v,", MaxHeaderValueCapture/4),
			},
		},
		{
			name: "an oversized value is cut and marked",
			in:   http.Header{"X-Pad": {oversized}, "Accept": {"*/*"}},
			want: map[string]string{
				"X-Pad":  oversized[:MaxHeaderValueCapture-len(captureTruncationMarker)] + captureTruncationMarker,
				"Accept": "*/*",
			},
		},
		{
			name: "a value is cut on a rune boundary",
			in:   http.Header{"X-Pad": {"a" + strings.Repeat("é", MaxHeaderValueCapture)}},
			want: map[string]string{
				"X-Pad": "a" + strings.Repeat("é", (MaxHeaderValueCapture-len(captureTruncationMarker)-1)/2) + captureTruncationMarker,
			},
		},
		{
			name: "an oversized credential is redacted, not counted",
			in:   http.Header{"Authorization": {"Bearer " + oversized}},
			want: map[string]string{"Authorization": "[REDACTED]"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, extractHeaders(tt.in))
		})
	}
}

func TestExtractHeadersBoundsStoredMap(t *testing.T) {
	tests := []struct {
		name        string
		padHeaders  int
		padBytes    int
		wantOmitted bool
	}{
		{name: "four oversized headers", padHeaders: 4, padBytes: 225000, wantOmitted: true},
		{name: "many small headers", padHeaders: 5000, padBytes: 16, wantOmitted: true},
		{name: "a header set under the limit", padHeaders: 20, padBytes: 512, wantOmitted: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := http.Header{"Accept": {"application/json"}, "User-Agent": {"curl/8.7.1"}}
			for i := range tt.padHeaders {
				in[fmt.Sprintf("X-Pad-%d", i)] = []string{strings.Repeat("a", tt.padBytes)}
			}

			got := extractHeaders(in)

			size := 0
			for key, value := range got {
				if key != TruncatedHeadersKey {
					size += len(key) + len(value)
				}
			}
			assert.LessOrEqual(t, size, MaxHeadersCapture)
			assert.Equal(t, "application/json", got["Accept"], "small headers are kept first")
			assert.Equal(t, "curl/8.7.1", got["User-Agent"])

			omitted, ok := got[TruncatedHeadersKey]
			require.Equal(t, tt.wantOmitted, ok)
			if !tt.wantOmitted {
				assert.Len(t, got, len(in))
				return
			}
			kept := len(got) - 1
			assert.Equal(t, fmt.Sprintf("%d headers omitted", len(in)-kept), omitted)
		})
	}
}

func TestRedactAttemptResponseHeadersBoundsStoredValues(t *testing.T) {
	got := RedactAttemptResponseHeaders(http.Header{"X-Upstream-Debug": {strings.Repeat("a", 1<<20)}})

	assert.Len(t, got["X-Upstream-Debug"], MaxHeaderValueCapture)
}

func TestMiddlewareBoundsRequestLineAndHeaderFields(t *testing.T) {
	oversized := strings.Repeat("a", 225000)
	logger := &capturingLogger{cfg: Config{Enabled: true, LogHeaders: true}}
	handler := Middleware(logger)(func(c *echo.Context) error {
		c.Response().Header().Set("X-Reply-Pad", oversized)
		return c.NoContent(http.StatusUnauthorized)
	})

	c, _ := echotest.Get(t, "/v1/conversations/"+oversized,
		echotest.WithHeader("User-Agent", oversized),
		echotest.WithHeader("X-Pad", oversized),
	)
	c.Request().Method = strings.Repeat("A", 900000)
	c.Request().Header.Set(core.RequestIDHeader, oversized)
	c.SetRequest(c.Request().WithContext(core.WithEffectiveUserPath(c.Request().Context(), "/"+oversized)))
	require.NoError(t, handler(c))

	require.Len(t, logger.entries, 1)
	entry := logger.entries[0]
	assert.Len(t, entry.Method, MaxMethodCapture)
	assert.Len(t, entry.Path, MaxIndexedTextCapture)
	assert.Len(t, entry.UserPath, MaxIndexedTextCapture)
	assert.Len(t, entry.RequestID, MaxIndexedTextCapture)
	assert.Len(t, entry.Data.UserAgent, MaxHeaderValueCapture)
	assert.Len(t, entry.Data.RequestHeaders["X-Pad"], MaxHeaderValueCapture)
	assert.Len(t, entry.Data.ResponseHeaders["X-Reply-Pad"], MaxHeaderValueCapture)
	assert.True(t, strings.HasSuffix(entry.Data.RequestHeaders["X-Pad"], captureTruncationMarker))
}

func TestBoundedText(t *testing.T) {
	const limit = 64
	cut := limit - len(captureTruncationMarker)
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "a short clean value is unchanged", in: "/v1/chat/completions", want: "/v1/chat/completions"},
		{name: "a value at the limit is unchanged", in: strings.Repeat("a", limit), want: strings.Repeat("a", limit)},
		{name: "a long value is cut inside the limit", in: strings.Repeat("a", limit+1), want: strings.Repeat("a", cut) + captureTruncationMarker},
		{name: "a NUL byte is removed", in: "/p/openai/a\x00b", want: "/p/openai/ab"},
		{name: "invalid UTF-8 is replaced", in: "/p/openai/a\xffb", want: "/p/openai/a\uFFFDb"},
		{
			name: "a value that only cleaning makes too long is cut",
			in:   strings.Repeat("a\xff", limit/2),
			want: strings.Repeat("a\uFFFD", cut/4) + "a" + captureTruncationMarker,
		},
		{
			name: "a cut steps back to a rune boundary",
			in:   strings.Repeat("é", limit),
			want: strings.Repeat("é", cut/2) + captureTruncationMarker,
		},
		{
			name: "invalid bytes do not make the cut walk back",
			in:   "secret" + strings.Repeat("\x80", 9000),
			want: "secret\uFFFD" + captureTruncationMarker,
		},
		{name: "an empty value stays empty", in: "", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := boundedText(tt.in, limit)

			assert.Equal(t, tt.want, got)
			assert.LessOrEqual(t, len(got), limit)
			assert.True(t, utf8.ValidString(got))
			assert.NotContains(t, got, "\x00")
		})
	}
}

func TestBoundedTextKeepsCleanValuesWithoutAllocating(t *testing.T) {
	value := strings.Repeat("a", MaxIndexedTextCapture)
	var got string
	allocs := testing.AllocsPerRun(100, func() { got = boundedIndexedText(value) })

	assert.Zero(t, allocs)
	assert.Equal(t, value, got)
}

// Text a store rejects fails the whole batch it is written in, so none may
// reach one: PostgreSQL refuses a NUL byte or invalid UTF-8 in a text column
// and an indexed value past about 2.7 KiB.
func TestMiddlewareStoresOnlyTextTheStoresAccept(t *testing.T) {
	tests := []struct {
		name string
		path string
	}{
		{name: "a NUL byte", path: "/p/openai/a\x00b"},
		{name: "invalid UTF-8", path: "/p/openai/a\xffb"},
		{name: "an index entry past the btree limit", path: "/p/openai/" + strings.Repeat("a", 3000)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := &capturingLogger{cfg: Config{Enabled: true, LogHeaders: true}}
			handler := Middleware(logger)(func(c *echo.Context) error {
				EnrichEntryWithError(c, "authentication_error", "no key for "+c.Request().URL.Path)
				return c.NoContent(http.StatusUnauthorized)
			})

			c, _ := echotest.Get(t, "/", echotest.WithHeader("X-Pad", "a\xffb"), echotest.WithHeader("User-Agent", "a\xffb"))
			c.Request().URL.Path = tt.path
			c.Request().Method = "GE\x00T"
			c.Request().Header["X-N\xffme"] = []string{"v"}
			require.NoError(t, handler(c))

			require.Len(t, logger.entries, 1)
			entry := logger.entries[0]
			texts := []string{entry.Path, entry.Method, entry.UserPath, entry.RequestID, entry.ClientIP, entry.Data.UserAgent, entry.Data.ErrorMessage}
			for name, value := range entry.Data.RequestHeaders {
				texts = append(texts, name, value)
			}
			for _, text := range texts {
				assert.True(t, utf8.ValidString(text), "%q", text)
				assert.NotContains(t, text, "\x00")
			}
			assert.LessOrEqual(t, len(entry.Path), MaxIndexedTextCapture)
			assert.Equal(t, "GET", entry.Method)
			assert.Equal(t, "a\uFFFDb", entry.Data.RequestHeaders["X-Pad"])
			assert.Equal(t, "v", entry.Data.RequestHeaders["X-N\uFFFDme"])
		})
	}
}

// storedEntryBytes is what the SQL stores write for an entry: its text
// columns and the JSON of its data column.
func storedEntryBytes(entry *LogEntry) int {
	return len(entry.ID) + len(entry.RequestID) + len(entry.ClientIP) + len(entry.Method) + len(entry.Path) +
		len(entry.UserPath) + len(entry.ErrorType) + len(marshalLogData(entry.Data, entry.ID))
}

// maxUnauthenticatedEntryBytes is the ceiling on what one request stores
// before its caller is known. The stored JSON writes a quote or a backslash
// as two bytes, so the header map and the user agent can take twice their
// capture limit; nothing a request carries is written larger than that.
const maxUnauthenticatedEntryBytes = 2*(MaxHeadersCapture+MaxHeaderValueCapture) + 3*MaxIndexedTextCapture + 4096

func TestUnauthenticatedEntryStoredSizeIsBounded(t *testing.T) {
	tests := []struct {
		name string
		fill string
	}{
		{name: "plain text", fill: "a"},
		{name: "characters HTML escaping would expand", fill: "<"},
		{name: "characters JSON escapes", fill: `"`},
		{name: "invalid UTF-8", fill: "\xff"},
		{name: "invalid UTF-8 between valid bytes", fill: "a\xff"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := &capturingLogger{cfg: Config{Enabled: true, LogHeaders: true, LogBodies: true}}
			handler := Middleware(logger)(func(c *echo.Context) error {
				EnrichEntryWithError(c, "authentication_error", "missing authorization header")
				return c.NoContent(http.StatusUnauthorized)
			})

			// The server reads at most 1 MiB of request line and headers.
			big := strings.Repeat(tt.fill, 1<<20/len(tt.fill))
			c, _ := echotest.Get(t, "/", echotest.WithHeader("User-Agent", big[:100000]))
			c.Request().Method = strings.Repeat("A", 100000)
			c.Request().URL.Path = "/v1/" + big[:100000]
			for i := range 64 {
				c.Request().Header[fmt.Sprintf("X-Pad-%d", i)] = []string{big[:8000]}
			}
			c.Request().Header["X-Big"] = []string{big[:200000]}
			require.NoError(t, handler(c))

			require.Len(t, logger.entries, 1)
			size := storedEntryBytes(logger.entries[0])
			t.Logf("stored bytes: %d", size)
			assert.LessOrEqual(t, size, maxUnauthenticatedEntryBytes)
		})
	}
}

func TestMarshalLogDataDoesNotEscapeHTML(t *testing.T) {
	data := &LogData{UserAgent: "<a&b>", RequestHeaders: map[string]string{"X-Pad": "<&>"}}

	stored := marshalLogData(data, "id")

	assert.Contains(t, string(stored), `"user_agent":"<a&b>"`)
	var back LogData
	require.NoError(t, json.Unmarshal(stored, &back))
	assert.Equal(t, data.UserAgent, back.UserAgent)
	assert.Equal(t, data.RequestHeaders, back.RequestHeaders)
}

// One row PostgreSQL rejects fails the batch it is written in, the other
// entries of that batch included, so a request must not be able to produce
// one. The PostgreSQL half runs when GOMODEL_TEST_POSTGRES_URL is set.
func TestSQLStoreWritesHostileRequestsWithTheirBatch(t *testing.T) {
	// Random text, since PostgreSQL compresses a repetitive index entry
	// below its size limit.
	random := rand.New(rand.NewPCG(1, 2))
	incompressible := make([]byte, 100000)
	for i := range incompressible {
		incompressible[i] = "abcdefghijklmnopqrstuvwxyz0123456789"[random.IntN(36)]
	}
	long := string(incompressible)
	paths := []string{
		"/p/openai/" + long,
		"/p/openai/a\x00b",
		"/p/openai/a\xffb",
	}

	runSQLStoreTest(t, 0, func(t *testing.T, store *SQLStore, db sqlx.DB) {
		logger := &capturingLogger{cfg: Config{Enabled: true, LogHeaders: true}}
		handler := Middleware(logger)(func(c *echo.Context) error {
			EnrichEntryWithError(c, "authentication_error", "rejected "+c.Request().URL.Path)
			return c.NoContent(http.StatusUnauthorized)
		})
		for _, path := range paths {
			c, _ := echotest.Get(t, "/", echotest.WithHeader("User-Agent", "a\xffb"), echotest.WithHeader("X-Pad", "a\xffb"))
			c.Request().URL.Path = path
			c.Request().Method = "GE\x00T" + long
			c.Request().Header.Set(core.RequestIDHeader, "r\x00\xff"+long)
			c.SetRequest(c.Request().WithContext(core.WithEffectiveUserPath(c.Request().Context(), "/u\x00\xff"+long)))
			require.NoError(t, handler(c))
		}
		require.Len(t, logger.entries, len(paths))

		ctx := context.Background()
		batch := append([]*LogEntry{testLogEntry("legitimate", time.Unix(1700000000, 0).UTC())}, logger.entries...)
		require.NoError(t, store.WriteBatch(ctx, batch))

		var count int
		require.NoError(t, db.QueryRow(ctx, `SELECT COUNT(*) FROM request_logs`).Scan(&count))
		assert.Equal(t, len(batch), count)
	})
}
