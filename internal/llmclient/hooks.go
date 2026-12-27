package llmclient

import "context"

// JoinHooks composes several hook sets into one. OnRequestStart callbacks run
// in order, threading the context through; OnRequestEnd callbacks run in
// order. Hook sets with nil callbacks are skipped.
func JoinHooks(hooks ...Hooks) Hooks {
	var starts []func(ctx context.Context, info RequestInfo) context.Context
	var ends []func(ctx context.Context, info ResponseInfo)
	var attemptStarts []func(ctx context.Context, info RequestInfo)
	var attemptEnds []func(ctx context.Context, info ResponseInfo)
	var firstChunks []func(ctx context.Context, info ResponseInfo)
	var empties []func(ctx context.Context, info ResponseInfo)
	var streamCloses []func(ctx context.Context, info StreamCloseInfo)
	var emptyResponses []func(ctx context.Context, info EmptyResponseInfo)
	for _, h := range hooks {
		if h.OnRequestStart != nil {
			starts = append(starts, h.OnRequestStart)
		}
		if h.OnRequestEnd != nil {
			ends = append(ends, h.OnRequestEnd)
		}
		if h.OnAttemptStart != nil {
			attemptStarts = append(attemptStarts, h.OnAttemptStart)
		}
		if h.OnAttemptEnd != nil {
			attemptEnds = append(attemptEnds, h.OnAttemptEnd)
		}
		if h.OnStreamFirstChunk != nil {
			firstChunks = append(firstChunks, h.OnStreamFirstChunk)
		}
		if h.OnStreamEmpty != nil {
			empties = append(empties, h.OnStreamEmpty)
		}
		if h.OnStreamClose != nil {
			streamCloses = append(streamCloses, h.OnStreamClose)
		}
		if h.OnEmptyResponse != nil {
			emptyResponses = append(emptyResponses, h.OnEmptyResponse)
		}
	}

	joined := Hooks{}
	if len(starts) == 1 {
		joined.OnRequestStart = starts[0]
	} else if len(starts) > 1 {
		joined.OnRequestStart = func(ctx context.Context, info RequestInfo) context.Context {
			for _, start := range starts {
				ctx = start(ctx, info)
			}
			return ctx
		}
	}
	if len(ends) == 1 {
		joined.OnRequestEnd = ends[0]
	} else if len(ends) > 1 {
		joined.OnRequestEnd = func(ctx context.Context, info ResponseInfo) {
			for _, end := range ends {
				end(ctx, info)
			}
		}
	}
	if len(attemptStarts) == 1 {
		joined.OnAttemptStart = attemptStarts[0]
	} else if len(attemptStarts) > 1 {
		joined.OnAttemptStart = func(ctx context.Context, info RequestInfo) {
			for _, start := range attemptStarts {
				start(ctx, info)
			}
		}
	}
	if len(attemptEnds) == 1 {
		joined.OnAttemptEnd = attemptEnds[0]
	} else if len(attemptEnds) > 1 {
		joined.OnAttemptEnd = func(ctx context.Context, info ResponseInfo) {
			for _, end := range attemptEnds {
				end(ctx, info)
			}
		}
	}
	if len(firstChunks) == 1 {
		joined.OnStreamFirstChunk = firstChunks[0]
	} else if len(firstChunks) > 1 {
		joined.OnStreamFirstChunk = func(ctx context.Context, info ResponseInfo) {
			for _, firstChunk := range firstChunks {
				firstChunk(ctx, info)
			}
		}
	}
	if len(empties) == 1 {
		joined.OnStreamEmpty = empties[0]
	} else if len(empties) > 1 {
		joined.OnStreamEmpty = func(ctx context.Context, info ResponseInfo) {
			for _, empty := range empties {
				empty(ctx, info)
			}
		}
	}
	if len(streamCloses) == 1 {
		joined.OnStreamClose = streamCloses[0]
	} else if len(streamCloses) > 1 {
		joined.OnStreamClose = func(ctx context.Context, info StreamCloseInfo) {
			for _, closeFn := range streamCloses {
				closeFn(ctx, info)
			}
		}
	}
	if len(emptyResponses) == 1 {
		joined.OnEmptyResponse = emptyResponses[0]
	} else if len(emptyResponses) > 1 {
		joined.OnEmptyResponse = func(ctx context.Context, info EmptyResponseInfo) {
			for _, emptyResponse := range emptyResponses {
				emptyResponse(ctx, info)
			}
		}
	}
	return joined
}
