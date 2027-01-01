package exchange

import (
	"testing"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatRequestToolPlanReasoning(t *testing.T) {
	req := decodeChat(t, `{"model":"m","messages":[
        {"role":"assistant","content":"hello","reasoning_content":"first","reasoning":"second","tool_plan":"plan"},
        {"role":"assistant","content":"hello","reasoning_content":"plan","reasoning":"plan","tool_plan":"plan"},
        {"role":"user","content":"hi","tool_plan":"ignored"},
        {"role":"assistant","content":"hi","tool_plan":""},
        {"role":"assistant","content":"hi","tool_plan":null},
        {"role":"assistant","content":"hi","tool_plan":{}}
    ]}`)
	p, err := FromChatRequest(req)
	require.NoError(t, err)
	targets := p.ReasoningTargets()
	var texts []string
	for _, target := range targets {
		texts = append(texts, target.Text)
	}
	require.Equal(t, []string{"first", "second", "plan", "plan", "plan"}, texts)
	unedited, err := ApplyToChatRequest(req, p)
	require.NoError(t, err)
	assert.Equal(t, string(mustJSON(t, req)), string(mustJSON(t, unedited)))
	require.NoError(t, p.SetTargetText(targets[2], "changed plan"))
	require.NoError(t, p.SetTargetText(targets[4], "another plan"))
	applied, err := ApplyToChatRequest(req, p)
	require.NoError(t, err)
	assert.JSONEq(t, `{"role":"assistant","content":"hello","reasoning_content":"first","reasoning":"second","tool_plan":"changed plan"}`, messageJSON(t, applied.Messages[0]))
	assert.JSONEq(t, `{"role":"assistant","content":"hello","reasoning_content":"plan","reasoning":"plan","tool_plan":"another plan"}`, messageJSON(t, applied.Messages[1]))
	assert.Equal(t, `"plan"`, string(req.Messages[0].ExtraFields.Lookup("tool_plan")))
	for i := 2; i < len(req.Messages); i++ {
		assert.Equal(t, messageJSON(t, req.Messages[i]), messageJSON(t, applied.Messages[i]))
	}
}

func TestChatResponseToolPlanRemainsVendorField(t *testing.T) {
	var resp core.ChatResponse
	require.NoError(t, json.Unmarshal([]byte(`{"id":"r","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi","reasoning":"think","tool_plan":"plan"},"finish_reason":"stop"}]}`), &resp))
	c, err := FromChatResponse(&resp)
	require.NoError(t, err)
	targets := c.ReasoningTargets()
	require.Len(t, targets, 1)
	require.NoError(t, c.SetTargetText(targets[0], "thought"))
	applied, err := ApplyToChatResponse(&resp, c)
	require.NoError(t, err)
	assert.JSONEq(t, `{"role":"assistant","content":"hi","reasoning":"thought","tool_plan":"plan"}`, messageJSON(t, applied.Choices[0].Message))
}
