package server

import (
	"bytes"
	"io"
	"net/http"
	"net/textproto"
	"strings"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestlog"
)

const requestSnapshotInlineBodyLimit int64 = 64 * 1024

// RequestSnapshotCapture captures immutable transport-level request data for
// model-facing endpoints. It does not read the body: that waits for
// authentication, in RequestBodyCapture.
func RequestSnapshotCapture(userPathHeader ...string) echo.MiddlewareFunc {
	userPathHeaderName := configuredUserPathHeaderName(userPathHeader...)
	// Header.Get/Set canonicalize a non-canonical key on every call, and the
	// default header name keeps its brand casing ("GoModel"), so canonicalize
	// it once here. userPathHeaderName stays the user-facing spelling for
	// error messages and context.
	canonicalUserPathHeader := textproto.CanonicalMIMEHeaderKey(userPathHeaderName)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			req, requestID := ensureRequestID(c.Request())
			c.Response().Header().Set(core.RequestIDHeader, requestID)
			desc := core.DescribeEndpoint(req.Method, req.URL.Path)
			if !desc.IngressManaged {
				// The configured header name must reach every handler that
				// reads the user path itself (GET /v1/models), not only the
				// model-interaction endpoints below.
				req = req.WithContext(core.WithUserPathHeaderName(req.Context(), userPathHeaderName))
				// Model endpoints that own their transport (MCP, realtime,
				// audio) take no snapshot, but their identity must still reach
				// the context: rate limits, budgets, session binding, and
				// usage attribution all read core.UserPathFromContext. A
				// managed key's bound path still wins — auth middleware runs
				// later and its context value shadows this one.
				if desc.ModelInteraction {
					userPath, err := core.NormalizeUserPath(req.Header.Get(canonicalUserPathHeader))
					if err != nil {
						return handleError(c, core.NewInvalidRequestError("invalid "+userPathHeaderName+" header", err))
					}
					if userPath != "" {
						req.Header.Set(canonicalUserPathHeader, userPath)
						req = req.WithContext(core.WithEffectiveUserPath(req.Context(), userPath))
					}
				}
				c.SetRequest(req)
				return next(c)
			}

			userPath, err := core.NormalizeUserPath(req.Header.Get(canonicalUserPathHeader))
			if err != nil {
				return handleError(c, core.NewInvalidRequestError("invalid "+userPathHeaderName+" header", err))
			}
			if userPath != "" {
				req.Header.Set(canonicalUserPathHeader, userPath)
			}

			// The Gemini routes take a credential in the query, which the auth
			// middleware reads from the URL; the snapshot must not keep it.
			query := req.URL.Query()
			if core.IsGeminiAPIPath(req.URL.Path) {
				query.Del(geminiQueryKeyParam)
			}

			// Query/route/trace maps are freshly built here, so the snapshot can
			// own them directly; only req.Header is live and gets cloned.
			snapshot := core.NewRequestSnapshotWithOwnedMaps(
				req.Method,
				req.URL.Path,
				snapshotRouteParams(req.URL.Path, routeParamsMap(c.PathValues())),
				query,
				req.Header,
				req.Header.Get("Content-Type"),
				nil,
				false,
				requestID,
				extractTraceMetadata(req.Header),
				userPath,
			)

			ctx := core.WithUserPathHeaderName(req.Context(), userPathHeaderName)
			ctx = core.WithRequestSnapshot(ctx, snapshot)
			if semantics := core.DeriveWhiteBoxPrompt(snapshot); semantics != nil {
				ctx = core.WithWhiteBoxPrompt(ctx, semantics)
			}
			c.SetRequest(req.WithContext(ctx))

			return next(c)
		}
	}
}

// RequestBodyCapture adds the request body to the snapshot and its selector
// hints to the request semantics. Known-small JSON bodies are captured once
// for the hot path; larger or unknown-size bodies only get a selector peek
// and stay on the live request stream until the handler decodes them.
//
// It runs after authentication, so a caller without credentials never makes
// the gateway read, decompress, or buffer a body.
func RequestBodyCapture() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			req := c.Request()
			snapshot := core.GetRequestSnapshot(req.Context())
			if snapshot == nil {
				return next(c)
			}
			bodyMode := core.DescribeEndpoint(req.Method, req.URL.Path).BodyMode
			bodyBytes, bodyNotCaptured, bodyCaptured, err := captureSmallRequestBodyForSnapshot(req, bodyMode)
			if err != nil {
				return handleError(c, core.NewInvalidRequestError("failed to read request body", err))
			}

			semantics := core.GetWhiteBoxPrompt(req.Context())
			if bodyCaptured {
				core.ApplyCapturedBodySelectorHints(semantics, bodyBytes)
				verifyCapturedOpaqueSelectorHints(bodyMode, bodyBytes, semantics)
			} else if semantics != nil {
				if err := seedRequestBodySelectorHints(req, bodyMode, semantics); err != nil {
					return handleError(c, requestBodyReadError(err))
				}
			}
			if bodyCaptured || bodyNotCaptured {
				snapshot = snapshot.WithOwnedCapturedBody(bodyBytes, bodyNotCaptured)
				c.SetRequest(req.WithContext(core.WithRequestSnapshot(req.Context(), snapshot)))
			}
			return next(c)
		}
	}
}

// verifyCapturedOpaqueSelectorHints re-reads the selector fields of a
// captured opaque body with the complete decoder. The snapshot's own peek
// takes the first model it meets, which is fine for a body the gateway will
// decode canonically, but an opaque body is forwarded as written and the
// upstream's parser may take the last one instead; a repeated model is
// therefore recorded as ambiguous so the passthrough route refuses it.
func verifyCapturedOpaqueSelectorHints(bodyMode core.BodyMode, body []byte, env *core.WhiteBoxPrompt) {
	if bodyMode != core.BodyModeOpaque || env == nil || !env.JSONBodyParsed {
		return
	}
	if hints := decodeCompleteRequestBodySelectorHints(bytes.NewReader(body)); hints.modelAmbiguous {
		core.MarkPassthroughModelAmbiguous(env)
	}
}

// requestBodyReadError shapes a failure to read the request body as a gateway
// error. One that already carries an HTTP status (the body limit's 413) keeps
// it so the client learns why; any other read failure is the client's
// malformed or interrupted request.
func requestBodyReadError(err error) error {
	if status := echo.StatusCode(err); status > 0 {
		return core.NewInvalidRequestErrorWithStatus(status, echoErrorMessage(err, status), err)
	}
	return core.NewInvalidRequestError("failed to read request body", err)
}

func configuredUserPathHeaderName(headerNames ...string) string {
	if len(headerNames) == 0 {
		return core.UserPathHeader
	}
	return core.UserPathHeaderName(headerNames[0])
}

func ensureRequestID(req *http.Request) (*http.Request, string) {
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	requestID := strings.TrimSpace(core.GetRequestID(req.Context()))
	if requestID == "" {
		requestID = clientRequestID(req.Header)
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}

	req.Header.Set(core.RequestIDHeader, requestID)
	if current := strings.TrimSpace(core.GetRequestID(req.Context())); current != requestID {
		req = req.WithContext(core.WithRequestID(req.Context(), requestID))
	}
	return req, requestID
}

func snapshotRouteParams(path string, params map[string]string) map[string]string {
	if provider, endpoint, ok := core.ParseProviderPassthroughPath(path); ok {
		if params == nil {
			params = make(map[string]string, 2)
		}
		if params["provider"] == "" {
			params["provider"] = provider
		}
		if params["endpoint"] == "" && endpoint != "" {
			params["endpoint"] = endpoint
		}
	}
	return params
}

func extractTraceMetadata(headers map[string][]string) map[string]string {
	traceHeaders := []string{"Traceparent", "Tracestate", "Baggage"}
	metadata := make(map[string]string, len(traceHeaders))
	for _, key := range traceHeaders {
		if values, ok := headers[key]; ok && len(values) > 0 {
			joined := strings.TrimSpace(strings.Join(values, ","))
			if joined != "" {
				metadata[key] = joined
			}
		}
	}
	if len(metadata) == 0 {
		return nil
	}
	return metadata
}

func captureSmallRequestBodyForSnapshot(req *http.Request, bodyMode core.BodyMode) ([]byte, bool, bool, error) {
	if !shouldCaptureSmallRequestBody(req, bodyMode) {
		return nil, snapshotBodyNotCaptured(req, bodyMode), false, nil
	}

	originalBody := req.Body
	limitedReader := io.LimitReader(originalBody, requestSnapshotInlineBodyLimit+1)
	bodyBytes, err := io.ReadAll(limitedReader)
	if err != nil {
		return nil, false, false, err
	}
	if int64(len(bodyBytes)) > requestSnapshotInlineBodyLimit {
		req.Body = &combinedReadCloser{
			Reader: io.MultiReader(bytes.NewReader(bodyBytes), originalBody),
			rc:     originalBody,
		}
		return nil, snapshotBodyNotCaptured(req, bodyMode), false, nil
	}

	if bodyBytes == nil {
		bodyBytes = []byte{}
	}
	req.Body = newBytesReadCloser(bodyBytes)
	return bodyBytes, false, true, nil
}

// bytesReadCloser is io.NopCloser(bytes.NewReader(b)) in one allocation
// instead of two; it keeps bytes.Reader's WriteTo for efficient copies and
// remembers its buffer so a handler can take the bytes without re-reading.
type bytesReadCloser struct {
	bytes.Reader
	body []byte
}

func newBytesReadCloser(body []byte) *bytesReadCloser {
	b := &bytesReadCloser{body: body}
	b.Reset(body)
	return b
}

func (*bytesReadCloser) Close() error { return nil }

// unread returns the whole buffer while nothing has been read from it yet.
func (b *bytesReadCloser) unread() ([]byte, bool) {
	if b == nil || b.Len() != len(b.body) {
		return nil, false
	}
	return b.body, true
}

func shouldCaptureSmallRequestBody(req *http.Request, bodyMode core.BodyMode) bool {
	if req == nil || req.Body == nil {
		return false
	}
	switch bodyMode {
	case core.BodyModeJSON, core.BodyModeOpaque:
	default:
		return false
	}
	return req.ContentLength >= 0 && req.ContentLength <= requestSnapshotInlineBodyLimit
}

func snapshotBodyNotCaptured(req *http.Request, bodyMode core.BodyMode) bool {
	if req == nil {
		return false
	}
	switch bodyMode {
	case core.BodyModeJSON, core.BodyModeOpaque:
		return req.ContentLength > requestlog.MaxBodyCapture
	default:
		return false
	}
}

type combinedReadCloser struct {
	io.Reader
	rc io.ReadCloser
}

func (c *combinedReadCloser) Close() error {
	return c.rc.Close()
}

func requestBodyBytes(c *echo.Context) ([]byte, error) {
	if snapshot := core.GetRequestSnapshot(c.Request().Context()); snapshot != nil {
		if body := snapshot.CapturedBodyView(); body != nil {
			return body, nil
		}
	}

	req := c.Request()
	if req.Body == nil {
		return []byte{}, nil
	}

	// A body already materialized past the request log capture limit (by the
	// session middleware, a rewrite, or an earlier call here) is replayed from
	// memory; hand that buffer out instead of copying it.
	if replay, ok := req.Body.(*bytesReadCloser); ok {
		if body, ok := replay.unread(); ok {
			return body, nil
		}
	}

	bodyBytes, err := readRequestBody(req.Body, req.ContentLength)
	if err != nil {
		return nil, err
	}
	if bodyBytes == nil {
		bodyBytes = []byte{}
	}
	req.Body = newBytesReadCloser(bodyBytes)
	storeRequestBodySnapshot(c, bodyBytes)
	return bodyBytes, nil
}

// maxRequestBodyPresize caps how much readRequestBody reserves up front, so a
// client declaring a large body cannot make the server hold that memory
// before sending it.
const maxRequestBodyPresize = 1 << 20

// readRequestBody is io.ReadAll for a request body, sized from its declared
// contentLength so a body of known length is read into one exact allocation
// instead of growing chunks plus a final copy. Past the first
// maxRequestBodyPresize bytes it at most doubles per step, capped at
// contentLength. The read result and its errors are io.ReadAll's.
func readRequestBody(r io.Reader, contentLength int64) ([]byte, error) {
	if contentLength <= 0 {
		return io.ReadAll(r)
	}
	b := make([]byte, 0, min(contentLength, maxRequestBodyPresize))
	for {
		n, err := r.Read(b[len(b):cap(b)])
		b = b[:len(b)+n]
		if err != nil {
			if err == io.EOF {
				err = nil
			}
			return b, err
		}
		if len(b) < cap(b) {
			continue
		}
		if int64(len(b)) >= contentLength {
			// The declared length is read; finish like io.ReadAll in case the
			// reader has not reported EOF yet or the body runs longer.
			rest, err := io.ReadAll(r)
			return append(b, rest...), err
		}
		grown := make([]byte, len(b), min(contentLength, 2*int64(cap(b))))
		copy(grown, b)
		b = grown
	}
}

// storeRequestBodySnapshot records the fully read body on the request snapshot
// and refreshes the white-box prompt semantics from it. The request log capture on
// the shared snapshot stops at MaxBodyCapture; the returned snapshot always
// carries the complete body so callers such as session detection can read an
// oversized one. It returns nil when the request has no snapshot.
func storeRequestBodySnapshot(c *echo.Context, bodyBytes []byte) *core.RequestSnapshot {
	if c == nil {
		return nil
	}
	req := c.Request()
	snapshot := core.GetRequestSnapshot(req.Context())
	if snapshot == nil {
		return nil
	}

	bodyNotCaptured := int64(len(bodyBytes)) > requestlog.MaxBodyCapture
	capturedBody := bodyBytes
	if bodyNotCaptured {
		capturedBody = nil
	}

	updated := snapshot.WithOwnedCapturedBody(capturedBody, bodyNotCaptured)
	ctx := core.WithRequestSnapshot(req.Context(), updated)
	previous := core.GetWhiteBoxPrompt(req.Context())
	complete := updated
	if bodyNotCaptured {
		complete = snapshot.WithOwnedCapturedBody(bodyBytes, false)
	}
	if semantics := core.RefreshWhiteBoxPrompt(complete, previous); semantics != nil {
		ctx = core.WithWhiteBoxPrompt(ctx, semantics)
	}
	c.SetRequest(req.WithContext(ctx))
	return complete
}
