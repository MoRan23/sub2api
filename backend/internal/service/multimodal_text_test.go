//go:build unit

package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMultimodalRoutesByInbound(t *testing.T) {
	account := mmAccount(1, mm.Plan{AllowPaid: true})
	account.Extra["openai_responses_supported"] = false
	require.NoError(t, json.Unmarshal([]byte(`{"api_protocol":"chat_completions","protocol_rules":[{"pattern":"*","protocol":"chat_completions"}]}`), &account.Credentials))
	for _, id := range []string{"qwen4-max", "deepseek-v4.1-flash-1214", "gpt-6.3-astra", "claude-sonnet-5", "future-model"} {
		for _, catalog := range [][]string{nil, {APIProtocolChatCompletions}, {APIProtocolAnthropic}} {
			for _, inbound := range []string{APIProtocolAnthropic, APIProtocolChatCompletions, APIProtocolResponses} {
				require.Equal(t, inbound, resolveUpstreamProtocol(account, inbound, id, catalog), id)
			}
		}
	}
}

func TestMultimodalChatURLWithResponsesInput(t *testing.T) {
	body := []byte(`{"model":"qwen4-max","input":"hello","max_output_tokens":32}`)
	upstream := &httpUpstreamRecorder{resp: deepSeekForwardHTTPResponse(`{"id":"chatcmpl-1","object":"chat.completion","model":"qwen4-max","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`, "application/json")}
	svc := openAIClientToolsTestService(upstream)
	c, _ := deepSeekForwardContext(body, "/v1/chat/completions", OpenAIClientTransportHTTP)
	result, err := svc.ForwardAsChatCompletions(t.Context(), c, mmAccount(1, mm.Plan{AllowPaid: true}), body, "", "")
	require.NoError(t, err)
	require.Equal(t, "/v1/chat/completions", upstream.lastReq.URL.Path)
	require.Equal(t, "/v1/chat/completions", result.UpstreamEndpoint)
	require.True(t, gjson.GetBytes(upstream.lastBody, "messages").IsArray())
	require.False(t, gjson.GetBytes(upstream.lastBody, "input").Exists())
}

func TestMultimodal429OnlyCoolsUpstreamModel(t *testing.T) {
	for _, tc := range []struct {
		path   string
		header http.Header
		delay  time.Duration
	}{
		{"/v1/responses", nil, 5 * time.Minute},
		{"/v1/messages", http.Header{"Retry-After": {"42"}}, 42 * time.Second},
		{"/v1/chat/completions", http.Header{"Retry-After": {"0"}}, 5 * time.Minute},
	} {
		t.Run(tc.path, func(t *testing.T) {
			repo := &errorPolicyRepoStub{}
			resp := deepSeekForwardHTTPResponse(`{"error":{"code":"rate_limit_exceeded","message":"rate limit"}}`, "application/json")
			resp.StatusCode, resp.Header = http.StatusTooManyRequests, tc.header
			upstream := &httpUpstreamRecorder{resp: resp}
			gateway := openAIClientToolsTestService(upstream)
			gateway.rateLimitService = &RateLimitService{accountRepo: repo}
			account := mmAccount(1, mm.Plan{AllowPaid: true})
			require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"alias":"qwen4-max","other":"glm-5.4","qwen4-max":"different"}}`), &account.Credentials))
			body := []byte(`{"model":"alias","messages":[{"role":"user","content":"hi"}],"max_tokens":32}`)
			if tc.path == "/v1/responses" {
				body = []byte(`{"model":"alias","input":"hi","max_output_tokens":32}`)
			}
			c, _ := deepSeekForwardContext(body, tc.path, OpenAIClientTransportHTTP)
			before := time.Now()
			var err error
			switch tc.path {
			case "/v1/responses":
				_, err = gateway.Forward(t.Context(), c, account, body)
			case "/v1/messages":
				_, err = gateway.ForwardAsAnthropic(t.Context(), c, account, body, "", "")
			case "/v1/chat/completions":
				_, err = gateway.ForwardAsChatCompletions(t.Context(), c, account, body, "", "")
			}
			var failover *UpstreamFailoverError
			require.ErrorAs(t, err, &failover)
			require.Equal(t, http.StatusTooManyRequests, failover.StatusCode)
			require.Equal(t, tc.path, upstream.lastReq.URL.Path)
			require.Len(t, repo.modelRateLimitCalls, 1)
			call := repo.modelRateLimitCalls[0]
			require.Equal(t, account.ID, call.accountID)
			require.Equal(t, "qwen4-max", call.scope)
			require.WithinRange(t, call.resetAt, before.Add(tc.delay), time.Now().Add(tc.delay))
			require.True(t, account.IsSchedulable())
			require.Positive(t, account.GetModelRateLimitRemainingTime("alias"))
			require.Zero(t, account.GetModelRateLimitRemainingTime("other"))
			gateway.handleOpenAIAccountUpstreamError(t.Context(), account, http.StatusTooManyRequests, nil, nil)
			require.Len(t, repo.modelRateLimitCalls, 1)
			require.Zero(t, repo.tempCalls)
		})
	}
}

func TestMultimodalDeepSeekMessagesPassthrough(t *testing.T) {
	const id = "deepseek-v4.1-flash-1214"
	models, err := mm.MergeText([]byte(`{"data":[{"id":"deepseek-v4.1-flash-1214",
		"architecture":{"output_modalities":["text"]},"pricing":{"unit":"1m_tokens","input":0.3,"output":1.2}}]}`), nil, mm.Catalog{}, time.Now())
	require.NoError(t, err)
	account := mmAccount(1, mm.Plan{AllowPaid: true})
	store := &mmState{states: map[int64]MediaCatalogState{account.ID: {
		Revision: mediaRevision(account), Catalog: mm.Catalog{Models: models},
	}}}
	gateway := &OpenAIGatewayService{accountRepo: mmAccounts{entries: []*Account{account}}}
	svc := NewMultimodalService(gateway, store)
	t.Cleanup(svc.Stop)
	routes, err := svc.textRoutes(t.Context(), 1, id)
	require.NoError(t, err)
	account.mediaText = routes[account.ID]
	require.NotNil(t, account.mediaText)
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			response := nativeAnthropicBufferedResponse()
			if stream {
				response = nativeAnthropicStreamResponse()
			}
			upstream := &httpUpstreamRecorder{resp: response}
			forwarder := openAIClientToolsTestService(upstream)
			body := []byte(fmt.Sprintf(`{"model":%q,"stream":%t,"max_tokens":128,
				"system":[{"type":"text","text":"Instructions","cache_control":{"type":"ephemeral"}}],
				"tools":[{"name":"lookup","input_schema":{"type":"object"}}],
				"messages":[{"role":"user","content":"hi"}]}`, id, stream))
			c, rec := deepSeekForwardContext(body, "/v1/messages", OpenAIClientTransportHTTP)
			result, err := forwarder.ForwardAsAnthropic(t.Context(), c, account, body, "", "")
			require.NoError(t, err)
			require.Equal(t, "https://relay.example/v1/messages", upstream.lastReq.URL.String())
			require.JSONEq(t, string(body), string(upstream.lastBody))
			require.Equal(t, "/v1/messages", GetActualOpenAIUpstreamEndpoint(c))
			require.Equal(t, "/v1/messages", result.UpstreamEndpoint)
			require.EqualValues(t, 93, result.Usage.InputTokens)
			require.EqualValues(t, 16, result.Usage.OutputTokens)
			require.Contains(t, rec.Body.String(), "pong")
		})
	}
}

func TestMultimodalNativeTextRequests(t *testing.T) {
	cases := []struct {
		model, endpoint, protocol, request, response, stream string
	}{
		{"gpt-5.4", "responses", APIProtocolResponses,
			`"input":"hi","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}],"max_output_tokens":128`,
			`{"type":"response.completed","response":{"id":"resp_5","status":"completed","model":"gpt-5.4","object":"response","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":40,"input_tokens_details":{"cached_tokens":10},"output_tokens":3}}}`,
			"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_5\",\"model\":\"gpt-5.4\",\"status\":\"in_progress\",\"output\":[]}}\n\nevent: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"hi\"}\n\nevent: response.completed\ndata: %s\n\n"},
		{"gpt-5.4", "chat/completions", APIProtocolChatCompletions,
			`"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]`,
			`{"id":"chatcmpl-5","object":"chat.completion","model":"gpt-5.4","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":40,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":10}}}`,
			"data: %s\n\ndata: [DONE]\n\n"},
		{"claude-sonnet-4-6", "messages", APIProtocolAnthropic,
			`"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"lookup","input_schema":{"type":"object"}}],"max_tokens":128`,
			`{"id":"msg_5","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":30,"cache_read_input_tokens":10,"output_tokens":3}}`,
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":%s}\n\nevent: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\nevent: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"},
	}
	for _, model := range []string{"qwen4-max", "gpt-5.4", "claude-sonnet-4-6"} {
		for _, tc := range cases {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", model, tc.endpoint, stream), func(t *testing.T) {
					payload := []byte(fmt.Sprintf(`{"model":%q,"stream":%t,%s}`, model, stream, tc.request))
					endpoint := "/v1/" + tc.endpoint
					c, rec := deepSeekForwardContext(payload, endpoint, OpenAIClientTransportHTTP)
					data, format := strings.ReplaceAll(tc.response, tc.model, model), "application/json"
					if tc.protocol == APIProtocolResponses && !stream {
						data = gjson.Get(data, "response").Raw
					}
					if stream {
						if tc.protocol == APIProtocolChatCompletions {
							data = strings.Replace(data, "\"message\":", "\"delta\":", 1)
						}
						data = fmt.Sprintf(strings.ReplaceAll(tc.stream, tc.model, model), data)
						format = "text/event-stream"
					}

					upstream := &httpUpstreamRecorder{responses: []*http.Response{deepSeekForwardHTTPResponse(data, format)}}
					svc := openAIClientToolsTestService(upstream)
					disableOpenAIForwardFixtureNormalization(svc)
					acct := mmAccount(7, mm.Plan{AllowPaid: true})
					var result *OpenAIForwardResult
					var err error
					switch tc.protocol {
					case APIProtocolResponses:
						result, err = svc.Forward(t.Context(), c, acct, payload)
					case APIProtocolAnthropic:
						result, err = svc.ForwardAsAnthropic(t.Context(), c, acct, payload, "", "")
					case APIProtocolChatCompletions:
						result, err = svc.ForwardAsChatCompletions(t.Context(), c, acct, payload, "", "")
					}
					require.NoError(t, err)
					require.Equal(t, "https://relay.example"+endpoint, upstream.lastReq.URL.String())
					require.Equal(t, model, gjson.GetBytes(upstream.lastBody, "model").String())
					require.EqualValues(t, 1, gjson.GetBytes(upstream.lastBody, "tools.#").Int())
					require.Empty(t, upstream.lastReq.Header.Get("ChatGPT-Account-ID"))
					require.NotNil(t, result)
					require.Equal(t, endpoint, GetActualOpenAIUpstreamEndpoint(c))
					require.Equal(t, endpoint, result.UpstreamEndpoint)
					require.EqualValues(t, 3, result.Usage.OutputTokens)
					require.EqualValues(t, 10, result.Usage.CacheReadInputTokens)
					require.Contains(t, rec.Body.String(), "hi")
				})
			}
		}
	}
}
