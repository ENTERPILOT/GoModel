// Package openai provides OpenAI API integration for the LLM gateway.
package openai

import (
	"context"
	"net/http"
	"strconv"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/workloadidentity"
)

// Registration provides factory registration for the OpenAI provider.
var Registration = providers.Registration{
	Type:                        "openai",
	New:                         New,
	PassthroughSemanticEnricher: passthroughSemanticEnricher,
	Discovery: providers.DiscoveryConfig{
		DefaultBaseURL:   defaultBaseURL,
		WorkloadIdentity: workloadidentity.TokenExchange,
	},
}

const (
	defaultBaseURL = "https://api.openai.com/v1"
)

// Provider implements the core.Provider interface for OpenAI.
// Credentials and the realtime base URL are both read live from the embedded
// CompatibleProvider, so SetBaseURL overrides and key rotation are honored on
// the realtime websocket dial target too (see realtime.go).
type Provider struct {
	*CompatibleProvider
}

// New creates a new OpenAI provider.
func New(cfg providers.ProviderConfig, opts providers.ProviderOptions) core.Provider {
	baseURL := providers.ResolveBaseURL(cfg.BaseURL, defaultBaseURL)
	return &Provider{
		CompatibleProvider: NewCompatibleProvider(cfg.APIKey, opts, CompatibleProviderConfig{
			ProviderName:            "openai",
			BaseURL:                 baseURL,
			SetHeaders:              setHeaders,
			AdaptChatRequestContext: adaptChatRequestWithContext,
			ForwardAllowedTools:     true,
		}),
	}
}

// setHeaders sets the required headers for OpenAI API requests.
// OpenAI requires the request ID to be ASCII-only and at most 512 bytes,
// otherwise it returns 400, so forwarding is gated by
// providers.IsValidClientRequestID.
func setHeaders(req *http.Request, apiKey string) {
	providers.SetAuthHeaders(req, apiKey, providers.AuthHeaderConfig{
		AuthScheme:        "Bearer ",
		RequestIDHeader:   "X-Client-Request-Id",
		ValidateRequestID: providers.IsValidClientRequestID,
	})
}

func isOSeriesModel(model string) bool {
	return core.CompileModelRuntimeTraits("openai", model, nil).Family == "o-series"
}

func isReasoningChatTraits(traits core.ModelRuntimeTraits) bool {
	return traits.Has(core.TraitUsesMaxCompletionTokens) || traits.Sampling == core.SamplingWhenReasoningOff
}

func isReasoningChatModel(model string) bool {
	return isReasoningChatTraits(core.CompileModelRuntimeTraits("openai", model, nil))
}

// adaptChatBodyForTraits rewrites a ChatRequest body according to the target
// model's independently configured SamplingPolicy and TraitUsesMaxCompletionTokens.
func adaptChatBodyForTraits(traits core.ModelRuntimeTraits, req *core.ChatRequest) (any, error) {
	dropSampling := false
	dropTopPOnly := false
	switch traits.Sampling {
	case core.SamplingNone:
		dropSampling = req.Temperature != nil || req.TopP != nil
	case core.SamplingWhenReasoningOff:
		eff := flatEffort(req)
		reasoningInactive := reasoningOff(eff) || (eff == "" && traits.ThinkingMode == core.ThinkingOnDemand)
		dropSampling = !reasoningInactive && (req.Temperature != nil || req.TopP != nil)
	case core.SamplingExclusiveTempTopP:
		dropTopPOnly = req.Temperature != nil && req.TopP != nil
	}
	mapMaxTokens := traits.Has(core.TraitUsesMaxCompletionTokens) && req.MaxTokens != nil
	if !dropSampling && !dropTopPOnly && !mapMaxTokens {
		return req, nil
	}
	adapted := *req
	if dropSampling {
		adapted.Temperature = nil
		adapted.TopP = nil
	} else if dropTopPOnly {
		adapted.TopP = nil
	}
	if mapMaxTokens {
		adapted.MaxTokens = nil
		extra, err := core.MergeUnknownJSONFields(req.ExtraFields, map[string]json.RawMessage{
			"max_completion_tokens": json.RawMessage(strconv.Itoa(*req.MaxTokens)),
		})
		if err != nil {
			return nil, core.NewInvalidRequestError("failed to adapt reasoning request: "+err.Error(), err)
		}
		adapted.ExtraFields = extra
	}
	return &adapted, nil
}

// maxStopSequences is the default longest "stop" list OpenAI Chat Completions
// accepts when ModelRuntimeTraits specifies no override.
const maxStopSequences = 4

// adaptChatRequestWithContext fits the canonical chat request to OpenAI Chat
// Completions using precomputed ModelRuntimeTraits: capping stop sequences,
// inlining text data-URL files, injecting reasoning_effort "none" for tool
// calls on models that require it, dropping reasoning fields on non-reasoning
// models (both nested and flat), and clamping effort levels.
func adaptChatRequestWithContext(ctx context.Context, req *core.ChatRequest) (*core.ChatRequest, error) {
	if req == nil {
		return req, nil
	}
	traits := core.ResolveModelTraits(ctx, "openai", req.Model)
	maxStops := maxStopSequences
	if traits.MaxStopSequences > 0 {
		maxStops = int(traits.MaxStopSequences)
	}
	req, err := providers.CapStopSequences(req, maxStops)
	if err != nil {
		return nil, err
	}
	req = adaptInlineFiles(req)
	explicitEffort := providers.RequestedChatEffort(req)
	if explicitEffort == "" && len(req.Tools) > 0 &&
		traits.Has(core.TraitChatToolsRequireNoReasoning) && traits.ThinkingMode != core.ThinkingAlwaysOn &&
		!req.ExtraFields.HasAny("reasoning_effort") {
		offToken := "none"
		if mapped, keep := supportedEffortWithKeep(traits, "none"); keep && reasoningOff(mapped) {
			offToken = mapped
		}
		return providers.AdaptReasoningEffortRequest(req, offToken)
	}
	effort := providers.EffectiveChatEffort(ctx, req, traits)
	if effort == "" {
		if req.Reasoning != nil {
			return providers.DropAllChatReasoning(req), nil
		}
		return req, nil
	}
	mapped, keep := supportedEffortWithKeep(traits, effort)
	if !keep {
		return providers.DropAllChatReasoning(req), nil
	}
	if req.Reasoning == nil && req.ExtraFields.Lookup("reasoning_effort") != nil && mapped == effort {
		return req, nil
	}
	return providers.AdaptReasoningEffortRequest(req, mapped)
}

func chatRequestBodyWithContext(ctx context.Context, req *core.ChatRequest) (any, error) {
	traits := core.ResolveModelTraits(ctx, "openai", req.Model)
	return adaptChatBodyForTraits(traits, req)
}
