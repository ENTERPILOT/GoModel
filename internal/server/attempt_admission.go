package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/ratelimit"
)

type requestAttemptAdmission struct {
	limiter         RateLimiter
	consumer        *ratelimit.Reservation
	pending         *ratelimit.Reservation
	pendingProvider string // route the pending reservation was acquired for
	pendingModel    string
	headers         ratelimit.HeaderSnapshot
	consumerAt      time.Time
	headersAt       time.Time
	changed         bool
}

// attemptAdmissionPool recycles per-request attempt state so the steady-state
// hot path performs no allocation for it. State is returned to the pool from
// admission.release, the last lifecycle step of a request's admission.
var attemptAdmissionPool = sync.Pool{New: func() any { return new(requestAttemptAdmission) }}

type terminalAdmissionError struct{ error }

func (e terminalAdmissionError) Unwrap() error      { return e.error }
func (e terminalAdmissionError) StopFailover() bool { return true }

type routeAdmissionError struct{ error }

func (e routeAdmissionError) Unwrap() error       { return e.error }
func (e routeAdmissionError) RouteRejected() bool { return true }

func (a *requestAttemptAdmission) Acquire(ctx context.Context, provider, model string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return noopRelease, err
	}
	if a.pending != nil {
		reservation := a.pending
		a.pending = nil
		if a.pendingProvider == provider && a.pendingModel == model {
			return reservation.ReleaseRoute, nil
		}
		// The reserved route was skipped before its attempt ran (e.g. the
		// primary saturated after admission); return its route capacity and
		// charge the caller's own provider/model instead.
		reservation.ReleaseRoute()
	}
	subjects := ratelimit.Subjects{Provider: provider, Model: model}
	if a.consumer == nil {
		subjects.UserPath = core.UserPathFromContext(ctx)
		if subjects.UserPath == "" {
			subjects.UserPath = "/"
		}
	}
	reservation, err := a.limiter.Acquire(subjects, time.Now().UTC())
	if err != nil {
		var exceeded *ratelimit.ExceededError
		if errors.As(err, &exceeded) && exceeded.Rule.Scope == ratelimit.ScopeUserPath {
			return noopRelease, terminalAdmissionError{rateLimitCheckError(err)}
		}
		if exceeded != nil && (exceeded.Rule.Scope == ratelimit.ScopeProvider || exceeded.Rule.Scope == ratelimit.ScopeModel) {
			return noopRelease, routeAdmissionError{rateLimitCheckError(err)}
		}
		return noopRelease, terminalAdmissionError{rateLimitCheckError(err)}
	}
	if a.consumer == nil {
		// Ingress had no reservation (the primary deferred to failover), so
		// no quota headers were published yet: mark the admission changed so
		// applyHeaders delivers this first real snapshot.
		a.consumer = reservation
		a.consumerAt = time.Now()
		a.headers = reservation.Headers()
		a.headersAt = a.consumerAt
		a.changed = true
		return reservation.ReleaseRoute, nil
	}
	a.changed = true
	consumerHeaders := a.consumer.ConsumerHeaders()
	elapsed := time.Since(a.consumerAt)
	consumerHeaders.RequestResetAfter = max(consumerHeaders.RequestResetAfter-elapsed, 0)
	consumerHeaders.TokenResetAfter = max(consumerHeaders.TokenResetAfter-elapsed, 0)
	a.headers = mergeAttemptHeaders(consumerHeaders, reservation.Headers())
	a.headersAt = time.Now()
	return reservation.Release, nil
}

func mergeAttemptHeaders(consumer, route ratelimit.HeaderSnapshot) ratelimit.HeaderSnapshot {
	if consumer.HasRequests && (!route.HasRequests || consumer.RequestRemaining <= route.RequestRemaining) {
		route.HasRequests = true
		route.RequestLimit, route.RequestRemaining, route.RequestResetAfter = consumer.RequestLimit, consumer.RequestRemaining, consumer.RequestResetAfter
	}
	if consumer.HasTokens && (!route.HasTokens || consumer.TokenRemaining <= route.TokenRemaining) {
		route.HasTokens = true
		route.TokenLimit, route.TokenRemaining, route.TokenResetAfter = consumer.TokenLimit, consumer.TokenRemaining, consumer.TokenResetAfter
	}
	return route
}

func admitAttemptRequest(ctx context.Context, limiter RateLimiter, checker BudgetChecker, route rateLimitRoute, onReserve func(*ratelimit.Reservation)) (admission, error) {
	var saturated error
	if err := enforceBudgetForContext(ctx, checker, route); err != nil {
		saturated = providerBudgetDeferrableToFailover(err, route)
		if saturated == nil {
			return admission{}, err
		}
	}
	var reservation *ratelimit.Reservation
	if saturated == nil {
		var err error
		reservation, err = acquireRateLimitForContext(ctx, limiter, route)
		if err != nil {
			saturated = routeSaturationDeferrableToFailover(err, route)
			if saturated == nil {
				return admission{}, err
			}
		}
	}
	now := time.Now()
	state := attemptAdmissionPool.Get().(*requestAttemptAdmission)
	*state = requestAttemptAdmission{limiter: limiter, consumer: reservation, pending: reservation, pendingProvider: route.provider, pendingModel: route.model, headers: reservation.Headers(), consumerAt: now, headersAt: now}
	if reservation != nil && onReserve != nil {
		onReserve(reservation)
	}
	return admission{saturatedRoute: saturated, attempts: state}, nil
}
