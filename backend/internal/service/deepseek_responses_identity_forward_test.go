package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestDeepSeekNativeResponsesForwardBodyIdentityReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		field, platform     string
		passthrough, stream bool
	}{
		{"thread_id", PlatformOpenAI, false, false},
		{"metadata.thread_id", PlatformDeepseek, false, true},
		{"session_id", PlatformOpenAI, true, false},
		{"client_metadata.session_id", PlatformDeepseek, false, false},
		{"metadata.session_id", PlatformOpenAI, false, true},
		{"conversation_id", PlatformOpenAI, true, true},
		{"client_metadata.conversation_id", PlatformDeepseek, false, true},
		{"metadata.conversation_id", PlatformOpenAI, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			cache := &deepSeekForwardReplayCache{}
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				deepSeekForwardResponse(tc.stream),
				deepSeekForwardHTTPResponse(`{"id":"next","status":"completed","output":[],"usage":{}}`, "application/json"),
			}}
			svc := openAIClientToolsTestService(upstream)
			svc.cache = cache
			disableOpenAIForwardFixtureNormalization(svc)
			account := deepSeekForwardAccount(tc.platform, APIProtocolResponses, tc.passthrough, nil)
			for turn, input := range []string{
				`[{"role":"user","content":"run both tools"}]`,
				`[` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"first result"}]`,
			} {
				body := []byte(fmt.Sprintf(`{"model":"deepseek-flash","stream":%t,"input":%s}`, turn == 0 && tc.stream, input))
				body, err := sjson.SetBytes(body, tc.field, "explicit-body-session")
				require.NoError(t, err)
				originalBody := bytes.Clone(body)
				c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
				c.Request.Header.Del("thread-id")
				originalHeaders := c.Request.Header.Clone()
				_, err = svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
				require.Equal(t, originalBody, body, "identity resolution must not mutate the inbound body")
				require.Equal(t, originalHeaders, c.Request.Header, "identity resolution must not rewrite inbound headers")
				require.Equal(t, "explicit-body-session", gjson.GetBytes(upstream.lastBody, tc.field).String(), "forwarded identity must remain client supplied")
				if turn == 0 {
					_, stores := cache.counts()
					require.Equal(t, 1, stores)
					continue
				}
				require.JSONEq(t, deepSeekForwardReasoning, gjson.GetBytes(upstream.lastBody, "input.0").Raw)
				require.Equal(t, "call_native_one", gjson.GetBytes(upstream.lastBody, "input.1.call_id").String())
				require.Equal(t, "call_native_one", gjson.GetBytes(upstream.lastBody, "input.2.call_id").String())
			}
			loads, stores := cache.counts()
			require.Equal(t, 1, loads)
			require.Equal(t, 1, stores)
			require.Len(t, upstream.requests, 2)
		})
	}
}

func TestDeepSeekNativeResponsesForwardExplicitIdentityIsolatesSharedPromptCacheKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name, header, field, platform string
		passthrough, stream           bool
	}{
		{"session header", "session_id", "", PlatformOpenAI, true, true},
		{"Claude header", claudeCodeSessionHeader, "", PlatformDeepseek, false, false},
		{"body session", "", "metadata.session_id", PlatformOpenAI, false, true},
		{"body conversation", "", "client_metadata.conversation_id", PlatformDeepseek, false, false},
	}
	for i, alias := range deepSeekResponsesIdentityAliasFixtures {
		platform := PlatformDeepseek
		if i%2 == 0 {
			platform = PlatformOpenAI
		}
		cases = append(cases, struct {
			name, header, field, platform string
			passthrough, stream           bool
		}{alias.source, alias.header, alias.path, platform, platform == PlatformOpenAI && i%3 == 0, i%3 != 0})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache := &deepSeekForwardReplayCache{}
			upstream := &httpUpstreamRecorder{responses: []*http.Response{
				deepSeekIdentityResponse(t, tc.stream, "reasoning for session A"),
				deepSeekIdentityResponse(t, tc.stream, "reasoning for session B"),
				deepSeekForwardHTTPResponse(`{"id":"next-a","status":"completed","output":[],"usage":{}}`, "application/json"),
				deepSeekForwardHTTPResponse(`{"id":"next-b","status":"completed","output":[],"usage":{}}`, "application/json"),
			}}
			svc := openAIClientToolsTestService(upstream)
			svc.cache = cache
			disableOpenAIForwardFixtureNormalization(svc)
			account := deepSeekForwardAccount(tc.platform, APIProtocolResponses, tc.passthrough, nil)
			for _, turn := range []struct {
				session, reasoning string
				followup           bool
			}{
				{"session-a", "reasoning for session A", false},
				{"session-b", "reasoning for session B", false},
				{"session-a", "reasoning for session A", true},
				{"session-b", "reasoning for session B", true},
			} {
				input := `[{"role":"user","content":"run both tools"}]`
				if turn.followup {
					input = `[` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"first result"}]`
				}
				body := []byte(fmt.Sprintf(`{"model":"deepseek-flash","stream":%t,"prompt_cache_key":"shared-prompt-cache-key","input":%s}`, !turn.followup && tc.stream, input))
				if tc.field != "" {
					updatedBody, err := sjson.SetBytes(body, tc.field, turn.session)
					require.NoError(t, err)
					body = updatedBody
				}
				originalBody := bytes.Clone(body)
				c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
				c.Request.Header.Del("thread-id")
				if tc.header != "" {
					c.Request.Header.Set(tc.header, turn.session)
				}
				originalHeaders := c.Request.Header.Clone()
				_, err := svc.Forward(context.Background(), c, account, body)
				require.NoError(t, err)
				require.Equal(t, originalBody, body)
				require.Equal(t, originalHeaders, c.Request.Header)
				require.Equal(t, "shared-prompt-cache-key", gjson.GetBytes(upstream.lastBody, "prompt_cache_key").String())
				if tc.field != "" {
					require.Equal(t, turn.session, gjson.GetBytes(upstream.lastBody, tc.field).String())
				}
				if tc.header == "session_id" {
					require.Equal(t, isolateOpenAISessionID(getAPIKeyIDFromContext(c), turn.session), upstream.lastReq.Header.Get(tc.header), "replay lookup must preserve the existing outbound session isolation")
				}
				if turn.followup {
					require.Equal(t, turn.reasoning, gjson.GetBytes(upstream.lastBody, "input.0.content.0.text").String())
					require.Equal(t, "call_native_one", gjson.GetBytes(upstream.lastBody, "input.1.call_id").String())
					require.Equal(t, "call_native_one", gjson.GetBytes(upstream.lastBody, "input.2.call_id").String())
				}
			}
			loads, stores := cache.counts()
			require.Equal(t, 2, loads)
			require.Equal(t, 2, stores)
			require.Len(t, cache.items, 2, "the same key and call IDs must still have separate explicit sessions")
			require.Len(t, upstream.requests, 4)
		})
	}
}

func deepSeekIdentityResponse(t *testing.T, stream bool, reasoning string) *http.Response {
	t.Helper()
	response := deepSeekForwardResponse(stream)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	response.Body = io.NopCloser(strings.NewReader(strings.ReplaceAll(string(body), "native reasoning", reasoning)))
	return response
}
