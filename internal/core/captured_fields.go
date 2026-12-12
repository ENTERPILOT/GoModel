package core

import (
	"bytes"
	"context"

	"github.com/goccy/go-json"
)

// CapturedFields holds the request body fields the gateway captured for
// storage (tagging.capture_body_fields), keyed by field name. Numbers are
// kept as json.Number, so the SQL stores keep an id or an amount as the
// client wrote it instead of rounding it to a float64. MongoDB has no such
// number: it keeps whole numbers up to 64 bits exactly and the rest as
// doubles.
type CapturedFields map[string]any

// UnmarshalJSON decodes stored captured fields without rounding numbers.
func (f *CapturedFields) UnmarshalJSON(data []byte) error {
	var fields map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&fields); err != nil {
		return err
	}
	*f = fields
	return nil
}

// WithCapturedFields returns a new context carrying the captured request body
// fields. They are stored with the request log entry and the usage record;
// the request forwarded upstream no longer has them.
func WithCapturedFields(ctx context.Context, fields CapturedFields) context.Context {
	if len(fields) == 0 {
		return ctx
	}
	return context.WithValue(ctx, capturedFieldsKey, fields)
}

// CapturedFieldsFromContext returns the request body fields captured for this
// request. Callers must treat the returned map as read-only.
func CapturedFieldsFromContext(ctx context.Context) CapturedFields {
	if ctx == nil {
		return nil
	}
	fields, _ := ctx.Value(capturedFieldsKey).(CapturedFields)
	return fields
}
