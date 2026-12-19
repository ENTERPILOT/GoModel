package session

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
)

func chatSnapshot(headers map[string][]string, body string) *core.RequestSnapshot {
	return core.NewRequestSnapshot(
		"POST", "/v1/chat/completions", nil, nil, headers,
		"application/json", []byte(body), false, "req-1", nil,
	)
}

func newBuiltinDetector(autoDetect bool) *Detector {
	return NewDetector(BuiltinRules(), autoDetect)
}

func TestDetectPrecedence(t *testing.T) {
	body := `{"model":"gpt-4o","session_id":"body-session","messages":[{"role":"user","content":"hi"}]}`
	tests := []struct {
		name    string
		headers map[string][]string
		body    string
		want    string
	}{
		{
			name:    "header beats body field",
			headers: map[string][]string{"X-Session-Id": {"11111111-2222-3333-4444-555555555555"}},
			body:    body,
			want:    "11111111-2222-3333-4444-555555555555",
		},
		{
			name: "claude code session header",
			headers: map[string][]string{
				"X-Claude-Code-Session-Id": {"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"},
			},
			body: body,
			want: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		},
		{
			name: "opencode zen session header",
			headers: map[string][]string{
				"X-Opencode-Session": {"ses_0123456789abcdef"},
			},
			body: body,
			want: "ses_0123456789abcdef",
		},
		{
			name: "codex session-id header",
			headers: map[string][]string{
				"Session-Id": {"99999999-8888-7777-6666-555555555555"},
			},
			body: body,
			want: "99999999-8888-7777-6666-555555555555",
		},
		{
			name: "body field beats auto detection",
			body: body,
			want: "body-session",
		},
		{
			name: "header value with control characters falls through to body",
			headers: map[string][]string{
				"X-Session-Id": {"bad\r\nvalue"},
			},
			body: body,
			want: "body-session",
		},
		{
			name: "oversized header value falls through to body",
			headers: map[string][]string{
				"X-Session-Id": {strings.Repeat("x", 300)},
			},
			body: body,
			want: "body-session",
		},
	}
	detector := newBuiltinDetector(true)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := detector.Detect(chatSnapshot(tt.headers, tt.body), "")
			require.Equal(t, tt.want, got)
		})
	}
}

func TestDetectBodySignals(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "anthropic metadata user_id json object format",
			body: `{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"{\"device_id\":\"abc\",\"session_id\":\"12345678-1234-1234-1234-123456789012\"}"}}`,
			want: "12345678-1234-1234-1234-123456789012",
		},
		{
			name: "anthropic metadata user_id legacy format",
			body: `{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"user_deadbeef_account_x_session_87654321-4321-4321-4321-210987654321"}}`,
			want: "87654321-4321-4321-4321-210987654321",
		},
		{
			name: "litellm session id body field",
			body: `{"model":"gpt-4o","litellm_session_id":"lls-1","messages":[{"role":"user","content":"hi"}]}`,
			want: "lls-1",
		},
		{
			name: "prompt cache key",
			body: `{"model":"gpt-4o","prompt_cache_key":"thread-42","messages":[{"role":"user","content":"hi"}]}`,
			want: "thread-42",
		},
		{
			name: "responses conversation string",
			body: `{"model":"gpt-4o","conversation":"conv_123","input":"hi"}`,
			want: "conv_123",
		},
		{
			name: "responses conversation object",
			body: `{"model":"gpt-4o","conversation":{"id":"conv_456"},"input":"hi"}`,
			want: "conv_456",
		},
	}
	detector := newBuiltinDetector(false)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := detector.Detect(chatSnapshot(nil, tt.body), "")
			require.Equal(t, tt.want, got)
		})
	}
}

func TestDetectMetadataWithoutSessionFallsThrough(t *testing.T) {
	// A metadata.user_id with no embedded session uuid must not become a
	// session id itself (it is a per-install value).
	body := `{"model":"claude-sonnet-5","messages":[{"role":"user","content":"hi"}],"metadata":{"user_id":"user_deadbeef"}}`
	got := newBuiltinDetector(false).Detect(chatSnapshot(nil, body), "")
	require.Empty(t, got)
}

func TestDetectUserPathScoping(t *testing.T) {
	detector := newBuiltinDetector(true)

	uuidHeaders := map[string][]string{"X-Session-Id": {"11111111-2222-3333-4444-555555555555"}}
	scopedUUID := detector.Detect(chatSnapshot(uuidHeaders, `{}`), "team/app")
	require.True(t, strings.HasPrefix(scopedUUID, "scoped-"), "uuid-shaped client id must be user-path scoped, got %q", scopedUUID)
	other := detector.Detect(chatSnapshot(uuidHeaders, `{}`), "team/other")
	require.NotEqual(t, scopedUUID, other)

	weakHeaders := map[string][]string{"Agent-Session-Id": {"20260727_3"}}
	scoped := detector.Detect(chatSnapshot(weakHeaders, `{}`), "team/app")
	require.True(t, strings.HasPrefix(scoped, "scoped-"), "weak id must be user-path scoped, got %q", scoped)
	again := detector.Detect(chatSnapshot(weakHeaders, `{}`), "team/app")
	require.Equal(t, scoped, again)
	other = // Hash scoping (with the \x00 separator plus cleanSessionID's control-char
		// rejection) is unambiguous: no path/id split can forge another tenant's
		// id the way plain "path|id" concatenation could.
		detector.Detect(chatSnapshot(weakHeaders, `{}`), "team/other")
	require.NotEqual(t, scoped, other)
	got := detector.Detect(chatSnapshot(weakHeaders, `{}`), "")
	require.Equal(t, "20260727_3", got)
	got = detector.Detect(chatSnapshot(uuidHeaders, `{}`), "")
	require.Equal(t, "11111111-2222-3333-4444-555555555555", got)
}

func TestDetectAutoStability(t *testing.T) {
	detector := newBuiltinDetector(true)
	first := `{"model":"gpt-4o","messages":[{"role":"user","content":"open the pod bay doors"}]}`
	second := `{"model":"gpt-4o","messages":[{"role":"user","content":"open the pod bay doors"},{"role":"assistant","content":"no"},{"role":"user","content":"please"}]}`
	other := `{"model":"gpt-4o","messages":[{"role":"user","content":"different opener"}]}`

	idFirst := detector.Detect(chatSnapshot(nil, first), "")
	idSecond := detector.Detect(chatSnapshot(nil, second), "")
	idOther := detector.Detect(chatSnapshot(nil, other), "")

	require.NotEmpty(t, idFirst)
	require.True(t, strings.HasPrefix(idFirst, "auto-"))
	require.Equal(t, idSecond, idFirst)
	require.NotEqual(t, idOther, idFirst)
	scoped := detector.Detect(chatSnapshot(nil, first), "team")
	require.NotEqual(t, idFirst, scoped)
}

func TestDetectAutoCanonicalizesStablePrefixJSON(t *testing.T) {
	detector := newBuiltinDetector(true)
	first := `{
		"model":"gpt-4o",
		"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object","properties":{"path":{"type":"string"},"line":{"type":"integer"}}}}}],
		"messages":[{"role":"user","content":[{"type":"text","text":"open\u0020file"}]}]
	}`
	reordered := `{"messages":[{"content":[{"text":"open file","type":"text"}],"role":"user"}],"tools":[{"function":{"parameters":{"properties":{"line":{"type":"integer"},"path":{"type":"string"}},"type":"object"},"name":"read"},"type":"function"}],"model":"gpt-4o"}`

	idFirst := detector.Detect(chatSnapshot(nil, first), "team")
	idReordered := detector.Detect(chatSnapshot(nil, reordered), "team")
	require.NotEmpty(t, idFirst)
	require.Equal(t, idReordered, idFirst)
}

func TestCanonicalSegmentFallsBackToExactRawJSON(t *testing.T) {
	for _, raw := range []string{
		`{"unterminated":`,
		`{"first":1}{"second":2}`,
		// Stray closing brackets: Decoder.More treats these as end of input,
		// so the trailing-data guard must decode to io.EOF to catch them.
		`1]`,
		`1}`,
	} {
		result := gjson.Result{Type: gjson.JSON, Raw: raw}
		got := string(canonicalSegment(result))
		assert.Equal(t, raw, got)
	}
}

func TestDetectAutoPreservesArrayOrderAndValues(t *testing.T) {
	detector := newBuiltinDetector(true)
	base := `{"model":"gpt-4o","tools":[{"type":"function","function":{"name":"first"}},{"type":"function","function":{"name":"second"}}],"messages":[{"role":"user","content":"hello"}]}`
	reorderedTools := `{"model":"gpt-4o","tools":[{"type":"function","function":{"name":"second"}},{"type":"function","function":{"name":"first"}}],"messages":[{"role":"user","content":"hello"}]}`
	changedValue := `{"model":"gpt-4o","tools":[{"type":"function","function":{"name":"first"}},{"type":"function","function":{"name":"second"}}],"messages":[{"role":"user","content":"hello!"}]}`

	id := detector.Detect(chatSnapshot(nil, base), "")
	require.NotEqual(t, detector.Detect(chatSnapshot(nil, reorderedTools), ""), id)
	require.NotEqual(t, detector.Detect(chatSnapshot(nil, changedValue), ""), id)
}

func TestDetectAutoSystemPromptShape(t *testing.T) {
	detector := newBuiltinDetector(true)
	first := `{"model":"gpt-4o","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"opener A"}]}`
	followUp := `{"model":"gpt-4o","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"opener A"},{"role":"assistant","content":"ok"},{"role":"user","content":"more"}]}`
	sibling := `{"model":"gpt-4o","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"opener B"}]}`

	idFirst := detector.Detect(chatSnapshot(nil, first), "")
	require.Equal(t, detector.Detect(chatSnapshot(nil, followUp), ""), idFirst)
	require.NotEqual(t, detector.Detect(chatSnapshot(nil, sibling), ""), idFirst)
}

func TestDetectAutoResponsesStringInput(t *testing.T) {
	snapshot := core.NewRequestSnapshot(
		"POST", "/v1/responses", nil, nil, nil,
		"application/json", []byte(`{"model":"gpt-4o","input":"hello"}`), false, "req-1", nil,
	)
	got := newBuiltinDetector(true).Detect(snapshot, "")
	require.True(t, strings.HasPrefix(got, "auto-"), "Detect() = %q, want auto- prefix", got)
}

func TestDetectAutoSkipsNonConversationEndpoints(t *testing.T) {
	snapshot := core.NewRequestSnapshot(
		"POST", "/v1/embeddings", nil, nil, nil,
		"application/json", []byte(`{"model":"text-embedding-3-small","input":"hi"}`), false, "req-1", nil,
	)
	got := newBuiltinDetector(true).Detect(snapshot, "")
	require.Empty(t, got)
}

func TestDetectBodyNotCaptured(t *testing.T) {
	snapshot := core.NewRequestSnapshot(
		"POST", "/v1/chat/completions", nil, nil,
		map[string][]string{"X-Session-Id": {"header-wins"}},
		"application/json", nil, true, "req-1", nil,
	)
	detector := newBuiltinDetector(true)
	got := detector.Detect(snapshot, "")
	require.Equal(t, "header-wins", got)

	snapshot = core.NewRequestSnapshot(
		"POST", "/v1/chat/completions", nil, nil, nil,
		"application/json", nil, true, "req-1", nil,
	)
	got = detector.Detect(snapshot, "")
	require.Empty(t, got)
}

func TestDetectAutoDisabled(t *testing.T) {
	body := `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`
	got := newBuiltinDetector(false).Detect(chatSnapshot(nil, body), "")
	require.Empty(t, got)
}

func TestDetectNilReceiverAndSnapshot(t *testing.T) {
	var detector *Detector
	got := detector.Detect(chatSnapshot(nil, `{}`), "")
	require.Empty(t, got)
	got = newBuiltinDetector(true).Detect(nil, "")
	require.Empty(t, got)
}

func responsesSnapshot(headers map[string][]string, body string) *core.RequestSnapshot {
	return core.NewRequestSnapshot(
		"POST", "/v1/responses", nil, nil, headers,
		"application/json", []byte(body), false, "req-1", nil,
	)
}

func TestDetectChainedInheritsPreviousResponseSession(t *testing.T) {
	const followUp = `{"model":"gpt-4o","previous_response_id":" resp_1 ","input":"and then?"}`
	stored := func(_ context.Context, id string) string {
		if id == "resp_1" {
			return "scoped-stored"
		}
		return ""
	}
	tests := []struct {
		name       string
		snapshot   *core.RequestSnapshot
		autoDetect bool
		previous   PreviousSession
		want       string
		wantAuto   bool
	}{
		{name: "follow-up takes the stored session", snapshot: responsesSnapshot(nil, followUp), autoDetect: true, previous: stored, want: "scoped-stored"},
		{name: "inherits with content detection off", snapshot: responsesSnapshot(nil, followUp), previous: stored, want: "scoped-stored"},
		{
			name:       "header rule wins",
			snapshot:   responsesSnapshot(map[string][]string{"X-Session-Id": {"explicit"}}, followUp),
			autoDetect: true, previous: stored, want: "explicit",
		},
		{
			name:       "body rule wins",
			snapshot:   responsesSnapshot(nil, `{"model":"gpt-4o","prompt_cache_key":"cache-key","previous_response_id":"resp_1","input":"x"}`),
			autoDetect: true, previous: stored, want: "cache-key",
		},
		{
			name:       "unknown response falls back to content",
			snapshot:   responsesSnapshot(nil, `{"model":"gpt-4o","previous_response_id":"resp_other","input":"x"}`),
			autoDetect: true, previous: stored, wantAuto: true,
		},
		{
			name:       "chat completions do not chain",
			snapshot:   chatSnapshot(nil, `{"model":"gpt-4o","previous_response_id":"resp_1","messages":[{"role":"user","content":"x"}]}`),
			autoDetect: true, previous: stored, wantAuto: true,
		},
		{name: "no lookup configured", snapshot: responsesSnapshot(nil, followUp), autoDetect: true, wantAuto: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := newBuiltinDetector(tt.autoDetect).DetectChained(context.Background(), tt.snapshot, "", tt.previous)
			if tt.wantAuto {
				assert.True(t, strings.HasPrefix(got, "auto-"), "DetectChained() = %q, want auto- prefix", got)
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDetectChainedSkipsLookupWithoutPreviousResponse(t *testing.T) {
	previous := func(context.Context, string) string {
		t.Error("lookup called for a request that continues nothing")
		return "scoped-stored"
	}
	bodies := []string{
		`{"model":"gpt-4o","input":"hello"}`,
		`{"model":"gpt-4o","previous_response_id":null,"input":"hello"}`,
		`{"model":"gpt-4o","previous_response_id":" ","input":"hello"}`,
		`{"model":"gpt-4o","previous_response_id":"resp_1","previous_response_id":"resp_2","input":"hello"}`,
	}
	for _, body := range bodies {
		got := newBuiltinDetector(true).DetectChained(context.Background(), responsesSnapshot(nil, body), "", previous)
		assert.True(t, strings.HasPrefix(got, "auto-"), "DetectChained(%s) = %q, want auto- prefix", body, got)
	}
}

func messagesSnapshot(body []byte) *core.RequestSnapshot {
	return core.NewRequestSnapshotWithOwnedMaps(
		"POST", "/v1/messages", nil, nil, nil,
		"application/json", body, false, "req-1", nil,
	)
}

// Clients move the prompt cache marker to the newest message every turn, so
// the opening carries it on the first request only.
func TestDetectAutoIgnoresCacheControl(t *testing.T) {
	tests := []struct {
		name     string
		first    string
		followUp string
	}{
		{
			name:     "marker leaves the first user turn",
			first:    `{"model":"claude","messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`,
			followUp: `{"model":"claude","messages":[{"role":"user","content":[{"type":"text","text":"hi"}]},{"role":"assistant","content":"yo"},{"role":"user","content":[{"type":"text","text":"more","cache_control":{"type":"ephemeral"}}]}]}`,
		},
		{
			name:     "marker ttl changes",
			first:    `{"model":"claude","messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`,
			followUp: `{"model":"claude","messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`,
		},
		{
			name:     "marker moves between system blocks and tools",
			first:    `{"model":"claude","system":[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral"}}],"tools":[{"name":"read"}],"messages":[{"role":"user","content":"hi"}]}`,
			followUp: `{"model":"claude","system":[{"type":"text","text":"be brief"}],"tools":[{"name":"read","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":"hi"}]}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			detector := newBuiltinDetector(true)
			first := detector.Detect(messagesSnapshot([]byte(tt.first)), "team")
			require.True(t, strings.HasPrefix(first, "auto-"), "Detect() = %q, want auto- prefix", first)
			assert.Equal(t, first, detector.Detect(messagesSnapshot([]byte(tt.followUp)), "team"))
		})
	}
}

// A member named cache_control that is not a marker is conversation content:
// here it is a tool argument, and its definition tells two tool sets apart.
func TestDetectAutoKeepsCacheControlThatIsNotAMarker(t *testing.T) {
	body := func(propertyType string) []byte {
		return []byte(`{"model":"claude","tools":[{"name":"configure","input_schema":{"type":"object","properties":{"cache_control":{"type":"` + propertyType + `"}}}}],"messages":[{"role":"user","content":"hi"}]}`)
	}
	detector := newBuiltinDetector(true)
	assert.NotEqual(t, detector.Detect(messagesSnapshot(body("string")), "team"), detector.Detect(messagesSnapshot(body("boolean")), "team"))

	raw := `{"cache_control":{"type":"string"},"nested":{"cache_control":"ephemeral"}}`
	assert.Equal(t, raw, string(canonicalSegment(gjson.Parse(raw))))
	assert.Equal(t, raw, string(canonicalSegmentDecoded([]byte(raw))))
}

func TestCanonicalSegmentDropsCacheControl(t *testing.T) {
	raw := `{"role":"user","cache_control":{"type":"ephemeral"},"content":[{"text":"hi","cache_control":{"type":"ephemeral"},"type":"text"}]}`
	want := `{"content":[{"text":"hi","type":"text"}],"role":"user"}`
	assert.Equal(t, want, string(canonicalSegment(gjson.Parse(raw))))
	assert.Equal(t, want, string(canonicalSegmentDecoded([]byte(raw))))
}

// Detection only reads the request: the bytes forwarded upstream keep their
// cache markers whether the id comes from a body rule or from the content.
func TestDetectLeavesBodyUnchanged(t *testing.T) {
	bodies := []string{
		`{"model":"claude","metadata":{"user_id":"user_abc_account__session_11111111-2222-3333-4444-555555555555"},"system":[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`,
		`{ "model": "claude", "tools": [{"name":"read","cache_control":{"type":"ephemeral"}}], "messages": [{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}] }`,
	}
	for _, body := range bodies {
		sent := []byte(body)
		snapshot := messagesSnapshot(sent)
		require.NotEmpty(t, newBuiltinDetector(true).Detect(snapshot, "team"))
		assert.Equal(t, body, string(sent))
		assert.Equal(t, body, string(snapshot.CapturedBodyView()))
	}
}

// TestDetectSkipsDoNotPassHeaders proves a header an operator marked
// do-not-pass never contributes a session id: detection must not
// re-enter a stripped value that forwarding will refuse to send.
func TestDetectSkipsDoNotPassHeaders(t *testing.T) {
	detector := newBuiltinDetector(true)
	snapshot := chatSnapshot(map[string][]string{
		"X-Session-Id": {"stripped-id"},
	}, `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`)

	strip := map[string]struct{}{"X-Session-Id": {}}
	ctx := core.WithTaggingStripHeaders(context.Background(), strip)
	got := detector.DetectChained(ctx, snapshot, "", nil)
	assert.NotEqual(t, "stripped-id", got, "do-not-pass session header must not be detected")
	assert.NotEmpty(t, got, "detection falls through to content auto-detect, not the stripped value")

	// Without the strip mark the same header still wins (precedence kept).
	assert.Equal(t, "stripped-id", detector.DetectChained(context.Background(), snapshot, "", nil))
}
