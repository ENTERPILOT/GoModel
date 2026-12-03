package geminiapi

import (
	"bytes"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
)

const internalErrorMessage = "an unexpected error occurred"

// ErrorFromGateway maps a gateway error into an HTTP status code and the
// Google Gemini JSON error envelope. Anything that is not a gateway error is
// reported as a generic INTERNAL error: its text may name internals and is
// never sent to the client.
func ErrorFromGateway(err error) (int, ErrorResponse) {
	var gatewayErr *core.GatewayError
	if !errors.As(err, &gatewayErr) || gatewayErr == nil {
		return http.StatusInternalServerError, newErrorResponse(http.StatusInternalServerError, internalErrorMessage, "INTERNAL")
	}
	status := gatewayErr.HTTPStatusCode()
	msg := gatewayErr.Message
	if strings.TrimSpace(msg) == "" {
		msg = http.StatusText(status)
		if msg == "" {
			msg = "request failed"
		}
	}
	return status, newErrorResponse(status, msg, grpcStatus(status, gatewayErr.Type))
}

// grpcStatus names the google.rpc.Code a Gemini error envelope reports for an
// HTTP status, falling back to the gateway error type for unmapped codes.
func grpcStatus(httpStatus int, errType core.ErrorType) string {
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
	case 499:
		return "CANCELLED"
	case http.StatusNotImplemented:
		return "UNIMPLEMENTED"
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return "UNAVAILABLE"
	case http.StatusInternalServerError:
		return "INTERNAL"
	}
	switch errType {
	case core.ErrorTypeInvalidRequest:
		return "INVALID_ARGUMENT"
	case core.ErrorTypeAuthentication:
		return "UNAUTHENTICATED"
	case core.ErrorTypePermission:
		return "PERMISSION_DENIED"
	case core.ErrorTypeNotFound:
		return "NOT_FOUND"
	case core.ErrorTypeRateLimit:
		return "RESOURCE_EXHAUSTED"
	case core.ErrorTypeProvider:
		return "UNAVAILABLE"
	}
	if httpStatus >= 400 && httpStatus < 500 {
		return "INVALID_ARGUMENT"
	}
	return "INTERNAL"
}

func newErrorResponse(code int, message, status string) ErrorResponse {
	return ErrorResponse{
		Error: ErrorDetail{
			Code:    code,
			Message: message,
			Status:  status,
		},
	}
}

func marshalSSEError(payload ErrorResponse) []byte {
	data, err := json.Marshal(payload)
	if err != nil {
		data = []byte(`{"error":{"code":500,"message":"stream error","status":"INTERNAL"}}`)
	}
	out := make([]byte, 0, len("data: ")+len(data)+len("\n\n"))
	out = append(out, "data: "...)
	out = append(out, data...)
	out = append(out, "\n\n"...)
	return out
}

// errorResponseFromUpstreamRaw parses an upstream OpenAI/OpenRouter mid-stream
// error payload into a Gemini ErrorResponse.
func errorResponseFromUpstreamRaw(raw json.RawMessage) ErrorResponse {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || core.IsJSONNull(trimmed) {
		return newErrorResponse(http.StatusBadGateway, "upstream stream error", "UNAVAILABLE")
	}
	if trimmed[0] == '"' {
		var msg string
		if err := json.Unmarshal(trimmed, &msg); err == nil && strings.TrimSpace(msg) != "" {
			return newErrorResponse(http.StatusBadGateway, msg, "UNAVAILABLE")
		}
		return newErrorResponse(http.StatusBadGateway, "upstream stream error", "UNAVAILABLE")
	}

	var parsed struct {
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Code    json.RawMessage `json:"code"`
		Status  string          `json:"status"`
	}
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return newErrorResponse(http.StatusBadGateway, "upstream stream error", "UNAVAILABLE")
	}

	msg := strings.TrimSpace(parsed.Message)
	if msg == "" {
		msg = "upstream stream error"
	}

	httpCode := parseHTTPCode(parsed.Code)
	if httpCode == 0 {
		httpCode = httpCodeFromTypeOrStatus(parsed.Type, parsed.Status, string(bytes.TrimSpace(parsed.Code)))
	}
	status := strings.TrimSpace(parsed.Status)
	if !isUpperGRPCStatus(status) {
		status = grpcStatus(httpCode, "")
	}
	return newErrorResponse(httpCode, msg, status)
}

func isUpperGRPCStatus(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func parseHTTPCode(raw json.RawMessage) int {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || core.IsJSONNull(trimmed) {
		return 0
	}
	var asInt int
	if err := json.Unmarshal(trimmed, &asInt); err == nil && asInt >= 400 && asInt <= 599 {
		return asInt
	}
	var asStr string
	if err := json.Unmarshal(trimmed, &asStr); err == nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(asStr)); convErr == nil && n >= 400 && n <= 599 {
			return n
		}
	}
	return 0
}

func httpCodeFromTypeOrStatus(errType, grpcStatus, codeRaw string) int {
	for _, candidate := range []string{grpcStatus, errType, strings.Trim(codeRaw, `"`)} {
		switch strings.ToLower(strings.TrimSpace(candidate)) {
		case "invalid_argument", "invalid_request_error", "bad_request", "context_length_exceeded":
			return http.StatusBadRequest
		case "unauthenticated", "authentication_error", "invalid_api_key":
			return http.StatusUnauthorized
		case "permission_denied", "permission_error":
			return http.StatusForbidden
		case "not_found", "not_found_error", "model_not_found":
			return http.StatusNotFound
		case "resource_exhausted", "rate_limit_error", "rate_limit_exceeded", "too_many_requests":
			return http.StatusTooManyRequests
		case "deadline_exceeded", "timeout":
			return http.StatusGatewayTimeout
		case "unavailable", "overloaded_error", "service_unavailable":
			return http.StatusServiceUnavailable
		case "internal", "internal_error":
			return http.StatusInternalServerError
		case "server_error", "api_error", "provider_error":
			return http.StatusBadGateway
		}
	}
	return http.StatusBadGateway
}
