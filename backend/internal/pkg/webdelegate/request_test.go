package webdelegate

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOnlyDeclaredBuiltinsAreDelegated(t *testing.T) {
	for _, body := range []string{
		`{"model":"deepseek-flash-cyber","input":"web_search"}`,
		`{"tools":[{"type":"function","name":"web_search"},{"type":"mcp","server_label":"web_fetch"},{"name":"deepseek_read_url","input_schema":{}},{"type":"safety_check"},{"type":"title"}]}`,
		`{"tools":[{"type":"web_search_custom"}],"input":[{"type":"web_search_call"}]}`,
	} {
		for _, p := range []Protocol{Responses, Chat, Messages} {
			require.Nil(t, Prepare(p, []byte(body)))
		}
	}
	body := []byte(`{"model":"d","input":[{"type":"web_search_call","action":{"query":"old"}},{"role":"user","content":"question"}],"tools":[{"type":"web_search_preview_2025_03_11"},{"type":"function","name":"sub2_web_search","parameters":{"z":1, "a":2}},{"type":"deepseek_read_url"},{"type":"title"},{"type":"safety_check"},{"type":"mcp"}],"tool_choice":{"type":"web_search"}}`)
	saved := bytes.Clone(body)
	r := Prepare(Responses, body)
	require.Equal(t, saved, body)
	require.True(t, r.Forced)
	require.Len(t, r.Tools, 2)
	require.Equal(t, "sub2_web_search_2", gjson.GetBytes(r.Body, "tool_choice.name").Str)
	require.Equal(t, "sub2_web_search_2", gjson.GetBytes(r.Body, "tools.0.name").Str)
	require.Equal(t, Fetch, r.Tools["sub2_web_fetch"].Operation)
	require.Contains(t, string(r.Body), `"parameters":{"z":1, "a":2}`)
	require.Contains(t, string(r.Body), "safety_check")
	require.Contains(t, string(r.Body), "title")
	require.Contains(t, string(r.Body), "mcp")
	require.NotContains(t, string(r.Body), `"type":"web_search_call"`)
	require.Contains(t, string(r.Body), "old")
	require.Equal(t, string(r.Body), string(Prepare(Responses, body).Body))
}

func TestToolChoiceAndProviderShapes(t *testing.T) {
	for _, tt := range []struct {
		p         Protocol
		raw, path string
		forced    bool
	}{
		{Responses, `{"tools":[{"type":"web_search"}],"tool_choice":"required"}`, "tools.0.name", true},
		{Responses, `{"tools":[{"type":"deepseek_web_search"},{"type":"function","name":"f"}],"tool_choice":"required"}`, "tools.0.name", false},
		{Responses, `{"tools":[{"type":"web_search"}],"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]}}`, "tool_choice.tools.0.name", true},
		{Messages, `{"tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"tool","name":"web_search"}}`, "tool_choice.name", true},
		{Messages, `{"tools":[{"type":"web_search_20260209","name":"web_search"}],"tool_choice":{"type":"any"}}`, "tools.0.name", true},
		{Chat, `{"web_search_options":{"search_context_size":"low"}}`, "tools.0.function.name", false},
		{Chat, `{"tools":[{"type":"web_search"}],"tool_choice":{"type":"web_search"}}`, "tool_choice.function.name", true},
	} {
		r := Prepare(tt.p, []byte(tt.raw))
		require.NotNil(t, r, tt.raw)
		require.Equal(t, tt.forced, r.Forced, tt.raw)
		require.True(t, gjson.ValidBytes(r.Body))
		require.Equal(t, "sub2_web_search", gjson.GetBytes(r.Body, tt.path).Str, tt.raw)
		require.False(t, gjson.GetBytes(r.Body, "web_search_options").Exists())
	}
	none := Prepare(Responses, []byte(`{"tools":[{"type":"web_search"}],"parallel_tool_calls":true,"tool_choice":"none"}`))
	require.True(t, none.Disabled)
	require.Empty(t, none.Tools)
	require.JSONEq(t, `{}`, string(none.Body))
}

func TestMixedContinuationPreservesLocalCalls(t *testing.T) {
	for _, tt := range []struct {
		p                 Protocol
		body, reply, next string
	}{
		{Responses, `{"input":"question","tools":[{"type":"web_search"},{"type":"function","name":"local"}]}`,
			`{"id":"r","output":[{"type":"function_call","call_id":"w","name":"sub2_web_search","arguments":"{\"query\":\"example\"}"},{"type":"function_call","call_id":"c","name":"local","arguments":"{}"}]}`,
			`{"tools":[{"type":"web_search"},{"type":"function","name":"local"}],"input":[{"type":"function_call","call_id":"c","name":"local","arguments":"{}"},{"type":"function_call_output","call_id":"c","output":"local output"}]}`},
		{Chat, `{"messages":[],"web_search_options":{}}`,
			`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"w","type":"function","function":{"name":"sub2_web_search","arguments":"{\"query\":\"example\"}"}},{"id":"c","type":"function","function":{"name":"local","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
			`{"web_search_options":{},"messages":[{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"local","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c","content":"local output"}]}`},
		{Messages, `{"messages":[],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
			`{"content":[{"type":"tool_use","id":"w","name":"sub2_web_search","input":{"query":"example"}},{"type":"tool_use","id":"c","name":"local","input":{}}],"stop_reason":"tool_use"}`,
			`{"tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"local","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"local output"}]}]}`},
	} {
		t.Run(string(tt.p), func(t *testing.T) {
			r := Prepare(tt.p, []byte(tt.body))
			turn, err := r.Decode([]byte(tt.reply))
			require.NoError(t, err)
			require.True(t, turn.Mixed())
			require.Equal(t, []string{"c"}, turn.External)
			steps := []Executed{{Call: turn.Calls[0], Result: Result{Text: "web output", Sources: []Source{{URL: "https://example.org"}}}}}
			session := Session{Request: r}
			resp, err := session.Advance(turn, steps, true)
			require.NoError(t, err)
			require.True(t, gjson.ValidBytes(resp))
			require.NotContains(t, string(resp), "sub2_web_search")
			require.Contains(t, string(resp), "local")
			next := Prepare(tt.p, []byte(tt.next))
			require.Equal(t, []string{"c"}, next.PendingIDs())
			require.False(t, next.Restore("other", steps))
			require.True(t, next.Restore("c", steps))
			require.Contains(t, string(next.Body), "local output")
			require.Contains(t, string(next.Body), "web output")
			require.Equal(t, 1, strings.Count(string(next.Body), `"name":"sub2_web_search"`)-1)
			require.True(t, json.Valid(next.Body))
		})
	}
}

func TestPreviousResponseIDReplaysOnlyMissingOutput(t *testing.T) {
	r := Prepare(Responses, []byte(`{"previous_response_id":"resp1","tools":[{"type":"web_search"}],"input":[{"type":"function_call_output","call_id":"external","output":"client"}]}`))
	step := Executed{Call: Call{ID: "internal", Name: "sub2_web_search", Args: json.RawMessage(`{"query":"a"}`)}, Result: Result{Text: "web output"}}
	require.True(t, r.Restore("external", []Executed{step}))
	require.Equal(t, 2, len(gjson.GetBytes(r.Body, "input").Array()))
	require.Equal(t, "internal", gjson.GetBytes(r.Body, "input.0.call_id").Str)
	require.Equal(t, "function_call_output", gjson.GetBytes(r.Body, "input.0.type").Str)
}

func TestWebToolPreservesPromptCacheBreakpoints(t *testing.T) {
	const marker = `{"type":"ephemeral","ttl":"1h"}`
	const input = `{"model":"m","prompt_cache_key":"client","prompt_cache_retention":"24h","system":[{"type":"text","text":"prompt","cache_control":` + marker + `}],"messages":[{"role":"assistant","content":[{"type":"web_search_tool_result","tool_use_id":"x","content":[],"cache_control":` + marker + `}]},{"role":"user","content":"question"}],"tools":[{"name":"own","input_schema":{"type":"object"}},{"type":"web_search_20250305","name":"web_search","cache_control":` + marker + `}]}`
	r := Prepare(Messages, []byte(input))
	require.NotNil(t, r)
	first := r.Body
	require.Equal(t, "sub2_web_search", gjson.GetBytes(first, "tools.1.name").Str)
	require.Equal(t, "text", gjson.GetBytes(first, "messages.0.content.0.type").Str)
	r.Continue(&Turn{Assistant: []json.RawMessage{json.RawMessage(`{"type":"tool_use","id":"a","name":"sub2_web_search","input":{"query":"q"}}`)}},
		[]Executed{{Call: Call{ID: "a", Name: "sub2_web_search"}, Result: Result{Text: "result"}}}, false)
	for _, body := range [][]byte{first, r.Body} {
		for _, path := range []string{"system.0.cache_control", "messages.0.content.0.cache_control", "tools.1.cache_control"} {
			require.Equal(t, marker, gjson.GetBytes(body, path).Raw, path)
		}
		require.False(t, gjson.GetBytes(body, "tools.0.cache_control").Exists())
		require.Equal(t, "client", gjson.GetBytes(body, "prompt_cache_key").Str)
		require.Equal(t, "24h", gjson.GetBytes(body, "prompt_cache_retention").Str)
	}
	require.Equal(t, gjson.GetBytes(first, "tools").Raw, gjson.GetBytes(r.Body, "tools").Raw)
}

func BenchmarkPrepareWebTools(b *testing.B) {
	for _, tc := range []struct{ name, decl string }{
		{"no_search", `{"type":"function","name":"code"}`},
		{"declared", `{"type":"web_search"}`},
	} {
		body := []byte(`{"model":"deepseek-flash-cyber","input":"` + strings.Repeat("x", 64<<10) + `","tools":[` + tc.decl + `]}`)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				_ = Prepare(Responses, body)
			}
		})
	}
}
