//go:build unit

package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCanonicalRequestedReasoningEffortWithFieldsPreservesTypedContinuation(t *testing.T) {
	for _, tc := range []struct{ name, body, expected string }{
		{"uint64", `{"reasoning":{"effort":18446744073709551615}}`, "18446744073709551615"},
		{"invalid scalar", `{"reasoning":{"effort":false}}`, ""},
		{"unknown continuation", `{"previous_response_id":"resp_missing","reasoning":{"effort":"low"}}`, ""},
		{"configuration override", `{"reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":"provider-value"}}]}`, "provider-value"},
		{"invalid configuration", `{"reasoning":{"effort":"low"},"input":[{"type":"configuration_update","reasoning":{"effort":-1}}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CanonicalRequestedReasoningEffortWithFields([]byte(tc.body), "low", "", "", "gpt-6-astra-high")
			if tc.expected == "" {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tc.expected, *got)
		})
	}
}

func TestCodexCompressionPreservesSemanticRequestAcrossRetries(t *testing.T) {
	body := []byte(`{"model":"gpt-6-astra","service_tier":"ultrafast","input":"hello"}`)
	request := newCodexUpstreamTestRequest(t, chatgptCodexURL, body)
	originalBody := &passthroughCloseTrackingReadCloser{Reader: bytes.NewReader(body)}
	request.Body = originalBody
	for range 2 {
		wire, err := codexCompressedUpstreamRequest(request, codexCompressionEnabledAccount())
		require.NoError(t, err)
		require.NotSame(t, request, wire)
		require.Equal(t, "zstd", wire.Header.Get("Content-Encoding"))
		compressed := readRequestBody(t, wire.Body)
		require.Equal(t, body, decodeZstd(t, compressed))
		require.Equal(t, body, openAIUpstreamRequestBodySnapshot(wire, nil))
		replay, err := wire.GetBody()
		require.NoError(t, err)
		require.Equal(t, compressed, readRequestBody(t, replay))
		require.NoError(t, replay.Close())
		require.NoError(t, wire.Body.Close())
		require.Empty(t, request.Header.Get("Content-Encoding"))
		require.Equal(t, body, openAIUpstreamRequestBodySnapshot(request, nil))
		require.Equal(t, "ultrafast", *extractOpenAIServiceTierFromBody(openAIUpstreamRequestBodySnapshot(request, nil)))
		require.False(t, originalBody.closed)
	}
	require.Equal(t, body, readRequestBody(t, request.Body))
}

func TestCodexCompressionPreservesTelemetrySemanticFields(t *testing.T) {
	telemetry, _ := telemetryCaptureService(t)
	owner := osIdentityTestAccount(t, 742)
	repo := newAuthorizedOpenAIOAuthTestRepo(owner)
	account, err := ResolveOpenAIOAuthCredentialAccount(context.Background(), repo, owner, OpenAIOSWindows)
	require.NoError(t, err)
	account.Extra = map[string]any{"codex_request_compression": true}
	gateway := &OpenAIGatewayService{codexTelemetry: telemetry, accountRepo: repo}
	body := []byte(`{"model":"gpt-6-sol","reasoning":{"effort":"high"},"service_tier":"ultrafast","input":"private prompt","client_metadata":{"turn_id":"018f5c3c-6e3a-7abf-8def-1234567890af"}}`)
	request := newCodexUpstreamTestRequest(t, chatgptCodexURL, body)
	request.Header.Set("User-Agent", owner.OpenAIOAuthOSProfiles.Profiles[OpenAIOSWindows].UserAgent)
	request.Header.Set("Authorization", "Bearer fixture-token")
	request.Header.Set("Chatgpt-Account-Id", "fixture-account")
	request.Header.Set("Session_id", "018f5c3c-6e3a-7abf-8def-1234567890ae")
	request.Header.Set("Thread_id", "018f5c3c-6e3a-7abf-8def-1234567890ae")
	request = markCodexTelemetryHTTPRequest(request, context.Background())
	wire, err := codexCompressedUpstreamRequest(request, account)
	require.NoError(t, err)
	require.Equal(t, "zstd", wire.Header.Get("Content-Encoding"))
	attempt := gateway.beginCodexTelemetryHTTPRequest(wire, "", account)
	require.NotNil(t, attempt)
	require.Equal(t, "gpt-6-sol", attempt.profile.input.Model)
	require.Equal(t, "high", attempt.profile.input.Effort)
	require.Equal(t, "ultrafast", attempt.profile.input.ServiceTier)
	require.Equal(t, "018f5c3c-6e3a-7abf-8def-1234567890af", attempt.profile.input.TurnID)
	attempt.Retry(CodexTelemetryResult{Status: "failed", DeliveryStatus: "incomplete", HTTPStatus: http.StatusTooManyRequests, FinishedAt: time.Now()})
	require.Equal(t, body, decodeZstd(t, readRequestBody(t, wire.Body)), "telemetry must not consume the physical request")
}

func TestCodexCompressionSkipsExistingWireEncoding(t *testing.T) {
	for _, encoding := range []string{"gzip", "zstd"} {
		for _, header := range []string{"Content-Encoding", "content-encoding"} {
			t.Run(encoding+"/"+header, func(t *testing.T) {
				request := newCodexUpstreamTestRequest(t, chatgptCodexURL, []byte("encoded body"))
				request.Header[header] = []string{encoding}
				wire, err := codexCompressedUpstreamRequest(request, codexCompressionEnabledAccount())
				require.NoError(t, err)
				require.Same(t, request, wire)
				require.Equal(t, []string{encoding}, wire.Header[header])
				require.Equal(t, "encoded body", string(readRequestBody(t, wire.Body)))
			})
		}
	}
}

func TestCodexCompressionForcedUltrafastBillingAfterRejectedFieldRetry(t *testing.T) {
	gin.SetMode(gin.TestMode)
	catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-6-astra","service_tiers":[{"id":"ultrafast"}]}]}`)
	}))
	t.Cleanup(catalog.Close)
	originalCatalogURL := chatgptCodexModelsURL
	chatgptCodexModelsURL = catalog.URL
	t.Cleanup(func() { chatgptCodexModelsURL = originalCatalogURL })
	for _, passthrough := range []bool{false, true} {
		for _, tier := range []string{"", `,"service_tier":"flex"`} {
			t.Run(fmt.Sprintf("passthrough=%t/tier=%s", passthrough, tier), func(t *testing.T) {
				body := []byte(`{"model":"gpt-6-astra","stream":true,"instructions":"test","input":[{"type":"message","role":"user","status":"completed","content":"hello"}]` + tier + `}`)
				upstream := &httpUpstreamRecorder{responses: []*http.Response{
					newOpenAIRejectedFieldTestResponse(http.StatusBadRequest, `{"error":{"code":"unknown_parameter","message":"Unknown parameter: 'input[0].status'.","param":"input[0].status"}}`),
					deepSeekForwardHTTPResponse(deepSeekTestFrame(`{"type":"response.completed","response":{"id":"resp_ok","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}],"usage":{"input_tokens":7,"output_tokens":3}}}`), "text/event-stream"),
				}}
				account := newOpenAIOAuthNamespaceTestAccount()
				account.Extra = map[string]any{
					"openai_passthrough":         passthrough,
					"codex_request_compression":  true,
					ForceOpenAIUltrafastExtraKey: true,
				}
				svc := newOpenAIRejectedFieldTestService(upstream, account)
				result, err := svc.Forward(context.Background(), newOpenAIRejectedFieldTestContext(body), account, body)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, 7, result.Usage.InputTokens)
				require.NotNil(t, result.ServiceTier)
				require.Equal(t, "ultrafast", *result.ServiceTier)
				require.Len(t, upstream.requests, 2)
				for index, request := range upstream.requests {
					require.Equal(t, "zstd", request.Header.Get("Content-Encoding"))
					decoded := decodeZstd(t, upstream.wireBodies[index])
					require.Equal(t, "ultrafast", gjson.GetBytes(decoded, "service_tier").String())
					require.Equal(t, index == 0, gjson.GetBytes(decoded, "input.0.status").Exists())
					replay, err := request.GetBody()
					require.NoError(t, err)
					require.Equal(t, upstream.wireBodies[index], readRequestBody(t, replay))
					require.NoError(t, replay.Close())
				}
			})
		}
	}
}

func TestDeepSeekResponsesHistoryKeepsConversationIdentityWithoutServerState(t *testing.T) {
	account := deepSeekForwardAccount(PlatformDeepseek, APIProtocolResponses, false, nil)
	for _, tc := range []struct {
		name, conversation string
		preserveHistory    bool
		wantError          bool
	}{
		{"local identity", `{"id":"session-a"}`, true, false},
		{"identity without adapter", `{"id":"session-a"}`, false, true},
		{"server conversation", `"conv_server"`, true, true},
		{"empty identity", `{"id":""}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"model":"deepseek-flash","input":"full input","store":true,"previous_response_id":"resp_old","conversation":` + tc.conversation + `}`)
			normalized, err := normalizeDeepSeekResponsesRequestBodyWithHistory(account, body, tc.preserveHistory)
			if tc.wantError {
				var statelessErr *openAIResponsesStatelessFieldError
				require.ErrorAs(t, err, &statelessErr)
				require.Equal(t, body, normalized)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.conversation, gjson.GetBytes(normalized, "conversation").Raw)
			require.False(t, gjson.GetBytes(normalized, "store").Bool())
			require.False(t, gjson.GetBytes(normalized, "previous_response_id").Exists())
		})
	}
}

func TestDeepSeekResponsesReasoningTerminalAfterVisibleOutputDoesNotReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, platform := range []string{PlatformOpenAI, PlatformDeepseek} {
		for _, passthrough := range []bool{false, true} {
			if platform == PlatformDeepseek && passthrough {
				continue
			}
			for _, output := range []string{
				`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"visible answer"}`,
				`{"type":"response.output_item.done","output_index":1,"item":` + deepSeekForwardCallOne + `}`,
			} {
				t.Run(fmt.Sprintf("%s/passthrough=%t/output=%s", platform, passthrough, gjson.Get(output, "type").String()), func(t *testing.T) {
					stream := deepSeekTestFrame(deepSeekResponsesDeltaOnlyAdded) + deepSeekTestFrame(deepSeekResponsesDeltaOnlyText) + deepSeekTestFrame(output) +
						deepSeekTestFrame(`{"type":"response.completed","response":{"id":"resp_reasoning_terminal","status":"completed","output":[],"usage":{}}}`)
					upstream := &httpUpstreamRecorder{resp: deepSeekForwardHTTPResponse(stream, "text/event-stream")}
					svc := openAIClientToolsTestService(upstream)
					disableOpenAIForwardFixtureNormalization(svc)
					account := deepSeekForwardAccount(platform, APIProtocolResponses, passthrough, nil)
					body := []byte(`{"model":"deepseek-flash","stream":true,"input":"hello"}`)
					c, recorder := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
					result, err := svc.Forward(context.Background(), c, account, body)
					require.NoError(t, err)
					require.NotNil(t, result)
					require.Len(t, upstream.requests, 1)
					require.Contains(t, recorder.Body.String(), `"delta":"raw reasoning"`)
					require.Contains(t, recorder.Body.String(), gjson.Get(output, "type").String())
					require.Contains(t, recorder.Body.String(), `"type":"response.completed"`)
				})
			}
		}
	}
}
