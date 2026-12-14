//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/webdelegate"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func serveWebTool(t *testing.T, exec *webExecution, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(exec.cfg)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(`{"web_tool_delegation":`+string(data)+`}`), &exec.primary.Extra))
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Set(string(middleware.ContextKeyAPIKey), exec.key)
	c.Set(string(middleware.ContextKeyUser), exec.subject)
	switch path {
	case "/v1/chat/completions":
		exec.primary.Credentials["api_protocol"] = service.APIProtocolChatCompletions
		exec.handler.ChatCompletions(c)
	case "/v1/messages":
		exec.key.Group.AllowMessagesDispatch = true
		exec.primary.Credentials["api_protocol"] = service.APIProtocolAnthropic
		exec.handler.Messages(c)
	case "/v1/responses":
		exec.handler.Responses(c)
	default:
		t.Fatal("unknown protocol")
	}
	return rec
}

func TestWebToolPrimaryStablePrefixAcrossDelegation(t *testing.T) {
	const history = `[{"role":"system","content":"system prompt"},{"role":"user","content":"question"}]`
	const ordinary = `{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"z":{"type":"string"},"a":{"type":"number"}}}}`
	const body = `{"model":"deepseek-flash-cyber","prompt_cache_key":"stable-session","input":` + history + `,"tools":[` + ordinary + `,{"type":"web_search"}]}`
	const first = `{"id":"a","object":"response","status":"completed","model":"deepseek-flash-cyber","output":[{"type":"function_call","name":"sub2_web_search","call_id":"c1","arguments":"{\"query\":\"news\"}"}],"usage":{"input_tokens":100,"output_tokens":20}}`
	const last = `{"id":"b","object":"response","status":"completed","model":"deepseek-flash-cyber","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"final"}]}],"usage":{"input_tokens":200,"output_tokens":10}}`
	var prefix, follow []byte
	for i := 0; i < 4; i++ {
		up := &webToolTestUpstream{responses: []*http.Response{
			deepSeekHandlerResponse(200, first),
			deepSeekHandlerResponse(200, `{"results":[{"url":"https://example.org","snippet":"search fact"}]}`),
			deepSeekHandlerResponse(200, last),
		}}
		exec, _, _ := testWebExecution(t, service.PlatformDeepseek, up)
		rec := serveWebTool(t, exec, "/v1/responses", body)
		require.Equal(t, 200, rec.Code, rec.Body.String())
		require.Len(t, up.bodies, 3)
		if i == 0 {
			prefix, follow = up.bodies[0], up.bodies[2]
		}
		require.Equal(t, prefix, up.bodies[0])
		require.Equal(t, follow, up.bodies[2])
		require.Equal(t, gjson.GetBytes(prefix, "tools").Raw, gjson.GetBytes(follow, "tools").Raw)
		require.Equal(t, gjson.GetBytes(prefix, "prompt_cache_key").Raw, gjson.GetBytes(follow, "prompt_cache_key").Raw)
		require.Equal(t, ordinary, gjson.GetBytes(prefix, "tools.0").Raw)
		require.Equal(t, history, gjson.GetBytes(prefix, "input").Raw)
		require.True(t, strings.HasPrefix(gjson.GetBytes(follow, "input").Raw, history[:len(history)-1]+","))
		require.NotContains(t, string(up.bodies[1]), "stable-session")
		require.NotContains(t, string(up.bodies[1]), "system prompt")
	}
}

func TestWebToolUnselectedKeepsOriginalBytes(t *testing.T) {
	for _, tc := range []struct {
		enabled bool
		body    string
	}{
		{false, `{ "model":"m", "input":"q", "tools":[{"type":"web_search"}]}`},
		{true, `{ "model":"m", "input":"q", "tools":[{"type":"function","name":"web_search"}]}`},
		{true, `{ "model":"m", "input":"q", "prompt_cache_key":"existing"}`},
	} {
		exec, _, _ := testWebExecution(t, service.PlatformDeepseek, &webToolTestUpstream{})
		exec.cfg.Enabled = tc.enabled
		encoded, err := json.Marshal(exec.cfg)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal([]byte(`{"web_tool_delegation":`+string(encoded)+`}`), &exec.primary.Extra))
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		original := []byte(tc.body)
		calls := 0
		_, err = forwardWithWebTools(exec.handler, c, exec.primary, exec.key, nil, webdelegate.Responses, original, func(body []byte) (*service.OpenAIForwardResult, error) {
			calls++
			require.Same(t, &original[0], &body[0])
			require.Equal(t, tc.body, string(body))
			return &service.OpenAIForwardResult{}, nil
		})
		require.NoError(t, err)
		require.Equal(t, 1, calls)
	}
}

func TestWebToolResponsesSSEActualTwoTurns(t *testing.T) {
	sse := func(events ...string) *http.Response {
		resp := deepSeekHandlerResponse(200, "data: "+strings.Join(events, "\n\ndata: ")+"\n\ndata: [DONE]\n\n")
		resp.Header.Set("Content-Type", "text/event-stream")
		return resp
	}
	stream := sse(
		`{"type":"response.created","response":{"id":"r1","model":"deepseek-flash-cyber","output":[]}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"rs1","type":"reasoning","content":[]}}`,
		`{"type":"response.reasoning_text.delta","output_index":0,"content_index":0,"delta":"before tool"}`,
		`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"f1","name":"sub2_web_search","call_id":"call1","arguments":""}}`,
		`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{\"query\":\"news\"}"}`,
		`{"type":"response.completed","response":{"id":"r1","model":"deepseek-flash-cyber","status":"completed","output":[{"id":"rs1","type":"reasoning","content":[]},{"type":"function_call","id":"f1","name":"sub2_web_search","call_id":"call1","arguments":"{\"query\":\"news\"}"}],"usage":{"input_tokens":15,"output_tokens":10,"total_tokens":25}}}`,
	)
	last := sse(
		`{"type":"response.created","response":{"id":"r2","model":"deepseek-flash-cyber","output":[]}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"m1","type":"message","role":"assistant","content":[]}}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":"m1","delta":"answer"}`,
		`{"type":"response.completed","response":{"id":"r2","status":"completed","model":"deepseek-flash-cyber","output":[{"id":"m1","type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}],"usage":{"input_tokens":32,"output_tokens":1,"total_tokens":33}}}`,
	)
	up := &webToolTestUpstream{responses: []*http.Response{stream, deepSeekHandlerResponse(200, `{"results":[{"url":"https://example.org","snippet":"web fact"}]}`), last}}
	exec, records, usage := testWebExecution(t, service.PlatformDeepseek, up)
	rec := serveWebTool(t, exec, "/v1/responses", `{"model":"deepseek-flash-cyber","input":"test","tools":[{"type":"web_search"}],"stream":true}`)
	wire := rec.Body.String()
	require.Equal(t, 200, rec.Code, wire)
	require.Len(t, up.bodies, 3, wire)
	require.Contains(t, string(up.bodies[2]), "before tool")
	require.Contains(t, string(up.bodies[2]), "web fact")
	require.NotContains(t, wire, "sub2_web")
	require.Equal(t, 1, strings.Count(wire, "event: response.completed"))
	require.Equal(t, 1, strings.Count(wire, "event: response.created"))
	require.Contains(t, wire, `"item_id":"rs1"`)
	require.Contains(t, wire, `"input_tokens":47`)
	require.Len(t, records.logs, 1)
	require.Len(t, usage.created, 2)
}

func TestWebToolOtherPrimaryProtocols(t *testing.T) {
	for _, tc := range []struct{ path, body, first, last string }{
		{"/v1/messages", `{"model":"deepseek-flash-cyber","max_tokens":200,"messages":[{"role":"user","content":"private question"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`,
			`{"type":"message","role":"assistant","id":"a","model":"deepseek-flash-cyber","content":[{"type":"tool_use","name":"sub2_web_search","id":"toolu_1","input":{"query":"news"}}],"stop_reason":"tool_use","usage":{"input_tokens":100,"output_tokens":20}}`,
			`{"type":"message","role":"assistant","id":"b","model":"deepseek-flash-cyber","content":[{"type":"text","text":"final"}],"stop_reason":"end_turn","usage":{"input_tokens":202,"output_tokens":12}}`},
		{"/v1/chat/completions", `{"model":"deepseek-flash-cyber","messages":[{"role":"user","content":"private question"}],"web_search_options":{}}`,
			`{"id":"a","object":"chat.completion","model":"deepseek-flash-cyber","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"type":"function","id":"tool_1","function":{"name":"sub2_web_search","arguments":"{\"query\":\"news\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120}}`,
			`{"id":"b","object":"chat.completion","model":"deepseek-flash-cyber","choices":[{"index":0,"message":{"role":"assistant","content":"final"},"finish_reason":"stop"}],"usage":{"prompt_tokens":202,"completion_tokens":12,"total_tokens":214}}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			up := &webToolTestUpstream{responses: []*http.Response{deepSeekHandlerResponse(200, tc.first), deepSeekHandlerResponse(200, `{"results":[{"url":"https://example.org","snippet":"from search"}]}`), deepSeekHandlerResponse(200, tc.last)}}
			exec, records, usage := testWebExecution(t, service.PlatformDeepseek, up)
			rec := serveWebTool(t, exec, tc.path, tc.body)
			require.Equal(t, 200, rec.Code, "%s paths=%v", rec.Body.String(), up.paths)
			require.Equal(t, []int64{31, 32, 31}, up.ids, "%s paths=%v", rec.Body.String(), up.paths)
			require.Contains(t, string(up.bodies[0]), "sub2_web_search")
			require.NotContains(t, string(up.bodies[0]), "deepseek_web_search")
			require.NotContains(t, string(up.bodies[0]), "web_search_options")
			require.JSONEq(t, `{"query":"news"}`, string(up.bodies[1]))
			require.Contains(t, string(up.bodies[2]), "from search")
			require.Contains(t, rec.Body.String(), "final")
			require.NotContains(t, rec.Body.String(), "sub2_web")
			require.Len(t, records.logs, 1)
			require.Len(t, usage.created, 2)
		})
	}
}

func TestWebToolFailuresAndLimit(t *testing.T) {
	const first = `{"id":"a","object":"response","status":"completed","model":"deepseek-flash-cyber","output":[{"type":"function_call","name":"sub2_web_search","call_id":"c1","arguments":"{\"query\":\"news\"}"}],"usage":{"input_tokens":100,"output_tokens":20}}`
	const last = `{"id":"b","object":"response","status":"completed","model":"deepseek-flash-cyber","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"final"}]}],"usage":{"input_tokens":200,"output_tokens":10}}`
	for _, tc := range []struct {
		name, choice      string
		missing           bool
		status, wantTurns int
	}{
		{"auto missing", "auto", true, 200, 2},
		{"required missing", "required", true, 502, 1},
		{"bounded", "required", false, 200, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &webToolTestUpstream{responses: []*http.Response{deepSeekHandlerResponse(200, first)}}
			exec, records, usage := testWebExecution(t, service.PlatformDeepseek, up)
			exec.cfg.MaxRounds = 1
			if tc.missing {
				exec.cfg.TargetGroupID = 999
			}
			if !tc.missing {
				up.responses = append(up.responses, deepSeekHandlerResponse(200, `{"results":[{"url":"https://example.org"}]}`))
			}
			up.responses = append(up.responses, deepSeekHandlerResponse(200, last))
			rec := serveWebTool(t, exec, "/v1/responses", `{"model":"deepseek-flash-cyber","input":"test","tools":[{"type":"web_search"}],"tool_choice":"`+tc.choice+`"}`)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Len(t, usage.created, tc.wantTurns)
			if tc.missing {
				require.Empty(t, records.logs)
				require.Equal(t, "target_unavailable", (<-usage.created).WebToolDelegation.Failure)
			}
			if tc.status == 502 {
				require.Contains(t, rec.Body.String(), "target_unavailable")
				require.Len(t, up.bodies, 1)
				return
			}
			body := up.bodies[len(up.bodies)-1]
			require.False(t, gjson.GetBytes(body, "tools").Exists())
			require.False(t, gjson.GetBytes(body, "tool_choice").Exists())
			require.Contains(t, rec.Body.String(), "final")
		})
	}
}

func TestWebToolBatchOnlyExecutesOnce(t *testing.T) {
	req := webdelegate.Prepare(webdelegate.Responses, []byte(`{"tools":[{"type":"web_search","max_uses":1}]}`))
	batch := webCallBatch{done: make(map[string]webdelegate.Executed), uses: make(map[string]int)}
	n := 0
	run := func(context.Context, webdelegate.Query, int) webdelegate.Result {
		n++
		return webdelegate.Result{Text: "done"}
	}
	call := webdelegate.Call{ID: "a", Name: "sub2_web_search", Args: json.RawMessage(`{"query":"q"}`)}
	dup := &webdelegate.Turn{Calls: []webdelegate.Call{call, call}}
	_, duplicate := batch.execute(context.Background(), req, dup, 1, run)
	require.Equal(t, "invalid_tool_batch", duplicate)
	require.Zero(t, n)
	turn := &webdelegate.Turn{Calls: []webdelegate.Call{call}}
	for i := 1; i <= 2; i++ {
		steps, failure := batch.execute(context.Background(), req, turn, i, run)
		require.Empty(t, failure)
		require.Equal(t, "done", steps[0].Result.Text)
	}
	turn.Calls[0].Args = json.RawMessage(`{"query":"different"}`)
	_, failure := batch.execute(context.Background(), req, turn, 3, run)
	require.Equal(t, "conflicting_tool_call", failure)
	turn.Calls[0].ID = "b"
	_, failure = batch.execute(context.Background(), req, turn, 4, run)
	require.Equal(t, "max_uses_exceeded", failure)
	_, failure = batch.execute(context.Background(), req, turn, 5, run)
	require.Equal(t, "max_uses_exceeded", failure)
	require.Equal(t, 1, n)
}
