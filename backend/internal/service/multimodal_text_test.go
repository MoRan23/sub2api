//go:build unit

package service

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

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
	for _, tc := range cases {
		for _, in := range cases {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s-to-%s/stream=%t", in.endpoint, tc.endpoint, stream), func(t *testing.T) {
					payload := []byte(fmt.Sprintf(`{"model":%q,"stream":%t,%s}`, tc.model, stream, in.request))
					c, rec := deepSeekForwardContext(payload, "/v1/"+in.endpoint, OpenAIClientTransportHTTP)
					data, format := tc.response, "application/json"
					useSSE := stream || (tc.protocol != in.protocol && tc.protocol != APIProtocolChatCompletions)
					if tc.protocol == APIProtocolResponses && !useSSE {
						data = gjson.Get(data, "response").Raw
					}
					if useSSE {
						if tc.protocol == APIProtocolChatCompletions {
							data = strings.Replace(data, "\"message\":", "\"delta\":", 1)
						}
						data = fmt.Sprintf(tc.stream, data)
						format = "text/event-stream"
					}

					upstream := &httpUpstreamRecorder{responses: []*http.Response{deepSeekForwardHTTPResponse(data, format)}}
					svc := openAIClientToolsTestService(upstream)
					disableOpenAIForwardFixtureNormalization(svc)
					acct := mmAccount(7, mm.Plan{AllowPaid: true})
					acct.mediaText = &mediaTextRoute{protocols: []string{tc.protocol}}
					var result *OpenAIForwardResult
					var err error
					switch in.protocol {
					case APIProtocolResponses:
						result, err = svc.Forward(t.Context(), c, acct, payload)
					case APIProtocolAnthropic:
						result, err = svc.ForwardAsAnthropic(t.Context(), c, acct, payload, "", "")
					case APIProtocolChatCompletions:
						result, err = svc.ForwardAsChatCompletions(t.Context(), c, acct, payload, "", "")
					}
					require.NoError(t, err)
					require.Equal(t, "https://relay.example/v1/"+tc.endpoint, upstream.lastReq.URL.String())
					require.Equal(t, tc.model, gjson.GetBytes(upstream.lastBody, "model").String())
					require.EqualValues(t, 1, gjson.GetBytes(upstream.lastBody, "tools.#").Int())
					require.Empty(t, upstream.lastReq.Header.Get("ChatGPT-Account-ID"))
					require.NotNil(t, result)
					require.EqualValues(t, 3, result.Usage.OutputTokens)
					require.EqualValues(t, 10, result.Usage.CacheReadInputTokens)
					require.Contains(t, rec.Body.String(), "hi")
				})
			}
		}
	}
}
