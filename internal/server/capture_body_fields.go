package server

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/goccy/go-json"
	"github.com/labstack/echo/v5"
	"github.com/tidwall/gjson"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

// Clients choose the captured values, and they are stored with every usage
// record, so one request stores at most maxCapturedFieldsBytes of them, as
// sent. A value nested deeper than maxCapturedFieldDepth is not stored
// either: MongoDB rejects a document nested past 100 levels. Nor is a number
// written with more than maxCapturedNumberBytes characters, which no id or
// amount needs.
const (
	maxCapturedFieldsBytes = 16 << 10
	maxCapturedFieldDepth  = 32
	maxCapturedNumberBytes = 1 << 10
	// maxZeroExponent is the largest exponent a zero may be written with,
	// the decimal exponent range of a float64.
	maxZeroExponent = 308
)

// CaptureBodyFields stores the listed top-level request body fields with the
// request log entry and the usage record, and removes them before the
// request goes upstream. Clients use such fields for their own metadata (a
// session object, app context), which a provider would reject or should not
// see. The request log entry keeps the body the client sent.
//
// A value that cannot be stored (over the size or depth limit, or holding
// text a database rejects) is removed all the same and reported in the log.
// A body that carries a listed field but cannot be rewritten is rejected, so
// the field never goes upstream.
//
// It runs after authentication, so only authenticated bodies are read, and
// before request rewriters and workflow resolution, which see the cleaned
// body.
func CaptureBodyFields(fields []string, requestLogger requestlog.LoggerInterface) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			if !carriesCapturableBody(c.Request()) {
				return next(c)
			}
			body, err := requestBodyBytes(c)
			if err != nil {
				return handleError(c, requestBodyReadError(err))
			}
			cleaned, captured, dropped, changed, err := takeBodyFields(body, fields)
			if err != nil {
				return handleError(c, core.NewInvalidRequestError("invalid request body: "+err.Error(), err))
			}
			if !changed {
				return next(c)
			}
			pinOriginalRequestLogRequestBody(c, requestLogger)
			applyRewrittenBody(c, cleaned)
			if len(dropped) > 0 {
				slog.Warn("captured body fields removed but not stored: over the size or depth limit, or not storable text",
					"fields", dropped, "request_id", requestIDFromContextOrHeader(c.Request()))
			}
			if len(captured) > 0 {
				c.SetRequest(c.Request().WithContext(core.WithCapturedFields(c.Request().Context(), captured)))
				requestlog.EnrichEntryWithCapturedFields(c, captured)
			}
			return next(c)
		}
	}
}

// carriesCapturableBody reports whether a request is a model call with a JSON
// body. A JSON endpoint decodes its body whatever Content-Type the client
// declares, so that header does not decide there. A provider passthrough body
// counts only when it is declared as JSON, so an upload is never buffered;
// its method does not matter, since PUT and PATCH bodies are forwarded like
// POST ones. MCP bodies are JSON-RPC envelopes, which carry no client fields.
func carriesCapturableBody(req *http.Request) bool {
	desc := core.DescribeEndpoint(req.Method, req.URL.Path)
	if !desc.ModelInteraction || desc.Operation == core.OperationMCP {
		return false
	}
	switch desc.BodyMode {
	case core.BodyModeJSON:
		return true
	case core.BodyModeOpaque:
		return isJSONContentType(req.Header)
	default:
		return false
	}
}

// takeBodyFields removes the listed top-level fields from a JSON object body.
// captured holds the removed values that can be stored, dropped names the
// ones that cannot. changed is false, and body is returned as is, when the
// body carries none of the fields or is not a JSON object. A body that
// carries one of them but does not decode is an error: forwarded as is, it
// would take the field upstream.
func takeBodyFields(body []byte, fields []string) (cleaned []byte, captured core.CapturedFields, dropped []string, changed bool, err error) {
	// A scan first: most bodies carry none of the fields and are never decoded.
	// The body is viewed as a string without a copy; nothing from the scan is kept.
	raw := unsafe.String(unsafe.SliceData(body), len(body))
	found := false
	if root := gjson.Parse(raw); root.IsObject() {
		root.ForEach(func(key, _ gjson.Result) bool {
			found = slices.Contains(fields, key.String())
			return !found
		})
	}
	if !found {
		// The scan stops at a malformed member and reads no body that is not
		// JSON, such as a multipart form, so a field could still be in one.
		for _, name := range fields {
			if strings.Contains(raw, `"`+name+`"`) && !gjson.Valid(raw) {
				return nil, nil, nil, false, fmt.Errorf("it names the captured field %q but is not valid JSON", name)
			}
		}
		return body, nil, nil, false, nil
	}
	// Values are read from the same decoded map they are removed from, so a
	// repeated key is judged by the value that is actually kept.
	var members map[string]json.RawMessage
	if err := json.Unmarshal(body, &members); err != nil {
		return nil, nil, nil, false, err
	}
	budget := maxCapturedFieldsBytes
	for _, name := range fields {
		raw, ok := members[name]
		if !ok {
			continue
		}
		delete(members, name)
		changed = true
		value, storable := capturedValue(raw, budget)
		if !storable {
			dropped = append(dropped, name)
			continue
		}
		budget -= len(raw)
		if captured == nil {
			captured = make(core.CapturedFields, len(fields))
		}
		captured[name] = value
	}
	if !changed {
		return body, nil, nil, false, nil
	}
	cleaned, err = encodeJSON(members)
	if err != nil {
		return nil, nil, nil, false, err
	}
	return cleaned, captured, dropped, true, nil
}

// capturedValue decodes one field value for storage. It reports false for a
// value larger than budget or one a database would reject. Numbers stay
// json.Number, so a long id is stored as sent.
func capturedValue(raw json.RawMessage, budget int) (any, bool) {
	// Checked before decoding, which replaces an invalid byte with U+FFFD.
	if len(raw) > budget || !utf8.Valid(raw) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	return value, storableJSON(value, 1)
}

// storableJSON reports whether every database takes a decoded JSON value.
// PostgreSQL and MongoDB reject a NUL character in text, and MongoDB limits
// how deep a document nests: depth is the level of value when it is an array
// or an object.
func storableJSON(value any, depth int) bool {
	switch value := value.(type) {
	case string:
		return storableText(value)
	case json.Number:
		return storableNumber(value)
	case []any:
		if depth > maxCapturedFieldDepth {
			return false
		}
		for _, item := range value {
			if !storableJSON(item, depth+1) {
				return false
			}
		}
	case map[string]any:
		if depth > maxCapturedFieldDepth {
			return false
		}
		for key, item := range value {
			if !storableText(key) || !storableJSON(item, depth+1) {
				return false
			}
		}
	}
	return true
}

func storableText(text string) bool {
	return !strings.ContainsRune(text, 0)
}

// storableNumber reports whether every database takes a number as written.
// MongoDB stores one that is no int64 as a float64, so it has to be in the
// float64 range: one past it fails the write, one too small becomes 0.
// PostgreSQL keeps 16383 digits after the decimal point, which a number in
// that range only exceeds with a very long literal.
func storableNumber(number json.Number) bool {
	if len(number) > maxCapturedNumberBytes {
		return false
	}
	value, err := number.Float64()
	if err != nil {
		return false
	}
	if value != 0 {
		return true
	}
	// A zero says nothing about how the number is written: 1e-400 underflows
	// to it, and PostgreSQL rejects 0e-20000 for its exponent.
	mantissa, exponent, _ := strings.Cut(strings.ToLower(number.String()), "e")
	if strings.ContainsAny(mantissa, "123456789") {
		return false
	}
	if exponent == "" {
		return true
	}
	power, err := strconv.Atoi(exponent)
	return err == nil && power >= -maxZeroExponent && power <= maxZeroExponent
}
