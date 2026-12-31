package core

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// batchInputFile serves one JSONL input file and records the rewritten one.
type batchInputFile struct {
	data    []byte
	created []byte
}

func (f *batchInputFile) GetFileContent(context.Context, string, string) (*FileContentResponse, error) {
	return &FileContentResponse{Data: f.data}, nil
}

func (f *batchInputFile) CreateFile(_ context.Context, _ string, req *FileCreateRequest) (*FileObject, error) {
	f.created = req.Content
	return &FileObject{ID: "file-rewritten"}, nil
}

// checkedBatchItems runs the input file through RewriteBatchSource with an
// identity rewrite, recording the custom_id of each item it checked.
func checkedBatchItems(t *testing.T, endpoint string, file *batchInputFile, operations ...Operation) ([]string, error) {
	t.Helper()
	var checked []string
	_, err := RewriteBatchSource(context.Background(), "openai", &BatchRequest{InputFileID: "file-in", Endpoint: endpoint}, file, operations,
		func(_ context.Context, item BatchRequestItem, _ *DecodedBatchItemRequest) (json.RawMessage, error) {
			checked = append(checked, item.CustomID)
			return item.Body, nil
		})
	return checked, err
}

const batchChatBody = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`

// A line the gateway cannot check is refused rather than forwarded: its model
// access and guardrails would otherwise never run.
func TestRewriteBatchSource_RefusesLinesItCannotCheck(t *testing.T) {
	tests := []struct {
		name    string
		line    string
		wantErr string
	}{
		{name: "legacy completions", line: `{"custom_id":"1","method":"POST","url":"/v1/completions","body":{"model":"gpt-3.5-turbo-instruct","prompt":"hi"}}`, wantErr: `unsupported batch url "/v1/completions"`},
		{name: "moderations", line: `{"custom_id":"1","method":"POST","url":"/v1/moderations","body":{"model":"omni-moderation-latest","input":"hi"}}`, wantErr: "unsupported batch url"},
		{name: "doubled slash", line: `{"custom_id":"1","url":"/v1//chat/completions","body":` + batchChatBody + `}`, wantErr: "unsupported batch url"},
		{name: "upper-case path", line: `{"custom_id":"1","url":"/V1/chat/completions","body":` + batchChatBody + `}`, wantErr: "unsupported batch url"},
		{name: "path below a supported endpoint", line: `{"custom_id":"1","url":"/v1/responses/compact","body":{"model":"gpt-4o-mini","input":"hi"}}`, wantErr: "unsupported batch url"},
		{name: "non-POST method", line: `{"custom_id":"1","method":"GET","url":"/v1/chat/completions","body":` + batchChatBody + `}`, wantErr: "batch items must use POST"},
		{name: "no body", line: `{"custom_id":"1","url":"/v1/chat/completions"}`, wantErr: "body is required"},
		{name: "body twice", line: `{"custom_id":"1","url":"/v1/chat/completions","body":{"model":"forbidden","messages":[]},"body":` + batchChatBody + `}`, wantErr: `key "body" is repeated`},
		{name: "body and Body", line: `{"custom_id":"1","url":"/v1/chat/completions","body":{"model":"forbidden","messages":[]},"Body":` + batchChatBody + `}`, wantErr: `key "Body" is not a batch item field`},
		{name: "model twice", line: `{"custom_id":"1","url":"/v1/chat/completions","body":{"model":"forbidden","model":"gpt-4o-mini","messages":[]}}`, wantErr: `key "model" is repeated`},
		{name: "model repeated through an escape", line: `{"custom_id":"1","url":"/v1/chat/completions","body":{"model":"forbidden","mo\u0064el":"gpt-4o-mini","messages":[]}}`, wantErr: `key "model" is repeated`},
		{name: "repeat after a repeated empty key", line: `{"custom_id":"1","url":"/v1/chat/completions","body":{"":0,"":1,"model":"forbidden","model":"gpt-4o-mini","messages":[]}}`, wantErr: `key "" is repeated`},
		{name: "model and Model", line: `{"custom_id":"1","url":"/v1/chat/completions","body":{"model":"forbidden","Model":"gpt-4o-mini","messages":[]}}`, wantErr: `keys "model" and "Model" differ only in case`},
		{name: "nested key repeated", line: `{"custom_id":"1","url":"/v1/chat/completions","body":{"model":"gpt-4o-mini","messages":[{"role":"user","content":"x","content":"y"}]}}`, wantErr: `key "content" is repeated`},
		{name: "keys equal under Unicode case folding", line: `{"custom_id":"1","url":"/v1/chat/completions","body":{"model":"gpt-4o-mini","messages":[],"meſſages":[{"role":"user","content":"x"}]}}`, wantErr: "differ only in case"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checked, err := checkedBatchItems(t, "/v1/chat/completions", &batchInputFile{data: []byte(tt.line + "\n")},
				OperationChatCompletions, OperationResponses, OperationEmbeddings)

			require.Error(t, err)
			assert.Contains(t, err.Error(), "batch input file line 1")
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Empty(t, checked)
		})
	}
}

// An item a preparer does not rewrite (guardrails leave embeddings alone) is
// still refused when the gateway cannot check it.
func TestRewriteBatchSource_RefusesUncheckableLinesOutsideTheOperations(t *testing.T) {
	file := &batchInputFile{data: []byte(`{"custom_id":"1","url":"/v1/moderations","body":{"input":"hi"}}` + "\n")}

	_, err := checkedBatchItems(t, "/v1/chat/completions", file, OperationChatCompletions, OperationResponses)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported batch url")
}

func TestRewriteBatchSource_RefusesAnUnsupportedBatchEndpoint(t *testing.T) {
	_, err := checkedBatchItems(t, "/v1/completions", &batchInputFile{}, OperationChatCompletions)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `unsupported batch endpoint "/v1/completions"`)
}

// A refused URL is named by its path alone: its query or user info can carry
// a credential, and the message is returned to the caller and logged.
func TestRewriteBatchSource_KeepsCredentialsOutOfTheURLError(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		url      string
		wantErr  string
	}{
		{name: "query on an item", endpoint: "/v1/chat/completions", url: "/openai/deployments/d/chat/completions?api-key=hunter2", wantErr: `unsupported batch url "/openai/deployments/d/chat/completions"`},
		{name: "user info on an item", endpoint: "/v1/chat/completions", url: "https://user:hunter2@provider.example/v1/completions", wantErr: `unsupported batch url "/v1/completions"`},
		{name: "query without a path", endpoint: "/v1/chat/completions", url: "?api-key=hunter2", wantErr: `unsupported batch url ""`},
		{name: "query on the batch endpoint", endpoint: "/v1/completions?api-key=hunter2", url: "/v1/chat/completions", wantErr: `unsupported batch endpoint "/v1/completions"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			line, err := json.Marshal(BatchRequestItem{CustomID: "1", URL: tt.url, Body: json.RawMessage(batchChatBody)})
			require.NoError(t, err)

			_, err = checkedBatchItems(t, tt.endpoint, &batchInputFile{data: append(line, '\n')}, OperationChatCompletions)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.NotContains(t, err.Error(), "hunter2")
		})
	}
}

// A repeated key is found in one read of the body however deep it nests, so
// a small, deeply nested line cannot hold a core for seconds.
func TestCheckBatchJSONKeys_ReadsDeeplyNestedBodiesOnce(t *testing.T) {
	const depth = 9000
	body := func(value string) []byte {
		return []byte(`{"model":"gpt-4o-mini","messages":[],"metadata":` + strings.Repeat("[", depth) + value + strings.Repeat("]", depth) + `}`)
	}

	start := time.Now()
	err := checkBatchJSONKeys(body(`"` + strings.Repeat("a", 1<<20) + `"`))
	elapsed := time.Since(start)

	require.NoError(t, err)
	// Rescanning the value at every level took seconds here; one read takes
	// about a millisecond, so the bound holds on a slow, race-enabled run.
	assert.Less(t, elapsed, time.Second)

	err = checkBatchJSONKeys(body(`{"k":1,"k":2}`))

	require.Error(t, err)
	assert.Contains(t, err.Error(), `key "k" is repeated`)
}

// Supported lines are checked and forwarded unchanged, including the
// unversioned paths Azure OpenAI batch files use and keys that differ only in
// case below the top level, as a tool schema's properties can.
func TestRewriteBatchSource_ForwardsCheckableLinesUnchanged(t *testing.T) {
	lines := strings.Join([]string{
		`{"custom_id":"chat","method":"POST","url":"/v1/chat/completions","body":` + batchChatBody + `}`,
		`{"custom_id":"azure","method":"POST","url":"/chat/completions","body":` + batchChatBody + `}`,
		`{"custom_id":"default","method":"POST","body":` + batchChatBody + `}`,
		`{"custom_id":"schema","method":"POST","url":"/v1/chat/completions","body":{"model":"gpt-4o-mini","messages":[],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"id":{"type":"string"},"ID":{"type":"string"}}}}}]}}`,
		`{"custom_id":"embed","method":"POST","url":"/v1/embeddings","body":{"model":"text-embedding-3-small","input":"hi"}}`,
	}, "\n") + "\n"
	file := &batchInputFile{data: []byte(lines)}

	checked, err := checkedBatchItems(t, "/v1/chat/completions", file, OperationChatCompletions, OperationResponses)

	require.NoError(t, err)
	assert.Equal(t, []string{"chat", "azure", "default", "schema"}, checked)
	assert.Nil(t, file.created, "unchanged lines need no new input file")
}

// A URL accepted generously is forwarded as the path that was checked, so
// the provider runs the endpoint the gateway authorized.
func TestRewriteBatchSource_ForwardsTheCheckedPath(t *testing.T) {
	file := &batchInputFile{data: []byte(`{"custom_id":"1","url":"https://provider.example/v1/responses/?trace=1","body":{"model":"gpt-4o-mini","input":"hi"}}` + "\n")}

	checked, err := checkedBatchItems(t, "/v1/chat/completions", file, OperationResponses)

	require.NoError(t, err)
	assert.Equal(t, []string{"1"}, checked)
	require.NotNil(t, file.created)
	var forwarded BatchRequestItem
	require.NoError(t, json.Unmarshal(file.created, &forwarded))
	assert.Equal(t, "/v1/responses", forwarded.URL)
}

// The rewrite callback gets a file line as it was written, as it does an
// inline item; the path and method are normalized only in what is forwarded.
func TestRewriteBatchSource_PassesTheWrittenLineToTheRewrite(t *testing.T) {
	const url = "https://provider.example/v1/responses/?trace=1"
	file := &batchInputFile{data: []byte(`{"custom_id":"1","method":"post","url":"` + url + `","body":{"model":"gpt-4o-mini","input":"hi"}}` + "\n")}
	var seen BatchRequestItem

	_, err := RewriteBatchSource(context.Background(), "openai", &BatchRequest{InputFileID: "file-in"}, file, []Operation{OperationResponses},
		func(_ context.Context, item BatchRequestItem, _ *DecodedBatchItemRequest) (json.RawMessage, error) {
			seen = item
			return item.Body, nil
		})

	require.NoError(t, err)
	assert.Equal(t, url, seen.URL)
	assert.Equal(t, "post", seen.Method)
	var forwarded BatchRequestItem
	require.NoError(t, json.Unmarshal(file.created, &forwarded))
	assert.Equal(t, "/v1/responses", forwarded.URL)
	assert.Equal(t, "POST", forwarded.Method)
}

// A method accepted generously is forwarded as POST, the method that was
// checked, and so is an item that leaves it out: OpenAI requires one.
func TestRewriteBatchSource_ForwardsPOSTAsTheMethod(t *testing.T) {
	tests := []struct {
		name          string
		method        string
		wantMethod    string
		wantRewritten bool
	}{
		{name: "lower case", method: `"method":"post",`, wantMethod: "POST", wantRewritten: true},
		{name: "padded", method: `"method":" POST ",`, wantMethod: "POST", wantRewritten: true},
		{name: "canonical", method: `"method":"POST",`, wantMethod: "POST"},
		{name: "omitted", wantMethod: "POST", wantRewritten: true},
	}
	identity := func(_ context.Context, item BatchRequestItem, _ *DecodedBatchItemRequest) (json.RawMessage, error) {
		return item.Body, nil
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := `{"custom_id":"1",` + tt.method + `"url":"/v1/chat/completions","body":` + batchChatBody + `}`

			file := &batchInputFile{data: []byte(item + "\n")}
			_, err := checkedBatchItems(t, "", file, OperationChatCompletions)
			require.NoError(t, err)
			if tt.wantRewritten {
				var forwarded BatchRequestItem
				require.NoError(t, json.Unmarshal(file.created, &forwarded))
				assert.Equal(t, tt.wantMethod, forwarded.Method)
			} else {
				assert.Nil(t, file.created, "the line is forwarded as written")
			}

			var req BatchRequest
			require.NoError(t, json.Unmarshal([]byte(`{"requests":[`+item+`]}`), &req))
			result, err := RewriteBatchSource(context.Background(), "openai", &req, nil, []Operation{OperationChatCompletions}, identity)
			require.NoError(t, err)
			assert.Equal(t, tt.wantMethod, result.Request.Requests[0].Method)
		})
	}
}

// Inline items follow the same rules, including a case variant of an item
// field, which would otherwise be forwarded beside the checked body.
func TestRewriteBatchSource_ChecksInlineItems(t *testing.T) {
	tests := []struct {
		name    string
		item    string
		wantErr string
		wantURL string
	}{
		{name: "unsupported url", item: `{"custom_id":"1","url":"/v1/completions","body":{"model":"m","prompt":"hi"}}`, wantErr: "batch item 0: unsupported batch url"},
		{name: "body twice", item: `{"custom_id":"1","url":"/v1/chat/completions","body":{"model":"forbidden","messages":[]},"body":` + batchChatBody + `}`, wantErr: `key "body" is repeated`},
		{name: "url twice", item: `{"custom_id":"1","url":"/v1/completions","url":"/v1/chat/completions","body":` + batchChatBody + `}`, wantErr: `key "url" is repeated`},
		{name: "case variant of body", item: `{"custom_id":"1","url":"/v1/chat/completions","body":` + batchChatBody + `,"Body":{"model":"forbidden","messages":[]}}`, wantErr: `key "Body" is not a batch item field`},
		{name: "model and Model", item: `{"custom_id":"1","url":"/v1/chat/completions","body":{"Model":"forbidden","model":"gpt-4o-mini","messages":[]}}`, wantErr: "differ only in case"},
		{name: "full url", item: `{"custom_id":"1","url":"https://provider.example/v1/chat/completions/","body":` + batchChatBody + `}`, wantURL: "/v1/chat/completions"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req BatchRequest
			if err := json.Unmarshal([]byte(`{"endpoint":"/v1/chat/completions","requests":[`+tt.item+`]}`), &req); err != nil {
				require.NotEmpty(t, tt.wantErr, "decode: %v", err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}

			result, err := RewriteBatchSource(context.Background(), "openai", &req, nil, []Operation{OperationChatCompletions},
				func(_ context.Context, item BatchRequestItem, _ *DecodedBatchItemRequest) (json.RawMessage, error) {
					return item.Body, nil
				})

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantURL, result.Request.Requests[0].URL)
		})
	}
}

// An inline item that does not decode is named by its index, like the items
// refused later, so the caller learns which one to fix.
func TestBatchRequestJSON_NamesTheInlineItemThatDoesNotDecode(t *testing.T) {
	valid := `{"custom_id":"0","url":"/v1/chat/completions","body":` + batchChatBody + `}`
	tests := []struct {
		name     string
		body     string
		wantItem string
	}{
		{name: "repeated key in the second item", body: `{"requests":[` + valid + `,{"custom_id":"1","url":"/v1/chat/completions","body":{"model":"a","model":"b","messages":[]}}]}`, wantItem: `batch item 1: key "model" is repeated`},
		{name: "wrong type in the first item", body: `{"requests":[{"custom_id":1},` + valid + `]}`, wantItem: "batch item 0: "},
		{name: "bad item in an earlier requests member", body: `{"requests":[` + valid + `,{"custom_id":1}],"requests":[` + valid + `]}`, wantItem: "batch item 1: "},
		{name: "error outside the items", body: `{"requests":"none"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req BatchRequest

			err := json.Unmarshal([]byte(tt.body), &req)

			require.Error(t, err)
			if tt.wantItem == "" {
				assert.NotContains(t, err.Error(), "batch item")
				return
			}
			assert.Contains(t, err.Error(), tt.wantItem)
		})
	}
}

func TestFoldJSONKey(t *testing.T) {
	assert.Equal(t, "state", FoldJSONKey("state"))
	assert.Equal(t, "state", FoldJSONKey("STATE"))
	assert.Equal(t, "state", FoldJSONKey("ſtate"))
	assert.Equal(t, "questions", FoldJSONKey("queſtions"))
	assert.Equal(t, "kkelvin", FoldJSONKey("\u212akelvin"))

	// Every Unicode SimpleFold orbit maps to one canonical key, and distinct
	// orbits stay distinct.
	seenOrbits := map[string]rune{}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		folded := FoldJSONKey(string(r))
		if prior, ok := seenOrbits[folded]; ok {
			require.True(t, strings.EqualFold(string(prior), string(r)), "FoldJSONKey merged unrelated runes %U and %U", prior, r)
			continue
		}
		seenOrbits[folded] = r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			require.Equal(t, folded, FoldJSONKey(string(next)), "SimpleFold orbit mismatch for %U and %U", r, next)
		}
	}
}
