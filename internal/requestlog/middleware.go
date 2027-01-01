package requestlog

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/enterpilot/gomodel/ext"
	"github.com/enterpilot/gomodel/internal/core"
)

// Note: contextKey type and constants (LogEntryKey, LogEntryStreamingKey,
// MaxBodyCapture, APIKeyHashPrefixLength) are defined in constants.go

const maxPooledResponseBodyCap = 64 * 1024

var (
	// emptyResponseBuffer is a read-only zero-length buffer swapped into
	// responseBodyCapture once its pooled buffer is returned, so post-handler
	// inspection (e.g., capture.body.Len()) sees 0 without allocating.
	emptyResponseBuffer    = &bytes.Buffer{}
	responseBodyBufferPool = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 4096))
		},
	}
)

func getResponseBodyBuffer() *bytes.Buffer {
	buf := responseBodyBufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

func putResponseBodyBuffer(buf *bytes.Buffer) {
	if buf == nil || buf == emptyResponseBuffer {
		return
	}
	if buf.Cap() <= maxPooledResponseBodyCap {
		buf.Reset()
		responseBodyBufferPool.Put(buf)
	}
}

// Middleware creates an Echo middleware for request logging.
// It captures request metadata at the start and response metadata at the end,
// then writes the log entry asynchronously.
func Middleware(logger LoggerInterface) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			// Skip if logging is disabled
			if logger == nil || !logger.Config().Enabled {
				return next(c)
			}

			cfg := logger.Config().ForPath(c.Request().URL.Path)

			// Skip non-model paths if OnlyModelInteractions is enabled
			if cfg.OnlyModelInteractions && !core.IsModelInteractionPath(c.Request().URL.Path) {
				return next(c)
			}

			// This only short-circuits when an upstream component has already
			// populated the context with a RequestLogs=false workflow before next(c).
			// In the common path workflow resolution happens later, so the real
			// gating occurs after next(c) once the final workflow has been resolved.
			if !requestLogEnabledForContext(c.Request().Context()) {
				return next(c)
			}

			start := time.Now()
			req := c.Request()

			// Read request ID (always set by the request ID middleware in http.go)
			requestID := req.Header.Get(core.RequestIDHeader)
			userPath := boundedIndexedText(core.UserPathFromContext(req.Context()))
			if userPath == "" {
				userPath = "/"
			}

			// Create initial log entry
			entry := &LogEntry{
				ID:        uuid.NewString(),
				Timestamp: start,
				RequestID: boundedIndexedText(requestID),
				ClientIP:  boundedIndexedText(c.RealIP()),
				Method:    boundedText(req.Method, MaxMethodCapture),
				Path:      boundedIndexedText(core.RecordedEndpoint(req.URL.Path)),
				UserPath:  userPath,
				Data: &LogData{
					UserAgent: boundedHeaderValue(req.UserAgent()),
					Labels:    core.RequestLabelsFromContext(req.Context()),
				},
			}

			// Hash API key if present (for identification without exposing the key)
			if authHeader := req.Header.Get("Authorization"); authHeader != "" {
				entry.Data.APIKeyHash = hashAPIKey(cfg.APIKeyHashSecret, authHeader)
			}
			if cfg.LogHeaders {
				PopulateRequestHeaders(entry, req.Header)
			}

			// Store entry in context for potential enrichment by handlers
			c.Set(string(LogEntryKey), entry)
			if publisher, ok := logger.(LiveEventEmitter); ok {
				c.Set(string(LogEntryLivePublisherKey), publisher)
				publisher.PublishLiveEvent(LiveEventRequestLogStarted, entry)
				// A handler panic unwinds past this middleware to the outer
				// recover, skipping every terminal live event below and
				// permanently orphaning the entry in live-dashboard
				// active-snapshot state. Publish the removal, then let the
				// panic continue to the recover middleware.
				defer func() {
					if r := recover(); r != nil {
						publisher.PublishLiveEvent(LiveEventRequestLogRemoved, entry)
						panic(r)
					}
				}()
			}

			// Create response body capture if logging bodies
			var responseCapture *responseBodyCapture
			if cfg.LogBodies {
				buf := getResponseBodyBuffer()
				responseCapture = &responseBodyCapture{
					ResponseWriter: c.Response(),
					body:           buf,
					shouldCapture: func() bool {
						return requestLogEnabledForContext(c.Request().Context()) && shouldCaptureResponseBody(c)
					},
				}
				defer func() {
					responseCapture.body = emptyResponseBuffer
					putResponseBodyBuffer(buf)
				}()
				c.SetResponse(responseCapture)
			}

			// Execute the handler
			err := next(c)

			applyWorkflow(entry, c.Request().Context())
			applyAuthentication(entry, c.Request().Context())

			if !requestLogEnabledForContext(c.Request().Context()) {
				if publisher, ok := c.Get(string(LogEntryLivePublisherKey)).(LiveEventEmitter); ok && publisher != nil {
					publisher.PublishLiveEvent(LiveEventRequestLogRemoved, entry)
				}
				return err
			}

			// Calculate duration
			entry.DurationNs = time.Since(start).Nanoseconds()

			// ResolveResponseStatus applies Echo v5 precedence rules for committed responses,
			// suggested status codes, and errors implementing HTTPStatusCoder.
			_, entry.StatusCode = echo.ResolveResponseStatus(c.Response(), err)

			// Request capture is deferred until after next so a later-resolved
			// RequestLogs=false workflow can skip it entirely. It reads the current
			// request: the body joins the snapshot only after authentication.
			PopulateRequestData(entry, c.Request(), cfg)

			// Log response headers if enabled
			if cfg.LogHeaders {
				PopulateResponseHeaders(entry, c.Response().Header())
			}

			// Capture response body if enabled
			if cfg.LogBodies && responseCapture != nil && shouldCaptureResponseBody(c) && responseCapture.body.Len() > 0 {
				bodyBytes := responseCapture.body.Bytes()

				// Audio responses are binary; the audio handler captures them
				// losslessly as base64 (gated by LogAudioBodies) before this
				// runs. Skip here so we neither corrupt the bytes via UTF-8
				// coercion nor clobber the handler-set body — and do not apply
				// the writer's truncation flag, which would conflict with the
				// fully-stored audio body (the handler tracks its own size cap).
				// The same applies to any handler that captured its own body
				// (image endpoints store a budgeted gallery instead of raw JSON).
				if !IsAudioContentType(c.Response().Header().Get("Content-Type")) && !IsResponseBodyCapturedByHandler(c) {
					// Set truncation flag if response body exceeded limit
					if responseCapture.truncated {
						entry.Data.ResponseBodyTooBigToHandle = true
					}

					// Decompress if Content-Encoding header is present
					if contentEncoding := c.Response().Header().Get("Content-Encoding"); contentEncoding != "" {
						if decompressed, ok := decompressBody(bodyBytes, contentEncoding); ok {
							bodyBytes = decompressed
						}
					}

					captureLoggedResponseBody(entry, bodyBytes)
				}
			}

			// Write log entry asynchronously (skip if streaming - the stream observer path handles it)
			if !IsEntryMarkedAsStreaming(c) {
				entry.Complete()
				logger.Write(entry)
			}

			return err
		}
	}
}

func applyWorkflow(entry *LogEntry, ctx context.Context) {
	if entry == nil || ctx == nil {
		return
	}

	if workflow := core.GetWorkflow(ctx); workflow != nil {
		enrichEntryWithWorkflow(entry, workflow)
	}
}

func applyAuthentication(entry *LogEntry, ctx context.Context) {
	if entry == nil || ctx == nil {
		return
	}
	if authKeyID := strings.TrimSpace(core.GetAuthKeyID(ctx)); authKeyID != "" {
		entry.AuthKeyID = authKeyID
	}
	if authentication, ok := ext.AuthenticationFromContext(ctx); ok {
		if principalID := strings.TrimSpace(authentication.PrincipalID); principalID != "" {
			entry.PrincipalID = principalID
		}
		if authMethod := NormalizeAuthMethod(authentication.Method); authMethod != "" {
			entry.AuthMethod = authMethod
		}
	}
	if userPath := strings.TrimSpace(core.UserPathFromContext(ctx)); userPath != "" {
		entry.UserPath = boundedIndexedText(userPath)
	}
	// Session detection runs after authentication (deeper in the chain than
	// this middleware), so the id only exists on the post-handler context.
	if sessionID := core.SessionIDFromContext(ctx); sessionID != "" {
		entry.SessionID = sessionID
	}
	// The entry snapshots labels before authentication runs, so auth-key
	// labels merged into the context during auth are re-read here.
	if entry.Data != nil {
		if labels := core.RequestLabelsFromContext(ctx); len(labels) > 0 {
			entry.Data.Labels = labels
		}
	}
}

func captureLoggedRequestBody(entry *LogEntry, bodyBytes []byte) {
	entry.Data.RequestBody = captureLoggedBody(bodyBytes)
}

func captureLoggedResponseBody(entry *LogEntry, bodyBytes []byte) {
	entry.Data.ResponseBody = captureLoggedBody(bodyBytes)
}

// responseBodyCapture wraps http.ResponseWriter to capture the response body.
// It implements http.Flusher and http.Hijacker by delegating to the underlying
// ResponseWriter if it supports those interfaces.
type responseBodyCapture struct {
	http.ResponseWriter
	body      *bytes.Buffer
	truncated bool
	// shouldCapture allows middleware to stop buffering once the request is
	// known to be streaming. Streaming responses are handled by the stream observer path.
	shouldCapture func() bool
}

func (r *responseBodyCapture) Write(b []byte) (int, error) {
	// Write to the capture buffer (limit to MaxBodyCapture to avoid memory issues).
	// Streaming responses bypass this path once marked or identified as SSE.
	if r.body != nil && r.body != emptyResponseBuffer && r.captureEnabled() && !r.truncated {
		remaining := int(MaxBodyCapture) - r.body.Len()
		if remaining > 0 {
			if len(b) <= remaining {
				r.body.Write(b)
			} else {
				r.body.Write(b[:remaining])
				r.truncated = true
			}
		} else {
			r.truncated = true
		}
	}
	// Write to the original response writer
	return r.ResponseWriter.Write(b)
}

func (r *responseBodyCapture) captureEnabled() bool {
	if r == nil || r.shouldCapture == nil {
		return true
	}
	return r.shouldCapture()
}

// Flush implements http.Flusher. It delegates to the underlying ResponseWriter
// if it implements http.Flusher, otherwise it's a no-op.
// This is required for SSE streaming to work correctly.
func (r *responseBodyCapture) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Hijack implements http.Hijacker. It delegates to the underlying ResponseWriter
// if it implements http.Hijacker, otherwise it returns an error.
// This is required for WebSocket upgrades to work correctly.
func (r *responseBodyCapture) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := r.ResponseWriter.(http.Hijacker); ok {
		return hijacker.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (r *responseBodyCapture) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func shouldCaptureResponseBody(c *echo.Context) bool {
	if c == nil {
		return true
	}
	if IsEntryMarkedAsStreaming(c) {
		return false
	}
	return !isEventStreamContentType(c.Response().Header().Get("Content-Type"))
}

func isEventStreamContentType(contentType string) bool {
	if contentType == "" {
		return false
	}
	mediaType, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
}

// extractHeaders extracts headers from a map[string][]string (http.Header or echo headers),
// taking the first value for each key and redacting sensitive headers in the
// same pass (the same rules as RedactHeaders). Values are cut to
// MaxHeaderValueCapture and the map to MaxHeadersCapture. A name is cleaned
// like a value; one too long to keep is left out by the map budget.
func extractHeaders(headers map[string][]string) map[string]string {
	result := make(map[string]string, len(headers))
	size := 0
	for key, values := range headers {
		if len(values) > 0 {
			value := boundedHeaderValue(redactHeaderValue(key, values[0]))
			key = boundedText(key, MaxHeadersCapture)
			result[key] = value
			size += len(key) + len(value)
		}
	}
	if size > MaxHeadersCapture {
		return trimHeadersToBudget(result)
	}
	return result
}

// hashAPIKey creates a short fingerprint of the API key for identification:
// the first APIKeyHashPrefixLength hex characters of HMAC-SHA256 keyed with
// the deployment's secret (Config.APIKeyHashSecret). The header is hashed
// before authentication, so it may hold any credential a client sends,
// including the master key; the secret keeps the fingerprint from being
// recomputed by someone who can only read request log entries. Without a secret no
// fingerprint is recorded.
func hashAPIKey(secret, authHeader string) string {
	if secret == "" {
		return ""
	}
	// Extract token from "Bearer <token>"
	token := strings.TrimPrefix(authHeader, "Bearer ")
	token = strings.TrimSpace(token)
	if token == "" {
		return ""
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil)[:APIKeyHashPrefixLength/2])
}

func requestLogEnabledForContext(ctx context.Context) bool {
	workflow := core.GetWorkflow(ctx)
	return workflow == nil || workflow.RequestLogEnabled()
}

// toValidUTF8String converts bytes to a valid UTF-8 string.
// If the input is already valid UTF-8, it returns it as-is.
// Otherwise, it replaces invalid bytes with the Unicode replacement character.
// This prevents "Invalid UTF-8 string in BSON document" errors in MongoDB.
func toValidUTF8String(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	// Replace invalid UTF-8 sequences with replacement character
	return strings.ToValidUTF8(string(b), "\uFFFD")
}

// decompressBody attempts to decompress the response body based on Content-Encoding.
// Returns original body unchanged if no decompression needed or if decompression fails.
//
// Supports gzip and deflate, which are the encodings a response can actually
// carry here: the gateway drops a forwarded Accept-Encoding so the transport
// negotiates gzip itself and hands back decoded bytes, and the only response
// compression of our own is gzip on the admin routes. Any other encoding is
// left untouched, as an unreadable one always was.
func decompressBody(body []byte, contentEncoding string) ([]byte, bool) {
	if len(body) == 0 || contentEncoding == "" {
		return body, false
	}

	// Parse encoding (handle "gzip, deflate" - take first)
	encoding := strings.TrimSpace(strings.Split(contentEncoding, ",")[0])
	encoding = strings.ToLower(encoding)

	if encoding == "identity" || encoding == "" {
		return body, false
	}

	const maxDecompressedSize = 2 * 1024 * 1024 // 2MB limit

	var reader io.ReadCloser
	var err error

	switch encoding {
	case "gzip":
		reader, err = gzip.NewReader(bytes.NewReader(body))
	case "deflate":
		reader = flate.NewReader(bytes.NewReader(body))
	default:
		return body, false
	}

	if err != nil {
		return body, false
	}
	defer reader.Close()

	// Read with size limit (compression bomb protection)
	decompressed, err := io.ReadAll(io.LimitReader(reader, maxDecompressedSize))
	if err != nil {
		return body, false
	}

	return decompressed, true
}
