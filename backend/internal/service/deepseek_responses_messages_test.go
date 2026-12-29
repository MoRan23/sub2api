package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const deepSeekMessagesCallOne = `{"type":"function_call","call_id":"fc_call_native_one","name":"first","arguments":"{\"value\":1}","status":"completed"}`
const deepSeekMessagesCallTwo = `{"type":"function_call","call_id":"fc_toolu_native_two","name":"second","arguments":"{\"value\":2}","status":"completed"}`
const deepSeekMessagesHistory = `[{"role":"assistant","content":[{"type":"tool_use","id":"fc_call_native_one","name":"first","input":{"value":1}},{"type":"tool_use","id":"fc_toolu_native_two","name":"second","input":{"value":2}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fc_toolu_native_two","content":"second result"},{"type":"tool_result","tool_use_id":"fc_call_native_one","content":"first result"}]}]`

func deepSeekMessagesResponse(stream bool) *http.Response {
	response := `{"id":"ds_messages_batch","model":"deepseek-flash","status":"completed","output":[` + deepSeekForwardReasoning + `,` + deepSeekMessagesCallOne + `,` + deepSeekMessagesCallTwo + `],"usage":{"input_tokens":7,"output_tokens":5}}`
	if !stream {
		return deepSeekForwardHTTPResponse(response, "application/json")
	}
	return deepSeekForwardHTTPResponse(
		deepSeekTestFrame(`{"type":"response.created","response":{"id":"ds_messages_batch","model":"deepseek-flash","output":[]}}`)+
			deepSeekTestFrame(`{"type":"response.output_item.done","output_index":0,"item":`+deepSeekForwardReasoning+`}`)+
			deepSeekTestFrame(`{"type":"response.output_item.done","output_index":1,"item":`+deepSeekMessagesCallOne+`}`)+
			deepSeekTestFrame(`{"type":"response.output_item.done","output_index":2,"item":`+deepSeekMessagesCallTwo+`}`)+
			deepSeekTestFrame(`{"type":"response.completed","response":`+response+`}`), "text/event-stream")
}

func deepSeekMessagesRequest(t *testing.T, session, identity, messages string, stream bool) (*gin.Context, []byte, *httptest.ResponseRecorder) {
	t.Helper()
	userID := "user_device_account__session_" + session
	if identity == "json metadata" {
		userID = fmt.Sprintf(`{"device_id":"device","session_id":%q}`, session)
	}
	if identity == "harness header" {
		userID = ""
	}
	encoded, err := json.Marshal(userID)
	require.NoError(t, err)
	body := []byte(fmt.Sprintf(`{"model":"public-alias","max_tokens":4096,"stream":%t,"metadata":{"user_id":%s},"messages":%s}`, stream, encoded, messages))
	c, recorder := deepSeekForwardContext(body, "/v1/messages", OpenAIClientTransportHTTP)
	c.Request.Header.Del("thread-id")
	if identity == "harness header" {
		c.Request.Header.Set("X-DeepSeek-Harness-Session-Id", session)
	}
	return c, body, recorder
}

func deepSeekMessagesClientBlocks(t *testing.T, body string, stream bool) []apicompat.AnthropicContentBlock {
	t.Helper()
	if !stream {
		var response apicompat.AnthropicResponse
		require.NoError(t, json.Unmarshal([]byte(body), &response))
		require.Equal(t, "message", response.Type)
		return response.Content
	}
	var blocks []apicompat.AnthropicContentBlock
	arguments := make(map[int]string)
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var event apicompat.AnthropicStreamEvent
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event))
		switch event.Type {
		case "content_block_start":
			require.Equal(t, len(blocks), *event.Index)
			blocks = append(blocks, *event.ContentBlock)
		case "content_block_delta":
			switch event.Delta.Type {
			case "thinking_delta":
				blocks[*event.Index].Thinking += event.Delta.Thinking
			case "signature_delta":
				blocks[*event.Index].Signature += event.Delta.Signature
			case "input_json_delta":
				arguments[*event.Index] += event.Delta.PartialJSON
			}
		}
	}
	for index, args := range arguments {
		blocks[index].Input = json.RawMessage(args)
	}
	return blocks
}

func TestDeepSeekMessagesResponsesJSONReadLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := deepSeekForwardAccount(PlatformOpenAI, APIProtocolResponses, false, map[string]any{"public-alias": "deepseek-flash"})
	upstream := &httpUpstreamRecorder{resp: deepSeekMessagesResponse(false)}
	svc := openAIClientToolsTestService(upstream)
	svc.cfg.Gateway.UpstreamResponseReadMaxBytes = 128
	c, body, recorder := deepSeekMessagesRequest(t, "session", "harness header", `[{"role":"user","content":"hello"}]`, false)
	_, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
	require.ErrorIs(t, err, ErrUpstreamResponseBodyTooLarge)
	require.Equal(t, http.StatusBadGateway, recorder.Code)
	require.Equal(t, "upstream_error", gjson.GetBytes(recorder.Body.Bytes(), "error.type").String())
}

func TestDeepSeekMessagesResponsesExplicitThinking(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, disableThinking := range []bool{false, true} {
		t.Run(fmt.Sprintf("disabled=%t", disableThinking), func(t *testing.T) {
			account := deepSeekForwardAccount(PlatformOpenAI, APIProtocolResponses, false, nil)
			body := []byte(`{"model":"deepseek-flash","max_tokens":4096,"stream":false,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"client raw reasoning","signature":"client-ciphertext"},{"type":"tool_use","id":"fc_call_native_one","name":"first","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fc_call_native_one","content":"done"}]}]}`)
			if disableThinking {
				body = []byte(strings.Replace(string(body), `"stream":false`, `"stream":false,"thinking":{"type":"disabled"}`, 1))
			}
			c, _ := deepSeekForwardContext(body, "/v1/messages", OpenAIClientTransportHTTP)
			upstream := &httpUpstreamRecorder{resp: deepSeekMessagesResponse(false)}
			svc := openAIClientToolsTestService(upstream)
			disableOpenAIForwardFixtureNormalization(svc)
			_, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
			require.NoError(t, err)
			require.Equal(t, "client raw reasoning", gjson.GetBytes(upstream.lastBody, "input.0.content.0.text").String())
			require.Equal(t, "reasoning_text", gjson.GetBytes(upstream.lastBody, "input.0.content.0.type").String())
			require.Equal(t, "client-ciphertext", gjson.GetBytes(upstream.lastBody, "input.0.encrypted_content").String())
			require.Equal(t, "fc_call_native_one", gjson.GetBytes(upstream.lastBody, "input.1.call_id").String())
		})
	}
}

func TestDeepSeekMessagesResponsesClientThinkingRoundTrip(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := deepSeekForwardAccount(PlatformOpenAI, APIProtocolResponses, false, map[string]any{"public-alias": "deepseek-flash"})
	cache := &deepSeekForwardReplayCache{}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		deepSeekMessagesResponse(false),
		deepSeekForwardHTTPResponse(`{"id":"next","status":"completed","output":[],"usage":{}}`, "application/json"),
	}}
	svc := openAIClientToolsTestService(upstream)
	svc.cache = cache
	disableOpenAIForwardFixtureNormalization(svc)
	c, body, recorder := deepSeekMessagesRequest(t, "roundtrip", "harness header", `[{"role":"user","content":"run both tools"}]`, false)
	_, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
	require.NoError(t, err)
	blocks := deepSeekMessagesClientBlocks(t, recorder.Body.String(), false)
	content, err := json.Marshal(blocks)
	require.NoError(t, err)
	messages := `[{"role":"assistant","content":` + string(content) + `},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fc_call_native_one","content":"first result"},{"type":"tool_result","tool_use_id":"fc_toolu_native_two","content":"second result"}]}]`
	c, body, _ = deepSeekMessagesRequest(t, "roundtrip", "harness header", messages, false)
	_, err = svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
	require.NoError(t, err)
	items := gjson.GetBytes(upstream.lastBody, "input").Array()
	require.Len(t, items, 5)
	require.Equal(t, blocks[0].Thinking, items[0].Get("content.0.text").String())
	require.Equal(t, blocks[0].Signature, items[0].Get("encrypted_content").String())
	require.Equal(t, blocks[1].ID, items[1].Get("call_id").String())
	require.Equal(t, blocks[2].ID, items[2].Get("call_id").String())
	require.Equal(t, blocks[1].ID, items[3].Get("call_id").String())
	require.Equal(t, blocks[2].ID, items[4].Get("call_id").String())
	loads, stores := cache.counts()
	require.Equal(t, 1, loads)
	require.Equal(t, 1, stores)
}

func TestDeepSeekMessagesResponsesDisabledThinkingSkipsCachedReasoning(t *testing.T) {
	gin.SetMode(gin.TestMode)
	account := deepSeekForwardAccount(PlatformDeepseek, APIProtocolResponses, false, map[string]any{"public-alias": "deepseek-flash"})
	cache := &deepSeekForwardReplayCache{}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		deepSeekMessagesResponse(false),
		deepSeekForwardHTTPResponse(`{"id":"next","status":"completed","output":[],"usage":{}}`, "application/json"),
	}}
	svc := openAIClientToolsTestService(upstream)
	svc.cache = cache
	const session = "e2371ab9-9a9b-4e38-8888-111111111111"
	c, body, _ := deepSeekMessagesRequest(t, session, "legacy metadata", `[{"role":"user","content":"run both tools"}]`, false)
	_, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
	require.NoError(t, err)
	c, body, _ = deepSeekMessagesRequest(t, session, "legacy metadata", deepSeekMessagesHistory, false)
	body = []byte(strings.Replace(string(body), `"stream":false`, `"stream":false,"thinking":{"type":"disabled"}`, 1))
	_, err = svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
	require.NoError(t, err)
	items := gjson.GetBytes(upstream.lastBody, "input").Array()
	require.Len(t, items, 4)
	require.Equal(t, "function_call", items[0].Get("type").String())
	loads, stores := cache.counts()
	require.Equal(t, 1, loads)
	require.Equal(t, 1, stores)
}

func TestDeepSeekMessagesResponsesExclusions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, model string
		oauth       bool
		repairOff   bool
		transport   OpenAIClientTransport
	}{
		{name: "default off", model: "deepseek-flash", repairOff: true, transport: OpenAIClientTransportHTTP},
		{name: "mapped away from deepseek", model: "gpt-5.4", transport: OpenAIClientTransportHTTP},
		{name: "oauth", model: "deepseek-flash", oauth: true, transport: OpenAIClientTransportHTTP},
		{name: "websocket", model: "deepseek-flash", transport: OpenAIClientTransportWS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := deepSeekForwardAccount(PlatformOpenAI, APIProtocolResponses, false, map[string]any{"public-alias": tc.model})
			if tc.repairOff {
				delete(account.Extra, DeepSeekResponsesHistoryRepairExtraKey)
			}
			cache := &deepSeekForwardReplayCache{}
			upstream := &httpUpstreamRecorder{resp: deepSeekMessagesResponse(!tc.repairOff)}
			svc := openAIClientToolsTestService(upstream)
			svc.cache = cache
			disableOpenAIForwardFixtureNormalization(svc)
			if tc.oauth {
				account.Type = AccountTypeOAuth
				account.Credentials["access_token"] = "oauth-token"
				account.Credentials["chatgpt_account_id"] = "chatgpt-account"
				authorizeOpenAIForwardFixture(svc, account)
			}
			c, body, _ := deepSeekMessagesRequest(t, "e2371ab9-9a9b-4e38-8888-111111111111", "legacy metadata", deepSeekMessagesHistory, false)
			SetOpenAIClientTransport(c, tc.transport)
			_, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "")
			require.NoError(t, err)
			loads, stores := cache.counts()
			require.Zero(t, loads)
			require.Zero(t, stores)
		})
	}
}

func TestDeepSeekMessagesResponsesReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, platform := range []string{PlatformOpenAI, PlatformDeepseek} {
		for _, identity := range []string{"legacy metadata", "json metadata", "harness header"} {
			for _, clientStream := range []bool{false, true} {
				for _, upstreamStream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/client=%t/upstream=%t", platform, identity, clientStream, upstreamStream), func(t *testing.T) {
						account := deepSeekForwardAccount(platform, APIProtocolResponses, false, map[string]any{"public-alias": "deepseek-flash"})
						cache := &deepSeekForwardReplayCache{}
						upstream := &httpUpstreamRecorder{responses: []*http.Response{
							deepSeekMessagesResponse(upstreamStream),
							deepSeekForwardHTTPResponse(deepSeekTestFrame(`{"type":"response.completed","response":{"id":"next","status":"completed","output":[],"usage":{}}}`), "text/event-stream"),
							deepSeekForwardHTTPResponse(deepSeekTestFrame(`{"type":"response.completed","response":{"id":"other","status":"completed","output":[],"usage":{}}}`), "text/event-stream"),
						}}
						svc := openAIClientToolsTestService(upstream)
						svc.cache = cache
						disableOpenAIForwardFixtureNormalization(svc)
						const session = "e2371ab9-9a9b-4e38-8888-111111111111"
						c, body, recorder := deepSeekMessagesRequest(t, session, identity, `[{"role":"user","content":"run both tools"}]`, clientStream)
						result, err := svc.ForwardAsAnthropic(context.Background(), c, account, body, "shared-prompt-key", "")
						require.NoError(t, err)
						require.EqualValues(t, 7, result.Usage.InputTokens)
						require.Equal(t, "deepseek-flash", gjson.GetBytes(upstream.lastBody, "model").String())
						blocks := deepSeekMessagesClientBlocks(t, recorder.Body.String(), clientStream)
						require.Len(t, blocks, 3)
						require.Equal(t, "native reasoning", blocks[0].Thinking)
						require.Equal(t, "native-encrypted", blocks[0].Signature)
						require.Equal(t, "fc_call_native_one", blocks[1].ID)
						require.JSONEq(t, `{"value":1}`, string(blocks[1].Input))
						require.Equal(t, "fc_toolu_native_two", blocks[2].ID)
						loads, stores := cache.counts()
						require.Zero(t, loads)
						require.Equal(t, 1, stores)
						c, body, _ = deepSeekMessagesRequest(t, session, identity, deepSeekMessagesHistory, false)
						_, err = svc.ForwardAsAnthropic(context.Background(), c, account, body, "shared-prompt-key", "")
						require.NoError(t, err)
						items := gjson.GetBytes(upstream.lastBody, "input").Array()
						require.Len(t, items, 5)
						require.JSONEq(t, deepSeekForwardReasoning, items[0].Raw)
						require.Equal(t, "fc_call_native_one", items[1].Get("call_id").String())
						require.Equal(t, "fc_toolu_native_two", items[2].Get("call_id").String())
						require.Equal(t, "fc_toolu_native_two", items[3].Get("call_id").String())
						require.Equal(t, "fc_call_native_one", items[4].Get("call_id").String())
						loads, stores = cache.counts()
						require.Equal(t, 1, loads, "each continuation loads once")
						require.Equal(t, 1, stores)
						c, body, _ = deepSeekMessagesRequest(t, "e2371ab9-9a9b-4e38-8888-222222222222", identity, deepSeekMessagesHistory, false)
						_, err = svc.ForwardAsAnthropic(context.Background(), c, account, body, "shared-prompt-key", "")
						require.NoError(t, err)
						require.Equal(t, "function_call", gjson.GetBytes(upstream.lastBody, "input.0.type").String())
						loads, stores = cache.counts()
						require.Equal(t, 2, loads)
						require.Equal(t, 1, stores)
					})
				}
			}
		}
	}
}
