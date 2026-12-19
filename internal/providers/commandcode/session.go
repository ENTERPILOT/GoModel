package commandcode

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/version"
)

const (
	// sessionHeader is the header Command Code requires on every Provider
	// API request from 2026-12-23 (GOAT/Pro/Max plans answer 400
	// session_id_required without one). One stable value per conversation;
	// any printable ASCII text up to 256 characters is accepted.
	sessionHeader = "CommandCode-Session-Id"
	// zdrHeader enforces zero data retention: with it, Command Code routes
	// only to upstreams that store nothing, and answers 422
	// cmd_zdr_no_providers instead of falling back silently.
	zdrHeader = "x-cmd-zdr"
)

// fallbackSessionHeaders are the header names Command Code accepts in
// place of sessionHeader (its documented fallback list). A client that
// already sends one of these — Claude Code, Codex, OpenCode, Pi, … —
// keeps its own value; the gateway forwards it under sessionHeader.
var fallbackSessionHeaders = []string{
	"X-Claude-Code-Session-Id",
	"session-id",
	"session_id",
	"x-session-affinity",
	"x-deepseek-harness-session-id",
	"agent-session-id",
	"x-session-id",
}

// detectorSessionHeaders are the header rules the shared session
// detector can derive an id from that Command Code does not list as
// fallbacks. A do-not-pass mark on one of these must also stop the
// derived value reaching upstream via the context fallback.
var detectorSessionHeaders = []string{
	"X-Opencode-Session",
	"X-Litellm-Session-Id",
	"Helicone-Session-Id",
}

// overlapSessionHeaders are the Command Code fallback names the
// detector also reads as header rules. Only these can feed the
// context fallback; the remaining fallbacks (x-session-affinity,
// x-deepseek-harness-session-id) are provider-direct only, so a
// strip on them must not suppress a detected id.
var overlapSessionHeaders = []string{
	"X-Claude-Code-Session-Id",
	"session-id",
	"session_id",
	"agent-session-id",
	"x-session-id",
}

// sessionHeaderEnvVar toggles forwarding of CommandCode-Session-Id. It
// defaults to enabled; set it to false to leave the header out.
const sessionHeaderEnvVar = "COMMANDCODE_SESSION_HEADER"

// zdrEnvVar enables the x-cmd-zdr: 1 header for this provider instance,
// mirroring Command Code's own CMD_ZDR=1 switch. Defaults to off.
const zdrEnvVar = "COMMANDCODE_ZDR"

// loadEnvBool resolves a boolean env toggle with the given default.
// Unset, empty, or unparsable values keep the default.
func loadEnvBool(name string, def bool) bool {
	raw, configured := os.LookupEnv(name)
	if !configured || strings.TrimSpace(raw) == "" {
		return def
	}
	enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		slog.Warn("invalid Command Code flag; using default",
			"env", name,
			"value", raw,
			"default", def)
		return def
	}
	return enabled
}

// loadSessionHeaderEnabled reports whether CommandCode-Session-Id should
// be sent, honoring COMMANDCODE_SESSION_HEADER.
func loadSessionHeaderEnabled() bool {
	return loadEnvBool(sessionHeaderEnvVar, true)
}

// loadZDREnabled reports whether x-cmd-zdr: 1 should be sent, honoring
// COMMANDCODE_ZDR.
func loadZDREnabled() bool {
	return loadEnvBool(zdrEnvVar, false)
}

// requestHeaders returns the per-request headers Command Code expects from
// a gateway: CommandCode-Session-Id (when enabled and a session is known),
// x-cmd-zdr: 1 (when ZDR is enabled for this instance), and a non-generic
// User-Agent. The same set is applied on the /chat/completions,
// /messages, and passthrough paths.
func requestHeaders(sessionEnabled, zdrEnabled bool) func(context.Context) http.Header {
	userAgent := "gomodel/" + version.Version
	return func(ctx context.Context) http.Header {
		headers := make(http.Header, 3)
		headers.Set("User-Agent", userAgent)
		if sessionEnabled {
			if id := sessionID(ctx); id != "" {
				headers.Set(sessionHeader, id)
			}
		}
		if zdrEnabled {
			// The instance toggle always sets x-cmd-zdr: 1. An explicit
			// falsey inbound value is the documented opt-out ("0",
			// "false", "no", "off" — see zdrIsFalsey) and is respected;
			// any other inbound value is replaced by the enforced "1",
			// matching Command Code's own plugin behaviour of
			// collapsing every spelling into a single enforced header.
			// Multi-value rule: any falsey inbound value opts out,
			// matching the passthrough merge (see zdrValuesOptOut).
			if !zdrValuesOptOut(ctx) {
				headers.Set(zdrHeader, "1")
			}
		}
		return headers
	}
}

// chatRequestHeaders adapts requestHeaders to the ChatRequestHeaders hook
// signature of the OpenAI-compatible provider.
func chatRequestHeaders(fn func(context.Context) http.Header) func(context.Context, *core.ChatRequest) http.Header {
	return func(ctx context.Context, _ *core.ChatRequest) http.Header {
		return fn(ctx)
	}
}

// sessionID resolves the value for CommandCode-Session-Id. A client that
// already speaks Command Code's dialect sends the header (or one of the
// documented fallback headers) and its value is forwarded verbatim;
// otherwise the session id GoModel detected (X-Session-Id, Claude Code's
// session, a body field, or the content-derived auto id) stands in, so any
// coding agent sends a conversation-stable id for free. Values longer than
// the 256 characters Command Code accepts are dropped, falling through to
// the next source instead of producing an upstream 400.
func sessionID(ctx context.Context) string {
	if id := usableSessionID(inboundHeader(ctx, sessionHeader)); id != "" {
		return id
	}
	for _, name := range fallbackSessionHeaders {
		if id := usableSessionID(inboundHeader(ctx, name)); id != "" {
			return id
		}
	}
	// The detector stores header-derived ids even when an operator
	// marked that header do-not-pass, and it scopes them under the
	// user path, so the context id can never be matched back to the
	// raw value. Provenance is therefore decided by rule order:
	// every header the provider accepts directly is already handled
	// above (unstripped), so if any of those — or any detector-only
	// header — is stripped while carrying a usable value, the
	// detected id may have come from it and must not be forwarded.
	detected := usableSessionID(core.SessionIDFromContext(ctx))
	if detected == "" {
		return ""
	}
	for _, name := range append(append([]string{"X-Session-Id"}, overlapSessionHeaders...), detectorSessionHeaders...) {
		if blockedUpstreamHeader(ctx, name) && rawInboundHeader(ctx, name) != "" {
			return ""
		}
	}
	return detected
}

// rawInboundHeader returns the first usable value of name in the
// captured snapshot without the do-not-pass filter: the guard above
// needs the value the detector saw, including stripped ones, to
// decide whether the detected id came from that header.
func rawInboundHeader(ctx context.Context, name string) string {
	snapshot := core.GetRequestSnapshot(ctx)
	if snapshot == nil {
		return ""
	}
	for key, values := range snapshot.HeadersView() {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value != "" && !strings.ContainsAny(value, "\r\n") && usableSessionID(value) != "" {
				return value
			}
		}
	}
	return ""
}

// blockedUpstreamHeader reports whether the captured inbound request
// marks name do-not-pass, so the context fallback must not resurrect
// a value the operator already ordered stripped.
func blockedUpstreamHeader(ctx context.Context, name string) bool {
	_, blocked := core.TaggingStripHeadersFromContext(ctx)[http.CanonicalHeaderKey(name)]
	return blocked
}

// maxSessionIDLen is the longest session id Command Code accepts
// ("Any printable ASCII text up to 256 characters").
const maxSessionIDLen = 256

// usableSessionID reports whether id fits Command Code's requirement:
// printable ASCII of at most 256 characters. A value outside that set
// is dropped, falling through to the next source.
func usableSessionID(id string) string {
	if len(id) > maxSessionIDLen {
		return ""
	}
	for _, r := range id {
		if r < 0x20 || r > 0x7e {
			return ""
		}
	}
	return id
}

// zdrValuesOptOut reports whether the captured inbound request carries
// any falsey x-cmd-zdr value the operator did not mark do-not-pass.
// It reads every permitted value (not just the first usable one), so
// ["1","off"] opts out here exactly as in the passthrough merge.
func zdrValuesOptOut(ctx context.Context) bool {
	for _, value := range inboundHeaderValues(ctx, zdrHeader) {
		if zdrIsFalsey(value) {
			return true
		}
	}
	return false
}

// inboundHeaderValues returns every permitted value of name on the
// captured inbound request, with inboundHeader's filtering: do-not-pass
// headers skipped, line-break values ignored, blanks dropped.
func inboundHeaderValues(ctx context.Context, name string) []string {
	snapshot := core.GetRequestSnapshot(ctx)
	if snapshot == nil {
		return nil
	}
	strip := core.TaggingStripHeadersFromContext(ctx)
	var out []string
	for key, values := range snapshot.HeadersView() {
		if !strings.EqualFold(key, name) {
			continue
		}
		if _, blocked := strip[http.CanonicalHeaderKey(key)]; blocked {
			continue
		}
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value != "" && !strings.ContainsAny(value, "\r\n") {
				out = append(out, value)
			}
		}
	}
	return out
}

// inboundHeader returns the first usable value of name on the captured
// inbound request, or "" when absent. Headers an operator marked
// do-not-pass (tagging strip set) are never read back upstream, values
// carrying line breaks are ignored so a client cannot inject headers,
// and a value sessionID would reject (overlong or non-printable) does
// not shadow a later usable duplicate.
func inboundHeader(ctx context.Context, name string) string {
	snapshot := core.GetRequestSnapshot(ctx)
	if snapshot == nil {
		return ""
	}
	strip := core.TaggingStripHeadersFromContext(ctx)
	for key, values := range snapshot.HeadersView() {
		if !strings.EqualFold(key, name) {
			continue
		}
		if _, blocked := strip[http.CanonicalHeaderKey(key)]; blocked {
			continue
		}
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value != "" && !strings.ContainsAny(value, "\r\n") && usableSessionID(value) != "" {
				return value
			}
		}
	}
	return ""
}
