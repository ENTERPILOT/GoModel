package openai

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/llmclient"
	"github.com/enterpilot/gomodel/internal/providers"
	"github.com/enterpilot/gomodel/internal/providers/providertest"
)

func decodeSchemaJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &out))
	return out
}

func encodeSchemaJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return string(encoded)
}

func TestIsMoonshotBaseURL(t *testing.T) {
	tests := []struct {
		url  string
		want bool
	}{
		{"https://api.moonshot.ai/v1", true},
		{"https://api.moonshot.cn/v1", true},
		{"https://api.kimi.ai/coding/v1", true},
		{"https://api.kimi.com/coding/v1", true},
		{"https://API.MOONSHOT.AI:443/v1/", true},
		{"https://moonshot.ai/v1", true},
		{"https://api.openai.com/v1", false},
		{"https://evil-moonshot.ai/v1", false},
		{"https://moonshot.ai.attacker.example/v1", false},
		{"http://127.0.0.1:8080/v1", false},
		{"", false},
		{"://bad", false},
	}
	for _, tc := range tests {
		assert.Equal(t, tc.want, isMoonshotBaseURL(tc.url), "url=%q", tc.url)
	}
}

func TestSanitizeMoonshotSchema(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "untyped enums infer scalar types",
			in: `{"type":"object","properties":{
				"status":{"enum":["todo","in_progress","done"]},
				"count":{"enum":[1,2]},
				"ratio":{"enum":[1,2.5]},
				"flag":{"enum":[true,false]},
				"nothing":{"enum":[null]}}}`,
			want: `{"type":"object","properties":{
				"status":{"type":"string","enum":["todo","in_progress","done"]},
				"count":{"type":"integer","enum":[1,2]},
				"ratio":{"type":"number","enum":[1,2.5]},
				"flag":{"type":"boolean","enum":[true,false]},
				"nothing":{"type":"null","enum":[null]}}}`,
		},
		{
			name: "nullable untyped enums get scalar plus null",
			in:   `{"type":"object","properties":{"status":{"enum":["todo",null]},"count":{"enum":[1,null]}}}`,
			want: `{"type":"object","properties":{
				"status":{"type":["string","null"],"enum":["todo",null]},
				"count":{"type":["integer","null"],"enum":[1,null]}}}`,
		},
		{
			name: "mixed-type enum splits into typed anyOf branches",
			in:   `{"type":"object","properties":{"size":{"description":"size","enum":["auto",1,2,null]}}}`,
			want: `{"type":"object","properties":{"size":{"description":"size","anyOf":[
				{"type":"string","enum":["auto"]},
				{"type":"integer","enum":[1,2]},
				{"type":"null"}]}}}`,
		},
		{
			name: "composite nullable enum splits into typed anyOf branches",
			in:   `{"type":"object","properties":{"point":{"enum":[{"x":1},null]}}}`,
			want: `{"type":"object","properties":{"point":{"anyOf":[{"type":"object","enum":[{"x":1}]},{"type":"null"}]}}}`,
		},
		{
			name: "multi-type array beside enum filters values and narrows type",
			in: `{"type":"object","properties":{
				"single":{"type":["string","integer","null"],"enum":["a","b"]},
				"filtered_single":{"type":["string","integer"],"enum":["a",true]},
				"filtered_null":{"type":["string","integer","null"],"enum":[null,true]},
				"multi":{"type":["string","integer"],"enum":["a",1,true]},
				"impossible":{"type":["string","integer"],"enum":[true]}}}`,
			want: `{"type":"object","properties":{
				"single":{"type":"string","enum":["a","b"]},
				"filtered_single":{"type":"string","enum":["a"]},
				"filtered_null":{"type":"null","enum":[null]},
				"multi":{"anyOf":[{"type":"string","enum":["a"]},{"type":"integer","enum":[1]}]},
				"impossible":{"not":{}}}}`,
		},
		{
			name: "empty enum is dropped",
			in:   `{"type":"object","properties":{"mode":{"description":"d","enum":[]}}}`,
			want: `{"type":"object","properties":{"mode":{"description":"d"}}}`,
		},
		{
			name: "null description is dropped",
			in:   `{"type":"object","properties":{"q":{"type":"string","description":null}}}`,
			want: `{"type":"object","properties":{"q":{"type":"string"}}}`,
		},
		{
			name: "tuple items become single schema",
			in: `{"type":"object","properties":{
				"pair":{"type":"array","items":[{"type":"string"},{"type":"integer"}]},
				"single":{"type":"array","items":[{"enum":["a"]}]},
				"none":{"type":"array","items":[]}}}`,
			want: `{"type":"object","properties":{
				"pair":{"type":"array","items":{"anyOf":[{"type":"string"},{"type":"integer"}]}},
				"single":{"type":"array","items":{"type":"string","enum":["a"]}},
				"none":{"type":"array"}}}`,
		},
		{
			name: "boolean schemas become objects while additionalProperties bool stays",
			in: `{"type":"object","properties":{
				"any":true,
				"never":false,
				"list":{"type":"array","items":true},
				"never_list":{"type":"array","items":false},
				"either":{"anyOf":[{"type":"string"},true]}},
				"$defs":{"Anything":true},
				"definitions":{"Nothing":false},
				"additionalProperties":false}`,
			want: `{"type":"object","properties":{
				"any":{},
				"never":{"not":{}},
				"list":{"type":"array","items":{}},
				"never_list":{"type":"array","items":{"not":{}}},
				"either":{"anyOf":[{"type":"string"},{}]}},
				"$defs":{"Anything":{}},
				"definitions":{"Nothing":{"not":{}}},
				"additionalProperties":false}`,
		},
		{
			name: "repairs reach nested schema containers without touching keyword-named properties",
			in: `{"type":"object",
				"properties":{
					"map":{"type":"object","additionalProperties":{"enum":["a"]}},
					"enum":{"type":"array","items":{"type":"string"}},
					"required":{"type":"boolean"},
					"type":{"enum":["x"]}},
				"$defs":{"Status":{"enum":["on","off"]},"Mixed":{"enum":["a",1]}},
				"definitions":{"Pair":{"type":"array","items":[{"type":"string"},{"type":"integer"}]}}}`,
			want: `{"type":"object",
				"properties":{
					"map":{"type":"object","additionalProperties":{"type":"string","enum":["a"]}},
					"enum":{"type":"array","items":{"type":"string"}},
					"required":{"type":"boolean"},
					"type":{"type":"string","enum":["x"]}},
				"$defs":{"Status":{"type":"string","enum":["on","off"]},"Mixed":{"anyOf":[{"type":"string","enum":["a"]},{"type":"integer","enum":[1]}]}},
				"definitions":{"Pair":{"type":"array","items":{"anyOf":[{"type":"string"},{"type":"integer"}]}}}}`,
		},
		{
			name: "ref to definition gaining anyOf in the same pass skips adding parent type",
			in: `{"type":"object",
				"properties":{"v":{"$ref":"#/$defs/U","enum":["a"]}},
				"$defs":{"U":{"enum":["a",1]}}}`,
			want: `{"type":"object",
				"properties":{"v":{"$ref":"#/$defs/U","enum":["a"]}},
				"$defs":{"U":{"anyOf":[{"type":"string","enum":["a"]},{"type":"integer","enum":[1]}]}}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := decodeSchemaJSON(t, tc.in)
			before := encodeSchemaJSON(t, in)

			got, changed := sanitizeMoonshotSchema(in, extractRootDefs(in), 0)
			require.True(t, changed)
			assert.JSONEq(t, tc.want, encodeSchemaJSON(t, got))
			assert.JSONEq(t, before, encodeSchemaJSON(t, in), "input schema must not be mutated")

			again, changedAgain := sanitizeMoonshotSchema(got, extractRootDefs(got), 0)
			assert.False(t, changedAgain, "sanitized schema must be idempotent")
			assert.Equal(t, reflect.ValueOf(got).Pointer(), reflect.ValueOf(again).Pointer())
		})
	}
}

func TestSanitizeMoonshotSchema_PreservesValidConstructs(t *testing.T) {
	cases := map[string]string{
		"plain strict object": `{"type":"object","properties":{"q":{"type":"string","description":"query"}},"required":["q"],"additionalProperties":false}`,
		"empty":               `{}`,
		"typed enums":         `{"type":"object","properties":{"a":{"type":"string","enum":["x"]},"b":{"type":["integer","null"],"enum":[1,null]},"c":{"type":["null","string"],"enum":["x",null]},"d":{"type":"array","enum":[[1]]},"e":{"type":["string"],"enum":["x"]}}}`,
		"at-least-one required in anyOf": `{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}},` +
			`"anyOf":[{"required":["a"]},{"required":["b"]}]}`,
		"narrowing enum beside ref": `{"type":"object","properties":{"color":{"$ref":"#/$defs/Color","type":"string","enum":["red"]}},` +
			`"$defs":{"Color":{"type":"string","enum":["red","blue"]}}}`,
		"untyped enum beside ref to anyOf def": `{"type":"object","properties":{"v":{"$ref":"#/$defs/U","enum":["a"]},"w":{"$ref":"#/definitions/U","enum":["a"]}},` +
			`"$defs":{"U":{"anyOf":[{"type":"string"},{"type":"integer"}]}},"definitions":{"U":{"anyOf":[{"type":"string"},{"type":"integer"}]}}}`,
		"untyped enum beside chained ref to anyOf def": `{"type":"object","properties":{"v":{"$ref":"#/$defs/A","enum":["a"]}},` +
			`"$defs":{"A":{"$ref":"#/$defs/B"},"B":{"anyOf":[{"type":"string"},{"type":"integer"}]}}}`,
		"untyped enum beside cyclic ref": `{"type":"object","properties":{"v":{"$ref":"#/$defs/A","enum":["a"]}},` +
			`"$defs":{"A":{"$ref":"#/$defs/B"},"B":{"$ref":"#/$defs/A"}}}`,
		"mixed enum beside ref to typed def": `{"type":"object","properties":{"v":{"$ref":"#/$defs/S","enum":["a",1]}},` +
			`"$defs":{"S":{"type":"string"}}}`,
		"mixed enum beside existing anyOf": `{"type":"object","properties":{"v":{"enum":["a",1],"anyOf":[{"type":"string"}]}}}`,
		"unsupported keywords ignored upstream": `{"type":"object","properties":{"a":{"oneOf":[{"type":"string"},{"const":1}]},` +
			`"b":{"type":"string","format":"uri","pattern":"^a"},"c":{"const":"x"}}}`,
		"malformed keywords left for upstream": `{"type":"object","properties":"nope","required":"a","enum":"x","anyOf":{},"items":7,"additionalProperties":{"type":"object","properties":{"bad":{"type":7,"enum":["a"]},"bad_list":{"type":["bogus"],"enum":["a"]},"bad_elem":{"type":[7],"enum":["a"]},"bad_sub":42}}}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			in := decodeSchemaJSON(t, raw)
			got, changed := sanitizeMoonshotSchema(in, extractRootDefs(in), 0)
			assert.False(t, changed)
			assert.JSONEq(t, raw, encodeSchemaJSON(t, got))
		})
	}
}

func TestSanitizeMoonshotTools_ShapesAndEdgeCases(t *testing.T) {
	const broken = `{"type":"object","properties":{"status":{"enum":["todo","done"]}}}`
	const fixed = `{"type":"object","properties":{"status":{"type":"string","enum":["todo","done"]}}}`

	t.Run("chat, responses flat, responses namespace, boolean and null parameters", func(t *testing.T) {
		tools := []map[string]any{
			{"type": "function", "function": map[string]any{"name": "chat_fn", "parameters": decodeSchemaJSON(t, broken)}},
			{"type": "function", "name": "resp_fn", "parameters": decodeSchemaJSON(t, broken)},
			{"type": "namespace", "name": "mcp", "tools": []any{
				map[string]any{"type": "function", "name": "ns_fn", "parameters": decodeSchemaJSON(t, broken)},
			}},
			{"type": "function", "function": map[string]any{"name": "bool_true", "parameters": true}},
			{"type": "function", "function": map[string]any{"name": "bool_false", "parameters": false}},
			{"type": "function", "function": map[string]any{"name": "null_params", "parameters": nil}},
			{"type": "function", "function": map[string]any{"name": "no_params"}},
			{"type": "namespace", "name": "clean_ns", "tools": []any{
				"not_a_map",
				map[string]any{"type": "function", "name": "ok_fn", "parameters": decodeSchemaJSON(t, fixed)},
			}},
			{},
			{"type": "web_search"},
		}

		got, changed := SanitizeMoonshotTools(tools)
		require.True(t, changed)
		require.Len(t, got, len(tools))

		assert.JSONEq(t, fixed, encodeSchemaJSON(t, got[0]["function"].(map[string]any)["parameters"]))
		assert.JSONEq(t, fixed, encodeSchemaJSON(t, got[1]["parameters"]))
		nsTools := got[2]["tools"].([]any)
		assert.JSONEq(t, fixed, encodeSchemaJSON(t, nsTools[0].(map[string]any)["parameters"]))
		assert.JSONEq(t, `{}`, encodeSchemaJSON(t, got[3]["function"].(map[string]any)["parameters"]))
		assert.JSONEq(t, `{"not":{}}`, encodeSchemaJSON(t, got[4]["function"].(map[string]any)["parameters"]))
		assert.JSONEq(t, `{}`, encodeSchemaJSON(t, got[5]["function"].(map[string]any)["parameters"]))
		_, hasParams := got[6]["function"].(map[string]any)["parameters"]
		assert.False(t, hasParams)
		assert.Equal(t, map[string]any{"type": "web_search"}, got[9])

		// Original inputs remain untouched.
		assert.JSONEq(t, broken, encodeSchemaJSON(t, tools[0]["function"].(map[string]any)["parameters"]))
		assert.Nil(t, tools[5]["function"].(map[string]any)["parameters"])
	})

	t.Run("in-memory Go int and json.Number enum literals", func(t *testing.T) {
		tools := []map[string]any{{
			"type": "function",
			"function": map[string]any{
				"name": "nums",
				"parameters": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"go_ints":  map[string]any{"enum": []any{1, int64(2)}},
						"json_num": map[string]any{"enum": []any{json.Number("10"), json.Number("2.5")}},
					},
				},
			},
		}}
		got, changed := SanitizeMoonshotTools(tools)
		require.True(t, changed)
		props := got[0]["function"].(map[string]any)["parameters"].(map[string]any)["properties"].(map[string]any)
		assert.Equal(t, "integer", props["go_ints"].(map[string]any)["type"])
		assert.Equal(t, "number", props["json_num"].(map[string]any)["type"])
	})

	t.Run("cyclic in-memory schema terminates safely", func(t *testing.T) {
		cyclic := map[string]any{"type": "object"}
		cyclic["properties"] = map[string]any{"self": cyclic}
		tools := []map[string]any{{
			"type":     "function",
			"function": map[string]any{"name": "cycle", "parameters": cyclic},
		}}
		_, changed := SanitizeMoonshotTools(tools)
		assert.False(t, changed)
	})
}

func TestCompatibleProvider_SanitizesToolsOnlyForMoonshotTargets(t *testing.T) {
	const rawBroken = `{"type":"object","properties":{"status":{"enum":["todo","done"]}}}`
	const rawFixed = `{"type":"object","properties":{"status":{"type":"string","enum":["todo","done"]}}}`

	t.Run("non-Moonshot host forwards schema unchanged", func(t *testing.T) {
		server, capture := providertest.JSONServer(t, http.StatusOK, providertest.ChatCompletionJSON)
		opts := providertest.Options(llmclient.Hooks{})
		opts.HTTPClient = server.Client()
		p := New(providers.ProviderConfig{APIKey: "sk-test", BaseURL: server.URL}, opts)

		_, err := p.ChatCompletion(context.Background(), &core.ChatRequest{
			Model:    "gpt-4o",
			Messages: []core.Message{{Role: "user", Content: "hi"}},
			Tools: []map[string]any{{
				"type":     "function",
				"function": map[string]any{"name": "task", "parameters": decodeSchemaJSON(t, rawBroken)},
			}},
		})
		require.NoError(t, err)

		tools := capture.Last(t).JSON(t)["tools"].([]any)
		fn := tools[0].(map[string]any)["function"].(map[string]any)
		assert.JSONEq(t, rawBroken, encodeSchemaJSON(t, fn["parameters"]))
	})

	t.Run("Moonshot host sanitizes Chat and Responses tools", func(t *testing.T) {
		server, capture := providertest.RouteServer(t, map[string]http.HandlerFunc{
			"/v1/chat/completions": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(providertest.ChatCompletionJSON))
			},
			"/v1/responses": func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"resp_1","object":"response","status":"completed","model":"kimi-k3.1-pro","output":[]}`))
			},
		})
		target, err := url.Parse(server.URL)
		require.NoError(t, err)
		opts := providertest.Options(llmclient.Hooks{})
		opts.HTTPClient = &http.Client{Transport: redirectTransport{target: target}}
		p := New(providers.ProviderConfig{APIKey: "sk-moonshot", BaseURL: "https://api.moonshot.ai/v1"}, opts)

		_, err = p.ChatCompletion(context.Background(), &core.ChatRequest{
			Model:    "kimi-k3.1-pro",
			Messages: []core.Message{{Role: "user", Content: "hi"}},
			Tools: []map[string]any{{
				"type":     "function",
				"function": map[string]any{"name": "task", "parameters": decodeSchemaJSON(t, rawBroken)},
			}},
		})
		require.NoError(t, err)

		_, err = p.Responses(context.Background(), &core.ResponsesRequest{
			Model: "kimi-k3.1-pro",
			Input: "hi",
			Tools: []map[string]any{{"type": "function", "name": "task", "parameters": decodeSchemaJSON(t, rawBroken)}},
		})
		require.NoError(t, err)

		recorded := capture.All()
		require.Len(t, recorded, 2)
		assert.Equal(t, "/v1/chat/completions", recorded[0].Path)
		chatFn := recorded[0].JSON(t)["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)
		assert.JSONEq(t, rawFixed, encodeSchemaJSON(t, chatFn["parameters"]))
		assert.Equal(t, "/v1/responses", recorded[1].Path)
		respTool := recorded[1].JSON(t)["tools"].([]any)[0].(map[string]any)
		assert.JSONEq(t, rawFixed, encodeSchemaJSON(t, respTool["parameters"]))
	})
}

func buildBenchMCPTools(t testing.TB, count int, untypedEnum bool) []map[string]any {
	t.Helper()
	enumSchema := `"status":{"type":"string","enum":["todo","in_progress","done"]}`
	if untypedEnum {
		enumSchema = `"status":{"enum":["todo","in_progress","done"]}`
	}
	raw := `{"type":"object","properties":{` +
		`"id":{"type":"string","description":"Task identifier"},` +
		`"title":{"type":"string","description":"Short summary"},` +
		`"priority":{"type":"integer","description":"1-5"},` +
		`"tags":{"type":"array","items":{"type":"string"}},` +
		`"assignee":{"anyOf":[{"type":"string"},{"type":"null"}]},` +
		enumSchema +
		`},"required":["id","status"],"additionalProperties":false}`

	tools := make([]map[string]any, count)
	for i := range count {
		var params map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &params))
		tools[i] = map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        fmt.Sprintf("mcp_tool_%d", i),
				"description": "Manage tasks in the project tracker",
				"parameters":  params,
			},
		}
	}
	return tools
}

func TestSanitizeMoonshotTools_ZeroAllocsOnCleanCatalog(t *testing.T) {
	clean := buildBenchMCPTools(t, 20, false)
	allocs := testing.AllocsPerRun(100, func() {
		out, changed := SanitizeMoonshotTools(clean)
		if changed || len(out) != 20 {
			panic("unexpected mutation on clean catalog")
		}
	})
	assert.Zero(t, allocs)
}

func BenchmarkSanitizeMoonshotTools(b *testing.B) {
	clean20 := buildBenchMCPTools(b, 20, false)
	dirty20 := buildBenchMCPTools(b, 20, true)

	b.Run("no_tools", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, changed := SanitizeMoonshotTools(nil); changed {
				b.Fatal("unexpected change")
			}
		}
	})

	b.Run("clean_20_mcp_tools", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, changed := SanitizeMoonshotTools(clean20); changed {
				b.Fatal("unexpected change")
			}
		}
	})

	b.Run("dirty_20_mcp_tools", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, changed := SanitizeMoonshotTools(dirty20); !changed {
				b.Fatal("expected change")
			}
		}
	})
}
