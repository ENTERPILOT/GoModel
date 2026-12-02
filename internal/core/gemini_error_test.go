package core

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGeminiErrorEnvelope(t *testing.T) {
	tests := []struct {
		name       string
		err        *GatewayError
		wantCode   int
		wantStatus string
		wantMsg    string
	}{
		{
			name:       "nil error defaults to 500 INTERNAL",
			err:        nil,
			wantCode:   http.StatusInternalServerError,
			wantStatus: "INTERNAL",
			wantMsg:    "an unexpected error occurred",
		},
		{
			name:       "400 INVALID_ARGUMENT",
			err:        NewInvalidRequestError("alt=sse query parameter is required", nil),
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    "alt=sse query parameter is required",
		},
		{
			name:       "401 UNAUTHENTICATED",
			err:        NewAuthenticationError("", "missing credentials"),
			wantCode:   http.StatusUnauthorized,
			wantStatus: "UNAUTHENTICATED",
			wantMsg:    "missing credentials",
		},
		{
			name:       "403 PERMISSION_DENIED",
			err:        NewPermissionError("model not allowed"),
			wantCode:   http.StatusForbidden,
			wantStatus: "PERMISSION_DENIED",
			wantMsg:    "model not allowed",
		},
		{
			name: "403 authentication error with 403 status maps to PERMISSION_DENIED",
			err: &GatewayError{
				Type:       ErrorTypeAuthentication,
				Message:    "forbidden",
				StatusCode: http.StatusForbidden,
			},
			wantCode:   http.StatusForbidden,
			wantStatus: "PERMISSION_DENIED",
			wantMsg:    "forbidden",
		},
		{
			name:       "404 NOT_FOUND",
			err:        NewModelNotFoundError("gemini-2.5-flash"),
			wantCode:   http.StatusNotFound,
			wantStatus: "NOT_FOUND",
			wantMsg:    "unsupported model: gemini-2.5-flash",
		},
		{
			name:       "429 RESOURCE_EXHAUSTED",
			err:        NewRateLimitError("gemini", "quota exceeded"),
			wantCode:   http.StatusTooManyRequests,
			wantStatus: "RESOURCE_EXHAUSTED",
			wantMsg:    "quota exceeded",
		},
		{
			name:       "500 INTERNAL",
			err:        NewProviderError("gemini", http.StatusInternalServerError, "internal error", nil),
			wantCode:   http.StatusInternalServerError,
			wantStatus: "INTERNAL",
			wantMsg:    "internal error",
		},
		{
			name:       "502 UNAVAILABLE",
			err:        NewProviderError("gemini", http.StatusBadGateway, "bad gateway", nil),
			wantCode:   http.StatusBadGateway,
			wantStatus: "UNAVAILABLE",
			wantMsg:    "bad gateway",
		},
		{
			name:       "503 UNAVAILABLE",
			err:        NewProviderError("gemini", http.StatusServiceUnavailable, "overloaded", nil),
			wantCode:   http.StatusServiceUnavailable,
			wantStatus: "UNAVAILABLE",
			wantMsg:    "overloaded",
		},
		{
			name:       "504 DEADLINE_EXCEEDED",
			err:        NewProviderError("gemini", http.StatusGatewayTimeout, "timed out", nil),
			wantCode:   http.StatusGatewayTimeout,
			wantStatus: "DEADLINE_EXCEEDED",
			wantMsg:    "timed out",
		},
		{
			name:       "empty message falls back to HTTP status text",
			err:        NewInvalidRequestError("", nil),
			wantCode:   http.StatusBadRequest,
			wantStatus: "INVALID_ARGUMENT",
			wantMsg:    http.StatusText(http.StatusBadRequest),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, envelope := GeminiErrorEnvelope(tt.err)
			require.Equal(t, tt.wantCode, status)
			errObj, ok := envelope["error"].(map[string]any)
			require.True(t, ok, "envelope[error] missing or wrong type: %#v", envelope)
			require.Equal(t, tt.wantCode, errObj["code"])
			require.Equal(t, tt.wantStatus, errObj["status"])
			require.Equal(t, tt.wantMsg, errObj["message"])
		})
	}
}
