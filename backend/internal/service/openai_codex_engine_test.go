package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func engineAccount() *Account {
	return &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
		Credentials: map[string]any{"base_url": "https://engine.example/prefix/v1/", "api_key": "engine-key", "model_mapping": map[string]any{"alias": "native", "native": "must-not-map-twice"}},
		Extra:       map[string]any{OpenAIAPIKeyModeExtraKey: "codex_engine", "openai_passthrough": true, "openai_responses_mode": "force_chat_completions", "openai_compact_supported": false, OpenAIRemoteCompactionV2SupportedExtraKey: false}}
}

func TestCodexEngineModeAndValidation(t *testing.T) {
	a := engineAccount()
	require.True(t, a.IsCodexEngine())
	require.False(t, a.IsOpenAIPassthroughEnabled())
	require.True(t, a.AllowsOpenAICompact())
	for _, capability := range []OpenAIEndpointCapability{OpenAIEndpointCapabilityResponses, OpenAIEndpointCapabilityChatCompletions, OpenAIEndpointCapabilityRemoteCompactionV2, OpenAIEndpointCapabilityAlphaSearch} {
		require.True(t, a.SupportsOpenAIEndpointCapability(capability))
	}
	require.Equal(t, "native", resolveOpenAIAccountUpstreamModelForRequest(a, "alias", false))
	require.NoError(t, ValidateOpenAIAPIKeyMode(a.Platform, a.Type, a.Extra))
	_, err := buildAccountForCreate(&CreateAccountInput{Platform: a.Platform, Type: a.Type, Credentials: a.Credentials}, a.Extra)
	require.NoError(t, err)
	for _, mode := range []any{"invalid", true, nil} {
		require.Error(t, ValidateOpenAIAPIKeyMode(a.Platform, a.Type, map[string]any{OpenAIAPIKeyModeExtraKey: mode}))
	}
	require.Error(t, ValidateOpenAIAPIKeyMode(a.Platform, AccountTypeOAuth, a.Extra))
	delete(a.Extra, OpenAIAPIKeyModeExtraKey)
	require.False(t, a.IsCodexEngine())
	require.True(t, a.IsOpenAIPassthroughEnabled())
	require.False(t, a.AllowsOpenAICompact())
}

func TestCodexEngineChatInputRejectionNeverFallsBack(t *testing.T) {
	const rejection = `{"error":{"code":"invalid_type","param":"input","message":"Expected a string, but got an array instead."}}`
	body := []byte(`{"model":"alias","messages":[{"role":"user","content":"hi"}],"stream":false,"access_programs":{"cyber":"client-choice"},"unknown":9007199254740993123}`)
	before := string(body)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusBadRequest,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(rejection))}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := engineAccount()
	account.Extra["openai_responses_mode"] = "auto"
	account.Extra["openai_responses_supported"] = true
	result, err := svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "")
	require.True(t, isCodexEngineResponseError(err))
	require.Nil(t, result)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, "/prefix/v1/chat/completions", upstream.lastReq.URL.Path)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, rejection, rec.Body.String())
	require.Equal(t, "native", gjson.GetBytes(upstream.lastBody, "model").String())
	require.Equal(t, "9007199254740993123", gjson.GetBytes(upstream.lastBody, "unknown").Raw)
	require.Equal(t, "client-choice", gjson.GetBytes(upstream.lastBody, "access_programs.cyber").String())
	require.Equal(t, before, string(body))
}

func TestCodexEngineURL(t *testing.T) {
	for _, base := range []string{"https://engine.example/prefix", "https://engine.example/prefix/", "https://engine.example/prefix/v1", "https://engine.example/prefix/v1/"} {
		got, err := codexEngineURL(base, "/v1/responses/compact")
		require.NoError(t, err)
		require.Equal(t, "https://engine.example/prefix/v1/responses/compact", got)
	}
}

func TestCodexEngineModeUpdate(t *testing.T) {
	account := engineAccount()
	account.ID = 721
	account.Extra = nil
	repo := &upstreamBillingProbeAccountRepo{accounts: map[int64]*Account{account.ID: account}}
	svc := &adminServiceImpl{accountRepo: repo}
	updated, err := svc.UpdateAccount(context.Background(), account.ID, &UpdateAccountInput{Extra: map[string]any{OpenAIAPIKeyModeExtraKey: "codex_engine"}})
	require.NoError(t, err)
	require.True(t, updated.IsCodexEngine())
	require.Equal(t, "engine-key", updated.GetOpenAIApiKey())
	require.Equal(t, "native", updated.GetMappedModel("alias"))
	_, err = svc.UpdateAccount(context.Background(), account.ID, &UpdateAccountInput{Extra: map[string]any{OpenAIAPIKeyModeExtraKey: "unknown"}})
	require.Error(t, err)
}

func TestCodexEngineStreamDeadlineAndTruncation(t *testing.T) {
	for _, stalled := range []bool{false, true} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		wire := "event: response.created\ndata: {\"type\":\"response.created\"}\n\n"
		var body io.ReadCloser = io.NopCloser(strings.NewReader(wire))
		if stalled {
			reader, writer := io.Pipe()
			body = reader
			defer writer.Close()
			go func() { _, _ = writer.Write([]byte(wire)) }()
		}
		upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body}}
		svc := &OpenAIGatewayService{httpUpstream: upstream, cfg: &config.Config{Gateway: config.GatewayConfig{OpenAIFirstOutputTimeoutSeconds: 1}}}
		start := time.Now()
		_, err := svc.Forward(context.Background(), c, engineAccount(), []byte(`{"model":"alias","stream":true}`))
		require.Error(t, err)
		require.False(t, isCodexEngineResponseError(err))
		require.Less(t, time.Since(start), 3*time.Second)
		require.Equal(t, wire, rec.Body.String(), "never append a synthetic terminal event")
	}
}

func TestCodexEngineMultipartRejectsOversizedPart(t *testing.T) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("image", "large.png")
	require.NoError(t, err)
	_, err = part.Write(make([]byte, openAIImageMaxUploadPartSize+1))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	_, err = codexEngineImagesJSON(body.Bytes(), writer.FormDataContentType())
	require.ErrorContains(t, err, "exceeds")
	parsed := &OpenAIImagesRequest{}
	require.ErrorContains(t, parseOpenAIImagesMultipartRequest(body.Bytes(), writer.FormDataContentType(), parsed), "exceeds")
}

func TestGPT63CodexEngineMappedResponses(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/v1/responses/compact"} {
		t.Run(path, func(t *testing.T) {
			body := []byte(`{"model":"alias","input":"hi","temperature":0.3,"reasoning":{"effort":"disabled"}}`)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			account := engineAccount()
			require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"alias":"gpt-6.3-astra"}}`), &account.Credentials))
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"usage":{"input_tokens":17,"output_tokens":8}}`)),
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			ctx := WithOpenAIReasoningEffortPolicy(context.Background(), "high", nil, ReasoningEffortOverLimitDowngrade)
			ctx, err := svc.PrepareOpenAIReasoningEffortContext(ctx, c, body, nil)
			require.NoError(t, err)
			routed, changed, err := ApplyOpenAIReasoningEffortBeforeRouting(ctx, body)
			require.NoError(t, err)
			require.False(t, changed)
			result, err := svc.Forward(ctx, c, account, routed)
			require.NoError(t, err)
			require.JSONEq(t, `{"model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"high"}}`, string(upstream.lastBody))
			require.Equal(t, "high", *result.ReasoningEffort)
			require.Equal(t, "disabled", *result.RequestedReasoningEffort)
		})
	}
}

func TestCodexEngineEntrypointsPreserveProtocol(t *testing.T) {
	for _, path := range []string{"/v1/responses", "/v1/responses/compact", "/v1/chat/completions", "/v1/messages", "/v1/messages/count_tokens", "/v1/alpha/search", "/v1/images/generations", "/v1/images/edits"} {
		t.Run(path, func(t *testing.T) {
			body := []byte(`{"model":"alias","stream":false,"service_tier":"fast","previous_response_id":"resp_original","input":[{"type":"reasoning","id":"item_original","encrypted_content":"opaque"},{"type":"compaction_trigger"}],"tools":[{"type":"namespace","name":"native","tools":[]}],"unknown":9007199254740993123,"messages":[{"role":"user","content":"hi"}],"images":[{"file_id":"opaque-id"}],"n":2,"quality":"high"}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			for _, name := range codexEnginePublicHeaders {
				c.Request.Header.Set(name, "client-public")
			}
			for _, name := range []string{"Authorization", "X-Api-Key", "Cookie", "X-Codex-Owner", "X-Codex-Route-Id", "X-Codex-Continuation-Authorized", "X-Codex-Metering-Request-Id"} {
				c.Request.Header.Set(name, "private")
			}
			response := `{"unknown":9007199254740993123,"usage":{"input_tokens":17,"output_tokens":8,"input_tokens_details":{"cached_tokens":3}},"data":[{"b64_json":"aGVsbG8="}]}`
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}, "X-Codex-Engine-Token-Estimate": {"estimated-v1"}, "X-Codex-Owner": {"secret"}}, Body: io.NopCloser(strings.NewReader(response))}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			a := engineAccount()
			var result *OpenAIForwardResult
			var err error
			switch path {
			case "/v1/responses", "/v1/responses/compact":
				result, err = svc.Forward(context.Background(), c, a, body)
			case "/v1/chat/completions":
				result, err = svc.ForwardAsChatCompletions(context.Background(), c, a, body, "", "")
			case "/v1/messages":
				result, err = svc.ForwardAsAnthropic(context.Background(), c, a, body, "", "")
			case "/v1/messages/count_tokens":
				err = svc.ForwardCountTokensAsAnthropic(context.Background(), c, a, body, "")
			case "/v1/alpha/search":
				result, err = svc.ForwardAlphaSearch(context.Background(), c, a, body)
			default:
				parsed, parseErr := svc.ParseOpenAIImagesRoutingRequest(c, body)
				require.NoError(t, parseErr)
				result, err = svc.ForwardImages(context.Background(), c, a, body, parsed, "")
			}
			require.NoError(t, err)
			require.Equal(t, "https://engine.example/prefix"+path, upstream.lastReq.URL.String())
			require.Equal(t, "Bearer engine-key", upstream.lastReq.Header.Get("Authorization"))
			for _, name := range codexEnginePublicHeaders {
				require.Equal(t, "client-public", upstream.lastReq.Header.Get(name), name)
			}
			for _, name := range []string{"X-Api-Key", "Cookie", "X-Codex-Owner", "X-Codex-Route-Id", "X-Codex-Continuation-Authorized", "X-Codex-Metering-Request-Id"} {
				require.Empty(t, upstream.lastReq.Header.Get(name), name)
			}
			expected := strings.Replace(string(body), `"model":"alias"`, `"model":"native"`, 1)
			expected = strings.Replace(expected, `"service_tier":"fast"`, `"service_tier":"priority"`, 1)
			require.Equal(t, expected, string(upstream.lastBody))
			require.Equal(t, response, rec.Body.String())
			require.Empty(t, rec.Header().Get("X-Codex-Owner"))
			require.Equal(t, "estimated-v1", rec.Header().Get("X-Codex-Engine-Token-Estimate"))
			if result != nil {
				require.Equal(t, strings.HasPrefix(path, "/v1/images/"), result.ImageEndpoint)
				require.Equal(t, 17, result.Usage.InputTokens)
				require.Equal(t, 8, result.Usage.OutputTokens)
				require.Equal(t, 3, result.Usage.CacheReadInputTokens)
			}
		})
	}
}

func TestCodexEngineBusinessErrorsAndSSE(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, body string
		status                  int
		failed                  bool
		input, output           int
	}{
		{"native error", "application/json", `{"error":{"code":"native_error","message":"original"}}`, 409, true, 0, 0},
		{"unknown context", "application/json", `{"error":{"code":"context_owner_unknown","type":"gateway_error","message":"Opaque context has no known account owner; restore replayable history"}}`, 409, true, 0, 0},
		{"rate limit", "application/json", `{"error":{"code":"rate_limit","message":"wait"}}`, 429, true, 0, 0},
		{"task state unconfirmed", "application/json", `{"error":{"code":"task_state_unconfirmed","type":"server_error","message":"The original accepted execution could not be confirmed"}}`, 503, true, 0, 0},
		{"responses", "text/event-stream", "event: response.completed\r\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":4,\"output_tokens\":5}}}\r\n\r\n", 200, false, 4, 5},
		{"chat", "text/event-stream", "data: {\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":7}}\n\ndata: [DONE]\n\n", 200, false, 6, 7},
		{"messages", "text/event-stream", "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":9}}}\n\nevent: message_delta\ndata: {\"usage\":{\"output_tokens\":10}}\n\nevent: message_stop\ndata: {}\n\n", 200, false, 9, 10},
		{"failed event", "text/event-stream", "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"native_error\"},\"usage\":{\"input_tokens\":2,\"output_tokens\":1}}}\n\n", 200, true, 2, 1},
		{"persisted context failure with usage", "text/event-stream", "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"native_error\",\"message\":\"{\\\"error\\\":{\\\"code\\\":\\\"unsupported_persisted_item_context\\\",\\\"param\\\":\\\"previous_response_id\\\"},\\\"status\\\":400}\"},\"usage\":{\"input_tokens\":53114,\"output_tokens\":21}}}\n\n", 200, true, 53114, 21},
		{"failed before usage", "text/event-stream", "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"native_error\",\"message\":\"Invalid input[28].id: expected rs prefix\"}}}\n\n", 200, true, 0, 0},
		{"zero usage failure", "text/event-stream", "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"native_error\"},\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n", 200, true, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
			wire := tc.body
			if tc.contentType == "text/event-stream" && tc.failed {
				wire += "event: response.completed\ndata: {}\n\n"
			}
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {tc.contentType}, "Retry-After": {"42"}, "X-Request-Id": {"req_engine_failure"}}, Body: io.NopCloser(strings.NewReader(wire))}}
			healthSettings, err := json.Marshal(OpenAIAPIKeyHealthBreakerSettings{Enabled: true, WindowMinutes: 1, FailureThreshold: 3, CooldownMinutes: 5})
			require.NoError(t, err)
			healthCache := &openAIAPIKeyHealthCacheStub{tripped: true}
			healthRepo := &openAIAPIKeyHealthAccountRepo{}
			healthBlocker := &openAIAPIKeyHealthRuntimeBlocker{}
			rateLimits := NewRateLimitService(healthRepo, nil, &config.Config{}, nil, healthCache)
			rateLimits.SetSettingService(NewSettingService(&openAIAPIKeyHealthSettingRepo{value: string(healthSettings)}, &config.Config{}))
			rateLimits.SetOpenAIAPIKeyHealthCache(healthCache)
			rateLimits.SetAccountRuntimeBlocker(healthBlocker)
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, rateLimitService: rateLimits}
			account := engineAccount()
			account.ID = 42
			account.Credentials["pool_mode"] = true
			result, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"alias","stream":true}`))
			require.Equal(t, tc.failed, isCodexEngineResponseError(err))
			if !tc.failed {
				require.NoError(t, err)
			}
			require.Equal(t, tc.status, rec.Code)
			require.Equal(t, tc.contentType, rec.Header().Get("Content-Type"))
			require.Equal(t, tc.body, rec.Body.String())
			require.Len(t, upstream.requests, 1)
			if tc.failed && tc.input == 0 && tc.output == 0 {
				require.Nil(t, result, "an unmetered rejection must not enter usage accounting")
			} else {
				require.NotNil(t, result)
				require.Equal(t, tc.input, result.Usage.InputTokens)
				require.Equal(t, tc.output, result.Usage.OutputTokens)
			}
			require.Equal(t, "42", rec.Header().Get("Retry-After"))
			require.True(t, CodexEngineResponseWritten(c))
			if tc.failed {
				require.False(t, svc.ReportOpenAIAccountScheduleResult(account, "native", false, nil, err))
				require.False(t, svc.ObserveOpenAIAccountHealthFailure(context.Background(), account, err))
				require.Zero(t, healthCache.recordCalls)
				require.Zero(t, healthCache.setCalls)
				require.Zero(t, healthRepo.setCalls)
				require.Zero(t, healthBlocker.calls)
				require.Nil(t, account.TempUnschedulableUntil)
				expectedStatus := tc.status
				if expectedStatus == 200 {
					expectedStatus = 502
				}
				require.Equal(t, expectedStatus, c.GetInt(OpsUpstreamStatusCodeKey))
				events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
				require.Len(t, events, 1)
				require.Equal(t, "req_engine_failure", events[0].UpstreamRequestID)
				require.Equal(t, expectedStatus, events[0].UpstreamStatusCode)
				require.NotEmpty(t, events[0].Reason)
				require.NotEmpty(t, events[0].Message)
				if tc.contentType == "application/json" {
					var failure *codexEngineResponseError
					require.ErrorAs(t, err, &failure)
					require.Equal(t, tc.status, failure.status)
					require.Equal(t, gjson.Get(tc.body, "error.code").String(), failure.code)
					require.Equal(t, gjson.Get(tc.body, "error.type").String(), failure.errorType)
					require.Equal(t, gjson.Get(tc.body, "error.message").String(), failure.message)
					require.Equal(t, failure.code, events[0].Reason)
					require.Equal(t, failure.message, events[0].Message)
					require.Equal(t, failure.message, c.GetString(OpsUpstreamErrorMessageKey))
				}
			}
		})
	}
}

func TestCodexEngineTaskStateFailuresPreserveWireWithoutReplayOrCooldown(t *testing.T) {
	const unconfirmed = `{"error":{"code":"task_state_unconfirmed","message":"Existing task state could not be confirmed","type":"gateway_error"}}`
	const cooling = "event: response.failed\ndata: {\"error\":{\"code\":\"task_cooling\",\"message\":\"Task checkpoint unloading is still being confirmed\",\"status_code\":409,\"type\":\"invalid_request_error\"}}\n\n"
	const requestBody = `{"model":"alias","stream":true,"previous_response_id":"resp_original","input":[{"type":"reasoning","id":"item_original","encrypted_content":"opaque-original","summary":[]},{"type":"reasoning","id":null,"encrypted_content":"opaque-null-id"},{"type":"function_call_output","call_id":"call_original","output":"tool result"},{"role":"user","content":"continue"}],"tools":[{"type":"namespace","name":"native","tools":[]}],"unknown":9007199254740993123}`
	for _, tc := range []struct {
		name, contentType, wire, code, errorType, message string
		wireStatus, semanticStatus                        int
	}{
		{"unconfirmed HTTP 503 JSON", "application/json", unconfirmed, "task_state_unconfirmed", "gateway_error", "Existing task state could not be confirmed", 503, 503},
		{"cooling accepted SSE", "text/event-stream", cooling, "task_cooling", "invalid_request_error", "Task checkpoint unloading is still being confirmed", 200, 409},
		{"cooling HTTP 409 SSE", "text/event-stream", cooling, "task_cooling", "invalid_request_error", "Task checkpoint unloading is still being confirmed", 409, 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(requestBody))
			resp := &http.Response{StatusCode: tc.wireStatus, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.wire))}
			resp.Header.Set("Content-Type", tc.contentType)
			resp.Header.Set("Retry-After", "17")
			resp.Header.Set("X-Request-ID", "req_engine_task_state")
			// A trusted deployment scope still cannot turn an unrelated task error
			// into the maintenance/capacity cooldown contract.
			resp.Header.Set(codexEngineUnavailableScopeHeader, "deployment")
			upstream := &httpUpstreamRecorder{resp: resp}
			healthSettings, err := json.Marshal(OpenAIAPIKeyHealthBreakerSettings{Enabled: true, WindowMinutes: 1, FailureThreshold: 1, CooldownMinutes: 5})
			require.NoError(t, err)
			healthCache := &openAIAPIKeyHealthCacheStub{tripped: true}
			healthRepo := &openAIAPIKeyHealthAccountRepo{}
			healthBlocker := &openAIAPIKeyHealthRuntimeBlocker{}
			rateLimits := NewRateLimitService(healthRepo, nil, &config.Config{}, nil, healthCache)
			rateLimits.SetSettingService(NewSettingService(&openAIAPIKeyHealthSettingRepo{value: string(healthSettings)}, &config.Config{}))
			rateLimits.SetOpenAIAPIKeyHealthCache(healthCache)
			rateLimits.SetAccountRuntimeBlocker(healthBlocker)
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, rateLimitService: rateLimits}
			account := engineAccount()
			account.ID, account.Schedulable, account.Status = 42, true, StatusActive
			account.Credentials["pool_mode"] = true
			account.Credentials["pool_mode_retry_count"] = 3
			body := []byte(requestBody)
			result, err := svc.Forward(context.Background(), c, account, body)

			var failure *codexEngineResponseError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.semanticStatus, failure.status)
			require.Equal(t, tc.code, failure.code)
			require.Equal(t, tc.errorType, failure.errorType)
			require.Equal(t, tc.message, failure.message)
			var failover *UpstreamFailoverError
			require.NotErrorAs(t, err, &failover, "task rejection must not enter handler account retry/failover")
			require.Nil(t, result, "a task rejection without reported usage must not create a usage record")
			require.Len(t, upstream.requests, 1)
			require.Equal(t, "/prefix/v1/responses", upstream.lastReq.URL.Path)
			require.Equal(t, strings.Replace(requestBody, `"model":"alias"`, `"model":"native"`, 1), string(upstream.lastBody), "only the configured model mapping may change the request")
			require.Equal(t, requestBody, string(body), "the original retry/history source must remain immutable")
			require.Equal(t, tc.wireStatus, rec.Code)
			require.Equal(t, tc.contentType, rec.Header().Get("Content-Type"))
			require.Equal(t, tc.wire, rec.Body.String(), "the error-only diagnostic must never replace the actual wire response")
			require.Equal(t, "17", rec.Header().Get("Retry-After"))
			require.Equal(t, "req_engine_task_state", rec.Header().Get("X-Request-ID"))
			require.True(t, CodexEngineResponseWritten(c), "the handler must not append a fallback error")
			require.Equal(t, tc.semanticStatus, c.GetInt(OpsUpstreamStatusCodeKey))
			require.Equal(t, tc.message, c.GetString(OpsUpstreamErrorMessageKey))
			events, ok := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.Len(t, events, 1)
			require.Equal(t, tc.semanticStatus, events[0].UpstreamStatusCode)
			require.Equal(t, tc.code, events[0].Reason)
			require.Equal(t, tc.message, events[0].Message)
			require.Equal(t, "req_engine_task_state", events[0].UpstreamRequestID)
			require.Equal(t, tc.code, gjson.Get(events[0].Detail, "error.code").String())
			require.Equal(t, tc.errorType, gjson.Get(events[0].Detail, "error.type").String())
			if tc.contentType == "text/event-stream" {
				require.Equal(t, 409, failure.reportedStatus)
				require.Equal(t, "stream_error", events[0].Kind)
				require.Contains(t, string(CodexEngineTerminalError(c)), `"code":"task_cooling"`)
				require.Contains(t, string(CodexEngineTerminalError(c)), `"status_code":409`)
			} else {
				require.Equal(t, "http_error", events[0].Kind)
			}
			require.False(t, svc.isCodexEngineDeploymentUnavailable(account, time.Now()))
			require.Empty(t, svc.codexEngineDeploymentCooldowns.until)
			require.False(t, svc.ReportOpenAIAccountScheduleResult(account, "native", false, nil, err))
			require.False(t, svc.ObserveOpenAIAccountHealthFailure(context.Background(), account, err))
			require.Zero(t, healthCache.recordCalls)
			require.Zero(t, healthCache.setCalls)
			require.Zero(t, healthRepo.setCalls)
			require.Zero(t, healthBlocker.calls)
			require.Equal(t, StatusActive, account.Status)
			require.True(t, account.Schedulable)
			require.Nil(t, account.TempUnschedulableUntil)
		})
	}
}

func TestCodexEngineFailureMetadataOmitsGeneratedContentAndCredentials(t *testing.T) {
	wire := `{"type":"response.failed","response":{"id":"resp_failed","error":{"status":403,"code":"too_many_denials","type":"permission_error","message":"denied engine-key https://example.test?access_token=secret"},"output":[{"text":"private generated content"}],"input":"private prompt"}}`
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Request-Id": {"req_fixture"}}, Body: io.NopCloser(strings.NewReader("data: " + wire + "\n\n"))}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	result, err := svc.Forward(context.Background(), c, engineAccount(), []byte(`{"model":"alias","stream":true}`))
	require.Nil(t, result)
	require.ErrorContains(t, err, "(403) [too_many_denials]")
	require.Equal(t, 403, c.GetInt(OpsUpstreamStatusCodeKey))
	events := c.MustGet(OpsUpstreamErrorsKey).([]*OpsUpstreamErrorEvent)
	require.Len(t, events, 1)
	require.Equal(t, "stream_error", events[0].Kind)
	require.Equal(t, "req_fixture", events[0].UpstreamRequestID)
	for _, private := range []string{"private generated content", "private prompt", "engine-key", "secret"} {
		require.NotContains(t, events[0].Detail, private)
		require.NotContains(t, err.Error(), private)
	}
	diagnostic := CodexEngineTerminalError(c)
	require.Contains(t, string(diagnostic), `"status_code":403`)
	require.Contains(t, string(diagnostic), `"code":"too_many_denials"`)
	for _, private := range []string{"private generated content", "private prompt", "engine-key", "secret"} {
		require.NotContains(t, string(diagnostic), private)
	}
	require.Equal(t, "data: "+wire+"\n\n", rec.Body.String(), "diagnostics must not alter the upstream response")
}

func TestCodexEngineTerminalErrorShapes(t *testing.T) {
	for _, tc := range []struct {
		name, payload, code, message string
		status                       int
	}{
		{"flat", `{"type":"error","code":"native_error","message":"specific cause"}`, "native_error", "specific cause", 502},
		{"flat response failed", `{"type":"response.failed","code":"native_error","message":"specific cause"}`, "native_error", "specific cause", 502},
		{"unnamed", `{"error":{"code":"native_error","message":"specific cause"}}`, "native_error", "specific cause", 502},
		{"status code", `{"type":"response.failed","response":{"error":{"status_code":403,"code":"permission_denied","message":"denied"}}}`, "permission_denied", "denied", 403},
		{"status alias", `{"type":"error","status":429,"error":{"code":"rate_limit_exceeded","message":"wait"}}`, "rate_limit_exceeded", "wait", 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := "data: " + tc.payload + "\n\n"
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			result, err := svc.Forward(context.Background(), c, engineAccount(), []byte(`{"model":"alias","stream":true}`))
			require.Nil(t, result)
			var failure *codexEngineResponseError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.status, failure.status)
			require.Equal(t, tc.code, failure.code)
			require.Equal(t, tc.message, failure.message)
			require.Contains(t, string(CodexEngineTerminalError(c)), tc.message)
			require.Equal(t, wire, rec.Body.String())
		})
	}
}

func TestCodexEngineFailureRetainsPartialImagesAndDiagnosticEvidence(t *testing.T) {
	for _, diagnostic := range []bool{false, true} {
		t.Run(map[bool]string{false: "partial image", true: "diagnostic without usage"}[diagnostic], func(t *testing.T) {
			ctx := context.Background()
			prefix := "data: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"ig_1\",\"type\":\"image_generation_call\",\"result\":\"aGVsbG8=\"}}\n\n"
			if diagnostic {
				ctx = withOpenAICandyTest(ctx, &openAICandyTestAttempt{})
				prefix = ""
			}
			wire := prefix + "data: {\"type\":\"response.failed\",\"response\":{\"model\":\"native\",\"error\":{\"code\":\"native_error\",\"message\":\"failed after output\"}}}\n\n"
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(wire))}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			result, err := svc.Forward(ctx, c, engineAccount(), []byte(`{"model":"alias","stream":true}`))
			require.True(t, isCodexEngineResponseError(err))
			require.NotNil(t, result)
			require.Equal(t, "native", result.UpstreamResponseModel)
			require.Zero(t, result.Usage.InputTokens)
			require.Zero(t, result.Usage.OutputTokens)
			if diagnostic {
				require.Zero(t, result.ImageCount)
			} else {
				require.Equal(t, 1, result.ImageCount, "delivered images remain billable even without token usage")
			}
			require.Equal(t, wire, rec.Body.String())
		})
	}
}

func TestCodexEngineMultipartPreservesOrderBytesAndParameters(t *testing.T) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for _, value := range []string{"first", "second"} {
		h := textproto.MIMEHeader{"Content-Disposition": {`form-data; name="image[]"; filename="test.png"`}, "Content-Type": {"image/png"}}
		part, err := w.CreatePart(h)
		require.NoError(t, err)
		_, err = part.Write([]byte(value))
		require.NoError(t, err)
	}
	require.NoError(t, w.WriteField("n", "3"))
	require.NoError(t, w.WriteField("quality", "high"))
	require.NoError(t, w.WriteField("size", "1536x1024"))
	require.NoError(t, w.WriteField("unknown", "kept"))
	require.NoError(t, w.Close())
	result, err := codexEngineImagesJSON(body.Bytes(), w.FormDataContentType())
	require.NoError(t, err)
	require.Equal(t, "data:image/png;base64,Zmlyc3Q=", gjson.GetBytes(result, "images.0.image_url").String())
	require.Equal(t, "data:image/png;base64,c2Vjb25k", gjson.GetBytes(result, "images.1.image_url").String())
	require.Equal(t, int64(3), gjson.GetBytes(result, "n").Int())
	require.Equal(t, "high", gjson.GetBytes(result, "quality").String())
	require.Equal(t, "1536x1024", gjson.GetBytes(result, "size").String())
	require.Equal(t, "kept", gjson.GetBytes(result, "unknown").String())
}
