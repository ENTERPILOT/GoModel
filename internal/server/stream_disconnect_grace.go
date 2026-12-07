package server

import (
	"context"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
)

// streamDisconnectGrace is how long a stream of the workflow may outlive its
// client, so the usage the provider reports in the stream's last event is
// still recorded. Zero when that usage would not be recorded anyway.
func (s *translatedInferenceService) streamDisconnectGrace(workflow *core.Workflow) time.Duration {
	if s.usageLogger == nil || (workflow != nil && !workflow.UsageEnabled()) {
		return 0
	}
	cfg := s.usageLogger.Config()
	if !cfg.Enabled {
		return 0
	}
	return cfg.StreamDisconnectGrace
}

// outliveClient returns the context a stream of the workflow runs under, and
// the function that releases it. With a grace, that context ends the grace
// after ctx, not together with it. The provider call and every layer that
// wraps its stream run under it, so the whole stream stays readable for that
// long after the client is gone. Without a grace it is ctx itself.
func (s *translatedInferenceService) outliveClient(ctx context.Context, workflow *core.Workflow) (context.Context, context.CancelFunc) {
	grace := s.streamDisconnectGrace(workflow)
	if grace <= 0 {
		return ctx, func() {}
	}
	streamCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stopWatch := context.AfterFunc(ctx, func() {
		// The timer goes with the stream context: a stream released
		// before the grace has passed does not leave it pending.
		timer := time.AfterFunc(grace, cancel)
		context.AfterFunc(streamCtx, func() { timer.Stop() })
	})
	return streamCtx, func() {
		stopWatch()
		cancel()
	}
}
