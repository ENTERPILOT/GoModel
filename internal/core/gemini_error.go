package core

import (
	"net/http"
	"strings"
)

// GeminiErrorEnvelope converts a GatewayError into an HTTP status code and the
// Google Gemini API error payload: {"error":{"code":...,"message":...,"status":...}}.
func GeminiErrorEnvelope(gatewayErr *GatewayError) (int, map[string]any) {
	if gatewayErr == nil {
		return http.StatusInternalServerError, map[string]any{
			"error": map[string]any{
				"code":    http.StatusInternalServerError,
				"message": "an unexpected error occurred",
				"status":  "INTERNAL",
			},
		}
	}

	status := gatewayErr.HTTPStatusCode()
	msg := gatewayErr.Message
	if strings.TrimSpace(msg) == "" {
		msg = http.StatusText(status)
		if msg == "" {
			msg = "request failed"
		}
	}

	return status, map[string]any{
		"error": map[string]any{
			"code":    status,
			"message": msg,
			"status":  GeminiGRPCStatus(status, gatewayErr.Type),
		},
	}
}

// GeminiGRPCStatus maps an HTTP status code (and optional GatewayError Type)
// into a Google RPC status string matching canonical Gemini error envelopes.
func GeminiGRPCStatus(httpStatus int, errTypes ...ErrorType) string {
	switch httpStatus {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return "INVALID_ARGUMENT"
	case http.StatusUnauthorized:
		return "UNAUTHENTICATED"
	case http.StatusForbidden:
		return "PERMISSION_DENIED"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusConflict:
		return "ABORTED"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "DEADLINE_EXCEEDED"
	case http.StatusTooManyRequests:
		return "RESOURCE_EXHAUSTED"
	case http.StatusNotImplemented:
		return "UNIMPLEMENTED"
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	case http.StatusInternalServerError:
		return "INTERNAL"
	}
	if len(errTypes) > 0 {
		switch errTypes[0] {
		case ErrorTypeInvalidRequest:
			return "INVALID_ARGUMENT"
		case ErrorTypeAuthentication:
			return "UNAUTHENTICATED"
		case ErrorTypePermission:
			return "PERMISSION_DENIED"
		case ErrorTypeNotFound:
			return "NOT_FOUND"
		case ErrorTypeRateLimit:
			return "RESOURCE_EXHAUSTED"
		case ErrorTypeProvider:
			return "UNAVAILABLE"
		}
	}
	if httpStatus >= 400 && httpStatus < 500 {
		return "INVALID_ARGUMENT"
	}
	return "INTERNAL"
}
