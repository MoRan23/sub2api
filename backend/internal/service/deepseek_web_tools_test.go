package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestDeepSeekWebToolsNormalization(t *testing.T) {
	for _, model := range []string{"deepseek-flash", "deepseek-flash-cyber"} {
		t.Run(model, func(t *testing.T) {
			body := []byte(`{"model":"` + model + `","tools":[{"type":"web_search","external_web_access":true}],"tool_choice":"none","input":[{"type":"web_search_call","kind":"deepseek_read_url","signature":"keep","page":{"content":"keep"}}]}`)
			got, native, err := normalizeDeepSeekResponsesWebTools(body, model)
			require.NoError(t, err)
			require.True(t, native)
			require.JSONEq(t, `[{"type":"deepseek_web_search"},{"type":"deepseek_read_url"}]`, gjson.GetBytes(got, "tools").Raw)
			require.Equal(t, "none", gjson.GetBytes(got, "tool_choice").String())
			require.Equal(t, gjson.GetBytes(body, "input").Raw, gjson.GetBytes(got, "input").Raw)
		})
	}
	t.Run("Pro standard search unchanged", func(t *testing.T) {
		body := []byte(`{"model":"deepseek-v4-pro","tools":[{"type":"web_search","filters":{"allowed_domains":["example.com"]}}]}`)
		got, native, err := normalizeDeepSeekResponsesWebTools(body, "deepseek-v4-pro")
		require.NoError(t, err)
		require.False(t, native)
		require.Same(t, &body[0], &got[0])
	})
	for _, model := range []string{"deepseek-flash", "deepseek-v4-pro"} {
		for _, toolType := range []string{"web_search", "deepseek_web_search"} {
			_, _, err := normalizeDeepSeekResponsesWebTools([]byte(`{"tools":[{"type":"`+toolType+`","external_web_access":false}]}`), model)
			require.ErrorContains(t, err, "require live search")
		}
	}
	t.Run("deduplicate native declarations", func(t *testing.T) {
		body := []byte(`{"tools":[{"type":"web_search"},{"type":"deepseek_web_search"},{"type":"deepseek_read_url"},{"type":"deepseek_read_url"}]}`)
		got, _, err := normalizeDeepSeekResponsesWebTools(body, "deepseek-flash")
		require.NoError(t, err)
		require.JSONEq(t, `[{"type":"deepseek_web_search"},{"type":"deepseek_read_url"}]`, gjson.GetBytes(got, "tools").Raw)
	})
	t.Run("client function named web_search unchanged", func(t *testing.T) {
		body := []byte(`{"tools":[{"type":"function","name":"web_search","parameters":{"type":"object"}}]}`)
		got, native, err := normalizeDeepSeekResponsesWebTools(body, "deepseek-flash")
		require.NoError(t, err)
		require.False(t, native)
		require.Same(t, &body[0], &got[0])
	})
	for _, fields := range []string{`,"external_web_access":false`, `,"indexed_web_access":true`, `,"filters":{"allowed_domains":["example.com"]}`, `,"user_location":{"country":"CN"}`, `,"search_context_size":"high"`} {
		t.Run(fields, func(t *testing.T) {
			_, _, err := normalizeDeepSeekResponsesWebTools([]byte(`{"tools":[{"type":"web_search"`+fields+`}]}`), "deepseek-flash")
			require.Error(t, err)
		})
	}
	for _, choice := range []string{`"required"`, `{"type":"web_search"}`, `{"type":"deepseek_web_search"}`} {
		_, _, err := normalizeDeepSeekResponsesWebTools([]byte(`{"tools":[{"type":"web_search"}],"tool_choice":`+choice+`}`), "deepseek-flash")
		require.ErrorContains(t, err, "forced tool_choice")
	}
}

func TestDeepSeekWebToolsForwardPreservesNativeOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	item := `{"id":"ws_1","type":"web_search_call","status":"completed","kind":"deepseek_read_url","signature":"sig","page":{"title":"Page","content":"body"},"error":null}`
	for _, streaming := range []bool{false, true} {
		for _, mapped := range []bool{false, true} {
			name := "buffered"
			if streaming {
				name = "streaming"
			}
			if mapped {
				name += " mapped OpenAI"
			}
			t.Run(name, func(t *testing.T) {
				streamValue := "false"
				if streaming {
					streamValue = "true"
				}
				body := []byte(`{"model":"deepseek-flash-cyber","stream":` + streamValue + `,"input":"search","tools":[{"type":"web_search"},{"type":"namespace","name":"code","tools":[{"type":"function","name":"run","parameters":{"type":"object"}}]}]}`)
				response := `{"id":"resp_search","status":"completed","output":[` + item + `],"usage":{"input_tokens":5,"output_tokens":2}}`
				contentType := "application/json"
				if streaming {
					response = "data: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":" + item + "}\n\ndata: {\"type\":\"response.completed\",\"response\":" + response + "}\n\n"
					contentType = "text/event-stream"
				}
				upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{contentType}}, Body: io.NopCloser(strings.NewReader(response))}}
				svc := openAIClientToolsTestService(upstream)
				account := deepSeekNativeResponsesImageAccount()
				if mapped {
					account = openaiMappedDeepSeekResponsesImageAccount()
				}
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
				result, err := svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, 0, result.SearchCount)
				require.Zero(t, result.WebSearchCalls)
				require.Equal(t, "deepseek_web_search", gjson.GetBytes(upstream.lastBody, "tools.0.type").String())
				require.Equal(t, "function", gjson.GetBytes(upstream.lastBody, "tools.1.type").String())
				require.Equal(t, "deepseek_read_url", gjson.GetBytes(upstream.lastBody, "tools.2.type").String())
				require.Contains(t, recorder.Body.String(), `"signature":"sig"`)
				require.Contains(t, recorder.Body.String(), `"kind":"deepseek_read_url"`)
				require.Contains(t, recorder.Body.String(), `"content":"body"`)
			})
		}
	}
}

func TestDeepSeekWebToolsRejectsLossyProtocolBeforeUpstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, payload := range []string{
		`{"tools":[{"type":"web_search"}]}`,
		`{"input":[{"type":"web_search_call","signature":"sig"}]}`,
		`{"messages":[{"role":"assistant","content":[{"type":"web_search_tool_result","tool_use_id":"id","content":[]}]}]}`,
		`{"messages":[{"role":"assistant","server_tool_calls":[{"id":"id"}]}]}`,
	} {
		account := deepSeekNativeResponsesImageAccount()
		require.Error(t, validateDeepSeekWebToolProtocol(account, []byte(payload), "deepseek-flash", APIProtocolAnthropic, APIProtocolResponses))
		require.NoError(t, validateDeepSeekWebToolProtocol(account, []byte(payload), "deepseek-flash", APIProtocolResponses, APIProtocolResponses))
	}
	body := []byte(`{"model":"deepseek-flash-cyber","input":"search","tools":[{"type":"web_search"}]}`)
	account := deepSeekNativeResponsesImageAccount()
	account.Credentials["api_protocol"] = APIProtocolChatCompletions
	upstream := &httpUpstreamRecorder{}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	_, err := openAIClientToolsTestService(upstream).Forward(context.Background(), c, account, body)
	require.ErrorContains(t, err, "matching client and upstream protocols")
	require.Equal(t, http.StatusBadRequest, c.Writer.Status())
	require.Nil(t, upstream.lastReq)
}

func TestDeepSeekMessagesWebSearchPreservesDeclarationsAndHistory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, typ := range []string{"web_search_20250305", "web_search_20260209"} {
		t.Run(typ, func(t *testing.T) {
			history := `{"role":"assistant","content":[{"type":"server_tool_use","id":"real_1","name":"web_search","input":{"query":"q"}},{"type":"web_search_tool_result","tool_use_id":"real_1","content":[{"type":"web_search_result","url":"https://example.com","encrypted_content":"sig"}]},{"type":"web_fetch_tool_result","tool_use_id":"real_2","content":{"text":"page"}}]}`
			body := []byte(`{"model":"deepseek-flash-cyber","stream":false,"thinking":{"type":"disabled"},"tools":[{"type":"` + typ + `","name":"web_search","max_uses":1}],"messages":[` + history + `,{"role":"user","content":"continue"}]}`)
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))}}
			svc := openAIClientToolsTestService(upstream)
			account := deepSeekNativeResponsesImageAccount()
			account.Credentials["api_protocol"] = APIProtocolAnthropic
			account.Credentials["base_url"] = "https://api.deepseek.com/anthropic"
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
			result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, 0, result.SearchCount)
			require.Zero(t, result.WebSearchCalls)
			require.JSONEq(t, gjson.GetBytes(body, "tools").Raw, gjson.GetBytes(upstream.lastBody, "tools").Raw)
			require.JSONEq(t, history, gjson.GetBytes(upstream.lastBody, "messages.0").Raw)
			simulated := []byte(strings.ReplaceAll(string(body), "real_1", "srvtoolu_ws_test"))
			filtered := FilterWebSearchHistoryBlocks(simulated, "deepseek-flash-cyber")
			require.NotContains(t, string(filtered), "srvtoolu_ws_test")
			require.Contains(t, string(filtered), "web_fetch_tool_result")
		})
	}
}

func TestDeepSeekChatWebToolsPreservesNativeResult(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"deepseek-flash-cyber","messages":[{"role":"user","content":"search"}],"tools":[{"type":"deepseek_web_search"},{"type":"deepseek_read_url"}]}`)
	response := `{"id":"chat_1","choices":[{"index":0,"message":{"role":"assistant","content":"found","server_tool_calls":[{"id":"s1","type":"deepseek_web_search","signature":"sig"}],"annotations":[{"type":"url_citation","url":"https://example.com"}]},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(response))}}
	account := deepSeekNativeResponsesImageAccount()
	account.Credentials["api_protocol"] = APIProtocolChatCompletions
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	result, err := openAIClientToolsTestService(upstream).ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Zero(t, result.SearchCount)
	require.Zero(t, result.WebSearchCalls)
	require.JSONEq(t, gjson.GetBytes(body, "tools").Raw, gjson.GetBytes(upstream.lastBody, "tools").Raw)
	require.Equal(t, "sig", gjson.Get(recorder.Body.String(), "choices.0.message.server_tool_calls.0.signature").String())
	require.Equal(t, "https://example.com", gjson.Get(recorder.Body.String(), "choices.0.message.annotations.0.url").String())
}

func BenchmarkDeepSeekWebToolsNoSearch(b *testing.B) {
	body := []byte(`{"model":"deepseek-flash","input":"` + strings.Repeat("text", 256*1024) + `","tools":[{"type":"function","name":"run"}]}`)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _, err := normalizeDeepSeekResponsesWebTools(body, "deepseek-flash")
		if err != nil {
			b.Fatal(err)
		}
	}
}

func TestDeepSeekWebToolsForwardUsesMappedModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, model := range []string{"deepseek-flash", "deepseek-flash-cyber", "deepseek-v4-pro"} {
		t.Run(model, func(t *testing.T) {
			account := openaiMappedDeepSeekResponsesImageAccount()
			require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"public-model":"`+model+`"}}`), &account.Credentials))
			body := []byte(`{"model":"public-model","input":"search","tools":[{"type":"web_search"}]}`)
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"id":"resp_1","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`))}}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
			_, err := openAIClientToolsTestService(upstream).Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			want := "deepseek_web_search"
			if model == "deepseek-v4-pro" {
				want = "web_search"
			}
			require.Equal(t, want, gjson.GetBytes(upstream.lastBody, "tools.0.type").String())
			require.False(t, gjson.GetBytes(upstream.lastBody, "tools.0.user_location").Exists())
		})
	}
}

func TestDeepSeekWebToolsExplicitRestrictionsRejectBeforeUpstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, restriction := range []string{`"user_location":{"city":"Tokyo"}`, `"external_web_access":false`} {
		body := []byte(`{"model":"deepseek-flash","input":"search","tools":[{"type":"web_search",` + restriction + `}]}`)
		upstream := &httpUpstreamRecorder{}
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		_, err := openAIClientToolsTestService(upstream).Forward(context.Background(), c, openaiMappedDeepSeekResponsesImageAccount(), body)
		require.Error(t, err)
		require.Equal(t, http.StatusBadRequest, c.Writer.Status())
		require.Nil(t, upstream.lastReq)
	}
}
