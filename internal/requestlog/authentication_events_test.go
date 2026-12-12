package requestlog

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/ext"
)

func TestAuthenticationEventRecorderWritesDurableRequestLogEntry(t *testing.T) {
	logger := &capturingLogger{cfg: Config{Enabled: true, OnlyModelInteractions: true}}
	recorder := NewAuthenticationEventRecorder(logger)
	timestamp := time.Date(2026, 8, 7, 12, 0, 0, 0, time.FixedZone("test", 2*60*60))
	recorder.RecordAuthenticationEvent(ext.AuthenticationEvent{
		Timestamp: timestamp, Type: "login", Outcome: "failure", Method: "sso",
		RequestID: "request-1", ClientIP: "192.0.2.10", HTTPMethod: "GET",
		Path:      "/sso/callback?code=secret-code&state=secret-state&id_token=secret-token&return_to=%2Fadmin%2Fdashboard",
		UserAgent: "browser", Reason: "group_denied",
	})

	require.Len(t, logger.entries, 1)

	entry := logger.entries[0]
	require.Equal(t, authenticationEventProvider, entry.Provider)
	require.Equal(t, 401, entry.StatusCode)
	require.Equal(t, "sso", entry.AuthMethod)
	require.Equal(t, "/sso/callback?code=REDACTED&id_token=REDACTED&return_to=%2Fadmin%2Fdashboard&state=REDACTED", entry.Path)
	require.Equal(t, "authentication_error", entry.ErrorType)
	require.Equal(t, "login", entry.Data.EventType)
	require.Equal(t, "group_denied", entry.Data.ErrorCode, "entry = %+v, data = %+v", entry, entry.Data)
	require.Same(t, time.UTC, entry.Timestamp.Location())
	require.True(t, entry.Timestamp.Equal(timestamp), "timestamp = %v, want %v in UTC", entry.Timestamp, timestamp)
}

func TestAuthenticationEventRecorderNoopsWhenRequestLogDisabled(t *testing.T) {
	logger := &capturingLogger{}
	NewAuthenticationEventRecorder(logger).RecordAuthenticationEvent(ext.AuthenticationEvent{Type: "login"})
	require.Empty(t, logger.entries)
}

func TestAuthenticationEventRecorderBoundsExtensionFields(t *testing.T) {
	oversized := strings.Repeat("a", 100000)
	logger := &capturingLogger{cfg: Config{Enabled: true}}
	NewAuthenticationEventRecorder(logger).RecordAuthenticationEvent(ext.AuthenticationEvent{
		Type: "login", Outcome: "failure", Method: "sso",
		RequestID: "req\x00" + oversized, ClientIP: "192.0.2.10\xff" + oversized, HTTPMethod: "GE\x00T" + oversized,
		Path: "/sso/\xff" + oversized, UserPath: "/team\x00/" + oversized, PrincipalID: "user\xff" + oversized,
		UserAgent: "browser\x00" + oversized,
	})

	require.Len(t, logger.entries, 1)
	entry := logger.entries[0]
	bounds := []struct {
		name  string
		value string
		limit int
	}{
		{"request id", entry.RequestID, MaxIndexedTextCapture},
		{"client ip", entry.ClientIP, MaxIndexedTextCapture},
		{"method", entry.Method, MaxMethodCapture},
		{"path", entry.Path, MaxIndexedTextCapture},
		{"user path", entry.UserPath, MaxIndexedTextCapture},
		{"principal id", entry.PrincipalID, MaxIndexedTextCapture},
		{"user agent", entry.Data.UserAgent, MaxHeaderValueCapture},
	}
	for _, tt := range bounds {
		t.Run(tt.name, func(t *testing.T) {
			assert.Len(t, tt.value, tt.limit)
			assert.True(t, utf8.ValidString(tt.value))
			assert.NotContains(t, tt.value, "\x00")
			assert.True(t, strings.HasSuffix(tt.value, captureTruncationMarker))
		})
	}
}
