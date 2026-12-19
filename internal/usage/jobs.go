package usage

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/enterpilot/gomodel/internal/core"
)

// JobTracker joins an async submission to its first successful result. Keep
// only attribution metadata, never input files, OCR output or request contexts.
// A poll alone cannot establish who submitted a job on a shared account.
type JobTracker struct{ store jobStore }

type jobStore interface {
	rememberJob(context.Context, string, *UsageEntry) error
	claimJob(context.Context, string) (*UsageEntry, error)
}

// JobRoute interprets a provider's submission and status responses. The name
// must be identical for both requests. An empty ID rejects the response.
type JobRoute interface {
	Name() string
	IsSubmission() bool
	Parse(body map[string]any) (id, model string, cost any)
}

type JobObserver struct {
	ctx        context.Context
	jobs       *JobTracker
	logger     LoggerInterface
	provider   string
	instance   string
	route      JobRoute
	submission *UsageEntry
}

// Observer joins responses for the same provider instance, route and job ID.
func (jobs *JobTracker) Observer(ctx context.Context, logger LoggerInterface, route JobRoute, provider, instance, model, requestID, path string) *JobObserver {
	if jobs == nil || route == nil || logger == nil || !logger.Config().Enabled || !core.GetWorkflow(ctx).UsageEnabled() {
		return nil
	}
	obs := &JobObserver{ctx: ctx, jobs: jobs, logger: logger, provider: provider, instance: instance, route: route}
	if route.IsSubmission() {
		obs.submission = &UsageEntry{
			Provider: provider, ProviderName: instance, Model: model, Endpoint: path, RequestID: requestID,
			UserPath: core.UserPathFromContext(ctx), AuthKeyID: core.GetAuthKeyID(ctx),
			SessionID: core.SessionIDFromContext(ctx), Labels: core.RequestLabelsFromContext(ctx),
		}
	}
	return obs
}

func (o *JobObserver) IsSubmission() bool { return o.submission != nil }

func (o *JobObserver) OnStreamClose() {}

func (o *JobObserver) OnJSONEvent(body map[string]any) {
	id, model, cost := o.route.Parse(body)
	if id == "" {
		return
	}
	key := o.provider + "-job\x00" + o.instance + "\x00" + o.route.Name() + "\x00" + id
	usageID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(o.ctx), 3*time.Second)
	defer cancel()
	if o.submission != nil {
		// The provider has already accepted the job. Retry the idempotent
		// attribution insert once within the same deadline. Never withhold
		// the job ID and cause the client to resubmit a paid request.
		err := o.jobs.store.rememberJob(ctx, usageID, o.submission)
		if errors.Is(err, errJobTrackingDisabled) {
			return
		}
		if err != nil && ctx.Err() == nil {
			select {
			case <-time.After(100 * time.Millisecond):
				err = o.jobs.store.rememberJob(ctx, usageID, o.submission)
			case <-ctx.Done():
			}
		}
		if err != nil {
			slog.Error("job usage unavailable: attribution write failed", "provider", o.provider, "request_id", o.submission.RequestID, "error", err)
			return
		}
	}
	// Reject missing or invalid costs before consuming the one claim.
	result := CalculateUsageCost(0, 0, map[string]any{providerCostMember: cost}, o.provider, nil)
	if result.TotalCost == nil || !isProviderReportedCostSource(result.Source) {
		return
	}
	entry, err := o.jobs.store.claimJob(ctx, usageID)
	if errors.Is(err, errJobTrackingDisabled) {
		return
	}
	if err != nil {
		slog.Warn("could not claim job usage", "provider", o.provider, "error", err)
		return
	}
	if entry == nil {
		return
	}
	entry.ID = usageID
	entry.ProviderID = id
	entry.Timestamp = time.Now().UTC()
	if entry.Model == "" {
		entry.Model = model
	}
	entry.RawData = map[string]any{providerCostMember: *result.TotalCost}
	applyUsageCosts(entry, o.provider, entry.Endpoint)
	// A poll may use another key. Do not expose the submitter's billing
	// details to a different caller.
	if entry.AuthKeyID == core.GetAuthKeyID(o.ctx) && entry.UserPath == core.UserPathFromContext(o.ctx) {
		CostReportFromContext(o.ctx).Record(o.logger, entry)
	}
	o.logger.Write(entry)
}
