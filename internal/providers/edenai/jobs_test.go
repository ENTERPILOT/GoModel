package edenai

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMatchJobRoute(t *testing.T) {
	const route = "universal-ai/async"
	for _, tt := range []struct{ provider, method, path string }{
		{"openai", "POST", route},
		{"openai", "GET", route + "/job"},
		{"edenai", "POST", "universal-ai"},
		{"edenai", "GET", route},
		{"edenai", "POST", route + "/job"},
		{"edenai", "DELETE", route + "/job"},
		{"edenai", "GET", route + "/job/output"},
		{"edenai", "GET", route + "/.."},
	} {
		assert.Nil(t, MatchJobRoute(tt.provider, tt.method, tt.path), "%+v", tt)
	}

	submit := MatchJobRoute("edenai", "POST", "/"+route+"/?a=1")
	require.NotNil(t, submit)
	assert.True(t, submit.IsSubmission())
	for _, bad := range []any{nil, 42, "", ".", "..", "a/b", "a\x00b"} {
		id, _, cost := submit.Parse(map[string]any{"public_id": bad, "status": "success", "cost": 1})
		assert.Empty(t, id)
		assert.Nil(t, cost)
	}
	id, model, cost := submit.Parse(map[string]any{"public_id": "job.1", "status": "success", "model": "m", "cost": 0.01})
	assert.Equal(t, "job.1", id)
	assert.Equal(t, "m", model)
	assert.Equal(t, 0.01, cost)
}

func TestOCRJobRequiresOneSuccessfulResult(t *testing.T) {
	poll := MatchJobRoute("edenai", "GET", "ocr/ocr_async/job/")
	require.NotNil(t, poll)
	assert.False(t, poll.IsSubmission())
	success := map[string]any{"final_status": "succeeded", "cost": 0.01}
	for _, body := range []map[string]any{
		{"status": "processing", "results": map[string]any{"a": success}},
		{"status": "finished", "results": map[string]any{"a": success, "b": success}},
		{"status": "finished", "results": map[string]any{"a": nil}},
		{"status": "finished", "results": map[string]any{"a": map[string]any{"final_status": "failed", "cost": 1}}},
		{"status": "success", "cost": 1},
	} {
		_, _, cost := poll.Parse(body)
		assert.Nil(t, cost)
	}
}
