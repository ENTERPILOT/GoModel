package core

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A translated body replaces the upstream's: the status and headers are kept,
// apart from the ones that described the bytes it replaces.
func TestPassthroughResponse_WithJSONBody(t *testing.T) {
	upstream := &PassthroughResponse{
		StatusCode: http.StatusOK,
		Headers: map[string][]string{
			"Content-Type":     {"text/plain"},
			"Content-Length":   {"7"},
			"Content-Encoding": {"gzip"},
			"Etag":             {`"abc"`},
			"X-Request-Id":     {"req-1"},
		},
		Body: io.NopCloser(strings.NewReader("ignored")),
	}

	got := upstream.WithJSONBody([]byte(`{"answers":{}}`))

	body, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answers":{}}`, string(body))
	assert.Equal(t, http.StatusOK, got.StatusCode)
	headers := http.Header(got.Headers)
	assert.Equal(t, "application/json", headers.Get("Content-Type"))
	assert.Empty(t, headers.Values("Content-Length"))
	assert.Empty(t, headers.Values("Content-Encoding"))
	assert.Empty(t, headers.Values("ETag"))
	assert.Equal(t, "req-1", headers.Get("X-Request-Id"))
	assert.Equal(t, []string{"7"}, upstream.Headers["Content-Length"], "the upstream response must not change")
}
