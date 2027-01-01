package openai

import (
	"context"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers"
)

// chatToolPreambleTokens is what Chat Completions bills on top of the
// Responses count for a request with tools on GPT-5 and later: a fixed tools
// preamble (the per-tool framing is the same on both APIs). Measured on
// gpt-5.5, gpt-5.6-terra, gpt-6-sol and gpt-6-luna.
const chatToolPreambleTokens = 82

// CountChatTokens counts a chat request's input tokens with OpenAI's
// /responses/input_tokens endpoint, for the request as the path that will
// serve it sends it: a request served through the Responses API is counted as
// translated, one served through Chat Completions with its chat adaptations
// applied and, when it carries tools on GPT-5 and later, the Chat tools
// preamble added. Older families have their own, smaller Chat preamble (6
// tokens on gpt-4o-mini) that is not added, so a Chat-served tool request
// there counts slightly below the billed input; OpenAI offers no count for
// Chat Completions itself. A request the translation cannot carry exactly answers
// core.ErrMessagesTokenCountUnsupported, so the caller estimates instead.
func (p *Provider) CountChatTokens(ctx context.Context, req *core.ChatRequest) (int, error) {
	// Stop sequences do not affect the input; the translation would refuse
	// the member, so it is dropped first.
	counted := *req
	counted.ExtraFields = req.ExtraFields.Without("stop")
	countedReq := providers.ChatWithinEffortCeiling(ctx, &counted, func(candidate *core.ChatRequest) string {
		return sentEffortWithContext(ctx, candidate)
	})
	_, viaResponses := responsesRouteWithContext(ctx, countedReq)
	if !viaResponses {
		adapted, err := p.adaptedChatRequest(ctx, countedReq)
		if err != nil {
			return 0, core.ErrMessagesTokenCountUnsupported
		}
		countedReq = adapted
	}
	responsesReq, err := chatToResponsesRequestWithContext(ctx, countedReq)
	if err != nil {
		return 0, core.ErrMessagesTokenCountUnsupported
	}
	// Output and storage settings do not affect the input count.
	responsesReq.MaxOutputTokens = nil
	responsesReq.Store = nil
	resp, err := p.CountResponseInputTokens(ctx, responsesReq)
	if err != nil {
		return 0, err
	}
	count := resp.InputTokens
	traits := core.ResolveModelTraits(ctx, "openai", countedReq.Model)
	if !viaResponses && len(countedReq.Tools) > 0 && traits.Has(core.TraitGPT5PlusChatToolsPreamble) {
		count += chatToolPreambleTokens
	}
	return count, nil
}
