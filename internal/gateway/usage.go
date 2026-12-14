package gateway

import (
	"context"
	"strings"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/usage"
)

// LogUsage writes one non-streaming usage entry when usage is enabled.
func (o *InferenceOrchestrator) LogUsage(
	ctx context.Context,
	workflow *core.Workflow,
	model, providerType, providerName string,
	extractFn func(*core.ModelPricing) *usage.UsageEntry,
) {
	o.logUsage(ctx, workflow, model, providerType, providerName, extractFn)
}

func (o *InferenceOrchestrator) logUsage(
	ctx context.Context,
	workflow *core.Workflow,
	model, providerType, providerName string,
	extractFn func(*core.ModelPricing) *usage.UsageEntry,
) {
	executedModel := ""
	if workflow != nil && workflow.Resolution != nil {
		executedModel = strings.TrimSpace(workflow.Resolution.ResolvedSelector.Model)
	}
	o.logUsageWithExecutedModel(ctx, workflow, model, executedModel, providerType, providerName, extractFn)
}

func (o *InferenceOrchestrator) logUsageWithExecutedModel(
	ctx context.Context,
	workflow *core.Workflow,
	model, executedModel, providerType, providerName string,
	extractFn func(*core.ModelPricing) *usage.UsageEntry,
) {
	if o.usageLogger == nil || !o.usageLogger.Config().Enabled || (workflow != nil && !workflow.UsageEnabled()) {
		return
	}
	var pricing *core.ModelPricing
	if o.pricingResolver != nil {
		pricing = o.pricingResolver.ResolvePricing(model, effectivePricingProvider(providerType, providerName))
	}
	if entry := extractFn(pricing); entry != nil {
		entry.ProviderName = strings.TrimSpace(providerName)
		entry.RoutedModel = strings.TrimSpace(model)
		entry.Operation = core.GenAIOperationFromContext(ctx).Name()
		entry.UserPath = core.UserPathFromContext(ctx)
		entry.SessionID = core.SessionIDFromContext(ctx)
		entry.AuthKeyID = core.GetAuthKeyID(ctx)
		entry.Labels = core.RequestLabelsFromContext(ctx)
		usage.ApplyRewriteSavings(entry, core.RewriteTokensSavedFromContext(ctx), pricing)
		if workflow != nil && workflow.Resolution != nil && workflow.Resolution.RoutePlan != nil {
			plan := workflow.Resolution.RoutePlan
			if src, strat := strings.TrimSpace(plan.OwnerSource), strings.TrimSpace(plan.Strategy); src != "" || strat != "" {
				entry.RouteOrigin = &usage.RouteOrigin{
					Source:   src,
					Strategy: strat,
					Model:    strings.TrimSpace(executedModel),
				}
			}
			if plan.BaselineModel != "" {
				baselineModel := plan.BaselineModel
				baselinePricing := usage.ResolveRoutingBaselinePricing(o.pricingResolver, baselineModel, effectivePricingProvider(providerType, providerName))
				actualType := strings.TrimSpace(providerType)
				if actualType == "" {
					actualType = usage.ResolveCanonicalProviderType(o.pricingResolver, entry.Provider)
				}
				baselineType := usage.ResolveRoutingBaselineProviderType(o.pricingResolver, baselineModel, actualType)
				usage.ApplyRoutingSavings(entry, baselineModel, baselinePricing, plan.ClassifierCostUSD, baselineType, actualType)
			}
		}
		usage.ReportCost(ctx, o.usageLogger, entry)
		o.usageLogger.Write(entry)
	}
}

func effectivePricingProvider(providerType, providerName string) string {
	if name := strings.TrimSpace(providerName); name != "" {
		return name
	}
	return strings.TrimSpace(providerType)
}

// ShouldEnforceReturningUsageData reports whether streams should request usage chunks.
func (o *InferenceOrchestrator) ShouldEnforceReturningUsageData() bool {
	if o.usageLogger == nil {
		return false
	}
	cfg := o.usageLogger.Config()
	return cfg.Enabled && cfg.EnforceReturningUsageData
}
