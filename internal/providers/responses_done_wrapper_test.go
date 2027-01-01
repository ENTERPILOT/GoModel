package providers

import (
	"crypto/sha256"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/enterpilot/gomodel/internal/streaming"

	"github.com/stretchr/testify/require"
)

type chunkedReadCloser struct {
	chunks [][]byte
	index  int
}

func (r *chunkedReadCloser) Read(p []byte) (int, error) {
	if r.index >= len(r.chunks) {
		return 0, io.EOF
	}

	n := copy(p, r.chunks[r.index])
	r.index++
	return n, nil
}

func (r *chunkedReadCloser) Close() error {
	return nil
}

func TestEnsureResponsesDone_AppendsDoneMarker(t *testing.T) {
	stream := io.NopCloser(strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"))

	data, err := io.ReadAll(EnsureResponsesDone(stream))
	require.NoError(t, err)

	got := string(data)
	require.True(t, strings.HasSuffix(got, "data: [DONE]\n\n"), "expected stream to end with done marker, got %q", got)
	require.Equal(t, 1, strings.Count(got, "[DONE]"), "expected exactly one done marker, got %q", got)
}

func TestEnsureResponsesDone_AppendsDoneMarkerAfterIncomplete(t *testing.T) {
	stream := io.NopCloser(strings.NewReader("event: response.incomplete\ndata: {\"type\":\"response.incomplete\"}\n\n"))

	data, err := io.ReadAll(EnsureResponsesDone(stream))
	require.NoError(t, err)

	got := string(data)
	require.True(t, strings.HasSuffix(got, "data: [DONE]\n\n"), "expected stream to end with done marker, got %q", got)
	require.Equal(t, 1, strings.Count(got, "[DONE]"), "expected exactly one done marker, got %q", got)
}

func TestEnsureResponsesDone_InsertsEventSeparatorBeforeDoneMarker(t *testing.T) {
	stream := io.NopCloser(strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\"}\n"))

	data, err := io.ReadAll(EnsureResponsesDone(stream))
	require.NoError(t, err)

	got := string(data)
	want := "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\ndata: [DONE]\n\n"
	require.Equal(t, want, got)
}

func TestEnsureResponsesDone_HandlesCompletedDataLineAtEOFWithoutTrailingNewline(t *testing.T) {
	stream := io.NopCloser(strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\"}"))

	data, err := io.ReadAll(EnsureResponsesDone(stream))
	require.NoError(t, err)

	got := string(data)
	want := "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\ndata: [DONE]\n\n"
	require.Equal(t, want, got)
}

func TestEnsureResponsesDone_PreservesExistingDoneMarker(t *testing.T) {
	stream := io.NopCloser(strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\"}\n\ndata: [DONE]\n\n"))

	data, err := io.ReadAll(EnsureResponsesDone(stream))
	require.NoError(t, err)

	got := string(data)
	require.Equal(t, 1, strings.Count(got, "[DONE]"), "expected existing done marker to be preserved without duplication, got %q", got)
}

func TestEnsureResponsesDone_PreservesSplitDoneMarker(t *testing.T) {
	stream := &chunkedReadCloser{
		chunks: [][]byte{
			[]byte("event: response.completed\ndata: {\"type\":\"response.completed\"}\n\ndata: [DO"),
			[]byte("NE]\n\n"),
		},
	}

	data, err := io.ReadAll(EnsureResponsesDone(stream))
	require.NoError(t, err)

	got := string(data)
	want := "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\ndata: [DONE]\n\n"
	require.Equal(t, want, got)
	require.Equal(t, 1, strings.Count(got, "[DONE]"), "expected exactly one done marker, got %q", got)
}

func TestEnsureResponsesDone_DoesNotMaskIncompleteStream(t *testing.T) {
	stream := io.NopCloser(strings.NewReader("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hel\"}\n\n"))

	data, err := io.ReadAll(EnsureResponsesDone(stream))
	require.NoError(t, err)

	got := string(data)
	require.NotContains(t, got, "[DONE]", "incomplete stream should remain incomplete")
}

func TestEnsureResponsesDone_PreservesEOFTerminatedDoneMarker(t *testing.T) {
	stream := io.NopCloser(strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\"}\n\ndata: [DONE]\n"))

	data, err := io.ReadAll(EnsureResponsesDone(stream))
	require.NoError(t, err)

	got := string(data)
	want := "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\ndata: [DONE]\n"
	require.Equal(t, want, got)
	require.Equal(t, 1, strings.Count(got, "[DONE]"), "expected exactly one done marker, got %q", got)
}

func TestEnsureResponsesDone_CompletesPartialDonePrefixWithoutDuplication(t *testing.T) {
	stream := &chunkedReadCloser{
		chunks: [][]byte{
			[]byte("event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"),
			[]byte("data: [DO"),
		},
	}

	data, err := io.ReadAll(EnsureResponsesDone(stream))
	require.NoError(t, err)

	got := string(data)
	want := "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\ndata: [DONE]\n\n"
	require.Equal(t, want, got)
}

func TestEnsureResponsesDone_IgnoresDoneSubstringInsideJSONPayload(t *testing.T) {
	stream := io.NopCloser(strings.NewReader(
		"event: response.output_text.delta\n" +
			"data: {\"type\":\"response.output_text.delta\",\"delta\":\"data: [DONE]\"}\n\n" +
			"event: response.completed\n" +
			"data: {\"type\":\"response.completed\"}\n",
	))

	data, err := io.ReadAll(EnsureResponsesDone(stream))
	require.NoError(t, err)

	got := string(data)
	require.Contains(t, got, "\"delta\":\"data: [DONE]\"")
	require.True(t, strings.HasSuffix(got, "\n\ndata: [DONE]\n\n"), "expected a real terminal done event at EOF, got %q", got)
}

// TestEnsureResponsesDone_DataLineSpacing covers both SSE spellings of a data
// line: every stream must end with exactly one terminal marker.
func TestEnsureResponsesDone_DataLineSpacing(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "completed event with a space gets a done marker",
			in:   "data: {\"type\":\"response.completed\"}\n\n",
			want: "data: {\"type\":\"response.completed\"}\n\ndata: [DONE]\n\n",
		},
		{
			name: "completed event without a space gets a done marker",
			in:   "data:{\"type\":\"response.completed\"}\n\n",
			want: "data:{\"type\":\"response.completed\"}\n\ndata: [DONE]\n\n",
		},
		{
			name: "done marker without a space is not duplicated",
			in:   "data:{\"type\":\"response.completed\"}\n\ndata:[DONE]\n\n",
			want: "data:{\"type\":\"response.completed\"}\n\ndata:[DONE]\n\n",
		},
		{
			name: "truncated done marker without a space is completed",
			in:   "data:{\"type\":\"response.completed\"}\n\ndata:[DO",
			want: "data:{\"type\":\"response.completed\"}\n\ndata:[DONE]\n\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := io.ReadAll(EnsureResponsesDone(io.NopCloser(strings.NewReader(tt.in))))
			require.NoError(t, err)
			require.Equal(t, tt.want, string(data))
		})
	}
}

func TestEnsureResponsesDone_RequiresValidTerminalEvent(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantDone bool
	}{
		{name: "truncated JSON", body: "data: {\"type\":\"response.completed\",\"response\":"},
		{name: "malformed JSON with event separator", body: "data: {\"type\":\"response.completed\",\"response\":\n\n"},
		{name: "nested type", body: "data: {\"type\":\"response.created\",\"response\":{\"metadata\":{\"type\":\"response.completed\"}}}\n\n"},
		{name: "spaces around colon", body: "data: {\"type\" : \"response.completed\", \"response\": {}}\n\n", wantDone: true},
		{name: "escaped JSON type", body: "data: {\"type\":\"response.\\u0064one\"}\n\n", wantDone: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := io.ReadAll(EnsureResponsesDone(io.NopCloser(strings.NewReader(tt.body))))
			require.NoError(t, err)
			want := tt.body
			if tt.wantDone {
				want += "data: [DONE]\n\n"
			}
			require.Equal(t, want, string(data))
		})
	}
}

func TestEnsureResponsesDone_AssembledTerminalEvent(t *testing.T) {
	tests := []struct {
		name, body, suffix string
	}{
		{"multiline", "event: response.completed\ndata: {\"type\":\"response.completed\",\ndata: \"response\":{}}\n\n", "data: [DONE]\n\n"},
		{"multiline CRLF", "event: response.completed\r\ndata: {\"type\":\"response.completed\",\r\ndata: \"response\":{}}\r\n\r\n", "data: [DONE]\n\n"},
		{"multiline with existing DONE", "data: {\"type\":\"response.completed\",\ndata: \"response\":{}}\n\ndata: [DONE]\n\n", ""},
		{"multiline with partial DONE", "data: {\"type\":\"response.completed\",\ndata: \"response\":{}}\n\ndata: [DO", "NE]\n\n"},
		{"multiline EOF", "data: {\"type\":\"response.completed\",\ndata: \"response\":{}}", "\n\ndata: [DONE]\n\n"},
		{"multiline EOF newline", "data: {\"type\":\"response.completed\",\ndata: \"response\":{}}\n", "\ndata: [DONE]\n\n"},
		{"JSON followed by invalid data field", "data: {\"type\":\"response.completed\"}\ndata: invalid\n\n", ""},
		{"truncated multiline", "data: {\"type\":\"response.completed\",\ndata: \"response\":\n\n", ""},
		{"non-JSON Unicode whitespace", "data: \u00a0{\"type\":\"response.completed\"}\n\n", ""},
		{"non-JSON control whitespace", "data: {\"type\":\"response.completed\"}\v\n\n", ""},
		{"valid JSON whitespace", "data: \t{\"type\":\"response.completed\"} \t\n\n", "data: [DONE]\n\n"},
		{"empty data then JSON", "data:\ndata: {\"type\":\"response.completed\"}\n\n", "data: [DONE]\n\n"},
		{"comment inside multiline terminal event", "data: {\"type\":\"response.completed\",\n: heartbeat\ndata: \"response\":{}}\n\n", "data: [DONE]\n\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream := EnsureResponsesDone(io.NopCloser(strings.NewReader(tt.body)))
			defer func() { _ = stream.Close() }()
			var out strings.Builder
			_, err := io.CopyBuffer(&out, stream, make([]byte, 3))
			require.NoError(t, err)
			require.Equal(t, tt.body+tt.suffix, out.String())
		})
	}
}

func TestEnsureResponsesDone_DoesNotReuseFinalDataFieldAtEOF(t *testing.T) {
	body := "data: {\"type\":\ndata: \"response.completed\",\"response\":{\ndata: }"
	stream := EnsureResponsesDone(io.NopCloser(iotest.DataErrReader(strings.NewReader(body))))
	got, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.Equal(t, body, string(got))
}

func TestEnsureResponsesDone_OversizedEventData(t *testing.T) {
	wrapper := &responsesDoneWrapper{eventData: make([]byte, streaming.MaxObservedEventBytes-1), eventHasData: true}
	// The separator and payload would exceed the established SSE event limit.
	wrapper.appendEventData([]byte("x"))
	require.Empty(t, wrapper.eventData)
	wrapper.processLine(nil)
	// The next event is independent and can still complete.
	wrapper.processLine([]byte("data: {\"type\":\"response.completed\"}"))
	wrapper.processLine(nil)
	require.Equal(t, responsesDoneMarker, wrapper.synthesizeDoneSuffix())
}

func TestEnsureResponsesDone_OversizedEventPassesThrough(t *testing.T) {
	// A syntactically valid terminal event whose assembled data exceeds the
	// shared limit. Forward it byte-for-byte without inventing a marker.
	prefix := "data: {\"type\":\"response.completed\",\n"
	line := "data: " + strings.Repeat(" ", 1<<20) + "\n"
	suffix := "data: \"response\":{}}\n\n"
	readers := []io.Reader{strings.NewReader(prefix)}
	for range 65 {
		readers = append(readers, strings.NewReader(line))
	}
	readers = append(readers, strings.NewReader(suffix))
	stream := EnsureResponsesDone(io.NopCloser(io.MultiReader(readers...)))
	// Verify the exact byte stream without retaining two 65 MiB copies.
	wantHash := sha256.New()
	_, _ = io.WriteString(wantHash, prefix)
	for range 65 {
		_, _ = io.WriteString(wantHash, line)
	}
	_, _ = io.WriteString(wantHash, suffix)
	gotHash := sha256.New()
	n, err := io.Copy(gotHash, stream)
	require.NoError(t, err)
	require.Equal(t, int64(len(prefix)+65*len(line)+len(suffix)), n)
	require.Equal(t, wantHash.Sum(nil), gotHash.Sum(nil))
}

func TestEnsureResponsesDone_LargeValidMultilineEvent(t *testing.T) {
	body := "data: {\"type\":\"response.completed\",\ndata: \"response\":{\"output\":\"" + strings.Repeat("a", 128<<10) + "\"}}\n\n"
	stream := EnsureResponsesDone(io.NopCloser(strings.NewReader(body)))
	got, err := io.ReadAll(stream)
	require.NoError(t, err)
	require.Len(t, got, len(body)+len(responsesDoneMarker))
	require.True(t, strings.HasPrefix(string(got), body))
	require.True(t, strings.HasSuffix(string(got), string(responsesDoneMarker)))
}
