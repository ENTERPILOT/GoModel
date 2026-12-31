package groq

import (
	"context"

	"github.com/goccy/go-json"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
)

const defaultMaxStopSequences = 4

// adaptChatRequestWithContext fits the canonical chat request to Groq using
// precomputed ModelRuntimeTraits: truncating stop sequences, mapping/clamping
// both nested and flat reasoning effort onto Groq's vocabulary, and defaulting
// reasoning_format to "parsed" on models with TraitReasoningFormatParsed.
func adaptChatRequestWithContext(ctx context.Context, req *core.ChatRequest) (*core.ChatRequest, error) {
	if req == nil {
		return req, nil
	}
	traits := core.ResolveModelTraits(ctx, "groq", req.Model)
	maxStops := defaultMaxStopSequences
	if traits.MaxStopSequences > 0 {
		maxStops = int(traits.MaxStopSequences)
	}
	adapted, err := providers.CapStopSequences(req, maxStops)
	if err != nil {
		return nil, err
	}
	adapted, traits, err = providers.AdaptChatEffortFromTraits(ctx, adapted, "groq")
	if err != nil {
		return nil, err
	}
	if !traits.Has(core.TraitReasoningFormatParsed) || adapted.ExtraFields.Lookup("reasoning_format") != nil {
		return adapted, nil
	}
	extra, err := core.MergeUnknownJSONFields(adapted.ExtraFields, map[string]json.RawMessage{
		"reasoning_format": json.RawMessage(`"parsed"`),
	})
	if err != nil {
		return nil, core.NewInvalidRequestError("failed to adapt reasoning request: "+err.Error(), err)
	}
	cloned := *adapted
	cloned.ExtraFields = extra
	return &cloned, nil
}
