package bedrock

import (
	"context"
	"encoding/base64"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/goccy/go-json"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/anthropic"
)

// Converse carries Claude's extended thinking in two places: the thinking
// configuration goes out under additionalModelRequestFields, and the
// reasoning comes back as reasoningContent blocks. Clients see it the way
// they do from the anthropic provider: the text as reasoning_content, and the
// signed blocks as replay state under extra_content.anthropic.thinking_blocks,
// which every dialect hands back so a thinking tool-use turn can continue.

// defaultThinkingAnswerRoom is the room for the answer added above a thinking
// budget when the client sent no output limit.
const defaultThinkingAnswerRoom = 4096

// claudeModel returns Anthropic's own ID for a Bedrock model ID that names a
// Claude model: a foundation model ("anthropic.claude-opus-4-6-v1"), a system
// inference profile ("us.anthropic.claude-sonnet-4-5-20250929-v1:0") or the
// ARN of either. An application inference profile has an opaque ID, so the
// model behind it cannot be told.
func claudeModel(modelID string) (string, bool) {
	_, name, ok := strings.Cut(strings.ToLower(modelID), "anthropic.")
	if !ok || !strings.HasPrefix(name, "claude-") {
		return "", false
	}
	return strings.ReplaceAll(name, ".", "-"), true
}

func claudeModelWithContext(ctx context.Context, modelID string) (string, bool) {
	if name, ok := claudeModel(modelID); ok {
		return name, true
	}
	traits := core.ResolveModelTraits(ctx, "bedrock", modelID)
	if core.CanonicalFamily(traits.Family) == "claude" || traits.OwnedBy == "anthropic" {
		return strings.ReplaceAll(core.BareModelID(modelID), ".", "-"), true
	}
	return "", false
}

// applyClaudeRequest adapts a Converse request to what Claude accepts: the
// sampling parameters the model takes, and the thinking configuration for the
// reasoning the client asked for. Bedrock returns the model's own validation
// errors, so the limits are those of Anthropic's API.
func applyClaudeRequest(ctx context.Context, parts *converseParts, model string, req *core.ChatRequest) {
	dropUnsupportedSampling(ctx, parts, model)

	thinking, ok := anthropic.ThinkingForWithContext(ctx, model, req)
	if !ok {
		return
	}
	thinks := thinking.Type != "disabled"
	if thinking.Type == "enabled" && forcesToolUse(parts.toolCfg) {
		// Manual extended thinking is rejected together with a forced tool
		// call; adaptive thinking supports forced tool use.
		slog.Info("thinking left out: tool_choice forces tool use", "model", model)
		return
	}
	if thinking.BudgetTokens > 0 && !fitThinkingBudget(ctx, parts, &thinking) {
		return
	}
	if thinks {
		dropSamplingForThinking(parts)
	}

	block := map[string]any{"type": thinking.Type}
	if thinking.BudgetTokens > 0 {
		block["budget_tokens"] = thinking.BudgetTokens
	}
	if thinking.Display != "" {
		block["display"] = thinking.Display
	}
	fields := map[string]any{"thinking": block}
	if thinking.Effort != "" {
		fields["output_config"] = map[string]any{"effort": thinking.Effort}
	}
	parts.additional = toDocument(fields)
}

func forcesToolUse(cfg *brtypes.ToolConfiguration) bool {
	if cfg == nil {
		return false
	}
	switch cfg.ToolChoice.(type) {
	case *brtypes.ToolChoiceMemberAny, *brtypes.ToolChoiceMemberTool:
		return true
	}
	return false
}

// fitThinkingBudget makes room for a manual thinking budget, which has to be
// below the output limit: the limit is raised above the budget, up to the
// output token ceiling of the caller's policy, and a budget that still does
// not fit shrinks. It reports false, leaving the request alone, when not even
// the smallest budget fits; only models that do not think unless asked take
// a budget, so leaving it out turns thinking off.
func fitThinkingBudget(ctx context.Context, parts *converseParts, thinking *anthropic.Thinking) bool {
	budget := thinking.BudgetTokens
	limit := 0
	if parts.infCfg != nil {
		limit = int(awssdk.ToInt32(parts.infCfg.MaxTokens))
	}
	switch {
	case limit == 0:
		limit = budget + defaultThinkingAnswerRoom
	case limit <= budget:
		limit = budget + anthropic.ThinkingAnswerRoom
	}
	if ceiling := core.RequestCeilingsFromContext(ctx).OutputTokens; ceiling > 0 && limit > ceiling {
		limit = ceiling
	}
	if budget >= limit {
		budget = max(limit-anthropic.ThinkingAnswerRoom, anthropic.MinThinkingBudget)
		if budget >= limit {
			slog.Info("thinking left out: no thinking budget fits under the output token limit",
				"max_tokens", limit, "requested_budget", thinking.BudgetTokens)
			return false
		}
	}
	thinking.BudgetTokens = budget
	if parts.infCfg == nil {
		parts.infCfg = &brtypes.InferenceConfiguration{}
	}
	parts.infCfg.MaxTokens = awssdk.Int32(int32(limit)) //nolint:gosec // G115: at most a budget plus answer room, or the caller's int32 limit.
	return true
}

// dropUnsupportedSampling removes the sampling parameters Claude answers
// with a 400: both on the models that removed them, and top_p whenever
// temperature is also set, which no current Claude model accepts. Failing the
// request would break every OpenAI SDK that fills in both defaults.
func dropUnsupportedSampling(ctx context.Context, parts *converseParts, model string) {
	cfg := parts.infCfg
	if cfg == nil || (cfg.Temperature == nil && cfg.TopP == nil) {
		return
	}
	switch {
	case anthropic.RejectsSamplingParametersWithContext(ctx, model):
		slog.Warn("dropping sampling parameters the model does not accept", "model", model)
		cfg.Temperature, cfg.TopP = nil, nil
	case cfg.Temperature != nil && cfg.TopP != nil:
		slog.Warn("dropping top_p; Claude accepts only one of temperature and top_p", "model", model)
		cfg.TopP = nil
	}
}

// dropSamplingForThinking removes the sampling values Claude rejects while
// thinking: a temperature other than 1 and a top_p below 0.95.
func dropSamplingForThinking(parts *converseParts) {
	cfg := parts.infCfg
	if cfg == nil {
		return
	}
	if cfg.Temperature != nil && *cfg.Temperature != 1 {
		slog.Warn("dropping temperature; extended thinking requires temperature=1", "temperature", *cfg.Temperature)
		cfg.Temperature = nil
	}
	if cfg.TopP != nil && *cfg.TopP < 0.95 {
		slog.Warn("dropping top_p; extended thinking requires top_p>=0.95", "top_p", *cfg.TopP)
		cfg.TopP = nil
	}
}

// thinkingBlock is one entry of extra_content.anthropic.thinking_blocks, in
// the shape Anthropic's Messages API uses for a thinking or redacted_thinking
// content block. A thinking block always carries its text, which is empty
// when the model omitted it.
type thinkingBlock struct {
	Type      string  `json:"type"`
	Thinking  *string `json:"thinking,omitempty"`
	Signature string  `json:"signature,omitempty"`
	Data      string  `json:"data,omitempty"`
}

// thinkingReplayBlocks returns the Converse reasoning blocks for the thinking
// an assistant message carries as replay state. Claude rejects a thinking
// block whose signature it did not mint, so reasoning another provider
// produced, which carries none, is left out instead of failing the turn.
func thinkingReplayBlocks(fields core.UnknownJSONFields) []brtypes.ContentBlock {
	raw := fields.ExtraContent(core.ExtraContentVendorAnthropic)
	if len(raw) == 0 {
		return nil
	}
	var extra struct {
		ThinkingBlocks []thinkingBlock `json:"thinking_blocks"`
	}
	if err := json.Unmarshal(raw, &extra); err != nil {
		return nil
	}
	var blocks []brtypes.ContentBlock
	for _, block := range extra.ThinkingBlocks {
		switch {
		case block.Type == "thinking" && strings.TrimSpace(block.Signature) != "":
			text := ""
			if block.Thinking != nil {
				text = *block.Thinking
			}
			blocks = append(blocks, &brtypes.ContentBlockMemberReasoningContent{
				Value: &brtypes.ReasoningContentBlockMemberReasoningText{
					Value: brtypes.ReasoningTextBlock{Text: awssdk.String(text), Signature: awssdk.String(block.Signature)},
				},
			})
		case block.Type == "redacted_thinking" && block.Data != "":
			data, err := base64.StdEncoding.DecodeString(block.Data)
			if err != nil {
				data = []byte(block.Data)
			}
			blocks = append(blocks, &brtypes.ContentBlockMemberReasoningContent{
				Value: &brtypes.ReasoningContentBlockMemberRedactedContent{Value: data},
			})
		}
	}
	return blocks
}

// reasoningState collects the reasoning blocks of one assistant turn, keyed
// by Converse content-block index. A buffered response adds whole blocks and
// a stream adds deltas; both render the same client-facing members.
type reasoningState struct {
	blocks map[int]*reasoningBlock
}

type reasoningBlock struct {
	text      strings.Builder
	signature string
	redacted  []byte
}

func (s *reasoningState) block(index int) *reasoningBlock {
	if s.blocks == nil {
		s.blocks = make(map[int]*reasoningBlock)
	}
	block := s.blocks[index]
	if block == nil {
		block = &reasoningBlock{}
		s.blocks[index] = block
	}
	return block
}

func (s *reasoningState) tracked(index int) bool {
	return s.blocks[index] != nil
}

func (s *reasoningState) addBlock(index int, content brtypes.ReasoningContentBlock) {
	switch c := content.(type) {
	case *brtypes.ReasoningContentBlockMemberReasoningText:
		block := s.block(index)
		block.text.WriteString(awssdk.ToString(c.Value.Text))
		block.signature = awssdk.ToString(c.Value.Signature)
	case *brtypes.ReasoningContentBlockMemberRedactedContent:
		s.block(index).redacted = c.Value
	}
}

// addDelta records one streamed reasoning delta and returns the readable
// text it carried, which is empty for a signature or redacted content.
func (s *reasoningState) addDelta(index int, delta brtypes.ReasoningContentBlockDelta) string {
	switch d := delta.(type) {
	case *brtypes.ReasoningContentBlockDeltaMemberText:
		s.block(index).text.WriteString(d.Value)
		return d.Value
	case *brtypes.ReasoningContentBlockDeltaMemberSignature:
		s.block(index).signature += d.Value
	case *brtypes.ReasoningContentBlockDeltaMemberRedactedContent:
		block := s.block(index)
		block.redacted = append(block.redacted, d.Value...)
	}
	return ""
}

// text joins the readable reasoning of every block, in upstream order.
func (s *reasoningState) text() string {
	var parts []string
	for _, index := range slices.Sorted(maps.Keys(s.blocks)) {
		if text := s.blocks[index].text.String(); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// extraContent renders the blocks a later turn has to carry back, signed
// thinking and redacted content, as an extra_content value. It is cumulative
// so a client that keeps only the most recent value still ends up with the
// whole turn. nil when there is nothing to replay, as for the models that do
// not sign their reasoning.
func (s *reasoningState) extraContent() json.RawMessage {
	var blocks []thinkingBlock
	for _, index := range slices.Sorted(maps.Keys(s.blocks)) {
		block := s.blocks[index]
		switch {
		case len(block.redacted) > 0:
			blocks = append(blocks, thinkingBlock{Type: "redacted_thinking", Data: base64.StdEncoding.EncodeToString(block.redacted)})
		case block.signature != "":
			text := block.text.String()
			blocks = append(blocks, thinkingBlock{Type: "thinking", Thinking: &text, Signature: block.signature})
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	vendor, err := json.Marshal(map[string][]thinkingBlock{core.ThinkingBlocksField: blocks})
	if err != nil {
		return nil
	}
	fields, err := core.UnknownJSONFields{}.WithExtraContent(core.ExtraContentVendorAnthropic, vendor)
	if err != nil {
		return nil
	}
	return fields.Lookup(core.ExtraContentField)
}

// messageFields returns the extra members of a buffered response message:
// reasoning_content with the readable text, and the replay state.
func (s *reasoningState) messageFields() core.UnknownJSONFields {
	members := make(map[string]json.RawMessage, 2)
	if text := s.text(); text != "" {
		if raw, err := json.Marshal(text); err == nil {
			members["reasoning_content"] = raw
		}
	}
	if extra := s.extraContent(); extra != nil {
		members[core.ExtraContentField] = extra
	}
	if len(members) == 0 {
		return core.UnknownJSONFields{}
	}
	return core.UnknownJSONFieldsFromMap(members)
}
