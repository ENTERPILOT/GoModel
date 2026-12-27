package requestlog

import (
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
)

const authenticationEventProvider = "authentication"

type authenticationEventRecorder struct {
	logger LoggerInterface
}

// NewAuthenticationEventRecorder adapts extension authentication lifecycle
// events into ordinary durable request log entries. It intentionally uses the same
// logger, retention, storage backend, and shutdown flush as request logging.
func NewAuthenticationEventRecorder(logger LoggerInterface) ext.AuthenticationEventRecorder {
	return &authenticationEventRecorder{logger: logger}
}

func (r *authenticationEventRecorder) RecordAuthenticationEvent(event ext.AuthenticationEvent) {
	if r == nil || r.logger == nil || !r.logger.Config().Enabled {
		return
	}

	timestamp := event.Timestamp
	if timestamp.IsZero() {
		timestamp = time.Now()
	}
	userPath, err := core.NormalizeUserPath(event.UserPath)
	if err != nil || userPath == "" {
		userPath = "/"
	}
	method := NormalizeAuthMethod(event.Method)
	if method == "" {
		method = AuthMethodExtension
	}
	status := 200
	errorType := ""
	eventType := NormalizeAuthMethod(event.Type)
	if eventType == "" {
		eventType = "authentication"
	}
	reason := NormalizeAuthMethod(event.Reason)
	if strings.EqualFold(strings.TrimSpace(event.Outcome), "failure") {
		status = 401
		errorType = "authentication_error"
		if reason == "" {
			reason = "unspecified"
		}
	}

	r.logger.Write(&LogEntry{
		ID:          uuid.NewString(),
		Timestamp:   timestamp.UTC(),
		Provider:    authenticationEventProvider,
		StatusCode:  status,
		RequestID:   boundedIndexedText(strings.TrimSpace(event.RequestID)),
		PrincipalID: boundedIndexedText(strings.TrimSpace(event.PrincipalID)),
		AuthMethod:  method,
		ClientIP:    boundedIndexedText(strings.TrimSpace(event.ClientIP)),
		Method:      boundedText(strings.TrimSpace(event.HTTPMethod), MaxMethodCapture),
		Path:        boundedIndexedText(core.RedactSensitiveURLQuery(strings.TrimSpace(event.Path))),
		UserPath:    boundedIndexedText(userPath),
		ErrorType:   errorType,
		Data: &LogData{
			UserAgent: boundedHeaderValue(strings.TrimSpace(event.UserAgent)),
			EventType: eventType,
			ErrorCode: reason,
		},
	})
}
