package gateway

import (
	"context"
	"io"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
)

// streamDisconnectGrace is how long a provider stream of the workflow may
// outlive its client, so the usage the provider reports in the stream's last
// event is still recorded. Zero when that usage would not be recorded anyway.
func (o *InferenceOrchestrator) streamDisconnectGrace(workflow *core.Workflow) time.Duration {
	if o.usageLogger == nil || (workflow != nil && !workflow.UsageEnabled()) {
		return 0
	}
	cfg := o.usageLogger.Config()
	if !cfg.Enabled {
		return 0
	}
	return cfg.StreamDisconnectGrace
}

// outliveClient wraps a streaming provider call so that the stream it opens
// runs under a context that ends grace after the caller's, not together with
// it. Closing the stream releases that context. Without a grace the call is
// returned as it is.
func outliveClient[Req any](grace time.Duration, call func(context.Context, Req, string) (io.ReadCloser, error)) func(context.Context, Req, string) (io.ReadCloser, error) {
	if grace <= 0 {
		return call
	}
	return func(ctx context.Context, req Req, providerName string) (io.ReadCloser, error) {
		providerCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		stopWatch := context.AfterFunc(ctx, func() { time.AfterFunc(grace, cancel) })
		release := func() {
			stopWatch()
			cancel()
		}
		stream, err := call(providerCtx, req, providerName)
		if err != nil || stream == nil {
			release()
			return stream, err
		}
		return &outlivingStream{ReadCloser: stream, release: release}, nil
	}
}

// outlivingStream releases the provider context of a stream opened by
// outliveClient once the stream is closed.
type outlivingStream struct {
	io.ReadCloser
	release func()
}

func (s *outlivingStream) Close() error {
	err := s.ReadCloser.Close()
	s.release()
	return err
}
