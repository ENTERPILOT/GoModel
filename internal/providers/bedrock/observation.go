package bedrock

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
)

const converseEndpoint = "Converse"

type callObservation struct {
	ctx       context.Context
	startedAt time.Time
	info      llmclient.RequestInfo
	hooks     llmclient.Hooks
}

func (p *Provider) beginCallObservation(ctx context.Context, model string, stream bool) callObservation {
	observation := callObservation{
		ctx:       ctx,
		startedAt: time.Now(),
		info: llmclient.RequestInfo{
			Provider:  p.responseProviderName(),
			Model:     model,
			Operation: llmclient.OperationChat,
			Endpoint:  converseEndpoint,
			Method:    http.MethodPost,
			Stream:    stream,
		},
		hooks: p.hooks,
	}
	if p.hooks.OnRequestStart != nil {
		if derived := p.hooks.OnRequestStart(ctx, observation.info); derived != nil {
			observation.ctx = derived
		}
	}
	return observation
}

func (o callObservation) beginAttempt() time.Time {
	if o.hooks.OnAttemptStart != nil {
		o.hooks.OnAttemptStart(o.ctx, o.info)
	}
	return time.Now()
}

func (o callObservation) endAttempt(attemptStartedAt time.Time, statusCode int, err error) {
	if o.hooks.OnAttemptEnd == nil {
		return
	}
	o.hooks.OnAttemptEnd(o.ctx, o.responseInfoSince(attemptStartedAt, statusCode, err))
}

func (o callObservation) endRequest(statusCode int, err error) {
	if o.hooks.OnRequestEnd == nil {
		return
	}
	o.hooks.OnRequestEnd(o.ctx, o.responseInfo(statusCode, err))
}

func (o callObservation) firstResponseChunk() {
	if o.hooks.OnStreamFirstChunk == nil {
		return
	}
	o.hooks.OnStreamFirstChunk(o.ctx, o.responseInfo(http.StatusOK, nil))
}

func (o callObservation) streamEmpty(err error) {
	if o.hooks.OnStreamEmpty == nil {
		return
	}
	o.hooks.OnStreamEmpty(o.ctx, o.responseInfo(http.StatusOK, err))
}

func (o callObservation) streamClose(bodyDuration time.Duration, outputTokens int, err error) {
	if o.hooks.OnStreamClose == nil {
		return
	}
	o.hooks.OnStreamClose(o.ctx, llmclient.StreamCloseInfo{
		Provider:     o.info.Provider,
		Model:        o.info.Model,
		Operation:    o.info.Operation,
		Endpoint:     o.info.Endpoint,
		BodyDuration: bodyDuration,
		OutputTokens: outputTokens,
		Error:        err,
	})
}

func (o callObservation) responseInfo(statusCode int, err error) llmclient.ResponseInfo {
	return o.responseInfoSince(o.startedAt, statusCode, err)
}

func (o callObservation) responseInfoSince(startedAt time.Time, statusCode int, err error) llmclient.ResponseInfo {
	return llmclient.ResponseInfo{
		Provider:   o.info.Provider,
		Model:      o.info.Model,
		Operation:  o.info.Operation,
		Endpoint:   o.info.Endpoint,
		Method:     o.info.Method,
		StatusCode: statusCode,
		Duration:   time.Since(startedAt),
		Stream:     o.info.Stream,
		Error:      err,
	}
}

func observedStream(body io.ReadCloser, observation callObservation) io.ReadCloser {
	return &observedReadCloser{
		ReadCloser:  body,
		openedAt:    time.Now(),
		observation: observation,
		onFirstRead: observation.firstResponseChunk,
		onEmpty:     observation.streamEmpty,
	}
}

// observedReadCloser reports the first delivered bytes (or that the stream
// ended before delivering any) and notifies OnStreamClose once when closed.
type observedReadCloser struct {
	io.ReadCloser
	openedAt    time.Time
	observation callObservation
	once        sync.Once
	closeOnce   sync.Once
	mu          sync.Mutex
	readErr     error
	onFirstRead func()
	onEmpty     func(err error)
}

func (r *observedReadCloser) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	switch {
	case n > 0:
		r.once.Do(r.onFirstRead)
	case err != nil:
		r.once.Do(func() { r.onEmpty(err) })
	}
	if err != nil && !errors.Is(err, io.EOF) {
		r.mu.Lock()
		if r.readErr == nil {
			r.readErr = err
		}
		r.mu.Unlock()
	}
	return n, err
}

func (r *observedReadCloser) Close() error {
	closeErr := r.ReadCloser.Close()
	r.closeOnce.Do(func() {
		r.mu.Lock()
		streamErr := r.readErr
		r.mu.Unlock()
		if streamErr == nil && closeErr != nil && !errors.Is(closeErr, io.EOF) {
			streamErr = closeErr
		}
		outputTokens := 0
		if converter, ok := r.ReadCloser.(*streamConverter); ok && converter.usage != nil && converter.usage.OutputTokens != nil {
			outputTokens = int(*converter.usage.OutputTokens)
		}
		if outputTokens == 0 {
			if counter := core.StreamOutputTokensFromContext(r.observation.ctx); counter != nil {
				outputTokens = int(counter.Load())
			}
		}
		r.observation.streamClose(time.Since(r.openedAt), outputTokens, streamErr)
	})
	return closeErr
}

func statusCodeFromError(err error) int {
	type httpStatus interface{ HTTPStatusCode() int }
	if status, ok := err.(httpStatus); ok {
		return status.HTTPStatusCode()
	}
	return 0
}
