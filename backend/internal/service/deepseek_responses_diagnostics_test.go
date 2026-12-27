package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const deepSeekMissingReasoningMessage = "The `reasoning_text` in the thinking mode must be passed back to the API. private-upstream-message"

func TestDeepSeekResponsesMissingReasoningDiagnostics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, name := range []string{"no_identity", "cache_unavailable", "no_calls", "miss", "batch_only", "hit", "error"} {
		t.Run(name, func(t *testing.T) {
			core, logs := observer.New(zap.WarnLevel)
			ctx := logger.IntoContext(context.Background(), zap.New(core).With(zap.String("request_id", "request-test"), zap.String("client_request_id", "client-request-test")))
			body := []byte(`{"model":"deepseek-flash","input":[{"type":"reasoning","id":"private-empty-id","summary":[]},` + deepSeekForwardReasoning + `,` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"private-tool-output"}]}`)
			if name == "no_calls" {
				body = []byte(`{"model":"deepseek-flash","input":[{"role":"user","content":"private-prompt"}]}`)
			}
			c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
			account := deepSeekForwardAccount(PlatformDeepseek, APIProtocolResponses, false, nil)
			cache := &deepSeekForwardReplayCache{}
			svc := &OpenAIGatewayService{cache: cache}
			if name == "cache_unavailable" {
				svc.cache = nil
			}
			if name == "error" {
				svc.cache = &deepSeekFailingReplayCache{loadErr: errors.New("private-cache-error")}
			}
			executionScope := "private-execution-scope"
			if name == "no_identity" {
				executionScope = ""
			}
			state := svc.newDeepSeekResponsesReplayState(c, account, "deepseek-flash", executionScope, false)
			if name == "hit" || name == "batch_only" {
				var reasoning json.RawMessage
				if name == "hit" {
					reasoning = json.RawMessage(deepSeekForwardReasoning)
				}
				require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, state.scope, "private-batch", []DeepSeekResponsesCall{{OutputType: "function_call_output", CallID: "call_native_one"}}, reasoning))
			}
			prepared, err := state.prepare(ctx, body)
			require.NoError(t, err)
			state.logMissingReasoning(ctx, http.StatusBadRequest, deepSeekMissingReasoningMessage, nil, prepared)
			entries := logs.FilterMessage("deepseek.responses.missing_reasoning").All()
			require.Len(t, entries, 1)
			fields := entries[0].ContextMap()
			expectedStatus := name
			if name == "batch_only" {
				expectedStatus = "hit"
			}
			require.Equal(t, expectedStatus, fields["lookup_status"])
			require.Equal(t, "request-test", fields["request_id"])
			require.Equal(t, "client-request-test", fields["client_request_id"])
			require.Equal(t, account.ID, fields["account_id"])
			require.Equal(t, name != "no_identity", fields["scope_present"])
			require.Equal(t, name != "no_identity" && name != "cache_unavailable", fields["cache_enabled"])
			require.Equal(t, int64(state.requestedRefs), fields["cache_requested_refs"])
			require.Equal(t, int64(state.matchedRefs), fields["cache_matched_refs"])
			require.Equal(t, int64(state.cachedReasoningRefs), fields["cached_reasoning_refs"])
			if name == "hit" || name == "batch_only" {
				require.Equal(t, int64(1), fields["cache_requested_refs"])
				require.Equal(t, int64(1), fields["cache_matched_refs"])
				require.Equal(t, name == "hit", state.cachedReasoningRefs == 1)
			}
			if name != "no_calls" {
				require.Equal(t, int64(2), fields["wire_reasoning_items"])
				require.Equal(t, int64(1), fields["wire_raw_reasoning_items"])
				require.Equal(t, int64(1), fields["wire_empty_reasoning_items"])
				require.Equal(t, int64(1), fields["wire_tool_calls"])
				require.Equal(t, int64(1), fields["wire_tool_outputs"])
			}
			encoded, err := json.Marshal(fields)
			require.NoError(t, err)
			for _, secret := range []string{"private-", "call_native", "native reasoning", "signature", "encrypted", "rs_native_ds"} {
				require.NotContains(t, string(encoded), secret)
			}
			state.logMissingReasoning(ctx, http.StatusOK, deepSeekMissingReasoningMessage, nil, prepared)
			state.logMissingReasoning(ctx, http.StatusBadRequest, "reasoning_text has an invalid type", nil, prepared)
			state.logMissingReasoning(ctx, http.StatusBadRequest, "model is missing", nil, prepared)
			(*deepSeekResponsesReplayState)(nil).logMissingReasoning(ctx, http.StatusBadRequest, deepSeekMissingReasoningMessage, nil, prepared)
			require.Equal(t, 1, logs.FilterMessage("deepseek.responses.missing_reasoning").Len())
		})
	}
}

func TestDeepSeekResponsesMissingReasoningDiagnosticsReadsWireOnlyOnMatchingError(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	ctx := logger.IntoContext(context.Background(), zap.New(core))
	reads := 0
	request := &http.Request{GetBody: func() (io.ReadCloser, error) {
		reads++
		return io.NopCloser(strings.NewReader(`{"input":[{"type":"reasoning","content":[{"type":"reasoning_text","text":"private-wire-text"}]}]}`)), nil
	}}
	state := &deepSeekResponsesReplayState{}
	state.logMissingReasoning(ctx, http.StatusOK, deepSeekMissingReasoningMessage, request, nil)
	state.logMissingReasoning(ctx, http.StatusBadRequest, "model missing", request, nil)
	(*deepSeekResponsesReplayState)(nil).logMissingReasoning(ctx, http.StatusBadRequest, deepSeekMissingReasoningMessage, request, nil)
	require.Zero(t, reads)
	require.Zero(t, logs.Len())
	state.logMissingReasoning(ctx, http.StatusBadRequest, deepSeekMissingReasoningMessage, request, []byte(`{"input":[]}`))
	require.Equal(t, 1, reads)
	require.Equal(t, int64(1), logs.All()[0].ContextMap()["wire_raw_reasoning_items"])
}

func TestDeepSeekResponsesMissingReasoningDiagnosticsForwardingPaths(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, platform := range []string{PlatformOpenAI, PlatformDeepseek} {
		for _, passthrough := range []bool{false, true} {
			name := platform + "/ordinary"
			if passthrough {
				name = platform + "/passthrough"
			}
			t.Run(name, func(t *testing.T) {
				core, logs := observer.New(zap.WarnLevel)
				ctx := logger.IntoContext(context.Background(), zap.New(core).With(zap.String("request_id", "forward-request")))
				response := deepSeekForwardHTTPResponse(`{"error":{"type":"invalid_request_error","message":"The reasoning_text must be passed back to the API."}}`, "application/json")
				response.StatusCode = http.StatusBadRequest
				upstream := &httpUpstreamRecorder{resp: response}
				svc := openAIClientToolsTestService(upstream)
				svc.cache = &deepSeekForwardReplayCache{}
				disableOpenAIForwardFixtureNormalization(svc)
				body := []byte(`{"model":"deepseek-flash","input":[` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"private-tool-output"}]}`)
				c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
				c.Request = c.Request.WithContext(ctx)
				_, err := svc.Forward(ctx, c, deepSeekForwardAccount(platform, APIProtocolResponses, passthrough, nil), body)
				require.Error(t, err)
				entries := logs.FilterMessage("deepseek.responses.missing_reasoning").All()
				require.Len(t, entries, 1)
				fields := entries[0].ContextMap()
				require.Equal(t, "forward-request", fields["request_id"])
				require.Equal(t, "header.thread-id", fields["identity_source"])
				require.Len(t, fields["scope_fingerprint"], 16)
				require.Equal(t, "miss", fields["lookup_status"])
				require.Equal(t, int64(0), fields["wire_reasoning_items"])
				require.Equal(t, int64(1), fields["wire_tool_calls"])
				require.Equal(t, int64(1), fields["wire_tool_outputs"])
				require.Len(t, upstream.requests, 1)
			})
		}
	}
}

func TestDeepSeekResponsesObservationReportsPartialDelivery(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	ctx := logger.IntoContext(context.Background(), zap.New(core))
	stream := `data: {"type":"response.reasoning_summary_text.delta","summary_index":0,"delta":"先分析"}` + "\n\n" +
		`data: {"type":"response.completed","response":{"id":"resp_first","status":"completed","output":[{"type":"reasoning","encrypted_content":"private_hidden"}],"usage":{"input_tokens":7,"output_tokens":5}}}` + "\n\n"
	resp := deepSeekForwardHTTPResponse(stream, "text/event-stream")
	resp.Header.Set("X-Request-Id", "upstream-42")
	upstream := &httpUpstreamRecorder{resp: resp}
	svc := openAIClientToolsTestService(upstream)
	svc.cache = &deepSeekForwardReplayCache{}
	disableOpenAIForwardFixtureNormalization(svc)
	body := []byte(`{"model":"deepseek-flash","stream":true,"input":[]}`)
	c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
	c.Request = c.Request.WithContext(ctx)
	result, err := svc.Forward(ctx, c, deepSeekForwardAccount(PlatformDeepseek, APIProtocolResponses, false, nil), body)
	require.ErrorIs(t, err, errOpenAIReasoningOnly)
	require.True(t, result.PartialResponse)
	entries := logs.FilterMessage("deepseek.responses.replay_observed").All()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	require.Equal(t, "reasoning_only_incomplete", fields["completion_classification"])
	require.EqualValues(t, len("先分析"), fields["reasoning_bytes_forwarded"])
	require.Equal(t, false, fields["semantic_output_seen"])
	require.Equal(t, true, fields["physical_output_started"])
	require.Equal(t, "response.completed", fields["terminal_event"])
	require.Equal(t, "upstream-42", fields["upstream_request_id"])
	require.NotContains(t, fields, "encrypted_content")
}

func TestDeepSeekResponsesObservationDiagnostics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	sources := map[string]string{
		"thread": "header.thread-id", "session": "header.session-id",
		"prompt_cache_key": "body.prompt_cache_key", "claude_session": "header.x-claude-code-session-id", "none": "none",
	}
	for _, platform := range []string{PlatformOpenAI, PlatformDeepseek} {
		for _, source := range []string{"thread", "session", "prompt_cache_key", "claude_session", "none"} {
			t.Run(platform+"/"+source, func(t *testing.T) {
				core, logs := observer.New(zap.InfoLevel)
				ctx := logger.IntoContext(context.Background(), zap.New(core).With(zap.String("request_id", "observed-request")))
				upstream := &httpUpstreamRecorder{resp: deepSeekForwardResponse(true)}
				svc := openAIClientToolsTestService(upstream)
				svc.cache = &deepSeekForwardReplayCache{}
				disableOpenAIForwardFixtureNormalization(svc)
				body := []byte(`{"model":"deepseek-flash","stream":true,"input":[]}`)
				if source == "prompt_cache_key" {
					body = []byte(`{"model":"deepseek-flash","stream":true,"input":[],"prompt_cache_key":"private-session"}`)
				}
				c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
				c.Request.Header.Del("thread-id")
				switch source {
				case "thread":
					c.Request.Header.Set("thread-id", "private-thread")
				case "session":
					c.Request.Header.Set("session-id", "private-session")
				case "claude_session":
					c.Request.Header.Set(claudeCodeSessionHeader, "private-claude-session")
				}
				c.Request = c.Request.WithContext(ctx)
				_, err := svc.Forward(ctx, c, deepSeekForwardAccount(platform, APIProtocolResponses, platform == PlatformOpenAI, nil), body)
				require.NoError(t, err)
				entries := logs.FilterMessage("deepseek.responses.replay_observed").All()
				require.Len(t, entries, 1)
				fields := entries[0].ContextMap()
				require.Equal(t, "observed-request", fields["request_id"])
				require.Equal(t, sources[source], fields["identity_source"])
				require.Equal(t, "completed", fields["observation_status"])
				require.Equal(t, "tool_call", fields["completion_classification"])
				require.Equal(t, true, fields["semantic_output_seen"])
				require.Equal(t, int64(2), fields["observed_tool_calls"])
				require.Equal(t, int64(1), fields["observed_reasoning_items"])
				require.Positive(t, fields["observed_reasoning_bytes"])
				if source == "none" {
					require.Equal(t, "cache_unavailable", fields["store_status"])
					require.Empty(t, fields["scope_fingerprint"])
					require.Empty(t, fields["tool_ref_fingerprints"])
				}
				if source != "none" {
					require.Equal(t, "stored", fields["store_status"])
					require.Len(t, fields["scope_fingerprint"], 16)
					require.Len(t, fields["tool_ref_fingerprints"], 2)
				}
				encoded, err := json.Marshal(fields)
				require.NoError(t, err)
				for _, secret := range []string{"private-", "call_native", "native reasoning", "signature", "encrypted", "rs_native_ds"} {
					require.NotContains(t, string(encoded), secret)
				}
			})
		}
	}
}

func TestDeepSeekResponsesObservationDiagnosticsStoreFailure(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	ctx := logger.IntoContext(context.Background(), zap.New(core).With(zap.String("request_id", "failed-store-request")))
	state := &deepSeekResponsesReplayState{scope: "0123456789abcdef0123456789abcdef", cache: &deepSeekFailingReplayCache{storeErr: errors.New("private-cache-error")}}
	resp := deepSeekForwardResponse(false)
	state.wrap(ctx, resp)
	_, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	failure := logs.FilterMessage("deepseek responses replay cache failed").All()
	require.Len(t, failure, 1)
	require.Equal(t, "failed-store-request", failure[0].ContextMap()["request_id"])
	observed := logs.FilterMessage("deepseek.responses.replay_observed").All()
	require.Len(t, observed, 1)
	require.Equal(t, "error", observed[0].ContextMap()["store_status"])
	require.Empty(t, observed[0].ContextMap()["tool_ref_fingerprints"])
	require.Equal(t, failure[0].ContextMap()["scope_fingerprint"], observed[0].ContextMap()["scope_fingerprint"])
}

func TestDeepSeekResponsesObservationUnsupportedContentType(t *testing.T) {
	core, logs := observer.New(zap.InfoLevel)
	ctx := logger.IntoContext(context.Background(), zap.New(core))
	resp := deepSeekForwardHTTPResponse("private-response-body", "text/plain")
	body := resp.Body
	state := &deepSeekResponsesReplayState{}
	state.wrap(ctx, resp)
	require.Equal(t, body, resp.Body)
	entries := logs.FilterMessage("deepseek.responses.replay_observed").All()
	require.Len(t, entries, 1)
	require.Equal(t, "unsupported_content_type", entries[0].ContextMap()["observation_status"])
	require.Equal(t, "not_observed", entries[0].ContextMap()["store_status"])
}

func TestDeepSeekResponsesToolReferenceDiagnosticsCorrelateWithinScope(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			core, logs := observer.New(zap.InfoLevel)
			ctx := logger.IntoContext(context.Background(), zap.New(core))
			state := &deepSeekResponsesReplayState{
				scope: "private-scope", identitySource: "body.session_id",
				cache: &deepSeekForwardReplayCache{},
			}
			resp := deepSeekForwardResponse(stream)
			state.wrap(ctx, resp)
			_, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			stored := logs.FilterMessage("deepseek.responses.replay_observed").All()
			require.Len(t, stored, 1)
			require.Equal(t, "stored", stored[0].ContextMap()["store_status"])
			refs := stored[0].ContextMap()["tool_ref_fingerprints"]
			require.Len(t, refs, 2)

			body := []byte(`{"input":[` + deepSeekForwardCallOne + `,` + deepSeekForwardCallTwo + `]}`)
			prepared, err := state.prepare(ctx, body)
			require.NoError(t, err)
			state.logMissingReasoning(ctx, http.StatusBadRequest, deepSeekMissingReasoningMessage, nil, prepared)
			missing := logs.FilterMessage("deepseek.responses.missing_reasoning").All()
			require.Len(t, missing, 1)
			require.Equal(t, "hit", missing[0].ContextMap()["lookup_status"])
			require.Equal(t, refs, missing[0].ContextMap()["tool_ref_fingerprints"])

			other := &deepSeekResponsesReplayState{scope: "private-other-scope", cache: state.cache}
			prepared, err = other.prepare(ctx, body)
			require.NoError(t, err)
			other.logMissingReasoning(ctx, http.StatusBadRequest, deepSeekMissingReasoningMessage, nil, prepared)
			missing = logs.FilterMessage("deepseek.responses.missing_reasoning").All()
			require.Equal(t, "miss", missing[1].ContextMap()["lookup_status"])
			require.Equal(t, true, missing[1].ContextMap()["scope_present"])
			require.NotEqual(t, refs, missing[1].ContextMap()["tool_ref_fingerprints"])
		})
	}
}

func TestDeepSeekResponsesToolReferenceDiagnosticsBoundedAndPrivate(t *testing.T) {
	state := &deepSeekResponsesReplayState{scope: "private-scope"}
	calls := make([]DeepSeekResponsesCall, 20)
	for i := range calls {
		calls[i] = DeepSeekResponsesCall{OutputType: "function_call_output", CallID: fmt.Sprintf("private-call-%d", i)}
	}
	refs := state.toolReferenceDigests(calls)
	require.Len(t, refs, 8)
	require.Equal(t, state.toolReferenceDigests(calls[12:]), refs)
	for _, ref := range refs {
		require.Regexp(t, `^[0-9a-f]{32}$`, ref)
	}
	otherType := calls[19]
	otherType.OutputType = "custom_tool_call_output"
	require.NotEqual(t, refs[7], state.toolReferenceDigests([]DeepSeekResponsesCall{otherType})[0])
	require.Empty(t, (&deepSeekResponsesReplayState{}).toolReferenceDigests(calls))
	require.Empty(t, state.toolReferenceDigests(nil))

	core, logs := observer.New(zap.InfoLevel)
	ctx := logger.IntoContext(context.Background(), zap.New(core))
	body := []byte(`{"model":"deepseek-flash","session_id":"private-session","metadata":{"conversation_id":"private-other"},"stream":true,"input":[]}`)
	c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
	c.Request.Header.Del("thread-id")
	upstream := &httpUpstreamRecorder{resp: deepSeekForwardResponse(true)}
	svc := openAIClientToolsTestService(upstream)
	svc.cache = &deepSeekForwardReplayCache{}
	disableOpenAIForwardFixtureNormalization(svc)
	_, err := svc.Forward(ctx, c, deepSeekForwardAccount(PlatformDeepseek, APIProtocolResponses, false, nil), body)
	require.NoError(t, err)
	entries := logs.FilterMessage("deepseek.responses.replay_observed").All()
	require.Len(t, entries, 1)
	fields := entries[0].ContextMap()
	require.Equal(t, "body.session_id", fields["identity_source"])
	encodedConflicts, err := json.Marshal(fields["identity_conflict_sources"])
	require.NoError(t, err)
	require.JSONEq(t, `["body.session_id","body.metadata.conversation_id"]`, string(encodedConflicts))
	encoded, err := json.Marshal(fields)
	require.NoError(t, err)
	for _, secret := range []string{"private-", "call_native", "native reasoning", "signature", "encrypted", "rs_native_ds"} {
		require.NotContains(t, string(encoded), secret)
	}
}
