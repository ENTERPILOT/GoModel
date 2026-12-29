package opencodego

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
	// sessionHeader keeps one conversation on one upstream (warm cache).
	sessionHeader = "x-opencode-session"
	// clientHeader identifies the calling tool to OpenCode Zen.
	clientHeader = "x-opencode-client"
	// defaultClient is sent when the inbound request carries no client name.
	defaultClient = "gomodel"
)

// detectorSessionHeaders mirrors builtin detector rules; custom rules can
// still leak via the context fallback. TODO: carry provenance in context.
var detectorSessionHeaders = []string{
	"X-Session-Id",
	"X-Opencode-Session",
	"X-Claude-Code-Session-Id",
	"Session-Id",
	"Session_id",
	"X-Litellm-Session-Id",
	"Helicone-Session-Id",
	"Agent-Session-Id",
}

// sessionHeaderEnvVar toggles x-opencode-session (default enabled).
const sessionHeaderEnvVar = "OPENCODE_GO_SESSION_HEADER"

// loadSessionHeaderEnabled honors OPENCODE_GO_SESSION_HEADER (default true).
func loadSessionHeaderEnabled() bool {
	raw, configured := os.LookupEnv(sessionHeaderEnvVar)
	if !configured || strings.TrimSpace(raw) == "" {
		return true
	}
	enabled, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		slog.Warn("invalid OpenCode Go session header flag; using default",
			"env", sessionHeaderEnvVar,
			"value", raw,
			"default", true)
		return true
	}
	return enabled
}

// requestHeaders builds the ID headers used on both upstream paths.
func requestHeaders(sessionEnabled bool) func(context.Context) http.Header {
	userAgent := "gomodel/" + version.Version
	return func(ctx context.Context) http.Header {
		headers := make(http.Header, 3)
		headers.Set("User-Agent", userAgent)
		client := inboundHeader(ctx, clientHeader)
		if client == "" {
			client = defaultClient
		}
		headers.Set(clientHeader, client)
		if sessionEnabled {
			if id := sessionID(ctx); id != "" {
				headers.Set(sessionHeader, id)
			}
		}
		return headers
	}
}

// chatRequestHeaders adapts requestHeaders to the chat hook signature.
func chatRequestHeaders(fn func(context.Context) http.Header) func(context.Context, *core.ChatRequest) http.Header {
	return func(ctx context.Context, _ *core.ChatRequest) http.Header {
		return fn(ctx)
	}
}

// sessionID forwards a client-sent session header, else the detected id.
func sessionID(ctx context.Context) string {
	if id := inboundHeader(ctx, sessionHeader); id != "" {
		return id
	}
	// Detector ids keep no provenance, so a stripped detector header
	// with a value blocks forwarding.
	detected := core.SessionIDFromContext(ctx)
	if detected == "" {
		return ""
	}
	for _, name := range detectorSessionHeaders {
		if blockedUpstreamHeader(ctx, name) && rawInboundHeader(ctx, name) != "" {
			return ""
		}
	}
	return detected
}

// inboundHeader returns the first usable inbound value, never stripped.
func inboundHeader(ctx context.Context, name string) string {
	if blockedUpstreamHeader(ctx, name) {
		return ""
	}
	return rawInboundHeader(ctx, name)
}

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
			if value != "" && !strings.ContainsAny(value, "\r\n") {
				return value
			}
		}
	}
	return ""
}

func blockedUpstreamHeader(ctx context.Context, name string) bool {
	_, blocked := core.TaggingStripHeadersFromContext(ctx)[http.CanonicalHeaderKey(name)]
	return blocked
}
