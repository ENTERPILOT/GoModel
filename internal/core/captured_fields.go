package core

import "context"

// WithCapturedFields returns a new context carrying the request body fields
// the gateway captured for storage (tagging.capture_body_fields), keyed by
// field name. They are stored with the request log entry and the usage
// record; the request forwarded upstream no longer has them.
func WithCapturedFields(ctx context.Context, fields map[string]any) context.Context {
	if len(fields) == 0 {
		return ctx
	}
	return context.WithValue(ctx, capturedFieldsKey, fields)
}

// CapturedFieldsFromContext returns the request body fields captured for this
// request. Callers must treat the returned map as read-only.
func CapturedFieldsFromContext(ctx context.Context) map[string]any {
	if ctx == nil {
		return nil
	}
	fields, _ := ctx.Value(capturedFieldsKey).(map[string]any)
	return fields
}
