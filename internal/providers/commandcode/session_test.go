package commandcode

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
	"github.com/enterpilot/gomodel/internal/version"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// headerServer records every request and answers with a minimal chat
// completion (or SSE stream) so both endpoint dialects succeed.
func headerServer(t *testing.T) (*httptest.Server, *providertest.Capture) {
	t.Helper()
	return providertest.Server(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/messages" {
			_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","created":1,"model":"z-ai/glm-5.3-flash","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`))
	})
}

func snapshotContext(ctx context.Context, headers map[string][]string) context.Context {
	snapshot := core.NewRequestSnapshot(http.MethodPost, "/v1/chat/completions", nil, nil, headers, "application/json", nil, false, "req-1", nil)
	return core.WithRequestSnapshot(ctx, snapshot)
}

func chatRequest(model string) *core.ChatRequest {
	return &core.ChatRequest{Model: model, Messages: []core.Message{{Role: "user", Content: "hi"}}}
}

func TestRequestHeaders_DetectedSessionForwarded(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "session-123")

	for _, model := range []string{"z-ai/glm-5.3-flash", "claude-sonnet-5-5"} {
		t.Run(model, func(t *testing.T) {
			_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest(model))
			require.NoError(t, err)

			got := capture.Last(t).Header
			assert.Equal(t, "session-123", got.Get(sessionHeader))
			assert.Equal(t, "gomodel/"+version.Version, got.Get("User-Agent"))
			assert.NotContains(t, got, http.CanonicalHeaderKey(zdrHeader), "ZDR stays off by default")
		})
	}
}

func TestRequestHeaders_StreamCarriesSession(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "session-stream")

	body, err := newTestProvider(server.URL, server.Client()).StreamChatCompletion(ctx, chatRequest("z-ai/glm-5.3-flash"))
	require.NoError(t, err)

	_, _ = io.ReadAll(body)
	_ = body.Close()
	assert.Equal(t, "session-stream", capture.Last(t).Header.Get(sessionHeader))
}

func TestRequestHeaders_InboundSessionWins(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "scoped-detected")
	ctx = snapshotContext(ctx, map[string][]string{
		"CommandCode-Session-Id": {"cc_client"},
	})
	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest("z-ai/glm-5.3-flash"))
	require.NoError(t, err)

	got := capture.Last(t).Header
	assert.Equal(t, "cc_client", got.Get(sessionHeader))
}

// TestRequestHeaders_FallbackSessionHeaders proves every documented
// fallback header name is forwarded under CommandCode-Session-Id.
func TestRequestHeaders_FallbackSessionHeaders(t *testing.T) {
	for _, name := range fallbackSessionHeaders {
		t.Run(name, func(t *testing.T) {
			server, capture := headerServer(t)
			ctx := snapshotContext(context.Background(), map[string][]string{name: {"fb_value"}})
			_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest("z-ai/glm-5.3-flash"))
			require.NoError(t, err)
			assert.Equal(t, "fb_value", capture.Last(t).Header.Get(sessionHeader))
		})
	}
}

func TestRequestHeaders_NoSessionSendsNoSessionHeader(t *testing.T) {
	server, capture := headerServer(t)
	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(context.Background(), chatRequest("z-ai/glm-5.3-flash"))
	require.NoError(t, err)

	got := capture.Last(t).Header
	assert.NotContains(t, got, http.CanonicalHeaderKey(sessionHeader), "%s should be absent without a session", sessionHeader)
}

func TestRequestHeaders_Disabled(t *testing.T) {
	t.Setenv(sessionHeaderEnvVar, "false")
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "session-123")
	ctx = snapshotContext(ctx, map[string][]string{"CommandCode-Session-Id": {"cc_client"}})

	for _, model := range []string{"z-ai/glm-5.3-flash", "claude-sonnet-5-5"} {
		t.Run(model, func(t *testing.T) {
			_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest(model))
			require.NoError(t, err)

			got := capture.Last(t).Header
			assert.NotContains(t, got, http.CanonicalHeaderKey(sessionHeader), "%s should be absent when disabled", sessionHeader)
			assert.Equal(t, "gomodel/"+version.Version, got.Get("User-Agent"), "identification is not gated")
		})
	}
}

func TestRequestHeaders_ZDREnabledByEnv(t *testing.T) {
	t.Setenv(zdrEnvVar, "1")
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "session-zdr")

	for _, model := range []string{"z-ai/glm-5.3-flash", "claude-sonnet-5-5"} {
		t.Run(model, func(t *testing.T) {
			_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest(model))
			require.NoError(t, err)
			assert.Equal(t, "1", capture.Last(t).Header.Get(zdrHeader))
		})
	}
}

// TestRequestHeaders_ClientZDROptOutWins proves an explicit inbound
// x-cmd-zdr: 0 survives the instance toggle: the gateway sends no ZDR
// header rather than forcing one the caller opted out of.
func TestRequestHeaders_ClientZDROptOutWins(t *testing.T) {
	t.Setenv(zdrEnvVar, "1")
	server, capture := headerServer(t)
	ctx := snapshotContext(context.Background(), map[string][]string{"X-Cmd-Zdr": {"0"}})

	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest("z-ai/glm-5.3-flash"))
	require.NoError(t, err)
	assert.Empty(t, capture.Last(t).Header.Get(zdrHeader), "explicit opt-out must not be overridden by the toggle")
}

// TestRequestHeaders_ZDRMultiValueOptOutWins proves the typed path
// honours a falsey value anywhere in the inbound list, matching the
// passthrough merge: ["1","off"] opts out instead of forcing "1".
func TestRequestHeaders_ZDRMultiValueOptOutWins(t *testing.T) {
	t.Setenv(zdrEnvVar, "1")
	server, capture := headerServer(t)
	ctx := snapshotContext(context.Background(), map[string][]string{"X-Cmd-Zdr": {"1", "off"}})

	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest("z-ai/glm-5.3-flash"))
	require.NoError(t, err)
	assert.Empty(t, capture.Last(t).Header.Get(zdrHeader),
		"a falsey value anywhere in the inbound list opts out on the typed path too")
}

func TestNew_FactoryConstructorWiresHeadersOnBothPaths(t *testing.T) {
	// Pin the env-driven defaults so an inherited override cannot disable
	// the header or reroute the /messages model through /chat/completions.
	t.Setenv(sessionHeaderEnvVar, "")
	t.Setenv(messagesModelsEnvVar, "claude-sonnet-5-5")
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "session-factory")
	provider := New(providers.ProviderConfig{APIKey: "sk-commandcode", BaseURL: server.URL}, providers.ProviderOptions{})

	tests := []struct {
		model    string
		wantPath string
	}{
		{model: "z-ai/glm-5.3-flash", wantPath: "/chat/completions"},
		{model: "claude-sonnet-5-5", wantPath: "/messages"},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			_, err := provider.ChatCompletion(ctx, chatRequest(tt.model))
			require.NoError(t, err)

			got := capture.Last(t)
			assert.Equal(t, tt.wantPath, got.Path)
			assert.Equal(t, "session-factory", got.Header.Get(sessionHeader))
		})
	}
}

// TestPassthrough_UnsafeSessionValueFallsBack proves a caller session
// value with line breaks never reaches the wire raw; the gateway
// default stands in instead.
func TestPassthrough_UnsafeSessionValueFallsBack(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "gw-safe-session")

	resp, err := newTestProvider(server.URL, server.Client()).Passthrough(ctx, &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "chat/completions",
		Body:     io.NopCloser(strings.NewReader(`{"model":"z-ai/glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`)),
		Headers:  http.Header{"Content-Type": {"application/json"}, sessionHeader: {"bad\r\nvalue"}},
	})
	require.NoError(t, err)

	_ = resp.Body.Close()
	assert.Equal(t, "gw-safe-session", capture.Last(t).Header.Get(sessionHeader),
		"an unsafe caller session value must fall back to the gateway default")
}

func TestPassthrough_FillsMissingHeaders(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "session-pass")

	resp, err := newTestProvider(server.URL, server.Client()).Passthrough(ctx, &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "chat/completions",
		Body:     io.NopCloser(strings.NewReader(`{"model":"z-ai/glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`)),
		Headers:  http.Header{"Content-Type": {"application/json"}, "CommandCode-Session-Id": {"caller-wins"}},
	})
	require.NoError(t, err)

	_ = resp.Body.Close()
	got := capture.Last(t).Header
	assert.Equal(t, "caller-wins", got.Get(sessionHeader))
	assert.Equal(t, "gomodel/"+version.Version, got.Get("User-Agent"))
}

func TestPassthrough_UnderscoreSpellingDoesNotSuppressCanonical(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "session-under")

	// ZDR on so the gateway default exists; header-name comparison is
	// casing-only (like opencodego), so the underscore spelling does
	// not count as the canonical header and the canonical default is
	// still sent alongside it.
	t.Setenv(zdrEnvVar, "1")
	resp, err := newTestProvider(server.URL, server.Client()).Passthrough(ctx, &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "chat/completions",
		Body:     io.NopCloser(strings.NewReader(`{"model":"z-ai/glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`)),
		Headers:  http.Header{"Content-Type": {"application/json"}, "X-Cmd_Zdr": {"0"}},
	})
	require.NoError(t, err)

	_ = resp.Body.Close()
	got := capture.Last(t).Header
	assert.Equal(t, "session-under", got.Get(sessionHeader))
	// Go canonicalizes X-Cmd_Zdr to X-Cmd_zdr on parse; read via Values.
	assert.Equal(t, []string{"0"}, got.Values("X-Cmd_Zdr"), "caller underscore spelling is forwarded as sent")
	assert.Equal(t, []string{"1"}, got.Values(zdrHeader), "canonical ZDR default must not be suppressed by the underscore spelling")
}

// TestPassthrough_DoNotPassRechecked proves the provider drops a
// do-not-pass header itself, even when the caller forgot to filter it.
func TestPassthrough_DoNotPassRechecked(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "session-pass-strip")
	strip := map[string]struct{}{http.CanonicalHeaderKey(sessionHeader): {}}
	ctx = core.WithTaggingStripHeaders(ctx, strip)

	resp, err := newTestProvider(server.URL, server.Client()).Passthrough(ctx, &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "chat/completions",
		Body:     io.NopCloser(strings.NewReader(`{"model":"z-ai/glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`)),
		Headers:  http.Header{"Content-Type": {"application/json"}, sessionHeader: {"should-not-pass"}},
	})
	require.NoError(t, err)

	_ = resp.Body.Close()
	got := capture.Last(t).Header
	assert.NotEqual(t, "should-not-pass", got.Get(sessionHeader),
		"a do-not-pass session header must be dropped at the provider boundary")
}

// TestPassthrough_ZDRMultiValueOptOutNormalised proves the production
// path: with COMMANDCODE_ZDR on, an inbound ["1","off"] passthrough is
// forwarded as the falsey value alone, not verbatim. The snapshot
// carries the same inbound values, so requestHeaders omits the ZDR
// default — without the snapshot the default would be present and
// the pre-fix in-loop branch would already normalise.
func TestPassthrough_ZDRMultiValueOptOutNormalised(t *testing.T) {
	t.Setenv(zdrEnvVar, "1")
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "session-zdr-multi")
	ctx = snapshotContext(ctx, map[string][]string{zdrHeader: {"1", "off"}})

	resp, err := newTestProvider(server.URL, server.Client()).Passthrough(ctx, &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "chat/completions",
		Body:     io.NopCloser(strings.NewReader(`{"model":"z-ai/glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`)),
		Headers:  http.Header{"Content-Type": {"application/json"}, zdrHeader: {"1", "off"}},
	})
	require.NoError(t, err)

	_ = resp.Body.Close()
	assert.Equal(t, []string{"off"}, capture.Last(t).Header.Values(zdrHeader),
		"the opt-out must normalise on the passthrough production path")
}

// TestPassthrough_ZDROptOutIsSemantic proves the ZDR merge is value-based,
// not presence-based: only an explicit falsey value opts out ("0",
// "false", "no", "off"), while an empty or junk caller value is
// replaced by the configured default. Go trims header OWS on the wire,
// so the spaced case expects the trimmed value back.
func TestPassthrough_ZDROptOutIsSemantic(t *testing.T) {
	for _, tt := range []struct {
		name   string
		values []string
		want   []string
	}{
		{name: "explicit zero opts out", values: []string{"0"}, want: []string{"0"}},
		{name: "false opts out", values: []string{"false"}, want: []string{"false"}},
		{name: "no opts out", values: []string{"no"}, want: []string{"no"}},
		{name: "off opts out", values: []string{"off"}, want: []string{"off"}},
		{name: "falsey case and space insensitive", values: []string{" OFF "}, want: []string{"OFF"}},
		{name: "empty does not suppress", values: []string{""}, want: []string{"1"}},
		{name: "junk does not suppress", values: []string{"banana"}, want: []string{"1"}},
		{name: "one keeps the default", values: []string{"1"}, want: []string{"1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(zdrEnvVar, "1")
			server, capture := headerServer(t)
			ctx := core.WithSessionID(context.Background(), "session-zdr-sem")

			resp, err := newTestProvider(server.URL, server.Client()).Passthrough(ctx, &core.PassthroughRequest{
				Method:   http.MethodPost,
				Endpoint: "chat/completions",
				Body:     io.NopCloser(strings.NewReader(`{"model":"z-ai/glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`)),
				Headers:  http.Header{"Content-Type": {"application/json"}, zdrHeader: tt.values},
			})
			require.NoError(t, err)

			_ = resp.Body.Close()
			assert.Equal(t, tt.want, capture.Last(t).Header.Values(zdrHeader),
				"only an explicit falsey value may suppress the configured ZDR default")
		})
	}
}

// TestWithDefaultHeaders_ZDRCaseVariantsRemoved proves a non-canonical
// caller key is deleted before the canonical default is written, so
// exactly one x-cmd-zdr entry remains with the default value.
func TestWithDefaultHeaders_ZDRCaseVariantsRemoved(t *testing.T) {
	caller := http.Header{}
	caller["x-cmd-zdr"] = []string{"banana"}
	defaults := http.Header{zdrHeader: {"1"}}
	merged := withDefaultHeaders(caller, defaults, true)

	var zdrKeys int
	for key := range merged {
		if strings.EqualFold(key, zdrHeader) {
			zdrKeys++
		}
	}
	assert.Equal(t, 1, zdrKeys, "exactly one canonical ZDR key must remain")
	assert.Equal(t, []string{"1"}, merged.Values(zdrHeader))
}

// TestWithDefaultHeaders_ZDROptOutNormalised proves the opt-out branch
// normalises case-variant keys: only the falsey values survive, under
// the single canonical key, whatever casing the caller used.
func TestWithDefaultHeaders_ZDROptOutNormalised(t *testing.T) {
	caller := http.Header{}
	caller["x-cmd-zdr"] = []string{"off"}
	caller["X-CMD-ZDR"] = []string{"1", "0"}
	defaults := http.Header{zdrHeader: {"1"}}
	merged := withDefaultHeaders(caller, defaults, true)

	var zdrKeys int
	for key := range merged {
		if strings.EqualFold(key, zdrHeader) {
			zdrKeys++
		}
	}
	assert.Equal(t, 1, zdrKeys, "exactly one canonical ZDR key must remain")
	assert.Equal(t, []string{"0", "off"}, merged.Values(zdrHeader),
		"only the falsey caller values survive an opt-out, sorted")
}

// TestWithDefaultHeaders_BlankCallerHeaderCountsAsAbsent proves an empty
// caller slot does not suppress the gateway default.
func TestWithDefaultHeaders_BlankCallerHeaderCountsAsAbsent(t *testing.T) {
	caller := http.Header{}
	caller[sessionHeader] = []string{""}
	defaults := http.Header{sessionHeader: {"gw-session"}}
	merged := withDefaultHeaders(caller, defaults, false)
	assert.Equal(t, []string{"gw-session"}, merged.Values(sessionHeader),
		"a blank caller session header must not suppress the gateway default")
}

// TestWithDefaultHeaders_ZDRNormalisesWithoutDefault proves the
// production shape the direct-default tests missed: with the instance
// toggle on, an inbound opt-out must normalise even when the
// per-request default set carries no x-cmd-zdr (requestHeaders omits
// it exactly then). Junk still collapses to the enforced "1", and
// with the toggle off the caller's values pass through untouched.
func TestWithDefaultHeaders_ZDRNormalisesWithoutDefault(t *testing.T) {
	caller := http.Header{zdrHeader: {"1", "off"}}
	merged := withDefaultHeaders(caller, http.Header{}, true)
	assert.Equal(t, []string{"off"}, merged.Values(zdrHeader),
		"only the falsey value survives, even with no ZDR default present")

	caller = http.Header{zdrHeader: {"banana"}}
	merged = withDefaultHeaders(caller, http.Header{}, true)
	assert.Equal(t, []string{"1"}, merged.Values(zdrHeader),
		"a non-falsey value is replaced by the enforced default")

	caller = http.Header{zdrHeader: {"1", "off"}}
	merged = withDefaultHeaders(caller, http.Header{}, false)
	// The toggle-off path clones the caller's non-canonical key
	// verbatim, so read it back case-insensitively rather than via
	// Values (which canonicalises the lookup key).
	var got []string
	for key, vals := range merged {
		if strings.EqualFold(key, zdrHeader) {
			got = append(got, vals...)
		}
	}
	assert.Equal(t, []string{"1", "off"}, got,
		"with the toggle off the caller's values stand untouched")
}

// TestWithDefaultHeaders_CaseVariantCallerValueNotDuplicated proves a
// winning caller value under a non-canonical key is not duplicated by
// the canonical default.
func TestWithDefaultHeaders_CaseVariantCallerValueNotDuplicated(t *testing.T) {
	caller := http.Header{}
	caller[strings.ToLower(sessionHeader)] = []string{"mine"}
	defaults := http.Header{sessionHeader: {"gw-session"}}
	merged := withDefaultHeaders(caller, defaults, false)

	var keys int
	var values []string
	for key, vals := range merged {
		if strings.EqualFold(key, sessionHeader) {
			keys++
			values = append(values, vals...)
		}
	}
	assert.Equal(t, 1, keys, "exactly one session header entry must remain")
	assert.Equal(t, []string{"mine"}, values, "the caller's value wins alone")
}

func TestWithDefaultHeaders(t *testing.T) {
	defaults := http.Header{"CommandCode-Session-Id": {"gw"}, "User-Agent": {"gomodel/dev"}}
	merged := withDefaultHeaders(nil, defaults, false)
	assert.Equal(t, "gw", merged.Get("CommandCode-Session-Id"))
	assert.Equal(t, "gomodel/dev", merged.Get("User-Agent"), "nil headers should take every default")

	// A non-canonical caller key still counts as present and is not duplicated.
	caller := http.Header{}
	caller[strings.ToLower("CommandCode-Session-Id")] = []string{"mine"}
	merged = withDefaultHeaders(caller, defaults, false)
	var sessionValues []string
	for key, values := range merged {
		if strings.EqualFold(key, "CommandCode-Session-Id") {
			sessionValues = append(sessionValues, values...)
		}
	}
	assert.Equal(t, []string{"mine"}, sessionValues, "caller value should win without duplication")
	assert.Equal(t, "gomodel/dev", merged.Get("User-Agent"), "missing default should be added")
	assert.Len(t, caller, 1)
}

func TestUsableSessionID(t *testing.T) {
	assert.Equal(t, "short", usableSessionID("short"))
	assert.Empty(t, usableSessionID(strings.Repeat("a", maxSessionIDLen+1)))
	assert.Equal(t, strings.Repeat("a", maxSessionIDLen), usableSessionID(strings.Repeat("a", maxSessionIDLen)))
	assert.Empty(t, usableSessionID("bad	value"), "control characters are not printable ASCII")
	assert.Empty(t, usableSessionID("bad\x7fvalue"), "DEL is not printable ASCII")
	assert.Empty(t, usableSessionID("séssion"), "non-ASCII is not printable ASCII")
}

// TestRequestHeaders_StrippedSessionNotResurrected proves a session
// header an operator marked do-not-pass cannot reappear upstream via
// the detector's context fallback.
func TestRequestHeaders_StrippedSessionNotResurrected(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "raw-stripped-value")
	ctx = snapshotContext(ctx, map[string][]string{"X-Session-Id": {"raw-stripped-value"}})
	strip := map[string]struct{}{http.CanonicalHeaderKey("X-Session-Id"): {}}
	ctx = core.WithTaggingStripHeaders(ctx, strip)

	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest("z-ai/glm-5.3-flash"))
	require.NoError(t, err)
	assert.NotContains(t, capture.Last(t).Header, http.CanonicalHeaderKey(sessionHeader),
		"a stripped session header must not be resurrected from context")
}

// TestRequestHeaders_StrippedDetectorHeaderNotResurrected proves a
// do-not-pass mark on a detector-only source header (outside Command
// Code's fallback list) also stops the derived id upstream.
func TestRequestHeaders_StrippedDetectorHeaderNotResurrected(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "oc-raw-value")
	ctx = snapshotContext(ctx, map[string][]string{"X-Opencode-Session": {"oc-raw-value"}})
	strip := map[string]struct{}{http.CanonicalHeaderKey("X-Opencode-Session"): {}}
	ctx = core.WithTaggingStripHeaders(ctx, strip)

	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest("z-ai/glm-5.3-flash"))
	require.NoError(t, err)
	assert.NotContains(t, capture.Last(t).Header, http.CanonicalHeaderKey(sessionHeader),
		"a stripped detector header must not resurrect via context")
}

// TestRequestHeaders_UnrelatedStripKeepsDetectedSession proves a
// do-not-pass mark on a header that carries no usable value does not
// suppress a body/auto-derived session id.
func TestRequestHeaders_UnrelatedStripKeepsDetectedSession(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "auto-derived-id")
	strip := map[string]struct{}{http.CanonicalHeaderKey("x-session-affinity"): {}}
	ctx = core.WithTaggingStripHeaders(ctx, strip)

	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest("z-ai/glm-5.3-flash"))
	require.NoError(t, err)
	assert.Equal(t, "auto-derived-id", capture.Last(t).Header.Get(sessionHeader),
		"an unrelated strip must not suppress the detected session")
}

// TestPassthrough_MultiValueSessionFiltersUnsafe proves a later
// unsafe value cannot ride along behind a good first one.
func TestPassthrough_MultiValueSessionFiltersUnsafe(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "gw-safe-session")

	resp, err := newTestProvider(server.URL, server.Client()).Passthrough(ctx, &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "chat/completions",
		Body:     io.NopCloser(strings.NewReader(`{"model":"z-ai/glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`)),
		Headers:  http.Header{"Content-Type": {"application/json"}, sessionHeader: {"good-value", "bad\r\nvalue"}},
	})
	require.NoError(t, err)

	_ = resp.Body.Close()
	assert.Equal(t, []string{"good-value"}, capture.Last(t).Header.Values(sessionHeader),
		"only usable session values may reach the wire")
}

// TestRequestHeaders_OversizedInboundSessionFallsThrough proves an
// over-256-char inbound session header is dropped and the detected
// session stands in, instead of producing an upstream 400.
func TestRequestHeaders_OversizedInboundSessionFallsThrough(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "detected-fallback")
	ctx = snapshotContext(ctx, map[string][]string{
		"CommandCode-Session-Id": {strings.Repeat("x", 300)},
	})
	_, err := newTestProvider(server.URL, server.Client()).ChatCompletion(ctx, chatRequest("z-ai/glm-5.3-flash"))
	require.NoError(t, err)
	assert.Equal(t, "detected-fallback", capture.Last(t).Header.Get(sessionHeader))
}

func TestInboundHeader_RejectsLineBreaks(t *testing.T) {
	ctx := snapshotContext(context.Background(), map[string][]string{
		"CommandCode-Session-Id": {"bad\r\nvalue", "  good  "},
	})
	assert.Equal(t, "good", inboundHeader(ctx, sessionHeader))
	assert.Empty(t, inboundHeader(context.Background(), sessionHeader))
}

func TestInboundHeader_SkipsUnusableAndDoNotPass(t *testing.T) {
	// An overlong first value must not shadow a later usable duplicate.
	ctx := snapshotContext(context.Background(), map[string][]string{
		"CommandCode-Session-Id": {strings.Repeat("x", maxSessionIDLen+1), "usable"},
	})
	assert.Equal(t, "usable", inboundHeader(ctx, sessionHeader))

	// A header an operator marked do-not-pass is never read back upstream.
	strip := map[string]struct{}{http.CanonicalHeaderKey(sessionHeader): {}}
	ctx = core.WithTaggingStripHeaders(ctx, strip)
	assert.Empty(t, inboundHeader(ctx, sessionHeader))
}

func TestLoadEnvToggles(t *testing.T) {
	sessionTests := []struct {
		name  string
		value string
		unset bool
		want  bool
	}{
		{name: "unset defaults on", unset: true, want: true},
		{name: "empty defaults on", value: "  ", want: true},
		{name: "false", value: "false", want: false},
		{name: "zero", value: "0", want: false},
		{name: "true", value: "true", want: true},
		{name: "garbage defaults on", value: "maybe", want: true},
	}
	for _, tt := range sessionTests {
		t.Run("session/"+tt.name, func(t *testing.T) {
			if tt.unset {
				t.Setenv(sessionHeaderEnvVar, "") // registers cleanup, then unset for real
				_ = os.Unsetenv(sessionHeaderEnvVar)
			} else {
				t.Setenv(sessionHeaderEnvVar, tt.value)
			}
			assert.Equal(t, tt.want, loadSessionHeaderEnabled())
		})
	}

	zdrTests := []struct {
		name  string
		value string
		unset bool
		want  bool
	}{
		{name: "unset defaults off", unset: true, want: false},
		{name: "empty defaults off", value: "  ", want: false},
		{name: "one", value: "1", want: true},
		{name: "true", value: "true", want: true},
		{name: "zero", value: "0", want: false},
		{name: "garbage defaults off", value: "maybe", want: false},
	}
	for _, tt := range zdrTests {
		t.Run("zdr/"+tt.name, func(t *testing.T) {
			if tt.unset {
				t.Setenv(zdrEnvVar, "") // registers cleanup, then unset for real
				_ = os.Unsetenv(zdrEnvVar)
			} else {
				t.Setenv(zdrEnvVar, tt.value)
			}
			assert.Equal(t, tt.want, loadZDREnabled())
		})
	}
}

func TestUsesMessagesEndpoint(t *testing.T) {
	for endpoint, want := range map[string]bool{
		"messages":              true,
		"/messages?beta=true":   true,
		"messages/count_tokens": true,
		"chat/completions":      false,
		"responses":             false,
		"other/messages":        false,
		"messages-other":        false,
		"v1/messages":           false,
		"":                      false,
	} {
		t.Run(endpoint, func(t *testing.T) {
			assert.Equal(t, want, usesMessagesEndpoint(endpoint))
		})
	}
}

func TestPassthrough_MessagesUsesAnthropicAuthentication(t *testing.T) {
	server, capture := headerServer(t)
	ctx := core.WithSessionID(context.Background(), "session-messages")

	resp, err := newTestProvider(server.URL, server.Client()).Passthrough(ctx, &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "messages?beta=true",
		Body:     io.NopCloser(strings.NewReader(`{"model":"claude-sonnet-5-5","max_tokens":32,"messages":[]}`)),
		Headers: http.Header{
			"Content-Type":  {"application/json"},
			"Authorization": {"Bearer caller-supplied"},
			"X-Api-Key":     {"caller-supplied"},
			"X_Api_Key":     {"caller-supplied"},
			"Cookie":        {"session=caller-supplied"},
		},
	})
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	req := capture.Last(t)
	assert.Equal(t, "/messages", req.Path)
	assert.Equal(t, "true", req.Query.Get("beta"))
	assert.Equal(t, "sk-commandcode", req.Header.Get("x-api-key"))
	assert.Empty(t, req.Header.Get("Authorization"))
	assert.Empty(t, req.Header.Get("X_Api_Key"))
	assert.Empty(t, req.Header.Get("Cookie"))
	assert.NotEmpty(t, req.Header.Get("anthropic-version"))
	assert.Equal(t, "session-messages", req.Header.Get(sessionHeader))
}

func TestPassthrough_MessagesWithoutHeaderHookUsesAnthropicAuthentication(t *testing.T) {
	server, capture := headerServer(t)
	p := newTestProvider(server.URL, server.Client())
	p.headers = nil

	resp, err := p.Passthrough(context.Background(), &core.PassthroughRequest{
		Method:   http.MethodPost,
		Endpoint: "messages",
		Body:     io.NopCloser(strings.NewReader(`{"model":"claude-sonnet-5-5","max_tokens":32,"messages":[]}`)),
		Headers:  http.Header{"Content-Type": {"application/json"}},
	})
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	req := capture.Last(t)
	assert.Equal(t, "/messages", req.Path)
	assert.Equal(t, "sk-commandcode", req.Header.Get("x-api-key"))
	assert.Empty(t, req.Header.Get("Authorization"))
}
