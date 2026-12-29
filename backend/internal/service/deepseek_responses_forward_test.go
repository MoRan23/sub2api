package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const deepSeekForwardReasoning = `{"type":"reasoning","id":"rs_native_ds","content":[{"type":"reasoning_text","text":"native reasoning","signature":"part-signature"}],"summary":[{"type":"summary_text","text":"visible summary"}],"encrypted_content":"native-encrypted","signature":"native-signature","provider_extension":{"sequence":9007199254740993}}`
const deepSeekForwardCallOne = `{"type":"function_call","id":"fc_native_one","call_id":"call_native_one","name":"first","arguments":"{\"value\":1}","status":"completed"}`
const deepSeekForwardCallTwo = `{"type":"function_call","id":"fc_native_two","call_id":"call_native_two","name":"second","arguments":"{\"value\":2}","status":"completed"}`

// This cache records the real forwarding hooks while retaining the production
// interface's whole-response batch association across two HTTP requests.
type deepSeekForwardReplayCache struct {
	GatewayCache
	mu     sync.Mutex
	items  map[string]map[DeepSeekResponsesCall]DeepSeekResponsesReplay
	loads  int
	stores int
}

func (c *deepSeekForwardReplayCache) LoadDeepSeekResponsesReplay(_ context.Context, scope string, calls []DeepSeekResponsesCall) (map[DeepSeekResponsesCall]DeepSeekResponsesReplay, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loads++
	found := make(map[DeepSeekResponsesCall]DeepSeekResponsesReplay)
	for _, call := range calls {
		if item, ok := c.items[scope][call]; ok {
			found[call] = item
		}
	}
	return found, nil
}

func (c *deepSeekForwardReplayCache) StoreDeepSeekResponsesReplay(_ context.Context, scope, batchID string, calls []DeepSeekResponsesCall, reasoning json.RawMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stores++
	if c.items == nil {
		c.items = make(map[string]map[DeepSeekResponsesCall]DeepSeekResponsesReplay)
	}
	if c.items[scope] == nil {
		c.items[scope] = make(map[DeepSeekResponsesCall]DeepSeekResponsesReplay)
	}
	for _, call := range calls {
		c.items[scope][call] = DeepSeekResponsesReplay{BatchID: batchID, Reasoning: append(json.RawMessage(nil), reasoning...)}
	}
	return nil
}

func (c *deepSeekForwardReplayCache) GetSessionAccountID(context.Context, int64, string) (int64, error) {
	return 0, ErrStickySessionNotFound
}

func (c *deepSeekForwardReplayCache) SetSessionAccountID(context.Context, int64, string, int64, time.Duration) error {
	return nil
}

func (c *deepSeekForwardReplayCache) RefreshSessionTTL(context.Context, int64, string, time.Duration) error {
	return nil
}

func (c *deepSeekForwardReplayCache) DeleteSessionAccountID(context.Context, int64, string) error {
	return nil
}

func (c *deepSeekForwardReplayCache) GetReasoningContent(context.Context, string) (string, error) {
	return "", ErrReasoningContentNotFound
}

func (c *deepSeekForwardReplayCache) SetReasoningContent(context.Context, string, string, time.Duration) error {
	return nil
}

func (c *deepSeekForwardReplayCache) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loads, c.stores
}

func deepSeekForwardAccount(platform, protocol string, passthrough bool, mapping map[string]any) *Account {
	return &Account{
		ID: 6901, Platform: platform, Type: AccountTypeAPIKey,
		Credentials: map[string]any{
			"api_key": "test-key", "base_url": "https://relay.example/v1",
			"api_protocol": protocol, "model_mapping": mapping,
			"api_base_urls": map[string]any{APIProtocolResponses: "https://relay.example/v1"},
		},
		Extra: map[string]any{"openai_passthrough": passthrough, "openai_responses_supported": true, DeepSeekResponsesHistoryRepairExtraKey: true},
	}
}

func deepSeekForwardContext(body []byte, path string, transport OpenAIClientTransport) (*gin.Context, *httptest.ResponseRecorder) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("thread-id", "native-deepseek-forward-thread")
	groupID := int64(3901)
	c.Set("api_key", &APIKey{ID: 2901, UserID: 1901, GroupID: &groupID})
	SetOpenAIClientTransport(c, transport)
	return c, recorder
}

func deepSeekForwardHTTPResponse(body, contentType string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{contentType}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func deepSeekForwardResponse(stream bool) *http.Response {
	output := "[" + deepSeekForwardReasoning + "," + deepSeekForwardCallOne + "," + deepSeekForwardCallTwo + "]"
	response := `{"id":"resp_native_ds_batch","object":"response","model":"deepseek-flash","status":"completed","output":` + output + `,"usage":{"input_tokens":7,"output_tokens":5,"total_tokens":12}}`
	if !stream {
		return deepSeekForwardHTTPResponse(response, "application/json")
	}
	events := []string{
		`data: {"type":"response.output_item.done","output_index":0,"item":` + deepSeekForwardReasoning + `}`,
		`data: {"type":"response.output_item.done","output_index":1,"item":` + deepSeekForwardCallOne + `}`,
		`data: {"type":"response.output_item.done","output_index":2,"item":` + deepSeekForwardCallTwo + `}`,
		`data: {"type":"response.completed","response":` + response + `}`,
	}
	return deepSeekForwardHTTPResponse(strings.Join(events, "\n\n")+"\n\n", "text/event-stream")
}

func deepSeekForwardClientResponse(t *testing.T, body string, stream bool) gjson.Result {
	t.Helper()
	if !stream {
		require.True(t, gjson.Valid(body), body)
		return gjson.Parse(body)
	}
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		event := gjson.Parse(strings.TrimPrefix(line, "data: "))
		if event.Get("type").String() == "response.completed" {
			return event.Get("response")
		}
	}
	t.Fatalf("response.completed missing from stream: %s", body)
	return gjson.Result{}
}

func TestDeepSeekResponsesHistoryRepairDisabled(t *testing.T) {
	for _, tc := range []struct {
		platform string
		pass     bool
	}{
		{PlatformOpenAI, false},
		{PlatformOpenAI, true},
		{PlatformDeepseek, false},
		{PlatformMultimodal, false},
	} {
		t.Run(fmt.Sprintf("%s/pass=%t", tc.platform, tc.pass), func(t *testing.T) {
			account := deepSeekForwardAccount(tc.platform, APIProtocolResponses, tc.pass, nil)
			cache := &deepSeekForwardReplayCache{}
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				deepSeekForwardResponse(false), deepSeekForwardResponse(true), deepSeekForwardResponse(false),
			}}
			svc := openAIClientToolsTestService(upstream)
			svc.cache = cache
			disableOpenAIForwardFixtureNormalization(svc)
			body := []byte(`{"model":"deepseek-flash","stream":false,"input":[{"role":"user","content":"run"}]}`)
			c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
			_, err := svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			_, seeded := cache.counts()
			require.Equal(t, 1, seeded)

			delete(account.Extra, DeepSeekResponsesHistoryRepairExtraKey)
			for _, stream := range []bool{true, false} {
				input := `[` + deepSeekForwardCallOne + `,{"role":"user","content":"keep position"},{"type":"function_call_output","call_id":"call_native_one","output":"result"}]`
				if !stream {
					input = `[{"type":"reasoning","id":"rs_client","content":[{"type":"text","text":"client input"}]},` + input[1:]
				}
				next := []byte(fmt.Sprintf(`{"model":"deepseek-flash","stream":%t,"store":false,"input":%s}`, stream, input))
				ctx, rec := deepSeekForwardContext(next, "/v1/responses", OpenAIClientTransportHTTP)
				_, err = svc.Forward(context.Background(), ctx, account, next)
				require.NoError(t, err)
				require.JSONEq(t, input, gjson.GetBytes(upstream.lastBody, "input").Raw)
				require.Contains(t, rec.Body.String(), "call_native_one")
				loads, stores := cache.counts()
				require.Zero(t, loads)
				require.Equal(t, seeded, stores)
				account.Extra[DeepSeekResponsesHistoryRepairExtraKey] = false
			}
		})
	}
}

func TestDeepSeekNativeResponsesForwardPreservesAndRecoversReasoning(t *testing.T) {
	gin.SetMode(gin.TestMode)
	accounts := []struct {
		name, platform, protocol, requestModel string
		passthrough                            bool
		mapping                                map[string]any
	}{
		{"openai mapped model", PlatformOpenAI, "", "public-alias", false, map[string]any{"public-alias": "deepseek-flash"}},
		{"deepseek mapped model", PlatformDeepseek, APIProtocolResponses, "public-alias", false, map[string]any{"public-alias": "deepseek-flash"}},
		{"deepseek adaptive", PlatformDeepseek, APIProtocolAdaptive, "deepseek-flash", false, nil},
		{"multimodal native", PlatformMultimodal, APIProtocolAdaptive, "deepseek-flash", false, nil},
		{"passthrough uses wire model", PlatformOpenAI, "", "deepseek-flash", true, map[string]any{"deepseek-flash": "gpt-5.4"}},
	}
	formats := []struct {
		name                    string
		clientStream, serverSSE bool
	}{
		{"json", false, false},
		{"sse", true, true},
		{"buffer upstream sse", false, true},
	}
	for _, accountCase := range accounts {
		for _, format := range formats {
			t.Run(accountCase.name+"/"+format.name, func(t *testing.T) {
				account := deepSeekForwardAccount(accountCase.platform, accountCase.protocol, accountCase.passthrough, accountCase.mapping)
				cache := &deepSeekForwardReplayCache{}
				upstream := &httpUpstreamRecorder{responses: []*http.Response{
					deepSeekForwardResponse(format.serverSSE),
					deepSeekForwardHTTPResponse(`{"id":"resp_native_ds_next","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`, "application/json"),
				}}
				svc := openAIClientToolsTestService(upstream)
				svc.cache = cache
				disableOpenAIForwardFixtureNormalization(svc)
				body := []byte(fmt.Sprintf(`{"model":%q,"stream":%t,"input":[{"role":"user","content":"run both tools"}]}`, accountCase.requestModel, format.clientStream))
				c, recorder := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
				result, err := svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, "deepseek-flash", gjson.GetBytes(upstream.lastBody, "model").String())
				clientResponse := deepSeekForwardClientResponse(t, recorder.Body.String(), format.clientStream)
				expectedReasoning := deepSeekForwardReasoning
				if format.clientStream {
					expectedReasoning = `{"type":"reasoning","id":"rs_native_ds","summary":[{"type":"summary_text","text":"visible summary"}]}`
					require.NotContains(t, recorder.Body.String(), "native-encrypted")
					require.NotContains(t, recorder.Body.String(), "native-signature")
				}
				require.JSONEq(t, expectedReasoning, clientResponse.Get("output.0").Raw)
				require.Equal(t, "call_native_one", clientResponse.Get("output.1.call_id").String())
				require.Equal(t, "call_native_two", clientResponse.Get("output.2.call_id").String())
				_, stores := cache.counts()
				require.Positive(t, stores, "the native response must seed the replay cache")

				// Outputs deliberately arrive in the opposite order to calls. Repair
				// must group the batch without changing either relative ordering.
				nextBody := []byte(fmt.Sprintf(`{"model":%q,"stream":false,"input":[%s,{"type":"function_call_output","call_id":"call_native_two","output":"second result"},%s,{"type":"function_call_output","call_id":"call_native_one","output":"first result"}]}`, accountCase.requestModel, deepSeekForwardCallOne, deepSeekForwardCallTwo))
				nextContext, _ := deepSeekForwardContext(nextBody, "/v1/responses", OpenAIClientTransportHTTP)
				_, err = svc.Forward(context.Background(), nextContext, account, nextBody)
				require.NoError(t, err)
				items := gjson.GetBytes(upstream.lastBody, "input").Array()
				require.Len(t, items, 5)
				require.JSONEq(t, deepSeekForwardReasoning, items[0].Raw)
				require.Equal(t, []string{"reasoning", "function_call", "function_call", "function_call_output", "function_call_output"}, []string{
					items[0].Get("type").String(), items[1].Get("type").String(), items[2].Get("type").String(), items[3].Get("type").String(), items[4].Get("type").String(),
				})
				require.Equal(t, "call_native_one", items[1].Get("call_id").String())
				require.Equal(t, "call_native_two", items[2].Get("call_id").String())
				require.Equal(t, "call_native_two", items[3].Get("call_id").String())
				require.Equal(t, "second result", items[3].Get("output").String())
				require.Equal(t, "call_native_one", items[4].Get("call_id").String())
				loads, _ := cache.counts()
				require.Positive(t, loads)
				require.Len(t, upstream.requests, 2)
			})
		}
	}
}

func TestDeepSeekNativeResponsesForwardClaudeSessionReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	identities := []struct {
		name, userIDFormat string
		header             bool
	}{
		{"header", "", true},
		{"legacy metadata", "user_device_account__session_%s", false},
		{"json metadata", `{"device_id":"device","session_id":"%s"}`, false},
	}
	for _, platform := range []string{PlatformOpenAI, PlatformDeepseek} {
		for _, identity := range identities {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", platform, identity.name, stream), func(t *testing.T) {
					cache := &deepSeekForwardReplayCache{}
					upstream := &httpUpstreamRecorder{responses: []*http.Response{
						deepSeekForwardResponse(stream),
						deepSeekForwardHTTPResponse(`{"id":"next","status":"completed","output":[],"usage":{}}`, "application/json"),
						deepSeekForwardHTTPResponse(`{"id":"other","status":"completed","output":[],"usage":{}}`, "application/json"),
					}}
					svc := openAIClientToolsTestService(upstream)
					svc.cache = cache
					disableOpenAIForwardFixtureNormalization(svc)
					account := deepSeekForwardAccount(platform, APIProtocolResponses, false, nil)
					request := func(session, input string, streaming bool) (*gin.Context, []byte) {
						userID := ""
						if identity.userIDFormat != "" {
							userID = fmt.Sprintf(identity.userIDFormat, session)
						}
						encodedUserID, err := json.Marshal(userID)
						require.NoError(t, err)
						body := []byte(fmt.Sprintf(`{"model":"deepseek-flash-cyber","stream":%t,"metadata":{"user_id":%s},"input":%s}`, streaming, encodedUserID, input))
						c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
						c.Request.Header.Del("thread-id")
						c.Request.Header.Set("User-Agent", "claude-cli/2.1.330 (external, cli)")
						if identity.header {
							c.Request.Header.Set(claudeCodeSessionHeader, session)
						}
						return c, body
					}
					const session = "e2371ab9-9a9b-4e38-8888-111111111111"
					c, body := request(session, `[{"role":"user","content":"run both tools"}]`, stream)
					_, err := svc.Forward(context.Background(), c, account, body)
					require.NoError(t, err)
					_, stores := cache.counts()
					require.Positive(t, stores)
					const history = `[` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"first result"}]`
					c, body = request(session, history, false)
					_, err = svc.Forward(context.Background(), c, account, body)
					require.NoError(t, err)
					require.JSONEq(t, deepSeekForwardReasoning, gjson.GetBytes(upstream.lastBody, "input.0").Raw)
					c, body = request("e2371ab9-9a9b-4e38-8888-222222222222", history, false)
					_, err = svc.Forward(context.Background(), c, account, body)
					require.NoError(t, err)
					require.Equal(t, "function_call", gjson.GetBytes(upstream.lastBody, "input.0.type").String())
					require.Len(t, upstream.requests, 3)
				})
			}
		}
	}
}

func TestDeepSeekNativeResponsesForwardExplicitSessionPrecedesClaude(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, existing := range []struct {
		name, header string
	}{
		{"codex thread", "thread-id"},
		{"generic session", "session-id"},
	} {
		t.Run(existing.name, func(t *testing.T) {
			cache := &deepSeekForwardReplayCache{}
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				deepSeekForwardResponse(false),
				deepSeekForwardHTTPResponse(`{"id":"next","status":"completed","output":[],"usage":{}}`, "application/json"),
			}}
			svc := openAIClientToolsTestService(upstream)
			svc.cache = cache
			disableOpenAIForwardFixtureNormalization(svc)
			account := deepSeekForwardAccount(PlatformOpenAI, APIProtocolResponses, false, nil)
			for turn, input := range []string{
				`[{"role":"user","content":"run both tools"}]`,
				`[` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"first result"}]`,
			} {
				body := []byte(fmt.Sprintf(`{"model":"deepseek-flash","stream":false,"input":%s}`, input))
				c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
				c.Request.Header.Del("thread-id")
				if existing.header != "" {
					c.Request.Header.Set(existing.header, "existing-session")
				}
				c.Request.Header.Set(claudeCodeSessionHeader, fmt.Sprintf("claude-session-%d", turn))
				_, err := svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
			}
			require.JSONEq(t, deepSeekForwardReasoning, gjson.GetBytes(upstream.lastBody, "input.0").Raw)
		})
	}
}

func TestDeepSeekNativeResponsesForwardClaudeSessionScopeBoundaries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, session := range []string{"", "claude-session"} {
		t.Run("session="+session, func(t *testing.T) {
			cache := &deepSeekForwardReplayCache{}
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				deepSeekForwardResponse(false),
				deepSeekForwardHTTPResponse(`{"id":"next","status":"completed","output":[],"usage":{}}`, "application/json"),
			}}
			svc := openAIClientToolsTestService(upstream)
			svc.cache = cache
			disableOpenAIForwardFixtureNormalization(svc)
			account := deepSeekForwardAccount(PlatformDeepseek, APIProtocolResponses, false, nil)
			for turn, input := range []string{
				`[{"role":"user","content":"run both tools"}]`,
				`[` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"first result"}]`,
			} {
				body := []byte(fmt.Sprintf(`{"model":"deepseek-flash","stream":false,"input":%s}`, input))
				c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
				c.Request.Header.Del("thread-id")
				c.Request.Header.Set("User-Agent", "claude-cli/2.1.330 (external, cli)")
				c.Request.Header.Set(claudeCodeSessionHeader, session)
				c.Request.Header.Set("x-openai-subagent", fmt.Sprintf("lane-%d", turn))
				_, err := svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
			}
			require.Equal(t, "function_call", gjson.GetBytes(upstream.lastBody, "input.0.type").String())
			_, stores := cache.counts()
			require.Equal(t, session != "", stores > 0, "a user agent alone must not enable replay caching")
		})
	}
}

func TestDeepSeekNativeResponsesForwardKeepsExplicitRawReasoning(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const nativeReasoning = `{"type":"reasoning","id":"ds_native_reasoning","call_id":"call_native_one","content":[{"type":"reasoning_text","text":"native reasoning","signature":"nested-native-signature"}],"summary":[],"signature":"native-signature"}`
	for _, platform := range []string{PlatformOpenAI, PlatformDeepseek} {
		t.Run(platform, func(t *testing.T) {
			body := []byte(`{"model":"deepseek-flash","stream":false,"store":false,"input":[` + nativeReasoning + `,` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"done"}]}`)
			c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
			upstream := &httpUpstreamRecorder{resp: deepSeekForwardHTTPResponse(`{"id":"resp_explicit","status":"completed","output":[],"usage":{}}`, "application/json")}
			svc := openAIClientToolsTestService(upstream)
			disableOpenAIForwardFixtureNormalization(svc)
			_, err := svc.Forward(context.Background(), c, deepSeekForwardAccount(platform, APIProtocolResponses, false, nil), body)
			require.NoError(t, err)
			require.JSONEq(t, nativeReasoning, gjson.GetBytes(upstream.lastBody, "input.0").Raw)
			require.Equal(t, "call_native_one", gjson.GetBytes(upstream.lastBody, "input.1.call_id").String())
		})
	}
}

func TestDeepSeekNativeResponsesForwardRecoversCustomToolReasoning(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const tools = `[{"type":"custom","name":"exec"}]`
	const upstreamCall = `{"type":"function_call","id":"fc_native_custom","call_id":"call_native_custom","name":"exec","arguments":"{\"input\":\"pwd\"}","status":"completed"}`
	cases := []struct {
		name, platform, model string
		passthrough           bool
		mapping               map[string]any
	}{
		{"openai mapped", PlatformOpenAI, "public-alias", false, map[string]any{"public-alias": "deepseek-flash"}},
		{"deepseek mapped", PlatformDeepseek, "public-alias", false, map[string]any{"public-alias": "deepseek-flash"}},
		{"openai passthrough", PlatformOpenAI, "deepseek-flash", true, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			account := deepSeekForwardAccount(tc.platform, APIProtocolResponses, tc.passthrough, tc.mapping)
			cache := &deepSeekForwardReplayCache{}
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				deepSeekForwardHTTPResponse(`{"id":"resp_custom_ds_batch","model":"deepseek-flash","status":"completed","output":[`+deepSeekForwardReasoning+`,`+upstreamCall+`],"usage":{"input_tokens":3,"output_tokens":2}}`, "application/json"),
				deepSeekForwardHTTPResponse(`{"id":"resp_custom_ds_next","status":"completed","output":[],"usage":{}}`, "application/json"),
			}}
			svc := openAIClientToolsTestService(upstream)
			svc.cache = cache
			disableOpenAIForwardFixtureNormalization(svc)
			firstBody := []byte(fmt.Sprintf(`{"model":%q,"stream":false,"tools":%s,"input":[{"role":"user","content":"print the directory"}]}`, tc.model, tools))
			firstContext, firstRecorder := deepSeekForwardContext(firstBody, "/v1/responses", OpenAIClientTransportHTTP)
			_, err := svc.Forward(context.Background(), firstContext, account, firstBody)
			require.NoError(t, err)
			require.Equal(t, "function", gjson.GetBytes(upstream.lastBody, "tools.0.type").String())
			clientResponse := deepSeekForwardClientResponse(t, firstRecorder.Body.String(), false)
			require.JSONEq(t, deepSeekForwardReasoning, clientResponse.Get("output.0").Raw)
			clientCall := clientResponse.Get("output.1")
			require.Equal(t, "custom_tool_call", clientCall.Get("type").String())
			require.Equal(t, "call_native_custom", clientCall.Get("call_id").String())
			require.Equal(t, "pwd", clientCall.Get("input").String())
			_, stores := cache.counts()
			require.Positive(t, stores)

			nextBody := []byte(fmt.Sprintf(`{"model":%q,"stream":false,"tools":%s,"input":[%s,{"type":"custom_tool_call_output","call_id":"call_native_custom","output":"directory result"}]}`, tc.model, tools, clientCall.Raw))
			nextContext, _ := deepSeekForwardContext(nextBody, "/v1/responses", OpenAIClientTransportHTTP)
			_, err = svc.Forward(context.Background(), nextContext, account, nextBody)
			require.NoError(t, err)
			items := gjson.GetBytes(upstream.lastBody, "input").Array()
			require.Len(t, items, 3, "client custom tool history must find the function-call cache entry")
			require.JSONEq(t, deepSeekForwardReasoning, items[0].Raw)
			require.Equal(t, "function_call", items[1].Get("type").String())
			require.Equal(t, "call_native_custom", items[1].Get("call_id").String())
			require.Equal(t, "exec", items[1].Get("name").String())
			require.JSONEq(t, `{"input":"pwd"}`, items[1].Get("arguments").String())
			require.Equal(t, "function_call_output", items[2].Get("type").String())
			require.Equal(t, "call_native_custom", items[2].Get("call_id").String())
			require.Equal(t, "directory result", items[2].Get("output").String())
			loads, _ := cache.counts()
			require.Positive(t, loads)
			require.Len(t, upstream.requests, 2)
		})
	}
}

func TestDeepSeekNativeResponsesForwardRecoversNamespaceAndToolSearchReasoning(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const tools = `[{"type":"namespace","name":"team","tools":[{"type":"function","name":"send","parameters":{"type":"object","properties":{}}}]},{"type":"tool_search"}]`
	const searchCall = `{"type":"function_call","id":"fc_native_search","call_id":"call_native_search","name":"tool_search","arguments":"{\"query\":\"team\"}","status":"completed"}`
	const namespaceCall = `{"type":"function_call","id":"fc_native_namespace","call_id":"call_native_namespace","name":"team__send","arguments":"{}","status":"completed"}`
	account := deepSeekForwardAccount(PlatformOpenAI, APIProtocolResponses, false, map[string]any{"public-alias": "deepseek-flash"})
	cache := &deepSeekForwardReplayCache{}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		deepSeekForwardHTTPResponse(`{"id":"resp_namespace_search_batch","model":"deepseek-flash","status":"completed","output":[`+deepSeekForwardReasoning+`,`+searchCall+`,`+namespaceCall+`],"usage":{"input_tokens":3,"output_tokens":2}}`, "application/json"),
		deepSeekForwardHTTPResponse(`{"id":"resp_namespace_search_next","status":"completed","output":[],"usage":{}}`, "application/json"),
	}}
	svc := openAIClientToolsTestService(upstream)
	svc.cache = cache
	disableOpenAIForwardFixtureNormalization(svc)
	firstBody := []byte(`{"model":"public-alias","stream":false,"tools":` + tools + `,"input":[{"role":"user","content":"find the team tool and send"}]}`)
	firstContext, firstRecorder := deepSeekForwardContext(firstBody, "/v1/responses", OpenAIClientTransportHTTP)
	_, err := svc.Forward(context.Background(), firstContext, account, firstBody)
	require.NoError(t, err)
	require.Equal(t, "function", gjson.GetBytes(upstream.lastBody, "tools.0.type").String())
	require.Equal(t, "team__send", gjson.GetBytes(upstream.lastBody, "tools.0.name").String())
	require.Equal(t, "function", gjson.GetBytes(upstream.lastBody, "tools.1.type").String())
	require.Equal(t, "tool_search", gjson.GetBytes(upstream.lastBody, "tools.1.name").String())
	clientResponse := deepSeekForwardClientResponse(t, firstRecorder.Body.String(), false)
	require.JSONEq(t, deepSeekForwardReasoning, clientResponse.Get("output.0").Raw)
	clientSearch := clientResponse.Get("output.1")
	require.Equal(t, "tool_search_call", clientSearch.Get("type").String())
	require.Equal(t, "call_native_search", clientSearch.Get("call_id").String())
	require.Equal(t, "team", clientSearch.Get("arguments.query").String())
	clientNamespace := clientResponse.Get("output.2")
	require.Equal(t, "function_call", clientNamespace.Get("type").String())
	require.Equal(t, "call_native_namespace", clientNamespace.Get("call_id").String())
	require.Equal(t, "team", clientNamespace.Get("namespace").String())
	require.Equal(t, "send", clientNamespace.Get("name").String())
	_, stores := cache.counts()
	require.Positive(t, stores)

	nextBody := []byte(`{"model":"public-alias","stream":false,"tools":` + tools + `,"input":[` + clientSearch.Raw + `,{"type":"tool_search_output","call_id":"call_native_search","output":{"groups":["team"]}},` + clientNamespace.Raw + `,{"type":"function_call_output","call_id":"call_native_namespace","output":"sent"}]}`)
	nextContext, _ := deepSeekForwardContext(nextBody, "/v1/responses", OpenAIClientTransportHTTP)
	_, err = svc.Forward(context.Background(), nextContext, account, nextBody)
	require.NoError(t, err)
	items := gjson.GetBytes(upstream.lastBody, "input").Array()
	require.Len(t, items, 5)
	require.JSONEq(t, deepSeekForwardReasoning, items[0].Raw)
	require.Equal(t, []string{"function_call", "function_call", "function_call_output", "function_call_output"}, []string{
		items[1].Get("type").String(), items[2].Get("type").String(), items[3].Get("type").String(), items[4].Get("type").String(),
	})
	require.Equal(t, []string{"call_native_search", "call_native_namespace", "call_native_search", "call_native_namespace"}, []string{
		items[1].Get("call_id").String(), items[2].Get("call_id").String(), items[3].Get("call_id").String(), items[4].Get("call_id").String(),
	})
	require.Equal(t, "tool_search", items[1].Get("name").String())
	require.JSONEq(t, `{"query":"team"}`, items[1].Get("arguments").String())
	require.Equal(t, "team__send", items[2].Get("name").String())
	require.False(t, items[2].Get("namespace").Exists())
	require.JSONEq(t, `{"groups":["team"]}`, items[3].Get("output").String())
	require.Equal(t, "sent", items[4].Get("output").String())
	loads, _ := cache.counts()
	require.Positive(t, loads)
	require.Len(t, upstream.requests, 2)
}

func TestDeepSeekNativeResponsesForwardRespectsNoneReasoningEffort(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const clientReasoning = `{"type":"reasoning","id":"rs_client_explicit","content":[{"type":"reasoning_text","text":"client-provided reasoning"}],"summary":[],"signature":"client-signature","encrypted_content":"client-encrypted"}`
	cases := []struct {
		name, effort, explicitReasoning, expectedReasoning string
	}{
		{"high restores cache", "high", "", deepSeekForwardReasoning},
		{"none suppresses cache", "none", "", ""},
		{"none preserves explicit reasoning", "none", clientReasoning, clientReasoning},
	}
	for _, platform := range []string{PlatformOpenAI, PlatformDeepseek} {
		for _, tc := range cases {
			t.Run(platform+"/"+tc.name, func(t *testing.T) {
				account := deepSeekForwardAccount(platform, APIProtocolResponses, false, map[string]any{"public-alias": "deepseek-flash"})
				cache := &deepSeekForwardReplayCache{}
				upstream := &httpUpstreamRecorder{responses: []*http.Response{
					deepSeekForwardResponse(false),
					deepSeekForwardHTTPResponse(`{"id":"resp_effort_next","status":"completed","output":[],"usage":{}}`, "application/json"),
				}}
				svc := openAIClientToolsTestService(upstream)
				svc.cache = cache
				disableOpenAIForwardFixtureNormalization(svc)
				firstBody := []byte(`{"model":"public-alias","stream":false,"reasoning":{"effort":"high"},"input":[{"role":"user","content":"run both tools"}]}`)
				firstContext, _ := deepSeekForwardContext(firstBody, "/v1/responses", OpenAIClientTransportHTTP)
				_, err := svc.Forward(context.Background(), firstContext, account, firstBody)
				require.NoError(t, err)
				_, stores := cache.counts()
				require.Positive(t, stores)

				inputPrefix := ""
				if tc.explicitReasoning != "" {
					inputPrefix = tc.explicitReasoning + ","
				}
				nextBody := []byte(fmt.Sprintf(`{"model":"public-alias","stream":false,"reasoning":{"effort":%q},"input":[%s%s,{"type":"function_call_output","call_id":"call_native_two","output":"second result"},%s,{"type":"function_call_output","call_id":"call_native_one","output":"first result"}]}`, tc.effort, inputPrefix, deepSeekForwardCallOne, deepSeekForwardCallTwo))
				nextContext, _ := deepSeekForwardContext(nextBody, "/v1/responses", OpenAIClientTransportHTTP)
				_, err = svc.Forward(context.Background(), nextContext, account, nextBody)
				require.NoError(t, err)
				require.Equal(t, "deepseek-flash", gjson.GetBytes(upstream.lastBody, "model").String())
				if platform == PlatformOpenAI {
					require.Equal(t, tc.effort, gjson.GetBytes(upstream.lastBody, "reasoning.effort").String())
				}
				if platform == PlatformDeepseek && tc.effort == "none" {
					require.False(t, gjson.GetBytes(upstream.lastBody, "reasoning.effort").Exists())
				}
				items := gjson.GetBytes(upstream.lastBody, "input").Array()
				if tc.expectedReasoning != "" {
					require.Len(t, items, 5)
					require.JSONEq(t, tc.expectedReasoning, items[0].Raw)
					items = items[1:]
				}
				require.Len(t, items, 4, "none must not reintroduce cached reasoning")
				require.Equal(t, []string{"function_call", "function_call", "function_call_output", "function_call_output"}, []string{
					items[0].Get("type").String(), items[1].Get("type").String(), items[2].Get("type").String(), items[3].Get("type").String(),
				})
				require.Equal(t, []string{"call_native_one", "call_native_two", "call_native_two", "call_native_one"}, []string{
					items[0].Get("call_id").String(), items[1].Get("call_id").String(), items[2].Get("call_id").String(), items[3].Get("call_id").String(),
				})
				require.Equal(t, "second result", items[2].Get("output").String())
				require.Equal(t, "first result", items[3].Get("output").String())
				loads, _ := cache.counts()
				require.Positive(t, loads, "batch recovery still loads metadata for stable ordering")
				require.Len(t, upstream.requests, 2)
			})
		}
	}
}

func TestDeepSeekNativeResponsesForwardDoesNotActivateForOtherDestinations(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name, platform, protocol, requestModel, path string
		transport                                    OpenAIClientTransport
		passthrough, oauth, stripContent             bool
		mapping                                      map[string]any
	}{
		{name: "openai mapped away", platform: PlatformOpenAI, requestModel: "deepseek-flash", mapping: map[string]any{"deepseek-flash": "gpt-5.4"}, stripContent: true},
		{name: "deepseek mapped away", platform: PlatformDeepseek, protocol: APIProtocolResponses, requestModel: "deepseek-flash", mapping: map[string]any{"deepseek-flash": "gpt-5.4"}},
		{name: "passthrough ignores mapping toward deepseek", platform: PlatformOpenAI, requestModel: "gpt-5.4", passthrough: true, mapping: map[string]any{"gpt-5.4": "deepseek-flash"}, stripContent: true},
		{name: "compact", platform: PlatformDeepseek, protocol: APIProtocolResponses, requestModel: "deepseek-flash", path: "/v1/responses/compact"},
		{name: "websocket ingress", platform: PlatformDeepseek, protocol: APIProtocolResponses, requestModel: "deepseek-flash", transport: OpenAIClientTransportWS},
		{name: "oauth", platform: PlatformOpenAI, requestModel: "deepseek-flash", oauth: true, stripContent: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":%q,"stream":false,"input":[%s,%s,{"type":"function_call_output","call_id":"call_native_one","output":"done"}]}`, tc.requestModel, deepSeekForwardReasoning, deepSeekForwardCallOne))
			path := tc.path
			if path == "" {
				path = "/v1/responses"
			}
			transport := tc.transport
			if transport == OpenAIClientTransportUnknown {
				transport = OpenAIClientTransportHTTP
			}
			c, _ := deepSeekForwardContext(body, path, transport)
			account := deepSeekForwardAccount(tc.platform, tc.protocol, tc.passthrough, tc.mapping)
			if tc.stripContent && !tc.oauth {
				account.Credentials["base_url"] = "https://api.openai.com/v1"
				delete(account.Credentials, "api_base_urls")
			}
			cache := &deepSeekForwardReplayCache{}
			upstream := &httpUpstreamRecorder{resp: deepSeekForwardResponse(false)}
			svc := openAIClientToolsTestService(upstream)
			svc.cache = cache
			disableOpenAIForwardFixtureNormalization(svc)
			if tc.oauth {
				account.Type = AccountTypeOAuth
				account.Credentials["access_token"] = "oauth-token"
				account.Credentials["chatgpt_account_id"] = "chatgpt-account"
				authorizeOpenAIForwardFixture(svc, account)
			}
			_, err := svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			require.NotNil(t, upstream.lastReq)
			loads, stores := cache.counts()
			require.Zero(t, loads)
			require.Zero(t, stores)
			if tc.stripContent {
				for _, item := range gjson.GetBytes(upstream.lastBody, "input").Array() {
					if item.Get("type").String() == "reasoning" {
						require.False(t, item.Get("content").Exists(), "ordinary OpenAI replay cleanup must remain active")
					}
				}
			}
		})
	}
}

func TestDeepSeekNativeResponsesForwardLeavesConversionPathsUnchanged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	anthropicResponse := strings.Join([]string{
		`event: message_start` + "\n" + `data: {"type":"message_start","message":{"id":"msg_native","type":"message","role":"assistant","model":"deepseek-flash","content":[],"usage":{"input_tokens":2,"output_tokens":0}}}`,
		`event: content_block_start` + "\n" + `data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`,
		`event: content_block_stop` + "\n" + `data: {"type":"content_block_stop","index":0}`,
		`event: message_delta` + "\n" + `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
		`event: message_stop` + "\n" + `data: {"type":"message_stop"}`,
	}, "\n\n") + "\n\n"
	cases := []struct {
		name, protocol, response, contentType, endpoint string
	}{
		{"chat completions", APIProtocolChatCompletions, `{"id":"chat_native","object":"chat.completion","model":"deepseek-flash","choices":[{"index":0,"message":{"role":"assistant","content":"done","reasoning_content":"existing chat reasoning"},"finish_reason":"stop"}],"usage":{"prompt_tokens":2,"completion_tokens":1}}`, "application/json", "/v1/chat/completions"},
		{"anthropic", APIProtocolAnthropic, anthropicResponse, "text/event-stream", "/v1/messages"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"deepseek-flash","stream":false,"input":[{"role":"user","content":"hello"}]}`)
			c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
			upstream := &httpUpstreamRecorder{resp: deepSeekForwardHTTPResponse(tc.response, tc.contentType)}
			svc := openAIClientToolsTestService(upstream)
			cache := &deepSeekForwardReplayCache{}
			svc.cache = cache
			account := deepSeekForwardAccount(PlatformDeepseek, tc.protocol, false, nil)
			if tc.protocol == APIProtocolAnthropic {
				account.Credentials["base_url"] = "https://relay.example"
			}
			_, err := svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			require.Equal(t, tc.endpoint, upstream.lastReq.URL.Path)
			require.True(t, gjson.GetBytes(upstream.lastBody, "messages").IsArray())
			loads, stores := cache.counts()
			require.Zero(t, loads)
			require.Zero(t, stores)
		})
	}
}
