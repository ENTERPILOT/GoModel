package providers

import (
	"bytes"
	"context"
	"strings"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/requestparams"
)

// RequestedChatEffort extracts the caller's requested reasoning effort from a
// ChatRequest: the nested reasoning.effort object wins when non-empty,
// falling back to the flat Chat Completions "reasoning_effort" member in
// ExtraFields. Returns "" when neither sets a string effort.
func RequestedChatEffort(req *core.ChatRequest) string {
	if req == nil {
		return ""
	}
	if req.Reasoning != nil {
		if effort := strings.TrimSpace(req.Reasoning.Effort); effort != "" {
			return effort
		}
	}
	raw := bytes.TrimSpace(req.ExtraFields.Lookup(flatReasoningEffortField))
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var effort string
	if err := json.Unmarshal(raw, &effort); err != nil {
		return ""
	}
	return strings.TrimSpace(effort)
}

// EffectiveChatEffort returns the requested effort for req, or the caller's
// effort ceiling when CapDefaultReasoningEffort is enabled on ctx and the
// target model thinks by default at a higher implicit level.
func EffectiveChatEffort(ctx context.Context, req *core.ChatRequest, traits core.ModelRuntimeTraits) string {
	if explicit := RequestedChatEffort(req); explicit != "" {
		return explicit
	}
	ceilings := core.RequestCeilingsFromContext(ctx)
	if !ceilings.CapDefaultReasoningEffort || ceilings.ReasoningEffort == "" {
		return ""
	}
	if traits.ThinkingMode != core.ThinkingDefaultOn && traits.ThinkingMode != core.ThinkingAlwaysOn {
		return ""
	}
	ceilingRank := requestparams.EffortRank(ceilings.ReasoningEffort)
	if ceilingRank < 0 {
		return ""
	}
	if traits.DefaultEffortRank >= 0 && int(traits.DefaultEffortRank) <= ceilingRank {
		return ""
	}
	return ceilings.ReasoningEffort
}

// AdaptReasoningEffortRequest rewrites GoModel's common nested reasoning shape
// into the flat "reasoning_effort" string extension used by several
// OpenAI-compatible providers (Gemini, DeepSeek, xAI, Z.ai, Groq). It
// shallow-copies the typed request and merges the effort into ExtraFields, so
// the body is marshaled only once, by the HTTP client.
func AdaptReasoningEffortRequest(req *core.ChatRequest, effort string) (*core.ChatRequest, error) {
	adapted := *req
	adapted.Reasoning = nil
	encodedEffort, err := json.Marshal(effort)
	if err != nil {
		return nil, core.NewInvalidRequestError("failed to adapt reasoning request: "+err.Error(), err)
	}
	extra, err := core.MergeUnknownJSONFields(req.ExtraFields, map[string]json.RawMessage{
		flatReasoningEffortField: encodedEffort,
	})
	if err != nil {
		return nil, core.NewInvalidRequestError("failed to adapt reasoning request: "+err.Error(), err)
	}
	adapted.ExtraFields = extra
	return &adapted, nil
}

// DropReasoning returns a shallow copy of req without the nested reasoning
// object, for upstreams that reject any reasoning parameter on the model.
func DropReasoning(req *core.ChatRequest) *core.ChatRequest {
	adapted := *req
	adapted.Reasoning = nil
	return &adapted
}

// DropAllChatReasoning removes both the nested reasoning object and any flat
// reasoning_effort member from ExtraFields, returning req itself when neither
// is present.
func DropAllChatReasoning(req *core.ChatRequest) *core.ChatRequest {
	if req == nil {
		return nil
	}
	hasFlat := req.ExtraFields.Lookup(flatReasoningEffortField) != nil
	if req.Reasoning == nil && !hasFlat {
		return req
	}
	adapted := *req
	adapted.Reasoning = nil
	if hasFlat {
		adapted.ExtraFields = req.ExtraFields.Without(flatReasoningEffortField)
	}
	return &adapted
}

// AdaptChatEffortFromTraits normalizes both nested reasoning.effort and flat
// ExtraFields["reasoning_effort"] against the target model's precomputed
// ModelRuntimeTraits, dropping unsupported reasoning fields and clamping
// effort levels onto the flat "reasoning_effort" wire field.
func AdaptChatEffortFromTraits(ctx context.Context, req *core.ChatRequest, providerType string) (*core.ChatRequest, core.ModelRuntimeTraits, error) {
	if req == nil {
		return nil, core.ModelRuntimeTraits{}, nil
	}
	traits := core.ResolveModelTraits(ctx, providerType, req.Model)
	effort := EffectiveChatEffort(ctx, req, traits)
	if effort == "" {
		if req.Reasoning != nil || req.ExtraFields.Lookup(flatReasoningEffortField) != nil {
			return DropAllChatReasoning(req), traits, nil
		}
		return req, traits, nil
	}
	mapped, keep := traits.ClampEffort(effort)
	if !keep {
		return DropAllChatReasoning(req), traits, nil
	}
	if req.Reasoning == nil && req.ExtraFields.Lookup(flatReasoningEffortField) != nil && mapped == effort {
		return req, traits, nil
	}
	adapted, err := AdaptReasoningEffortRequest(req, mapped)
	return adapted, traits, err
}
