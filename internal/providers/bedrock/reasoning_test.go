package bedrock

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime"
	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

const (
	manualThinkingModel   = "us.anthropic.claude-sonnet-4-5-20250929-v1:0"
	adaptiveThinkingModel = "anthropic.claude-opus-4-6-v1"
)

func TestClaudeModel(t *testing.T) {
	tests := []struct {
		modelID string
		want    string
		ok      bool
	}{
		{"anthropic.claude-opus-4-6-v1", "claude-opus-4-6-v1", true},
		{"us.anthropic.claude-sonnet-4-5-20250929-v1:0", "claude-sonnet-4-5-20250929-v1:0", true},
		{"us-gov.anthropic.claude-opus-5.5", "claude-opus-5-5", true},
		{"arn:aws:bedrock:us-east-1:123456789012:inference-profile/global.anthropic.claude-fable-5", "claude-fable-5", true},
		{"amazon.nova-lite-v1:0", "", false},
		{"arn:aws:bedrock:us-east-1:123456789012:application-inference-profile/abc123", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.modelID, func(t *testing.T) {
			got, ok := claudeModel(tt.modelID)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

// additionalFields decodes the additionalModelRequestFields of parts.
func additionalFields(t *testing.T, parts converseParts) map[string]any {
	t.Helper()
	if parts.additional == nil {
		return nil
	}
	raw, err := parts.additional.MarshalSmithyDocument()
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))
	return fields
}

func TestBuildConverseParts_Reasoning(t *testing.T) {
	forcedTool := map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}
	tests := []struct {
		name            string
		model           string
		reasoning       *core.Reasoning
		flatEffort      string
		maxTokens       int
		temperature     *float64
		topP            *float64
		toolChoice      any
		outputCeiling   int
		wantFields      map[string]any
		wantMaxTokens   int32
		wantTemperature *float32
		wantTopP        *float32
	}{
		{
			name:  "no effort sends no thinking",
			model: manualThinkingModel,
		},
		{
			name:          "manual budget from the flat effort, with room when no limit was sent",
			model:         manualThinkingModel,
			flatEffort:    "medium",
			wantFields:    map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": float64(10000)}},
			wantMaxTokens: 10000 + defaultThinkingAnswerRoom,
		},
		{
			name:          "a limit below the budget is raised above it",
			model:         manualThinkingModel,
			reasoning:     &core.Reasoning{Effort: "low"},
			maxTokens:     1000,
			wantFields:    map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": float64(5000)}},
			wantMaxTokens: 6024,
		},
		{
			name:          "a limit above the budget is kept",
			model:         manualThinkingModel,
			reasoning:     &core.Reasoning{Effort: "low"},
			maxTokens:     32000,
			wantFields:    map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": float64(5000)}},
			wantMaxTokens: 32000,
		},
		{
			name:          "the budget shrinks under the output ceiling",
			model:         manualThinkingModel,
			reasoning:     &core.Reasoning{Effort: "high"},
			outputCeiling: 4000,
			wantFields:    map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": float64(2976)}},
			wantMaxTokens: 4000,
		},
		{
			name:          "thinking is left out when no budget fits the output ceiling",
			model:         manualThinkingModel,
			reasoning:     &core.Reasoning{Effort: "high"},
			maxTokens:     1024,
			outputCeiling: 1024,
			wantMaxTokens: 1024,
		},
		{
			name:       "effort none sends no thinking where it is off by default",
			model:      manualThinkingModel,
			flatEffort: "none",
		},
		{
			name:      "adaptive thinking with effort",
			model:     adaptiveThinkingModel,
			reasoning: &core.Reasoning{Effort: "xhigh"},
			wantFields: map[string]any{
				"thinking":      map[string]any{"type": "adaptive"},
				"output_config": map[string]any{"effort": "high"},
			},
		},
		{
			name:      "a reasoning summary asks for readable thinking",
			model:     "global.anthropic.claude-opus-4-8",
			reasoning: &core.Reasoning{Effort: "max", Summary: "auto"},
			wantFields: map[string]any{
				"thinking":      map[string]any{"type": "adaptive", "display": "summarized"},
				"output_config": map[string]any{"effort": "max"},
			},
		},
		{
			name:       "effort none disables thinking where it is on by default",
			model:      "us.anthropic.claude-sonnet-5",
			flatEffort: "none",
			wantFields: map[string]any{"thinking": map[string]any{"type": "disabled"}},
		},
		{
			name:          "thinking drops the sampling values Claude rejects with it",
			model:         manualThinkingModel,
			reasoning:     &core.Reasoning{Effort: "low"},
			maxTokens:     8000,
			temperature:   new(0.2),
			wantFields:    map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": float64(5000)}},
			wantMaxTokens: 8000,
		},
		{
			name:          "thinking keeps a top_p it accepts",
			model:         manualThinkingModel,
			reasoning:     &core.Reasoning{Effort: "low"},
			maxTokens:     8000,
			topP:          new(0.99),
			wantFields:    map[string]any{"thinking": map[string]any{"type": "enabled", "budget_tokens": float64(5000)}},
			wantMaxTokens: 8000,
			wantTopP:      new(float32(0.99)),
		},
		{
			name:            "a forced tool call wins over thinking",
			model:           manualThinkingModel,
			reasoning:       &core.Reasoning{Effort: "high"},
			temperature:     new(0.2),
			toolChoice:      "required",
			wantTemperature: new(float32(0.2)),
		},
		{
			name:       "adaptive thinking works alongside forced tool call",
			model:      adaptiveThinkingModel,
			reasoning:  &core.Reasoning{Effort: "medium"},
			toolChoice: "required",
			wantFields: map[string]any{
				"thinking":      map[string]any{"type": "adaptive"},
				"output_config": map[string]any{"effort": "medium"},
			},
		},
		{
			name:            "top_p is dropped next to temperature",
			model:           manualThinkingModel,
			temperature:     new(0.2),
			topP:            new(0.9),
			wantTemperature: new(float32(0.2)),
		},
		{
			name:        "sampling is dropped on models that removed it",
			model:       "us.anthropic.claude-opus-4-8",
			temperature: new(0.2),
		},
		{
			name:            "other model families are left alone",
			model:           "amazon.nova-lite-v1:0",
			reasoning:       &core.Reasoning{Effort: "high"},
			temperature:     new(0.2),
			topP:            new(0.9),
			wantTemperature: new(float32(0.2)),
			wantTopP:        new(float32(0.9)),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &core.ChatRequest{
				Model:       tt.model,
				Messages:    []core.Message{{Role: "user", Content: "hi"}},
				Reasoning:   tt.reasoning,
				Temperature: tt.temperature,
				TopP:        tt.topP,
			}
			if tt.maxTokens > 0 {
				req.MaxTokens = &tt.maxTokens
			}
			if tt.flatEffort != "" {
				req.ExtraFields = core.UnknownJSONFieldsFromMap(map[string]json.RawMessage{
					"reasoning_effort": json.RawMessage(`"` + tt.flatEffort + `"`),
				})
			}
			if tt.toolChoice != nil {
				req.Tools = []map[string]any{forcedTool}
				req.ToolChoice = tt.toolChoice
			}
			ctx := core.WithRequestCeilings(t.Context(), core.RequestCeilings{OutputTokens: tt.outputCeiling})

			parts, err := buildConverseParts(ctx, req)
			require.NoError(t, err)

			assert.Equal(t, tt.wantFields, additionalFields(t, parts))
			if tt.toolChoice == "required" {
				require.NotNil(t, parts.toolCfg)
				assert.IsType(t, &brtypes.ToolChoiceMemberAny{}, parts.toolCfg.ToolChoice)
			}
			infCfg := parts.infCfg
			if infCfg == nil {
				infCfg = &brtypes.InferenceConfiguration{}
			}
			assert.Equal(t, tt.wantMaxTokens, awssdk.ToInt32(infCfg.MaxTokens))
			assert.Equal(t, tt.wantTemperature, infCfg.Temperature)
			assert.Equal(t, tt.wantTopP, infCfg.TopP)
			assert.Equal(t, parts.additional, converseInput(parts).AdditionalModelRequestFields)
			assert.Equal(t, parts.additional, converseStreamInput(parts).AdditionalModelRequestFields)
		})
	}
}

func thinkingExtraFields(t *testing.T, blocks string) core.UnknownJSONFields {
	t.Helper()
	fields, err := core.UnknownJSONFields{}.WithExtraContent(core.ExtraContentVendorAnthropic,
		json.RawMessage(`{"thinking_blocks":`+blocks+`}`))
	require.NoError(t, err)
	return fields
}

func TestConvertMessages_ReplaysSignedThinking(t *testing.T) {
	assistant := core.Message{
		Role:    "assistant",
		Content: "Let me check.",
		ToolCalls: []core.ToolCall{{
			ID: "call_1", Type: "function", Function: core.FunctionCall{Name: "lookup", Arguments: "{}"},
		}},
		ExtraFields: thinkingExtraFields(t, `[
			{"type":"thinking","thinking":"plan","signature":"sig"},
			{"type":"thinking","thinking":"from another provider","signature":""},
			{"type":"redacted_thinking","data":"cmVkYWN0ZWQ="}
		]`),
	}
	messages := []core.Message{{Role: "user", Content: "hi"}, assistant}

	_, converted, err := convertMessages(messages, true)
	require.NoError(t, err)
	require.Len(t, converted, 2)
	content := converted[1].Content
	require.Len(t, content, 4)

	signed, ok := content[0].(*brtypes.ContentBlockMemberReasoningContent)
	require.True(t, ok)
	text, ok := signed.Value.(*brtypes.ReasoningContentBlockMemberReasoningText)
	require.True(t, ok)
	assert.Equal(t, "plan", awssdk.ToString(text.Value.Text))
	assert.Equal(t, "sig", awssdk.ToString(text.Value.Signature))

	redactedBlock, ok := content[1].(*brtypes.ContentBlockMemberReasoningContent)
	require.True(t, ok)
	redacted, ok := redactedBlock.Value.(*brtypes.ReasoningContentBlockMemberRedactedContent)
	require.True(t, ok)
	assert.Equal(t, []byte("redacted"), redacted.Value)

	assert.IsType(t, &brtypes.ContentBlockMemberText{}, content[2])
	assert.IsType(t, &brtypes.ContentBlockMemberToolUse{}, content[3])

	// Only Claude takes its thinking back.
	_, converted, err = convertMessages(messages, false)
	require.NoError(t, err)
	assert.Len(t, converted[1].Content, 2)
}

func reasoningTextBlock(text, signature string) brtypes.ContentBlock {
	block := brtypes.ReasoningTextBlock{Text: awssdk.String(text)}
	if signature != "" {
		block.Signature = awssdk.String(signature)
	}
	return &brtypes.ContentBlockMemberReasoningContent{
		Value: &brtypes.ReasoningContentBlockMemberReasoningText{Value: block},
	}
}

func TestConvertConverseOutput_Reasoning(t *testing.T) {
	out := &bedrockruntime.ConverseOutput{
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Role: brtypes.ConversationRoleAssistant,
			Content: []brtypes.ContentBlock{
				reasoningTextBlock("plan", "sig"),
				&brtypes.ContentBlockMemberReasoningContent{
					Value: &brtypes.ReasoningContentBlockMemberRedactedContent{Value: []byte("redacted")},
				},
				&brtypes.ContentBlockMemberText{Value: "391"},
			},
		}},
		StopReason: brtypes.StopReasonEndTurn,
	}

	msg := convertConverseOutput(manualThinkingModel, out).Choices[0].Message

	assert.Equal(t, "391", msg.Content)
	assert.JSONEq(t, `"plan"`, string(msg.ExtraFields.Lookup("reasoning_content")))
	assert.JSONEq(t, `{"thinking_blocks":[
		{"type":"thinking","thinking":"plan","signature":"sig"},
		{"type":"redacted_thinking","data":"cmVkYWN0ZWQ="}
	]}`, string(msg.ExtraFields.ExtraContent(core.ExtraContentVendorAnthropic)))

	// The replay state a response carries is what a later request restores.
	replayed := thinkingReplayBlocks(msg.ExtraFields)
	require.Len(t, replayed, 2)
	assert.Equal(t, out.Output.(*brtypes.ConverseOutputMemberMessage).Value.Content[:2], replayed)
}

func TestConvertConverseOutput_UnsignedReasoningHasNoReplayState(t *testing.T) {
	out := &bedrockruntime.ConverseOutput{
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Content: []brtypes.ContentBlock{reasoningTextBlock("thoughts", ""), &brtypes.ContentBlockMemberText{Value: "ok"}},
		}},
	}

	msg := convertConverseOutput("deepseek.r1-v1:0", out).Choices[0].Message

	assert.JSONEq(t, `"thoughts"`, string(msg.ExtraFields.Lookup("reasoning_content")))
	assert.Nil(t, msg.ExtraFields.Lookup(core.ExtraContentField))
}

func TestConvertConverseOutput_NoReasoningKeepsMessageShape(t *testing.T) {
	out := &bedrockruntime.ConverseOutput{
		Output: &brtypes.ConverseOutputMemberMessage{Value: brtypes.Message{
			Content: []brtypes.ContentBlock{&brtypes.ContentBlockMemberText{Value: "ok"}},
		}},
	}

	msg := convertConverseOutput("model", out).Choices[0].Message

	assert.True(t, msg.ExtraFields.IsEmpty())
}

// streamDeltas decodes the choice deltas of the SSE chunks a converter has
// buffered.
func streamDeltas(t *testing.T, sc *streamConverter) []map[string]any {
	t.Helper()
	var deltas []map[string]any
	for line := range strings.SplitSeq(string(sc.buf), "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta map[string]any `json:"delta"`
			} `json:"choices"`
		}
		require.NoError(t, json.Unmarshal([]byte(payload), &chunk))
		require.Len(t, chunk.Choices, 1)
		deltas = append(deltas, chunk.Choices[0].Delta)
	}
	return deltas
}

func TestStreamConverter_Reasoning(t *testing.T) {
	sc := newOpenAIStream(nil, manualThinkingModel, providerName)
	reasoningDelta := func(delta brtypes.ReasoningContentBlockDelta) brtypes.ConverseStreamOutput {
		return &brtypes.ConverseStreamOutputMemberContentBlockDelta{Value: brtypes.ContentBlockDeltaEvent{
			ContentBlockIndex: awssdk.Int32(0),
			Delta:             &brtypes.ContentBlockDeltaMemberReasoningContent{Value: delta},
		}}
	}
	for _, event := range []brtypes.ConverseStreamOutput{
		reasoningDelta(&brtypes.ReasoningContentBlockDeltaMemberText{Value: "pl"}),
		reasoningDelta(&brtypes.ReasoningContentBlockDeltaMemberText{Value: "an"}),
		reasoningDelta(&brtypes.ReasoningContentBlockDeltaMemberSignature{Value: "sig"}),
		&brtypes.ConverseStreamOutputMemberContentBlockStop{Value: brtypes.ContentBlockStopEvent{ContentBlockIndex: awssdk.Int32(0)}},
		&brtypes.ConverseStreamOutputMemberContentBlockDelta{Value: brtypes.ContentBlockDeltaEvent{
			ContentBlockIndex: awssdk.Int32(1),
			Delta:             &brtypes.ContentBlockDeltaMemberText{Value: "391"},
		}},
		&brtypes.ConverseStreamOutputMemberContentBlockStop{Value: brtypes.ContentBlockStopEvent{ContentBlockIndex: awssdk.Int32(1)}},
	} {
		sc.handleEvent(event)
	}

	deltas := streamDeltas(t, sc)
	require.Len(t, deltas, 4)
	assert.Equal(t, map[string]any{"reasoning_content": "pl"}, deltas[0])
	assert.Equal(t, map[string]any{"reasoning_content": "an"}, deltas[1])
	assert.Equal(t, map[string]any{core.ExtraContentField: map[string]any{
		core.ExtraContentVendorAnthropic: map[string]any{core.ThinkingBlocksField: []any{
			map[string]any{"type": "thinking", "thinking": "plan", "signature": "sig"},
		}},
	}}, deltas[2])
	assert.Equal(t, map[string]any{"content": "391"}, deltas[3])
}

// TestChatCompletion_ReasoningOnTheWire drives the AWS SDK against a fake
// Converse endpoint: the thinking configuration and the replayed thinking
// have to serialize into the request Bedrock expects, and the reasoning of
// the response has to come back out.
func TestChatCompletion_ReasoningOnTheWire(t *testing.T) {
	server, capture := providertest.JSONServer(t, http.StatusOK, `{
		"output": {"message": {"role": "assistant", "content": [
			{"reasoningContent": {"reasoningText": {"text": "plan", "signature": "sig2"}}},
			{"text": "18C and sunny"}
		]}},
		"stopReason": "end_turn",
		"usage": {"inputTokens": 10, "outputTokens": 20, "totalTokens": 30}
	}`)
	p := &Provider{runtime: bedrockruntime.New(bedrockruntime.Options{
		Region:       "us-east-1",
		BaseEndpoint: awssdk.String(server.URL),
		Credentials:  credentials.NewStaticCredentialsProvider("id", "secret", ""),
	})}
	maxTokens := 8000

	resp, err := p.ChatCompletion(t.Context(), &core.ChatRequest{
		Model:     manualThinkingModel,
		MaxTokens: &maxTokens,
		Reasoning: &core.Reasoning{Effort: "low"},
		Messages: []core.Message{
			{Role: "user", Content: "Weather in Paris?"},
			{
				Role: "assistant",
				ToolCalls: []core.ToolCall{{
					ID: "call_1", Type: "function", Function: core.FunctionCall{Name: "weather", Arguments: `{"city":"Paris"}`},
				}},
				ExtraFields: thinkingExtraFields(t, `[{"type":"thinking","thinking":"call the tool","signature":"sig1"}]`),
			},
			{Role: "tool", ToolCallID: "call_1", Content: "18C"},
		},
	})
	require.NoError(t, err)

	sent := capture.Last(t).JSON(t)
	assert.Equal(t, map[string]any{
		"thinking": map[string]any{"type": "enabled", "budget_tokens": float64(5000)},
	}, sent["additionalModelRequestFields"])
	messages, _ := sent["messages"].([]any)
	require.Len(t, messages, 3)
	assistant, _ := messages[1].(map[string]any)
	content, _ := assistant["content"].([]any)
	require.Len(t, content, 2)
	assert.Equal(t, map[string]any{"reasoningContent": map[string]any{
		"reasoningText": map[string]any{"text": "call the tool", "signature": "sig1"},
	}}, content[0])

	msg := resp.Choices[0].Message
	assert.Equal(t, "18C and sunny", msg.Content)
	assert.JSONEq(t, `"plan"`, string(msg.ExtraFields.Lookup("reasoning_content")))
	assert.JSONEq(t, `{"thinking_blocks":[{"type":"thinking","thinking":"plan","signature":"sig2"}]}`,
		string(msg.ExtraFields.ExtraContent(core.ExtraContentVendorAnthropic)))
}
