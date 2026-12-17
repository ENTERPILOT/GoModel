package usage

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/streaming"
)

// EdenAIJobs joins an async submission to its first successful result. Keep
// only attribution metadata, never input files, OCR output or request contexts.
// A poll alone cannot establish who submitted a job on a shared account.
type EdenAIJobs struct{ store jobStore }

type jobStore interface {
	rememberJob(context.Context, string, *UsageEntry) error
	claimJob(context.Context, string) (*UsageEntry, error)
}

type edenJobKey struct{ instance, route, id string }

func (k edenJobKey) usageID() string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("edenai-job\x00"+k.instance+"\x00"+k.route+"\x00"+k.id)).String()
}

func validJobID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/\x00")
}

type edenJobObserver struct {
	ctx        context.Context
	jobs       *EdenAIJobs
	logger     LoggerInterface
	key        edenJobKey
	submission *UsageEntry
}

// Observer handles Universal AI v3 and the v2 multi-page OCR endpoint.
func (jobs *EdenAIJobs) Observer(ctx context.Context, logger LoggerInterface, method, endpoint, instance, model, requestID, path string) streaming.Observer {
	if logger == nil || !logger.Config().Enabled || !core.GetWorkflow(ctx).UsageEnabled() {
		return nil
	}
	route, _, _ := strings.Cut(endpoint, "?")
	route = strings.Trim(route, "/")
	var id string
	switch method {
	case http.MethodGet:
		i := strings.LastIndexByte(route, '/')
		if i < 0 || !validJobID(route[i+1:]) {
			return nil
		}
		route, id = route[:i], route[i+1:]
	case http.MethodPost:
	default:
		return nil
	}
	if route != "universal-ai/async" && route != "ocr/ocr_async" {
		return nil
	}
	obs := &edenJobObserver{ctx: ctx, jobs: jobs, logger: logger, key: edenJobKey{instance, route, id}}
	if method == http.MethodPost {
		obs.submission = &UsageEntry{
			Provider: "edenai", ProviderName: instance, Model: model, Endpoint: path, RequestID: requestID,
			UserPath: core.UserPathFromContext(ctx), AuthKeyID: core.GetAuthKeyID(ctx),
			SessionID: core.SessionIDFromContext(ctx), Labels: core.RequestLabelsFromContext(ctx),
		}
	}
	return obs
}

func (o *edenJobObserver) OnStreamClose() {}

func (o *edenJobObserver) OnJSONEvent(body map[string]any) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(o.ctx), 3*time.Second)
	defer cancel()
	id, _ := body["public_id"].(string)
	key := o.key
	if o.submission != nil {
		if !validJobID(id) {
			return
		}
		key.id = id
		// The provider has already accepted the job. Retry the idempotent
		// attribution insert once within the same deadline. Never withhold
		// the job ID and cause the client to resubmit a paid request.
		err := o.jobs.store.rememberJob(ctx, key.usageID(), o.submission)
		if errors.Is(err, errJobTrackingDisabled) {
			return
		}
		if err != nil && ctx.Err() == nil {
			select {
			case <-time.After(100 * time.Millisecond):
				err = o.jobs.store.rememberJob(ctx, key.usageID(), o.submission)
			case <-ctx.Done():
			}
		}
		if err != nil {
			slog.Error("Eden AI job usage unavailable: attribution write failed", "request_id", o.submission.RequestID, "error", err)
			return
		}
	} else if id != "" && id != key.id {
		return
	}
	cost, model, ok := key.cost(body)
	if !ok {
		return
	}
	entry, err := o.jobs.store.claimJob(ctx, key.usageID())
	if errors.Is(err, errJobTrackingDisabled) {
		return
	}
	if err != nil {
		slog.Warn("could not claim Eden AI job usage", "error", err)
		return
	}
	if entry == nil {
		return
	}
	entry.ID = key.usageID()
	entry.ProviderID = key.id
	entry.Timestamp = time.Now().UTC()
	if entry.Model == "" {
		entry.Model = model
	}
	entry.RawData = map[string]any{providerCostMember: cost}
	applyUsageCosts(entry, "edenai", entry.Endpoint)
	// A poll may use another key. Do not expose the submitter's billing
	// details to a different caller.
	if entry.AuthKeyID == core.GetAuthKeyID(o.ctx) && entry.UserPath == core.UserPathFromContext(o.ctx) {
		CostReportFromContext(o.ctx).Record(o.logger, entry)
	}
	o.logger.Write(entry)
}

func (key edenJobKey) cost(body map[string]any) (float64, string, bool) {
	var model string
	if key.route == "ocr/ocr_async" {
		results, _ := body["results"].(map[string]any)
		if body["status"] != "finished" || len(results) != 1 {
			return 0, "", false
		}
		for provider, value := range results {
			body, _ = value.(map[string]any)
			if body["final_status"] != "succeeded" {
				return 0, "", false
			}
			model = "ocr/ocr_async/" + provider
		}
	} else if body["status"] != "success" {
		return 0, "", false
	} else {
		model, _ = body["model"].(string)
	}
	result, ok := edenAICost(body, "edenai")
	if !ok {
		return 0, "", false
	}
	return *result.TotalCost, model, true
}
