package core

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFileReferences(t *testing.T) {
	tests := []struct {
		name string
		body string
		want []string
		// wantMentions are the IDs named by a fileid:// URI in a string.
		wantMentions []string
	}{
		{name: "chat file part", body: `{"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"file","file":{"file_id":"file-1"}}]}]}`, want: []string{"file-1"}},
		{name: "responses input_file", body: `{"input":[{"role":"user","content":[{"type":"input_file","file_id":"file-1"}]}]}`, want: []string{"file-1"}},
		{name: "responses input_image", body: `{"input":[{"role":"user","content":[{"type":"input_image","file_id":"file-1"}]}]}`, want: []string{"file-1"}},
		{name: "responses part with the chat nesting", body: `{"input":[{"content":[{"type":"input_file","file":{"file_id":"file-1"}}]}]}`, want: []string{"file-1"}},
		{name: "chat part with the flat form", body: `{"messages":[{"content":[{"type":"file","file_id":"file-1"}]}]}`, want: []string{"file-1"}},
		{name: "anthropic document source", body: `{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"file","file_id":"file-1"}}]}]}`, want: []string{"file-1"}},
		{name: "anthropic source inside a tool result", body: `{"messages":[{"content":[{"type":"tool_result","content":[{"type":"image","source":{"type":"file","file_id":"file-1"}}]}]}]}`, want: []string{"file-1"}},
		{name: "anthropic container upload", body: `{"messages":[{"content":[{"type":"container_upload","file_id":"file-1"}]}]}`, want: []string{"file-1"}},
		{name: "code interpreter container", body: `{"tools":[{"type":"code_interpreter","container":{"type":"auto","file_ids":["file-1","file-2"]}}]}`, want: []string{"file-1", "file-2"}},
		{name: "shell environment", body: `{"tools":[{"type":"shell","environment":{"type":"container_auto","file_ids":["file-1"]}}]}`, want: []string{"file-1"}},
		{name: "file URIs in message text", body: `{"messages":[{"role":"system","content":"fileid://file-1,fileid://file-2"},{"role":"user","content":[{"type":"text","text":"read fileid://file-3."}]}]}`, wantMentions: []string{"file-1", "file-2", "file-3"}},
		{name: "file URI in another case, escaped, and spaced", body: `{"messages":[{"content":"FileID:\/\/file-1 file\u0069d:// file-2 fileid:///file-3"}]}`, wantMentions: []string{"file-1", "file-2", "file-3"}},
		{name: "file URI repeating its scheme", body: `{"messages":[{"content":"fileid://fileid://file-1"}]}`, wantMentions: []string{"fileid", "file-1"}},
		{name: "file URI scheme without an ID", body: `{"messages":[{"role":"user","content":"what is fileid://? or ://"}]}`},
		{name: "file URI in a member name", body: `{"metadata":{"fileid://file-1":"x"}}`},
		{name: "computer screenshot", body: `{"input":[{"type":"computer_call_output","output":{"type":"computer_screenshot","file_id":"file-1"}}]}`, want: []string{"file-1"}},
		{name: "image generation mask", body: `{"tools":[{"type":"image_generation","input_image_mask":{"file_id":"file-1"}}]}`, want: []string{"file-1"}},
		{name: "prompt variable", body: `{"prompt":{"id":"pmpt_1","variables":{"doc":{"type":"input_file","file_id":"file-1"}}}}`, want: []string{"file-1"}},
		{name: "type after the id", body: `{"input":[{"content":[{"file_id":"file-1","type":"input_file"}]}]}`, want: []string{"file-1"}},
		{name: "member names in another case", body: `{"input":[{"content":[{"TYPE":"input_file","File_ID":"file-1"}]}]}`, want: []string{"file-1"}},
		{name: "escaped member names", body: `{"input":[{"content":[{"t\u0079pe":"input_file","file\u005fid":"file-1"}]}]}`, want: []string{"file-1"}},
		{name: "repeated members all count", body: `{"input":[{"content":[{"type":"text","type":"input_file","file_id":"file-1","file_id":"file-2"}]}]}`, want: []string{"file-1", "file-2"}},
		{name: "batch item bodies", body: `{"requests":[{"custom_id":"1","url":"/v1/chat/completions","body":{"messages":[{"content":[{"type":"file","file":{"file_id":"file-1"}}]}]}}]}`, want: []string{"file-1"}},
		{name: "several values, as in a batch file", body: `{"body":{"input":[{"content":[{"type":"input_file","file_id":"file-1"}]}]}}` + "\n\n" + `{"body":{"input":[{"content":[{"type":"input_file","file_id":"file-2"}]}]}}` + "\n", want: []string{"file-1", "file-2"}},
		{name: "tool argument is not a reference", body: `{"messages":[{"content":[{"type":"tool_use","name":"read","input":{"file_id":"mine"}}]}]}`},
		{name: "replayed annotation is not a reference", body: `{"input":[{"content":[{"type":"output_text","text":"x","annotations":[{"type":"container_file_citation","file_id":"cfile_1"},{"type":"file_citation","file_id":"file-1"}]}]}]}`},
		{name: "metadata is not a reference", body: `{"metadata":{"file_id":"mine"},"input":"hi"}`},
		{name: "schema property is not a reference", body: `{"tools":[{"type":"function","function":{"parameters":{"type":"object","properties":{"file_id":{"type":"string"},"file_ids":{"type":"array"}}}}}]}`},
		{name: "file data and url are not references", body: `{"input":[{"content":[{"type":"input_file","file_data":"data:text/plain;base64,aGk=","file_url":"https://example.com/a.pdf"}]}]}`},
		{name: "file ids outside a container or environment", body: `{"attachments":{"file_ids":["mine"]}}`},
		{name: "not an object", body: `"file_id"`},
		{name: "empty body"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, mentions, err := FileReferences([]byte(tt.body))

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantMentions, mentions)
		})
	}
}

func TestFileReferences_RejectsBodiesItCannotRead(t *testing.T) {
	for name, body := range map[string]string{
		"truncated":      `{"input":[{"type":"input_file","file_id":"file-1"}`,
		"trailing data":  `{"input":"hi"} trailing`,
		"not JSON":       `--boundary`,
		"single quotes":  `{'type':'input_file','file_id':'file-1'}`,
		"trailing comma": `{"type":"input_file","file_id":"file-1",}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := FileReferences([]byte(body))

			assert.Error(t, err)
		})
	}
}

// A reference at the bottom of a deeply nested body is found in one read, so
// such a body cannot hold a core for seconds.
func TestFileReferences_ReadsDeeplyNestedBodiesOnce(t *testing.T) {
	const depth = 9000
	body := `{"input":` + strings.Repeat("[", depth) + `{"type":"input_file","file_id":"file-1"},"` + strings.Repeat("a", 1<<20) + `"` + strings.Repeat("]", depth) + `}`

	got, _, err := FileReferences([]byte(body))

	require.NoError(t, err)
	assert.Equal(t, []string{"file-1"}, got)
}
