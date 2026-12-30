package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httpsendobserver"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func f64p(v float64) *float64 { return &v }

type httpUpstreamRecorder struct {
	lastReq      *http.Request
	lastBody     []byte
	lastProxyURL string
	requests     []*http.Request
	bodies       [][]byte
	wireBodies   [][]byte // exact transport bytes, including compression

	resp      *http.Response
	responses []*http.Response
	err       error
}

// decodedBody exposes the JSON for an attempt without changing the wire bytes
// used by compression, ContentLength and replay assertions.
func (u *httpUpstreamRecorder) decodedBody(t *testing.T, index int) []byte {
	t.Helper()
	require.Greater(t, len(u.bodies), index)
	return u.bodies[index]
}

func (u *httpUpstreamRecorder) decodedBodies(t *testing.T) [][]byte {
	t.Helper()
	bodies := make([][]byte, len(u.bodies))
	for i := range bodies {
		bodies[i] = u.decodedBody(t, i)
	}
	return bodies
}

func decodeRecordedUpstreamBody(req *http.Request, body []byte) ([]byte, error) {
	if req.Header.Get("Content-Encoding") != codexRequestContentEncoding {
		return body, nil
	}
	decoder, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	return decoder.DecodeAll(body, nil)
}

type passthroughErrReadCloser struct {
	err error
}

type passthroughCloseTrackingReadCloser struct {
	io.Reader
	closed bool
}

func (r *passthroughCloseTrackingReadCloser) Close() error {
	r.closed = true
	return nil
}

func (r passthroughErrReadCloser) Read(_ []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	return 0, io.ErrUnexpectedEOF
}

func (r passthroughErrReadCloser) Close() error {
	return nil
}

func (u *httpUpstreamRecorder) Do(req *http.Request, proxyURL string, accountID int64, accountConcurrency int) (*http.Response, error) {
	httpsendobserver.Notify(req)
	u.lastReq = req
	u.lastProxyURL = proxyURL
	if req != nil && req.Body != nil {
		b, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		u.lastBody, err = decodeRecordedUpstreamBody(req, b)
		if err != nil {
			return nil, err
		}
		u.wireBodies = append(u.wireBodies, b)
		u.bodies = append(u.bodies, u.lastBody)
		req.Body = io.NopCloser(bytes.NewReader(b))
	}
	u.requests = append(u.requests, req)
	if u.err != nil {
		return nil, u.err
	}
	if len(u.responses) > 0 {
		resp := u.responses[0]
		u.responses = u.responses[1:]
		return resp, nil
	}
	return u.resp, nil
}

func (u *httpUpstreamRecorder) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

// Forwarding fixtures explicitly provision private OAuth slots so these tests
// reach their protocol assertions. Other authentication modes keep their setup.
func authorizeOpenAIForwardFixture(svc *OpenAIGatewayService, account *Account) {
	if !IsOpenAIOAuthOSProfileOwner(account) {
		return
	}
	repo := newAuthorizedOpenAIOAuthTestRepo(account)
	repo.AccountRepository = svc.accountRepo
	svc.accountRepo = repo
}

// Raw API-key passthrough tests exercise the explicit normalization opt-out;
// enabled fingerprint projection intentionally adds its own Codex metadata.
func disableOpenAIForwardFixtureNormalization(svc *OpenAIGatewayService) {
	svc.settingService = NewSettingService(&dailyRotationSettingRepo{values: map[string]string{
		SettingKeyEnableOpenAICodexFingerprintNormalization: "false",
	}}, nil)
}

func openAIForwardFixtureUserAgent(t *testing.T, account *Account, os string) string {
	t.Helper()
	ua, ok := openai.EnsureCodexTUIUserAgent(account.OpenAIOAuthOSProfiles.Profiles[os].UserAgent, codexCLIVersion)
	require.True(t, ok)
	return ua
}

func TestOpenAIGatewayService_ResponsesUnknownModelDoesNotFallbackToGPT54(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	originalBody := []byte(`{"model":"gpt6","stream":false,"instructions":"local-test-instructions","input":[{"type":"text","text":"hi"}]}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(originalBody))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid_unknown_model"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"model not found"}}`)),
	}}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:          123,
		Name:        "acc",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc",
		},
		Status:      StatusActive,
		Schedulable: true,
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, originalBody)
	require.Error(t, err)
	require.Nil(t, result)
	require.NotNil(t, upstream.lastReq)
	require.Equal(t, "https://chatgpt.com/backend-api/codex/responses", upstream.lastReq.URL.String())
	sentBody := upstream.decodedBody(t, 0)
	require.Equal(t, "gpt6", gjson.GetBytes(sentBody, "model").String())
	require.NotEqual(t, "gpt-5.4", gjson.GetBytes(sentBody, "model").String())
	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, http.StatusBadRequest, failoverErr.StatusCode)
	require.False(t, c.Writer.Written(), "managed missing-model errors are handled by the outer failover loop")
}

func TestOpenAIGatewayService_OAuthResponsesPromotesSystemMessageWithoutDuplication(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const systemPrompt = "Unique system prefix for Responses token accounting."
	const existingInstructions = "Existing instructions."
	body := []byte(`{"model":"gpt-5.4","stream":false,"instructions":"` + existingInstructions + `","input":[{"role":"system","content":"` + systemPrompt + `"},{"role":"user","content":"hello"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{err: errors.New("stop after capture")}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID:          124,
		Name:        "openai-oauth",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc",
		},
		Status:      StatusActive,
		Schedulable: true,
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, body)

	require.Error(t, err)
	require.Nil(t, result)
	sentBody := upstream.decodedBody(t, 0)
	require.NotEmpty(t, sentBody)
	require.Equal(t, systemPrompt+"\n\n"+existingInstructions, gjson.GetBytes(sentBody, "instructions").String())
	require.Equal(t, int64(1), gjson.GetBytes(sentBody, "input.#").Int())
	require.Equal(t, "user", gjson.GetBytes(sentBody, "input.0.role").String())
	require.Equal(t, 1, strings.Count(string(sentBody), systemPrompt))
}

func TestOpenAIGatewayService_NativeResponsesBodyModificationPreservesHTMLChars(t *testing.T) {
	gin.SetMode(gin.TestMode)

	payloadText := strings.Repeat(`<tag>&value</tag>`, 128)
	originalBody := []byte(fmt.Sprintf(`{"model":"gpt-5.5","stream":false,"max_output_tokens":100,"previous_response_id":"resp_prev","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}]}`, payloadText))
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(originalBody))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid_native_reencode"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"stop after capture"}}`)),
	}}
	svc := &OpenAIGatewayService{
		cfg: &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{
			Enabled:           false,
			AllowInsecureHTTP: true,
		}}},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:          456,
		Name:        "openai-apikey",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "sk-test",
			"base_url": "http://upstream.example",
		},
		Extra: map[string]any{
			openai_compat.ExtraKeyResponsesMode:      string(openai_compat.ResponsesSupportModeAuto),
			openai_compat.ExtraKeyResponsesSupported: true,
		},
		Status:      StatusActive,
		Schedulable: true,
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, originalBody)
	require.Error(t, err)
	require.Nil(t, result)
	require.NotNil(t, upstream.lastReq)
	require.Equal(t, "http://upstream.example/v1/responses", upstream.lastReq.URL.String())
	require.Contains(t, string(upstream.lastBody), payloadText)
	require.NotContains(t, string(upstream.lastBody), `\\u003c`)
	require.NotContains(t, string(upstream.lastBody), `\\u003e`)
	require.NotContains(t, string(upstream.lastBody), `\\u0026`)
}

func TestOpenAIGatewayService_OAuthMessagesBridgePreservesCallerDeveloperInstructions(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	originalBody := []byte(`{"model":"gpt-5.5","stream":true,"prompt_cache_key":"anthropic-metadata-session-1","input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"<sub2api-claude-code-todo-guard>"}]},{"type":"message","role":"user","content":"hello"}]}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(originalBody))
	c.Request.Header.Set("Content-Type", "application/json")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid_bridge"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"bridge stop"}}`)),
	}}
	svc := &OpenAIGatewayService{
		cfg:          &config.Config{},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:          123,
		Name:        "acc",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc",
		},
		Status:      StatusActive,
		Schedulable: true,
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, originalBody)
	require.Error(t, err)
	require.Nil(t, result)
	require.NotNil(t, upstream.lastReq)
	sentBody := upstream.decodedBody(t, 0)
	require.Equal(t, "", gjson.GetBytes(sentBody, "instructions").String())
	identity := OpenAIOutboundSessionIdentity{
		SessionID: upstream.lastReq.Header.Get("session-id"),
		ThreadID:  upstream.lastReq.Header.Get("thread-id"),
	}
	require.NoError(t, ValidateOpenAIOutboundSessionIdentity(identity))
	require.Equal(t, identity.SessionID, gjson.GetBytes(sentBody, "prompt_cache_key").String())
	require.Empty(t, upstream.lastReq.Header.Get("Session_Id"))
	require.Empty(t, upstream.lastReq.Header.Get("Conversation_Id"))
	require.Empty(t, upstream.lastReq.Header.Get("OpenAI-Beta"))
	require.Equal(t, openai.CodexDefaultOriginator, upstream.lastReq.Header.Get("originator"))
}

type openAIPassthroughFailoverRepo struct {
	stubOpenAIAccountRepo
	rateLimitCalls []time.Time
	overloadCalls  []time.Time
}

func (r *openAIPassthroughFailoverRepo) SetRateLimited(_ context.Context, _ int64, resetAt time.Time) error {
	r.rateLimitCalls = append(r.rateLimitCalls, resetAt)
	return nil
}

func (r *openAIPassthroughFailoverRepo) SetOverloaded(_ context.Context, _ int64, until time.Time) error {
	r.overloadCalls = append(r.overloadCalls, until)
	return nil
}

var structuredLogCaptureMu sync.Mutex

type inMemoryLogSink struct {
	mu     sync.Mutex
	events []*logger.LogEvent
}

func (s *inMemoryLogSink) WriteLogEvent(event *logger.LogEvent) {
	if event == nil {
		return
	}
	cloned := *event
	if event.Fields != nil {
		cloned.Fields = make(map[string]any, len(event.Fields))
		for k, v := range event.Fields {
			cloned.Fields[k] = v
		}
	}
	s.mu.Lock()
	s.events = append(s.events, &cloned)
	s.mu.Unlock()
}

func (s *inMemoryLogSink) ContainsMessage(substr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ev := range s.events {
		if ev != nil && strings.Contains(ev.Message, substr) {
			return true
		}
	}
	return false
}

func (s *inMemoryLogSink) ContainsMessageAtLevel(substr, level string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	wantLevel := strings.ToLower(strings.TrimSpace(level))
	for _, ev := range s.events {
		if ev == nil {
			continue
		}
		if strings.Contains(ev.Message, substr) && strings.ToLower(strings.TrimSpace(ev.Level)) == wantLevel {
			return true
		}
	}
	return false
}

func (s *inMemoryLogSink) ContainsFieldValue(field, substr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ev := range s.events {
		if ev == nil || ev.Fields == nil {
			continue
		}
		if v, ok := ev.Fields[field]; ok && strings.Contains(fmt.Sprint(v), substr) {
			return true
		}
	}
	return false
}

func (s *inMemoryLogSink) ContainsField(field string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ev := range s.events {
		if ev == nil || ev.Fields == nil {
			continue
		}
		if _, ok := ev.Fields[field]; ok {
			return true
		}
	}
	return false
}

func captureStructuredLog(t *testing.T) (*inMemoryLogSink, func()) {
	t.Helper()
	structuredLogCaptureMu.Lock()

	err := logger.Init(logger.InitOptions{
		Level:       "debug",
		Format:      "json",
		ServiceName: "sub2api",
		Environment: "test",
		Output: logger.OutputOptions{
			ToStdout: true,
			ToFile:   false,
		},
		Sampling: logger.SamplingOptions{Enabled: false},
	})
	require.NoError(t, err)

	sink := &inMemoryLogSink{}
	logger.SetSink(sink)
	return sink, func() {
		logger.SetSink(nil)
		structuredLogCaptureMu.Unlock()
	}
}

func TestOpenAIGatewayService_OAuthPassthrough_StreamKeepsToolNameAndBodyNormalized(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	c.Request.Header.Set("Authorization", "Bearer inbound-should-not-forward")
	c.Request.Header.Set("Cookie", "secret=1")
	c.Request.Header.Set("X-Api-Key", "sk-inbound")
	c.Request.Header.Set("X-Goog-Api-Key", "goog-inbound")
	c.Request.Header.Set("Accept-Encoding", "gzip")
	c.Request.Header.Set("Proxy-Authorization", "Basic abc")
	c.Request.Header.Set("X-Test", "keep")
	c.Request.Header.Set("x-codex-beta-features", "remote_compaction_v2")

	originalBody := []byte(`{"model":"gpt-5.2","stream":true,"store":true,"instructions":"local-test-instructions","input":[{"type":"text","text":"hi"}]}`)

	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.added","item":{"type":"tool_call","tool_calls":[{"function":{"name":"apply_patch"}}]}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
		Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
	}
	upstream := &httpUpstreamRecorder{resp: resp}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
		openAITokenProvider: &OpenAITokenProvider{ // minimal: will be bypassed by nil cache/service, but GetAccessToken uses provider only if non-nil
			accountRepo: nil,
		},
	}

	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	// Use the gateway method that reads token from credentials when provider is nil.
	svc.openAITokenProvider = nil

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, originalBody)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Stream)

	// 1) 透传 OAuth 请求体与旧链路关键行为保持一致：store=false + stream=true。
	sentBody := upstream.decodedBody(t, 0)
	require.Equal(t, false, gjson.GetBytes(sentBody, "store").Bool())
	require.Equal(t, true, gjson.GetBytes(sentBody, "stream").Bool())
	require.Equal(t, "local-test-instructions", strings.TrimSpace(gjson.GetBytes(sentBody, "instructions").String()))
	// 其余关键字段保持原值。
	require.Equal(t, "gpt-5.2", gjson.GetBytes(sentBody, "model").String())
	require.Equal(t, "hi", gjson.GetBytes(sentBody, "input.0.text").String())

	// 2) only auth is replaced; inbound auth/cookie are not forwarded
	require.Equal(t, "Bearer oauth-token", upstream.lastReq.Header.Get("Authorization"))
	// 强制统一出口：客户端自报的 codex_cli_rs/0.1.0 不会到达上游。
	require.Equal(t, openAIForwardFixtureUserAgent(t, account, "windows"), upstream.lastReq.Header.Get("User-Agent"))
	require.Empty(t, upstream.lastReq.Header.Get("Cookie"))
	require.Empty(t, upstream.lastReq.Header.Get("X-Api-Key"))
	require.Empty(t, upstream.lastReq.Header.Get("X-Goog-Api-Key"))
	require.Empty(t, upstream.lastReq.Header.Get("Accept-Encoding"))
	require.Empty(t, upstream.lastReq.Header.Get("Proxy-Authorization"))
	require.Empty(t, upstream.lastReq.Header.Get("X-Test"))
	require.Equal(t, "remote_compaction_v2", upstream.lastReq.Header.Get("x-codex-beta-features"))

	// 3) required OAuth headers are present
	require.Equal(t, "chatgpt.com", upstream.lastReq.Host)
	require.Equal(t, "chatgpt-acc", upstream.lastReq.Header.Get("chatgpt-account-id"))

	// 4) downstream SSE keeps tool name (no toolCorrector)
	body := rec.Body.String()
	require.Contains(t, body, "apply_patch")
	require.NotContains(t, body, "\"name\":\"edit\"")
}

func TestOpenAIGatewayService_OAuthPassthrough_GroupForceOpenAIFastInjectsMissingTier(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")
	body := []byte(`{"model":"gpt-5.6-sol","stream":true,"instructions":"test","input":"hi"}`)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID: 123, Name: "oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:       map[string]any{"openai_passthrough": true}, Status: StatusActive, Schedulable: true,
		RateMultiplier: f64p(1),
	}
	ctx := context.WithValue(context.Background(), ctxkey.Group, &Group{
		ID: 7, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, ForceOpenAIFast: true,
	})

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(ctx, c, account, body)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, OpenAIFastTierPriority, gjson.GetBytes(upstream.decodedBody(t, 0), "service_tier").String())
	require.NotNil(t, result.ServiceTier)
	require.Equal(t, OpenAIFastTierPriority, *result.ServiceTier)
}

// 「自动透传（仅替换认证）」的默认行为必须真的只替换认证：namespace 声明、
// namespace 形态的 tool_choice、历史调用项上的 namespace 都原样转发，只清掉
// 非调用项上的残留 namespace（Codex 协议里只有调用项会带该字段）。
func TestOpenAIGatewayService_OAuthPassthrough_PreservesNamespaceRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")

	originalBody := []byte(`{
		"model":"gpt-5.5",
		"stream":true,
		"instructions":"local-test-instructions",
		"tools":[
			{"type":"function","name":"plain","description":"keep","parameters":{"type":"object"}},
			{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","description":"spawn","parameters":{"type":"object"}}]}
		],
		"tool_choice":{"type":"function","name":"spawn_agent","namespace":"collaboration"},
		"input":[
			{"type":"function_call","call_id":"call_old","name":"spawn_agent","namespace":"collaboration","arguments":"{}"},
			{"type":"message","role":"user","namespace":"residual","content":[{"type":"input_text","text":"keep","namespace":"nested"}]}
		]
	}`)

	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"spawn_agent","namespace":"collaboration","arguments":"{}"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_preserve"}},
		Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID: 125, Name: "acc", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:       map[string]any{"openai_passthrough": true}, Status: StatusActive, Schedulable: true, RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, originalBody)
	require.NoError(t, err)
	require.NotNil(t, result)

	sentBody := upstream.decodedBody(t, 0)
	require.Len(t, gjson.GetBytes(sentBody, "tools").Array(), 2)
	require.Equal(t, "namespace", gjson.GetBytes(sentBody, "tools.1.type").String())
	require.Equal(t, "collaboration", gjson.GetBytes(sentBody, "tools.1.name").String())
	require.Equal(t, "spawn_agent", gjson.GetBytes(sentBody, "tools.1.tools.0.name").String())
	require.Equal(t, "collaboration", gjson.GetBytes(sentBody, "tool_choice.namespace").String())
	require.Equal(t, "spawn_agent", gjson.GetBytes(sentBody, "tool_choice.name").String())
	require.Equal(t, "collaboration", gjson.GetBytes(sentBody, "input.0.namespace").String())
	require.Equal(t, "spawn_agent", gjson.GetBytes(sentBody, "input.0.name").String())
	require.False(t, gjson.GetBytes(sentBody, "input.1.namespace").Exists())
	require.Equal(t, "nested", gjson.GetBytes(sentBody, "input.1.content.0.namespace").String())
	require.NotContains(t, string(sentBody), "collaboration__spawn_agent")

	// 未摊平即无需回程还原，上游事件原样下发。
	downstream := rec.Body.String()
	require.Contains(t, downstream, `"name":"spawn_agent"`)
	require.Contains(t, downstream, `"namespace":"collaboration"`)
}

// 兼容开关打开时的旧行为：摊平请求、回程还原。默认路径见
// TestOpenAIGatewayService_OAuthPassthrough_PreservesNamespaceRequest。
func TestOpenAIGatewayService_OAuthPassthrough_FlattenEnabledNamespaceRequestAndStreamResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")

	originalBody := []byte(`{
		"model":"gpt-5.5",
		"stream":true,
		"instructions":"local-test-instructions",
		"tools":[
			{"type":"function","name":"plain","description":"keep","parameters":{"type":"object"}},
			{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","description":"spawn","parameters":{"type":"object"}}]}
		],
		"tool_choice":{"type":"function","name":"spawn_agent","namespace":"collaboration"},
		"input":[
			{"type":"function_call","call_id":"call_old","name":"spawn_agent","namespace":"collaboration","arguments":"{}"},
			{"type":"message","role":"user","namespace":"residual","content":[{"type":"input_text","text":"keep","namespace":"nested"}]}
		]
	}`)

	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"collaboration__spawn_agent","arguments":""}}`,
		"",
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"collaboration__spawn_agent","arguments":"{}"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"collaboration__spawn_agent","arguments":"{}"}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_namespace"}},
		Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID: 123, Name: "acc", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra: map[string]any{
			"openai_passthrough":                  true,
			"openai_responses_flatten_namespaces": true,
		},
		Status: StatusActive, Schedulable: true, RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, originalBody)
	require.NoError(t, err)
	require.NotNil(t, result)

	sentBody := upstream.decodedBody(t, 0)
	require.Len(t, gjson.GetBytes(sentBody, "tools").Array(), 2)
	require.Equal(t, "plain", gjson.GetBytes(sentBody, "tools.0.name").String())
	require.Equal(t, "function", gjson.GetBytes(sentBody, "tools.1.type").String())
	require.Equal(t, "collaboration__spawn_agent", gjson.GetBytes(sentBody, "tools.1.name").String())
	require.False(t, gjson.GetBytes(sentBody, "tools.1.tools").Exists())
	require.Equal(t, "collaboration__spawn_agent", gjson.GetBytes(sentBody, "tool_choice.name").String())
	require.False(t, gjson.GetBytes(sentBody, "tool_choice.namespace").Exists())
	require.Equal(t, "collaboration__spawn_agent", gjson.GetBytes(sentBody, "input.0.name").String())
	require.False(t, gjson.GetBytes(sentBody, "input.0.namespace").Exists())
	require.False(t, gjson.GetBytes(sentBody, "input.1.namespace").Exists())
	require.Equal(t, "nested", gjson.GetBytes(sentBody, "input.1.content.0.namespace").String())
	require.Len(t, upstream.bodies, 1)

	downstream := rec.Body.String()
	require.NotContains(t, downstream, "collaboration__spawn_agent")
	require.Contains(t, downstream, `"name":"spawn_agent"`)
	require.Contains(t, downstream, `"namespace":"collaboration"`)
}

// 兼容开关打开时的旧行为；默认保留路径见
// TestOpenAIGatewayService_OAuthPreservesCodexNamespaceTools。
func TestOpenAIGatewayService_NativeOAuth_FlattenEnabledNamespaceRequestAndStreamResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")
	body := []byte(`{
		"model":"gpt-5.5","stream":true,"instructions":"test",
		"tools":[{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","parameters":{"type":"object"}}]}],
		"input":[{"type":"function_call","call_id":"call_old","name":"spawn_agent","namespace":"collaboration","arguments":"{}"}]
	}`)
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"collaboration__spawn_agent","arguments":""}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"collaboration__spawn_agent","arguments":"{}"}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_native_namespace"}},
		Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID: 124, Name: "native", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:       map[string]any{"openai_responses_flatten_namespaces": true},
		Status:      StatusActive, Schedulable: true, RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.NotNil(t, result)
	sentBody := upstream.decodedBody(t, 0)
	require.Equal(t, "function", gjson.GetBytes(sentBody, "tools.0.type").String())
	require.Equal(t, "collaboration__spawn_agent", gjson.GetBytes(sentBody, "tools.0.name").String())
	require.Equal(t, "collaboration__spawn_agent", gjson.GetBytes(sentBody, "input.0.name").String())
	require.False(t, gjson.GetBytes(sentBody, "input.0.namespace").Exists())
	require.NotContains(t, rec.Body.String(), "collaboration__spawn_agent")
	require.Contains(t, rec.Body.String(), `"name":"spawn_agent"`)
	require.Contains(t, rec.Body.String(), `"namespace":"collaboration"`)
}

func TestOpenAIGatewayService_NativeOAuth_NamespaceNonStreamingResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	setOpenAIResponsesNamespaceNames(c, map[string]apicompat.ResponsesNamespaceName{
		"collaboration__spawn_agent": {Namespace: "collaboration", Name: "spawn_agent"},
	})
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{
			"id":"resp_1","output":[{"type":"function_call","name":"collaboration__spawn_agent","call_id":"call_1","arguments":"{}"}],
			"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}
		}`)),
	}

	result, err := (&OpenAIGatewayService{cfg: &config.Config{}}).handleNonStreamingResponse(
		context.Background(), resp, c, &Account{Type: AccountTypeOAuth}, "gpt-5.5", "gpt-5.5",
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotContains(t, rec.Body.String(), "collaboration__spawn_agent")
	require.Contains(t, rec.Body.String(), `"name":"spawn_agent"`)
	require.Contains(t, rec.Body.String(), `"namespace":"collaboration"`)
}

func TestOpenAIGatewayService_OAuthPassthrough_NamespaceNonStreamingResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"resp_1","output":[{"type":"function_call","name":"collaboration__spawn_agent","call_id":"call_1","arguments":"{}"}],"usage":{"input_tokens":1,"output_tokens":1}}`)),
	}
	names := map[string]apicompat.ResponsesNamespaceName{
		"collaboration__spawn_agent": {Namespace: "collaboration", Name: "spawn_agent"},
	}
	setOpenAIResponsesNamespaceNames(c, names)

	result, err := (&OpenAIGatewayService{cfg: &config.Config{}}).handleNonStreamingResponsePassthrough(
		context.Background(), resp, c, installationTestOAuthAccount(nil), "gpt-5.5", "",
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotContains(t, rec.Body.String(), "collaboration__spawn_agent")
	require.Contains(t, rec.Body.String(), `"name":"spawn_agent"`)
	require.Contains(t, rec.Body.String(), `"namespace":"collaboration"`)
}

func TestOpenAIGatewayService_OAuthPassthrough_NamespaceRestoreErrorDoesNotStageTurnState(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	setOpenAIResponsesNamespaceNames(c, map[string]apicompat.ResponsesNamespaceName{
		"collaboration__spawn_agent": {Namespace: "collaboration", Name: "spawn_agent"},
	})
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Content-Type":       []string{"application/json"},
			"X-Codex-Turn-State": []string{"undelivered-restore-state"},
		},
		Body: io.NopCloser(strings.NewReader(`{"id":"resp_1","output":[{"type":"function_call","name":"collaboration__spawn_agent"}],"usage":{"input_tokens":1,"output_tokens":1},"overflow":1e1000}`)),
	}

	result, err := (&OpenAIGatewayService{cfg: &config.Config{}}).handleNonStreamingResponsePassthrough(
		context.Background(), resp, c, installationTestOAuthAccount(nil), "gpt-5.5", "",
	)
	require.Error(t, err)
	require.Nil(t, result)
	require.False(t, c.Writer.Written())
	require.Empty(t, rec.Header().Get(openAICodexTurnStateHeader))
}

// 摊平名冲突只在兼容开关打开时才可能发生：默认保留 namespace，不存在平名冲突。
func TestOpenAIGatewayService_OAuthPassthrough_FlattenEnabledNamespaceCollisionReturnsBadRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")
	body := []byte(`{
		"model":"gpt-5.5","stream":true,"instructions":"test",
		"tools":[
			{"type":"function","name":"collaboration__spawn_agent","parameters":{"type":"object"}},
			{"type":"namespace","name":"collaboration","tools":[{"type":"function","name":"spawn_agent","parameters":{"type":"object"}}]}
		],"input":"hi"
	}`)
	upstream := &httpUpstreamRecorder{}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID: 123, Name: "acc", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra: map[string]any{
			"openai_passthrough":                  true,
			"openai_responses_flatten_namespaces": true,
		},
		Status: StatusActive, Schedulable: true, RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, body)
	require.Error(t, err)
	require.Nil(t, result)
	require.Nil(t, upstream.lastReq)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, "invalid_request_error", gjson.Get(rec.Body.String(), "error.type").String())
	require.Equal(t, "tools", gjson.Get(rec.Body.String(), "error.param").String())
	require.Contains(t, gjson.Get(rec.Body.String(), "error.message").String(), "conflicts with a top-level tool")
}

func TestOpenAIGatewayService_OAuthPassthrough_CompactUsesJSONAndKeepsNonStreaming(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	c.Request.Header.Set("Content-Type", "application/json")

	originalBody := []byte(`{"model":"gpt-5.1-codex","stream":true,"store":true,"prompt_cache_key":"compact-session","instructions":"local-test-instructions","input":[{"type":"text","text":"compact me"}]}`)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid-compact"}},
		Body:       io.NopCloser(strings.NewReader(`{"id":"cmp_123","usage":{"input_tokens":11,"output_tokens":22}}`)),
	}
	upstream := &httpUpstreamRecorder{resp: resp}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}

	account := &Account{
		ID:          123,
		Name:        "acc",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":          "oauth-token",
			"chatgpt_account_id":    "chatgpt-acc",
			"model_mapping":         map[string]any{"gpt-5.1-codex": "gpt-5.1-account"},
			"compact_model_mapping": map[string]any{"gpt-5.1-codex": "gpt-5.1-compact"},
		},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, originalBody)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.False(t, result.Stream)

	require.False(t, gjson.GetBytes(upstream.lastBody, "store").Exists())
	require.False(t, gjson.GetBytes(upstream.lastBody, "stream").Exists())
	require.Equal(t, "gpt-5.1-compact", gjson.GetBytes(upstream.lastBody, "model").String())
	require.Equal(t, "compact me", gjson.GetBytes(upstream.lastBody, "input.0.text").String())
	require.Equal(t, "local-test-instructions", strings.TrimSpace(gjson.GetBytes(upstream.lastBody, "instructions").String()))
	require.Equal(t, "application/json", upstream.lastReq.Header.Get("Accept"))
	require.Equal(t, codexCLIVersion, upstream.lastReq.Header.Get("Version"))
	identity := OpenAIOutboundSessionIdentity{
		SessionID: upstream.lastReq.Header.Get("session-id"),
		ThreadID:  upstream.lastReq.Header.Get("thread-id"),
	}
	require.NoError(t, ValidateOpenAIOutboundSessionIdentity(identity))
	require.Empty(t, upstream.lastReq.Header.Get("Session_Id"))
	require.Equal(t, "chatgpt.com", upstream.lastReq.Host)
	require.Equal(t, "chatgpt-acc", upstream.lastReq.Header.Get("chatgpt-account-id"))
	require.Contains(t, rec.Body.String(), `"id":"cmp_123"`)
}

type passthroughCompactWindowCache struct {
	outboundIdentityGatewayCacheStub
	mu                          sync.Mutex
	windowStore                 *openAICodexWindowLocalStore
	commitErr                   error
	commitCalls                 int
	lastProposedContextWindowID string
	lastResult                  OpenAICodexWindowCommitResult
}

func (c *passthroughCompactWindowCache) compactWindowStore() *openAICodexWindowLocalStore {
	if c.windowStore == nil {
		c.windowStore = newOpenAICodexWindowLocalStore(32)
	}
	return c.windowStore
}

func (c *passthroughCompactWindowCache) ResolveOpenAICodexWindow(ctx context.Context, mappingKey string, candidate OpenAICodexWindowSnapshot, ttl time.Duration) (OpenAICodexWindowSnapshot, error) {
	c.mu.Lock()
	store := c.compactWindowStore()
	c.mu.Unlock()
	return store.ResolveOpenAICodexWindow(ctx, mappingKey, candidate, ttl)
}

func (c *passthroughCompactWindowCache) CommitOpenAICodexWindow(ctx context.Context, mappingKey string, expected OpenAICodexWindowSnapshot, compactDigest, proposedNextContextWindowID string, ttl time.Duration) (OpenAICodexWindowCommitResult, error) {
	c.mu.Lock()
	c.commitCalls++
	c.lastProposedContextWindowID = proposedNextContextWindowID
	commitErr := c.commitErr
	store := c.compactWindowStore()
	c.mu.Unlock()
	if commitErr != nil {
		return OpenAICodexWindowCommitResult{}, commitErr
	}
	result, err := store.CommitOpenAICodexWindow(ctx, mappingKey, expected, compactDigest, proposedNextContextWindowID, ttl)
	c.mu.Lock()
	c.lastResult = result
	c.mu.Unlock()
	return result, err
}

func newOpenAIPassthroughCompactWindowTest(
	t *testing.T,
	upstreamBody string,
	contentType string,
) (*OpenAIGatewayService, *gin.Context, *httptest.ResponseRecorder, *httpUpstreamRecorder, *passthroughCompactWindowCache, []byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set(codexInstallationIDKey, "client-installation")
	c.Request.Header.Set(openAIWSTurnMetadataHeader, `{"session_id":"01989f44-7c00-7000-8000-000000000101","thread_id":"01989f44-7c00-7000-8000-000000000101","turn_id":"01989f44-7c00-7000-8000-000000000102","turn_started_at_unix_ms":1}`)

	responseHeaders := make(http.Header)
	responseHeaders.Set("Content-Type", contentType)
	responseHeaders.Set("x-request-id", "rid-compact-window")
	responseHeaders.Set(openAICodexTurnStateHeader, "turn-state-after-compact")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     responseHeaders,
		Body:       io.NopCloser(strings.NewReader(upstreamBody)),
	}
	upstream := &httpUpstreamRecorder{resp: resp}
	cache := &passthroughCompactWindowCache{}
	svc := &OpenAIGatewayService{
		cfg:          &config.Config{JWT: config.JWTConfig{Secret: "compact-window-secret-" + t.Name()}, Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
		cache:        cache,
	}
	account := &Account{
		ID:          123,
		Name:        "acc",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:       map[string]any{"openai_passthrough": true},
		Status:      StatusActive, Schedulable: true, RateMultiplier: f64p(1),
	}
	c.Set("test_account", account)
	authorizeOpenAIForwardFixture(svc, account)
	body := []byte(`{"model":"gpt-5.1-codex","stream":true,"store":true,"instructions":"local-test-instructions","input":[{"type":"text","text":"compact me"}]}`)
	return svc, c, rec, upstream, cache, body
}

func newOpenAIPassthroughLocalCompactionWindowTest(
	t *testing.T,
	upstreamBody string,
	contentType string,
) (*OpenAIGatewayService, *gin.Context, *httptest.ResponseRecorder, *httpUpstreamRecorder, *passthroughCompactWindowCache, []byte) {
	t.Helper()
	svc, c, rec, upstream, cache, _ := newOpenAIPassthroughCompactWindowTest(t, upstreamBody, contentType)
	c.Request.URL.Path = "/v1/responses"
	metadata := `{"request_kind":"compaction","compaction":{"trigger":"manual","reason":"user_requested","implementation":"responses","phase":"standalone_turn","strategy":"memento"}}`
	body := []byte(fmt.Sprintf(
		`{"model":"gpt-5.1-codex","stream":true,"store":true,"instructions":"local-test-instructions","input":[{"type":"text","text":"compact locally"}],"client_metadata":{"x-codex-turn-metadata":%q}}`,
		metadata,
	))
	return svc, c, rec, upstream, cache, body
}

func openAIPassthroughCompactWindowTestAccount(c *gin.Context) *Account {
	account, _ := c.Get("test_account")
	typed, _ := account.(*Account)
	return typed
}

func TestPrepareOpenAIPassthroughCompactWindowUsesFinalizedRequestKindAsAuthority(t *testing.T) {
	svc, c, _, _, _, body := newOpenAIPassthroughCompactWindowTest(t, `{}`, "application/json")
	account := openAIPassthroughCompactWindowTestAccount(c)
	authorizeOpenAIForwardFixture(svc, account)
	req, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, body, "oauth-token")
	require.NoError(t, err)
	plan, ok := OpenAIOAuthIdentityPlanFromContext(c)
	require.True(t, ok)
	require.True(t, plan.WireProfile.Finalized)
	require.Equal(t, CodexWireRequestCompaction, plan.WireProfile.RequestKind)

	clearOpenAIPassthroughCompactWindow(c)
	c.Request.URL.Path = "/v1/responses"
	MarkOpenAINativeCompactionV2(c)
	turnPlan := plan
	turnPlan.WireProfile.RequestKind = CodexWireRequestTurn
	SetOpenAIOAuthIdentityPlan(c, turnPlan)
	require.Equal(t, body, svc.prepareOpenAIPassthroughCompactWindow(context.Background(), c, account, req, body, turnPlan))
	require.False(t, openAIPassthroughCompactWindowActive(c), "finalized turn profile must fail closed despite native marker")

	c.Set(openAINativeCompactionV2Key, false)
	SetOpenAIOAuthIdentityPlan(c, plan)
	svc.prepareOpenAIPassthroughCompactWindow(context.Background(), c, account, req, body, plan)
	require.True(t, openAIPassthroughCompactWindowActive(c), "finalized compaction profile must not require path or marker fallback")
}

func requireOpenAICodexContextWindowRotation(t *testing.T, metadataRaw string, next OpenAICodexWindowSnapshot) string {
	t.Helper()
	current := strings.TrimSpace(gjson.Get(metadataRaw, "context_window_id").String())
	require.NotEmpty(t, current)
	_, err := canonicalUUIDv7(current)
	require.NoError(t, err)
	_, err = canonicalUUIDv7(next.ContextWindowID)
	require.NoError(t, err)
	require.NotEqual(t, current, next.ContextWindowID)
	return current
}

func TestOpenAIGatewayService_OAuthPassthrough_CompactJSONCommitsWindowAfterDeliveredSuccess(t *testing.T) {
	svc, c, rec, upstream, cache, body := newOpenAIPassthroughCompactWindowTest(t,
		`{"id":"resp_compact","status":"completed","output":[{"id":"cmp_1","type":"compaction","encrypted_content":"blob"}],"usage":{"input_tokens":1,"output_tokens":1}}`,
		"application/json",
	)

	result, err := svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 1, cache.commitCalls)
	require.Equal(t, OpenAICodexWindowCommitAdvanced, cache.lastResult.Status)
	require.Equal(t, uint64(1), cache.lastResult.Snapshot.Number)
	require.Contains(t, upstream.lastReq.Header.Get(openAIWSTurnMetadataHeader), `"request_kind":"compaction"`)
	metadata := gjson.Parse(upstream.lastReq.Header.Get(openAIWSTurnMetadataHeader))
	require.Equal(t, metadata.Get("thread_id").String()+":0", metadata.Get("window_id").String())
	requestContextWindowID := requireOpenAICodexContextWindowRotation(t, metadata.Raw, cache.lastResult.Snapshot)
	require.Equal(t, cache.lastProposedContextWindowID, cache.lastResult.Snapshot.ContextWindowID)
	committedPlan, ok := OpenAIOAuthIdentityPlanFromContext(c)
	require.True(t, ok)
	require.Equal(t, cache.lastResult.Snapshot, committedPlan.Window)
	require.Equal(t, cache.lastResult.Snapshot.ContextWindowID, committedPlan.WireProfile.ContextWindowID)
	require.NotEqual(t, requestContextWindowID, committedPlan.Window.ContextWindowID)
	require.NotEqual(t, "client-installation", upstream.lastReq.Header.Get(codexInstallationIDKey))
	require.Equal(t, "turn-state-after-compact", rec.Header().Get(openAICodexTurnStateHeader))
}

func TestOpenAIGatewayService_OAuthPassthrough_LocalResponsesCompactionCommitsAfterDeliveredCompleted(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.done","item":{"id":"msg_local","type":"message","role":"assistant","content":[{"type":"output_text","text":"summary"}]}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_local","status":"completed","output":[{"id":"msg_local","type":"message","role":"assistant","content":[{"type":"output_text","text":"summary"}]}],"usage":{"input_tokens":2,"output_tokens":1,"total_tokens":3}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	svc, c, _, upstream, cache, body := newOpenAIPassthroughLocalCompactionWindowTest(t, upstreamSSE, "text/event-stream")

	result, err := svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Stream)
	require.Equal(t, 1, cache.commitCalls)
	require.Equal(t, OpenAICodexWindowCommitAdvanced, cache.lastResult.Status)
	require.Equal(t, uint64(1), cache.lastResult.Snapshot.Number)

	plan, ok := OpenAIOAuthIdentityPlanFromContext(c)
	require.True(t, ok)
	mode, ok := OpenAICodexCompactionModeForFinalizedPlan(plan)
	require.True(t, ok)
	require.Equal(t, CodexCompactionModeLocalResponses, mode)
	metadata := gjson.GetBytes(upstream.decodedBody(t, 0), "client_metadata.x-codex-turn-metadata").String()
	require.Equal(t, CodexCompactionImplementationResponses, gjson.Get(metadata, "compaction.implementation").String())
	require.NotEmpty(t, gjson.Get(metadata, "context_window_id").String())
}

func TestOpenAIGatewayService_OAuthPassthrough_LocalResponsesCompactionAllowsEmptyCompleted(t *testing.T) {
	upstreamSSE := `data: {"type":"response.completed","response":{"id":"resp_local_empty","status":"completed","output":[]}}` + "\n\n"
	svc, c, _, _, cache, body := newOpenAIPassthroughLocalCompactionWindowTest(t, upstreamSSE, "text/event-stream")

	result, err := svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 1, cache.commitCalls)
	require.Equal(t, uint64(1), cache.lastResult.Snapshot.Number)
}

func TestOpenAIGatewayService_OAuthPassthrough_LocalCompactionPromotesOnlyCompleteFlushedSSEFrames(t *testing.T) {
	completed := `data: {"type":"response.completed","response":{"id":"resp_local_frame","status":"completed","output":[]}}`
	tests := []struct {
		name         string
		upstreamBody string
		failAfter    int
		expectCommit int
	}{
		{
			name:         "terminal delimiter write fails",
			upstreamBody: completed + "\n\n",
			failAfter:    1,
		},
		{
			name:         "terminal frame is not closed before EOF",
			upstreamBody: completed,
			failAfter:    -1,
		},
		{
			name:         "complete terminal frame is flushed",
			upstreamBody: completed + "\n\n",
			failAfter:    -1,
			expectCommit: 1,
		},
		{
			name:         "later done write failure keeps completed frame",
			upstreamBody: completed + "\n\ndata: [DONE]\n\n",
			failAfter:    2,
			expectCommit: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, c, _, _, cache, body := newOpenAIPassthroughLocalCompactionWindowTest(t, tt.upstreamBody, "text/event-stream")
			if tt.failAfter >= 0 {
				c.Writer = &failingGinWriter{ResponseWriter: c.Writer, failAfter: tt.failAfter}
			}

			_, _ = svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
			require.Equal(t, tt.expectCommit, cache.commitCalls)
		})
	}
}

func TestOpenAIGatewayService_LocalResponsesNormalStreamAllowsEmptyCompleted(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.completed","response":{"id":"resp_local_empty_normal","status":"completed","output":[]}}`,
		"",
	}, "\n")
	svc, c, rec, _, cache, requestBody := newOpenAIPassthroughLocalCompactionWindowTest(t, `{}`, "application/json")
	account := openAIPassthroughCompactWindowTestAccount(c)
	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, requestBody, "oauth-token")
	require.NoError(t, err)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
	}

	result, err := svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "gpt-5.1-codex", "gpt-5.1-codex")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Contains(t, rec.Body.String(), `"type":"response.completed"`)
	require.Equal(t, 1, cache.commitCalls)
}

func TestOpenAIGatewayService_OAuthPassthrough_LocalResponsesCompactionRequiresCompleted(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "response done",
			body: strings.Join([]string{
				`data: {"type":"response.output_item.done","item":{"id":"msg_done","type":"message"}}`, "",
				`data: {"type":"response.done","response":{"id":"resp_done","status":"done","output":[{"id":"msg_done","type":"message"}]}}`, "",
				"data: [DONE]", "",
			}, "\n"),
		},
		{
			name: "completed event with done status",
			body: strings.Join([]string{
				`data: {"type":"response.completed","response":{"id":"resp_wrong_status","status":"done","output":[{"type":"message"}]}}`, "",
				"data: [DONE]", "",
			}, "\n"),
		},
		{
			name: "eof without completed",
			body: strings.Join([]string{
				`data: {"type":"response.output_item.done","item":{"id":"msg_eof","type":"message"}}`, "",
			}, "\n"),
		},
		{
			name: "failed terminal",
			body: strings.Join([]string{
				`data: {"type":"response.failed","response":{"id":"resp_failed","status":"failed","error":{"message":"failed"}}}`, "",
			}, "\n"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, c, _, _, cache, body := newOpenAIPassthroughLocalCompactionWindowTest(t, tc.body, "text/event-stream")
			_, _ = svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
			require.Equal(t, 0, cache.commitCalls)
		})
	}
}

func TestOpenAIGatewayService_LocalResponsesSSEToJSONPreservesDoneTerminal(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.done","item":{"id":"msg_local_json","type":"message"}}`,
		"",
		`data: {"type":"response.done","response":{"id":"resp_local_json","status":"completed","output":[{"id":"msg_local_json","type":"message"}]}}`,
		"",
	}, "\n")

	t.Run("standard response chain", func(t *testing.T) {
		svc, c, _, _, cache, requestBody := newOpenAIPassthroughLocalCompactionWindowTest(t, `{}`, "application/json")
		account := openAIPassthroughCompactWindowTestAccount(c)
		authorizeOpenAIForwardFixture(svc, account)
		_, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, requestBody, "oauth-token")
		require.NoError(t, err)
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}}

		result, err := svc.handleSSEToJSON(resp, c, account, []byte(upstreamSSE), "gpt-5.1-codex", "gpt-5.1-codex")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 0, cache.commitCalls)
	})

	t.Run("passthrough response chain", func(t *testing.T) {
		svc, c, _, _, cache, requestBody := newOpenAIPassthroughLocalCompactionWindowTest(t, `{}`, "application/json")
		account := openAIPassthroughCompactWindowTestAccount(c)
		authorizeOpenAIForwardFixture(svc, account)
		_, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, requestBody, "oauth-token")
		require.NoError(t, err)
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}}

		result, err := svc.handlePassthroughSSEToJSON(context.Background(), resp, c, account, []byte(upstreamSSE), "gpt-5.1-codex", "gpt-5.1-codex")
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 0, cache.commitCalls)
	})
}

func TestOpenAIGatewayService_LocalResponsesSSEToJSONFailureIsSticky(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.failed","response":{"id":"resp_failed_first","status":"failed","error":{"message":"failed first"}}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_completed_later","status":"completed","output":[{"id":"msg_later","type":"message"}]}}`,
		"",
	}, "\n")

	for _, tc := range []struct {
		name        string
		passthrough bool
	}{
		{name: "standard"},
		{name: "passthrough", passthrough: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, c, _, _, cache, requestBody := newOpenAIPassthroughLocalCompactionWindowTest(t, `{}`, "application/json")
			account := openAIPassthroughCompactWindowTestAccount(c)
			authorizeOpenAIForwardFixture(svc, account)
			_, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, requestBody, "oauth-token")
			require.NoError(t, err)
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}}
			if tc.passthrough {
				_, err = svc.handlePassthroughSSEToJSON(context.Background(), resp, c, account, []byte(upstreamSSE), "gpt-5.1-codex", "gpt-5.1-codex")
			} else {
				_, err = svc.handleSSEToJSON(resp, c, account, []byte(upstreamSSE), "gpt-5.1-codex", "gpt-5.1-codex")
			}
			require.NoError(t, err)
			require.Equal(t, 0, cache.commitCalls)
		})
	}
}

func TestOpenAIGatewayService_LocalResponsesJSONCommitsWithoutCompactionItem(t *testing.T) {
	responseBody := `{"id":"resp_local_json","status":"completed","output":[{"id":"msg_local_json","type":"message"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`

	for _, tc := range []struct {
		name        string
		passthrough bool
	}{
		{name: "standard"},
		{name: "passthrough", passthrough: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, c, _, _, cache, requestBody := newOpenAIPassthroughLocalCompactionWindowTest(t, `{}`, "application/json")
			account := openAIPassthroughCompactWindowTestAccount(c)
			authorizeOpenAIForwardFixture(svc, account)
			_, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, requestBody, "oauth-token")
			require.NoError(t, err)
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(responseBody)),
			}
			if tc.passthrough {
				_, err = svc.handleNonStreamingResponsePassthrough(context.Background(), resp, c, account, "gpt-5.1-codex", "gpt-5.1-codex")
			} else {
				_, err = svc.handleNonStreamingResponse(context.Background(), resp, c, account, "gpt-5.1-codex", "gpt-5.1-codex")
			}
			require.NoError(t, err)
			require.Equal(t, 1, cache.commitCalls)
		})
	}
}

func TestCommitDeliveredOpenAIPassthroughCompactWindowSurvivesPostDeliveryCancellation(t *testing.T) {
	cache := &passthroughCompactWindowCache{}
	svc := &OpenAIGatewayService{cache: cache}
	account := &Account{ID: 123, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", nil).WithContext(requestCtx)
	threadID := "01989f44-7c00-7000-8000-000000000201"
	contextWindowID := "01989f44-7c00-7000-8000-000000000202"
	state := openAIPassthroughCompactWindowContext{
		mappingKey: strings.Repeat("a", 64),
		expected: OpenAICodexWindowSnapshot{
			ThreadID:        threadID,
			ContextWindowID: contextWindowID,
		},
		digest: strings.Repeat("b", 64),
		plan: OpenAIOAuthIdentityPlan{
			TurnIdentityRequested: true,
			TurnIdentityEnabled:   true,
			TurnIdentity:          OpenAICodexTurnIdentity{SessionID: threadID, ThreadID: threadID, Relation: OpenAICodexTurnRelationRoot},
			Window:                OpenAICodexWindowSnapshot{ThreadID: threadID, ContextWindowID: contextWindowID},
			WireProfile:           finalizedCodexCompactionTestProfile(CodexCompactionModeLegacy),
		},
	}
	c.Set(openAIPassthroughCompactWindowContextKey, state)
	delivery := openAIJSONCompactionDelivery([]byte(`{"status":"completed","output":[{"id":"cmp_cancel_race","type":"compaction"}]}`))
	cancelRequest()
	workCtx, cancelWork := context.WithCancel(context.Background())
	cancelWork()

	svc.commitDeliveredOpenAIPassthroughCompactWindow(workCtx, c, account, &http.Response{StatusCode: http.StatusOK}, &delivery, "")
	require.Equal(t, 1, cache.commitCalls)
	require.Equal(t, uint64(1), cache.lastResult.Snapshot.Number)
	require.Equal(t, cache.lastProposedContextWindowID, cache.lastResult.Snapshot.ContextWindowID)
	require.NotEqual(t, contextWindowID, cache.lastResult.Snapshot.ContextWindowID)
}

func TestOpenAIGatewayService_OAuthPassthrough_CompactSSEToJSONCommitsWindow(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.done","item":{"id":"cmp_sse_json","type":"compaction","encrypted_content":"blob"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_sse_json","status":"completed","output":[{"id":"cmp_sse_json","type":"compaction","encrypted_content":"blob"}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		"",
	}, "\n")
	svc, c, _, upstream, cache, body := newOpenAIPassthroughCompactWindowTest(t, upstreamSSE, "text/event-stream")

	result, err := svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 1, cache.commitCalls)
	require.Equal(t, uint64(1), cache.lastResult.Snapshot.Number)
	requireOpenAICodexContextWindowRotation(t, upstream.lastReq.Header.Get(openAIWSTurnMetadataHeader), cache.lastResult.Snapshot)
}

func TestOpenAIGatewayService_OAuthPassthrough_LegacyCompactSSEToJSONCommitsAddedOnlyItem(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"cmp_added_only","type":"compaction","encrypted_content":"blob"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_added_only","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		"",
	}, "\n")
	svc, c, rec, _, cache, body := newOpenAIPassthroughCompactWindowTest(t, upstreamSSE, "text/event-stream")

	result, err := svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 1, cache.commitCalls)
	require.Equal(t, uint64(1), cache.lastResult.Snapshot.Number)
	require.Equal(t, "cmp_added_only", gjson.GetBytes(rec.Body.Bytes(), "output.0.id").String())
	require.Equal(t, "compaction", gjson.GetBytes(rec.Body.Bytes(), "output.0.type").String())
}

func TestOpenAIGatewayService_OAuthPassthrough_CompactSSEToJSONDoesNotCommitMultipleDistinctRawItems(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.done","item":{"id":"cmp_distinct_a","type":"compaction","encrypted_content":"a"}}`,
		"",
		`data: {"type":"response.output_item.done","item":{"id":"cmp_distinct_b","type":"compaction","encrypted_content":"b"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_distinct","status":"completed","output":[{"id":"msg_distinct","type":"message","role":"assistant","content":[]}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		"",
	}, "\n")
	svc, c, rec, _, cache, body := newOpenAIPassthroughCompactWindowTest(t, upstreamSSE, "text/event-stream")

	result, err := svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Zero(t, cache.commitCalls)
	require.Len(t, gjson.GetBytes(rec.Body.Bytes(), "output").Array(), 1)
	require.Equal(t, "message", gjson.GetBytes(rec.Body.Bytes(), "output.0.type").String())
}

func TestOpenAIGatewayService_OAuthPassthrough_CompactSSEToJSONRejectsDuplicateDistinctDoneWithSingleDeliveredItem(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.done","item":{"id":"cmp_done_a","type":"compaction","encrypted_content":"a"}}`,
		"",
		`data: {"type":"response.output_item.done","item":{"id":"cmp_done_b","type":"compaction","encrypted_content":"b"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_done_duplicate","status":"completed","output":[{"id":"cmp_done_a","type":"compaction","encrypted_content":"a"}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		"",
	}, "\n")
	svc, c, rec, _, cache, body := newOpenAIPassthroughCompactWindowTest(t, upstreamSSE, "text/event-stream")

	result, err := svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Zero(t, cache.commitCalls)
	require.Equal(t, "cmp_done_a", gjson.GetBytes(rec.Body.Bytes(), "output.0.id").String(),
		"the downstream JSON remains authoritative even though raw done multiplicity blocks commit")
}

func TestOpenAIJSONCompactionDeliveryFromSSERetainsSameIDDoneMultiplicity(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.done","item":{"id":"cmp_done_replayed","type":"compaction","encrypted_content":"blob"}}`,
		"",
		`data: {"type":"response.output_item.done","item":{"id":"cmp_done_replayed","type":"compaction","encrypted_content":"blob"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_done_replayed","status":"completed","output":[{"id":"cmp_done_replayed","type":"compaction","encrypted_content":"blob"}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		"",
	}, "\n")
	deliveredBody := []byte(`{"id":"resp_done_replayed","status":"completed","output":[{"id":"cmp_done_replayed","type":"compaction","encrypted_content":"blob"}]}`)

	delivery := openAIJSONCompactionDeliveryFromSSE(upstreamSSE, deliveredBody, "response.completed")
	require.Equal(t, 2, delivery.remoteV2CompactionDoneCount)
	require.False(t, delivery.ValidForMode(CodexCompactionModeRemoteV2))
	require.True(t, delivery.ValidForMode(CodexCompactionModeLegacy),
		"legacy compatibility still reasons about one distinct delivered item")
}

func TestOpenAIGatewayService_OAuthPassthrough_NativeCompactionTrueSSECommitsFromSingleDoneAndCompleted(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.done","item":{"id":"cmp_stream","type":"compaction","encrypted_content":"blob"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_stream","status":"completed","output":[{"id":"cmp_terminal_other","type":"compaction","encrypted_content":"terminal"}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	svc, c, _, upstream, cache, body := newOpenAIPassthroughCompactWindowTest(t, upstreamSSE, "text/event-stream")
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set(openAIWSTurnMetadataHeader, `{"request_kind":"compaction","session_id":"01989f44-7c00-7000-8000-000000000111","thread_id":"01989f44-7c00-7000-8000-000000000111","turn_id":"01989f44-7c00-7000-8000-000000000112","turn_started_at_unix_ms":1}`)
	MarkOpenAINativeCompactionV2(c)

	_, err := svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
	require.NoError(t, err)
	require.Equal(t, 1, cache.commitCalls)
	require.Equal(t, uint64(1), cache.lastResult.Snapshot.Number)
	require.Contains(t, strings.TrimSpace(c.Request.Header.Get(openAIWSTurnMetadataHeader)), `"request_kind":"compaction"`)
	metadata := gjson.Parse(upstream.lastReq.Header.Get(openAIWSTurnMetadataHeader))
	require.Equal(t, metadata.Get("thread_id").String()+":0", metadata.Get("window_id").String())
	requireOpenAICodexContextWindowRotation(t, metadata.Raw, cache.lastResult.Snapshot)
}

func TestOpenAIGatewayService_OAuthPassthrough_NativeCompactionTrueSSERequiresFlushedTerminalFrame(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.done","item":{"id":"cmp_remote_frame","type":"compaction","encrypted_content":"blob"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_remote_frame","status":"completed","output":[{"id":"cmp_remote_frame","type":"compaction","encrypted_content":"blob"}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		"",
	}, "\n")
	svc, c, _, _, cache, body := newOpenAIPassthroughCompactWindowTest(t, upstreamSSE, "text/event-stream")
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set(openAIWSTurnMetadataHeader, `{"request_kind":"compaction","session_id":"01989f44-7c00-7000-8000-000000000131","thread_id":"01989f44-7c00-7000-8000-000000000131","turn_id":"01989f44-7c00-7000-8000-000000000132","turn_started_at_unix_ms":1}`)
	MarkOpenAINativeCompactionV2(c)
	// The compaction item frame is fully delivered (writes 1-2). The terminal
	// data line is delivered (write 3), but its frame delimiter fails (write 4).
	c.Writer = &failingGinWriter{ResponseWriter: c.Writer, failAfter: 3}

	_, _ = svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
	require.Zero(t, cache.commitCalls)
}

func TestOpenAIGatewayService_OAuthPassthrough_NativeCompactionTrueSSERejectsSameIDDuplicateDone(t *testing.T) {
	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.done","item":{"id":"cmp_stream_replayed","type":"compaction","encrypted_content":"blob"}}`,
		"",
		`data: {"type":"response.output_item.done","item":{"id":"cmp_stream_replayed","type":"compaction","encrypted_content":"blob"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_stream_replayed","status":"completed","output":[{"id":"cmp_stream_replayed","type":"compaction","encrypted_content":"blob"}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	svc, c, _, _, cache, body := newOpenAIPassthroughCompactWindowTest(t, upstreamSSE, "text/event-stream")
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set(openAIWSTurnMetadataHeader, `{"request_kind":"compaction","session_id":"01989f44-7c00-7000-8000-000000000141","thread_id":"01989f44-7c00-7000-8000-000000000141","turn_id":"01989f44-7c00-7000-8000-000000000142","turn_started_at_unix_ms":1}`)
	MarkOpenAINativeCompactionV2(c)

	_, err := svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
	require.NoError(t, err)
	require.Zero(t, cache.commitCalls)
}

func TestOpenAIGatewayService_OAuthPassthrough_NativeCompactionTrueSSERequiresDoneAndCompleted(t *testing.T) {
	tests := []struct {
		name         string
		upstreamBody string
		bodyContains string
	}{
		{
			name: "added only",
			upstreamBody: strings.Join([]string{
				`data: {"type":"response.output_item.added","item":{"id":"cmp_stream_added","type":"compaction","encrypted_content":"blob"}}`, "",
				`data: {"type":"response.completed","response":{"id":"resp_stream_added","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`, "",
				"data: [DONE]", "",
			}, "\n"),
			bodyContains: `"id":"cmp_stream_added"`,
		},
		{
			name: "terminal output only",
			upstreamBody: strings.Join([]string{
				`data: {"type":"response.completed","response":{"id":"resp_stream_terminal","status":"completed","output":[{"id":"cmp_stream_terminal","type":"compaction","encrypted_content":"blob"}],"usage":{"input_tokens":1,"output_tokens":1}}}`, "",
				"data: [DONE]", "",
			}, "\n"),
			bodyContains: `"id":"cmp_stream_terminal"`,
		},
		{
			name: "response done",
			upstreamBody: strings.Join([]string{
				`data: {"type":"response.output_item.done","item":{"id":"cmp_stream_done","type":"compaction","encrypted_content":"blob"}}`, "",
				`data: {"type":"response.done","response":{"id":"resp_stream_done","status":"done","output":[{"id":"cmp_stream_done","type":"compaction","encrypted_content":"blob"}],"usage":{"input_tokens":1,"output_tokens":1}}}`, "",
				"data: [DONE]", "",
			}, "\n"),
			bodyContains: `"type":"response.done"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, c, rec, upstream, cache, body := newOpenAIPassthroughCompactWindowTest(t, tt.upstreamBody, "text/event-stream")
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Header.Set(openAIWSTurnMetadataHeader, `{"request_kind":"compaction","session_id":"01989f44-7c00-7000-8000-000000000121","thread_id":"01989f44-7c00-7000-8000-000000000121","turn_id":"01989f44-7c00-7000-8000-000000000122","turn_started_at_unix_ms":1}`)
			MarkOpenAINativeCompactionV2(c)

			_, err := svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
			require.NoError(t, err)
			require.Contains(t, rec.Body.String(), tt.bodyContains)
			require.Zero(t, cache.commitCalls)
			metadata := gjson.Parse(upstream.lastReq.Header.Get(openAIWSTurnMetadataHeader))
			contextPlan, ok := OpenAIOAuthIdentityPlanFromContext(c)
			require.True(t, ok)
			require.Zero(t, contextPlan.Window.Number)
			require.Equal(t, metadata.Get("context_window_id").String(), contextPlan.Window.ContextWindowID)
		})
	}
}

func TestOpenAIGatewayService_OAuthPassthrough_NativeCompactionJSONWithoutDoneDoesNotCommit(t *testing.T) {
	svc, c, rec, upstream, cache, body := newOpenAIPassthroughCompactWindowTest(t,
		`{"id":"resp_native_json","status":"completed","output":[{"id":"cmp_native_json","type":"compaction","encrypted_content":"blob"}],"usage":{"input_tokens":1,"output_tokens":1}}`,
		"application/json",
	)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set(openAIWSTurnMetadataHeader, `{"request_kind":"compaction","session_id":"01989f44-7c00-7000-8000-000000000151","thread_id":"01989f44-7c00-7000-8000-000000000151","turn_id":"01989f44-7c00-7000-8000-000000000152","turn_started_at_unix_ms":1}`)
	MarkOpenAINativeCompactionV2(c)

	account := openAIPassthroughCompactWindowTestAccount(c)
	authorizeOpenAIForwardFixture(svc, account)
	upstreamReq, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, body, "oauth-token")
	require.NoError(t, err)
	result, err := svc.handleNonStreamingResponsePassthrough(
		context.Background(), upstream.resp, c, account, "gpt-5.1-codex", "gpt-5.1-codex",
	)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Contains(t, rec.Body.String(), `"id":"cmp_native_json"`)
	require.Zero(t, cache.commitCalls)
	metadata := gjson.Parse(upstreamReq.Header.Get(openAIWSTurnMetadataHeader))
	contextPlan, ok := OpenAIOAuthIdentityPlanFromContext(c)
	require.True(t, ok)
	require.Zero(t, contextPlan.Window.Number)
	require.Equal(t, metadata.Get("context_window_id").String(), contextPlan.Window.ContextWindowID)
}

func TestOpenAIGatewayService_OAuthPassthrough_CompactDoesNotCommitFailedOrAmbiguousOrDisconnected(t *testing.T) {
	tests := []struct {
		name        string
		body        string
		contentType string
		statusCode  int
		disconnect  bool
		cancel      bool
	}{
		{
			name:        "failed",
			contentType: "application/json",
			body:        `{"id":"resp_failed","status":"failed","output":[{"id":"cmp_1","type":"compaction"}]}`,
		},
		{
			name:        "zero items",
			contentType: "application/json",
			body:        `{"id":"resp_empty","status":"completed","output":[]}`,
		},
		{
			name:        "two items",
			contentType: "application/json",
			body:        `{"id":"resp_two","status":"completed","output":[{"id":"cmp_1","type":"compaction"},{"id":"cmp_2","type":"compaction"}]}`,
		},
		{
			name:        "stream disconnect before terminal",
			contentType: "text/event-stream",
			body: strings.Join([]string{
				`data: {"type":"response.output_item.done","item":{"id":"cmp_1","type":"compaction"}}`,
				"",
			}, "\n"),
			disconnect: true,
		},
		{
			name:        "successful JSON body write fails",
			contentType: "application/json",
			body:        `{"id":"resp_disconnected","status":"completed","output":[{"id":"cmp_1","type":"compaction"}]}`,
			disconnect:  true,
		},
		{
			name:        "non 2xx successful payload",
			contentType: "application/json",
			body:        `{"id":"resp_redirect","status":"completed","output":[{"id":"cmp_1","type":"compaction"}],"usage":{"input_tokens":1,"output_tokens":1}}`,
			statusCode:  http.StatusTemporaryRedirect,
		},
		{
			name:        "abandoned request",
			contentType: "application/json",
			body:        `{"id":"resp_abandoned","status":"completed","output":[{"id":"cmp_1","type":"compaction"}]}`,
			cancel:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, c, _, upstream, cache, body := newOpenAIPassthroughCompactWindowTest(t, tt.body, tt.contentType)
			if tt.statusCode != 0 {
				upstream.resp.StatusCode = tt.statusCode
			}
			if tt.disconnect {
				c.Writer = &failingGinWriter{ResponseWriter: c.Writer, failAfter: 0}
			}
			ctx := context.Background()
			if tt.cancel {
				reqCtx, cancel := context.WithCancel(context.Background())
				c.Request = c.Request.WithContext(reqCtx)
				cancel()
				ctx = reqCtx
			}
			_, _ = svc.Forward(ctx, c, openAIPassthroughCompactWindowTestAccount(c), body)
			require.Equal(t, 0, cache.commitCalls)
			if plan, ok := OpenAIOAuthIdentityPlanFromContext(c); ok && plan.Window.ContextWindowID != "" {
				requestContextWindowID := gjson.Get(upstream.lastReq.Header.Get(openAIWSTurnMetadataHeader), "context_window_id").String()
				require.Equal(t, requestContextWindowID, plan.Window.ContextWindowID)
			}
		})
	}
}

func TestOpenAIGatewayService_OAuthCompactNormalHandlerRequires2xxDeliveredBody(t *testing.T) {
	for _, tt := range []struct {
		name         string
		statusCode   int
		failWrite    bool
		clientStream bool
		expectCommit int
	}{
		{name: "delivered success", statusCode: http.StatusOK, expectCommit: 1},
		{name: "legacy JSON to SSE bridge delivered success", statusCode: http.StatusOK, clientStream: true, expectCommit: 1},
		{name: "body write fails", statusCode: http.StatusOK, failWrite: true},
		{name: "redirect is not success", statusCode: http.StatusTemporaryRedirect},
	} {
		t.Run(tt.name, func(t *testing.T) {
			svc, c, _, _, cache, requestBody := newOpenAIPassthroughCompactWindowTest(t, `{}`, "application/json")
			account := openAIPassthroughCompactWindowTestAccount(c)
			authorizeOpenAIForwardFixture(svc, account)
			upstreamReq, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, requestBody, "oauth-token")
			require.NoError(t, err)
			if tt.clientStream {
				MarkOpenAICompactClientStream(c)
			}
			if tt.failWrite {
				c.Writer = &failingGinWriter{ResponseWriter: c.Writer, failAfter: 0}
			}

			resp := &http.Response{
				StatusCode: tt.statusCode,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(
					`{"id":"resp_compact","status":"completed","output":[{"id":"cmp_1","type":"compaction"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`,
				)),
			}
			_, _ = svc.handleNonStreamingResponse(context.Background(), resp, c, account, "gpt-5.1-codex", "gpt-5.1-codex")
			require.Equal(t, tt.expectCommit, cache.commitCalls)
			if tt.expectCommit == 1 {
				requireOpenAICodexContextWindowRotation(t, upstreamReq.Header.Get(openAIWSTurnMetadataHeader), cache.lastResult.Snapshot)
			}
		})
	}
}

func TestOpenAIGatewayService_OAuthCompactNormalStreamingHandlerRotatesContextWindowAfterDeliveredSSE(t *testing.T) {
	svc, c, _, _, cache, requestBody := newOpenAIPassthroughCompactWindowTest(t, `{}`, "application/json")
	account := openAIPassthroughCompactWindowTestAccount(c)
	authorizeOpenAIForwardFixture(svc, account)
	upstreamReq, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, requestBody, "oauth-token")
	require.NoError(t, err)

	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.done","item":{"id":"cmp_normal_sse","type":"compaction","encrypted_content":"blob"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_normal_sse","status":"completed","output":[{"id":"cmp_normal_sse","type":"compaction","encrypted_content":"blob"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
	}

	result, err := svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "gpt-5.1-codex", "gpt-5.1-codex")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 1, cache.commitCalls)
	requireOpenAICodexContextWindowRotation(t, upstreamReq.Header.Get(openAIWSTurnMetadataHeader), cache.lastResult.Snapshot)
}

func TestOpenAIGatewayService_OAuthLegacyCompactNormalStreamingHandlerCommitsAddedOnlyCompaction(t *testing.T) {
	svc, c, rec, _, cache, requestBody := newOpenAIPassthroughCompactWindowTest(t, `{}`, "application/json")
	account := openAIPassthroughCompactWindowTestAccount(c)
	authorizeOpenAIForwardFixture(svc, account)
	upstreamReq, err := svc.buildUpstreamRequestOpenAIPassthrough(context.Background(), c, account, requestBody, "oauth-token")
	require.NoError(t, err)

	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_item.added","item":{"id":"cmp_normal_added","type":"compaction","encrypted_content":"blob"}}`,
		"",
		`data: {"type":"response.completed","response":{"id":"resp_normal_added","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
	}

	result, err := svc.handleStreamingResponse(context.Background(), resp, c, account, time.Now(), "gpt-5.1-codex", "gpt-5.1-codex")
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Contains(t, rec.Body.String(), `"id":"cmp_normal_added"`)
	require.Contains(t, rec.Body.String(), `"type":"response.completed"`)
	require.Equal(t, 1, cache.commitCalls)
	require.Equal(t, uint64(1), cache.lastResult.Snapshot.Number)
	requireOpenAICodexContextWindowRotation(t, upstreamReq.Header.Get(openAIWSTurnMetadataHeader), cache.lastResult.Snapshot)
	committedPlan, ok := OpenAIOAuthIdentityPlanFromContext(c)
	require.True(t, ok)
	require.Equal(t, cache.lastResult.Snapshot, committedPlan.Window)
}

func TestOpenAIGatewayService_OAuthPassthrough_CompactStoreFailureKeepsSuccessResponse(t *testing.T) {
	svc, c, rec, upstream, cache, body := newOpenAIPassthroughCompactWindowTest(t,
		`{"id":"resp_compact","status":"completed","output":[{"id":"cmp_1","type":"compaction","encrypted_content":"blob"}],"usage":{"input_tokens":1,"output_tokens":1}}`,
		"application/json",
	)
	cache.commitErr = errors.New("redis unavailable")

	result, err := svc.Forward(context.Background(), c, openAIPassthroughCompactWindowTestAccount(c), body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 1, cache.commitCalls)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), `"id":"resp_compact"`)
	state, ok := openAIPassthroughCompactWindowFromContext(c)
	require.True(t, ok)
	requestContextWindowID := gjson.Get(upstream.lastReq.Header.Get(openAIWSTurnMetadataHeader), "context_window_id").String()
	require.Equal(t, requestContextWindowID, state.plan.Window.ContextWindowID)
	require.NotEqual(t, cache.lastProposedContextWindowID, state.plan.Window.ContextWindowID)
}

func TestOpenAIGatewayService_OAuthPassthrough_UpstreamRequestIgnoresClientCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqCtx, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil)).WithContext(reqCtx)
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	cancel()

	originalBody := []byte(`{"model":"gpt-5.2","stream":true,"store":true,"instructions":"local-test-instructions","input":[{"type":"text","text":"hi"}]}`)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_passthrough_ctx"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`data: {"type":"response.completed","response":{"usage":{"input_tokens":2,"output_tokens":1}}}`,
			"",
			"data: [DONE]",
			"",
		}, "\n"))),
	}}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true, "openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeOff},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(reqCtx, c, account, originalBody)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, upstream.lastReq)
	require.NoError(t, upstream.lastReq.Context().Err())
}

func TestOpenAIGatewayService_OAuthPassthrough_CodexMissingInstructionsGetsDefault(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			path := "/v1/responses"
			responseBody := strings.Join([]string{
				`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
				"", "data: [DONE]", "",
			}, "\n")
			responseContentType := "text/event-stream"
			if !stream {
				path = "/v1/responses/compact"
				responseBody = `{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`
				responseContentType = "application/json"
			}
			c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(nil))
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.98.0")

			originalBody := []byte(fmt.Sprintf(`{"model":"gpt-5.1-codex-max","stream":%t,"store":true,"input":[{"type":"text","text":"hi"}]}`, stream))
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{responseContentType}, "x-request-id": []string{"rid"}},
				Body:       io.NopCloser(strings.NewReader(responseBody)),
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := &Account{
				ID: 123, Name: "acc", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
				Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
				Extra:       map[string]any{"openai_passthrough": true, "openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeOff},
				Status:      StatusActive, Schedulable: true, RateMultiplier: f64p(1),
			}

			authorizeOpenAIForwardFixture(svc, account)
			result, err := svc.Forward(context.Background(), c, account, originalBody)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, upstream.lastReq)
			sentBody := upstream.decodedBody(t, 0)
			if stream {
				require.True(t, gjson.GetBytes(sentBody, "stream").Bool())
			} else {
				require.False(t, gjson.GetBytes(sentBody, "stream").Exists())
			}
			require.Equal(t, defaultCodexSynthInstructions("gpt-5.1-codex-max"), gjson.GetBytes(sentBody, "instructions").String())
		})
	}
}

func TestOpenAIGatewayService_Forward_MissingInstructionsUsesMappedModelTemplate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.98.0")

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_mapped_astra"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
			"", "data: [DONE]", "",
		}, "\n"))),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID: 123, Name: "acc", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc",
			"model_mapping":      map[string]any{"astra-public": "gpt-6-astra"},
		},
		Extra: map[string]any{
			"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeOff,
		},
		Status: StatusActive, Schedulable: true, RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"astra-public","stream":true,"store":true,"input":[{"type":"text","text":"hi"}]}`))
	require.NoError(t, err)
	require.NotNil(t, result)
	sentBody := upstream.decodedBody(t, 0)
	require.Equal(t, "gpt-6-astra", gjson.GetBytes(sentBody, "model").String())
	require.Equal(t, defaultCodexSynthInstructions("gpt-6-astra"), gjson.GetBytes(sentBody, "instructions").String())
}

func TestOpenAIGatewayService_Forward_PreservesPythonToolsWithMissingInstructionsFallback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeAPIKey} {
		for _, passthrough := range []bool{false, true} {
			for _, explicitInstructions := range []bool{false, true} {
				t.Run(fmt.Sprintf("type=%s/passthrough=%t/instructions=%t", accountType, passthrough, explicitInstructions), func(t *testing.T) {
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					body := []byte(`{"model":"gpt-5.5","stream":true,"tools":[{"type":"function","name":"python","parameters":{"type":"object","properties":{}}},{"type":"function","name":"python_exec","parameters":{"type":"object","properties":{}}}],"tool_choice":{"type":"function","name":"python"},"input":[{"type":"function_call","call_id":"call_python","name":"python","arguments":"{}"},{"type":"function_call_output","call_id":"call_python","output":"done"},{"role":"user","content":"hello"}]}`)
					if explicitInstructions {
						body, _ = sjson.SetBytes(body, "instructions", "Keep the caller's python tool name.")
					}
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
					c.Request.Header.Set("User-Agent", "codex_cli_rs/0.98.0")
					upstream := &httpUpstreamRecorder{resp: &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
						Body: io.NopCloser(strings.NewReader(strings.Join([]string{
							`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_new","call_id":"call_new","name":"python","arguments":""}}`,
							"",
							`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_new","call_id":"call_new","name":"python","arguments":"{}"}}`,
							"",
							`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"function_call","id":"fc_new","call_id":"call_new","name":"python","arguments":"{}"}],"usage":{"input_tokens":1,"output_tokens":1}}}`,
							"", "data: [DONE]", "",
						}, "\n"))),
					}}
					svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
					account := &Account{
						ID: 123, Name: "mock", Platform: PlatformOpenAI, Type: accountType, Concurrency: 1,
						Credentials: map[string]any{"access_token": "oauth-token", "api_key": "api-key", "chatgpt_account_id": "chatgpt-acc"},
						Extra: map[string]any{
							"openai_passthrough": passthrough, "openai_responses_supported": true,
							"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeOff,
						},
						Status: StatusActive, Schedulable: true, RateMultiplier: f64p(1),
					}
					authorizeOpenAIForwardFixture(svc, account)
					result, err := svc.Forward(context.Background(), c, account, body)
					require.NoError(t, err)
					require.NotNil(t, result)
					require.NotNil(t, upstream.lastReq)
					sentBody := upstream.decodedBody(t, 0)
					require.Equal(t, "python", gjson.GetBytes(sentBody, "tools.0.name").String())
					require.Equal(t, "python_exec", gjson.GetBytes(sentBody, "tools.1.name").String())
					require.Equal(t, "python", gjson.GetBytes(sentBody, "tool_choice.name").String())
					require.Equal(t, "python", gjson.GetBytes(sentBody, "input.0.name").String())
					if explicitInstructions {
						require.Equal(t, "Keep the caller's python tool name.", gjson.GetBytes(sentBody, "instructions").String())
					} else {
						require.Equal(t, defaultCodexSynthInstructions("gpt-5.5"), gjson.GetBytes(sentBody, "instructions").String())
					}
					require.Contains(t, rec.Body.String(), `"name":"python"`)
					require.NotContains(t, rec.Body.String(), `"name":"python_exec"`)
				})
			}
		}
	}
}

func TestOpenAIGatewayService_CompatBridgesPreservePythonToolNames(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, accountType := range []string{AccountTypeOAuth, AccountTypeAPIKey} {
		for _, bridge := range []string{"chat", "messages"} {
			t.Run(accountType+"/"+bridge, func(t *testing.T) {
				body := []byte(`{"model":"gpt-5.4","stream":false,"messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"python","parameters":{"type":"object","properties":{}}}},{"type":"function","function":{"name":"python_exec","parameters":{"type":"object","properties":{}}}}]}`)
				path := "/v1/chat/completions"
				if bridge == "messages" {
					body = []byte(`{"model":"gpt-5.4","stream":false,"max_tokens":32,"messages":[{"role":"user","content":"hello"}],"tools":[{"name":"python","input_schema":{"type":"object","properties":{}}},{"name":"python_exec","input_schema":{"type":"object","properties":{}}}]}`)
					path = "/v1/messages"
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
				upstream := &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusBadRequest,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"mock upstream stop"}}`)),
				}}
				svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
				account := &Account{
					ID: 123, Platform: PlatformOpenAI, Type: accountType, Concurrency: 1,
					Credentials: map[string]any{"access_token": "oauth-token", "api_key": "api-key"},
					Extra:       map[string]any{"openai_responses_supported": true},
				}
				var err error
				if bridge == "messages" {
					authorizeOpenAIForwardFixture(svc, account)
					_, err = svc.ForwardAsAnthropic(context.Background(), c, account, body, "", "gpt-5.4")
				} else {
					authorizeOpenAIForwardFixture(svc, account)
					_, err = svc.ForwardAsChatCompletions(context.Background(), c, account, body, "", "gpt-5.4")
				}
				require.Error(t, err)
				require.NotNil(t, upstream.lastReq, "request must reach the mocked upstream without a name-collision rejection")
				sentBody := upstream.decodedBody(t, 0)
				require.Equal(t, "python", gjson.GetBytes(sentBody, "tools.0.name").String())
				require.Equal(t, "python_exec", gjson.GetBytes(sentBody, "tools.1.name").String())
				require.Equal(t, defaultCodexSynthInstructions("gpt-5.4"), gjson.GetBytes(sentBody, "instructions").String())
			})
		}
	}
}

func TestOpenAIGatewayService_OAuthPassthrough_DisabledUsesLegacyTransform(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")

	// store=true + stream=false should be forced to store=false + stream=true by applyCodexOAuthTransform (OAuth legacy path)
	inputBody := []byte(`{"model":"gpt-5.2","stream":false,"store":true,"input":[{"type":"text","text":"hi"}]}`)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}
	upstream := &httpUpstreamRecorder{resp: resp}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}

	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": false},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, inputBody)
	require.NoError(t, err)

	// legacy path rewrites request body (not byte-equal)
	sentBody := upstream.decodedBody(t, 0)
	require.NotEqual(t, inputBody, sentBody)
	require.Contains(t, string(sentBody), `"store":false`)
	require.Contains(t, string(sentBody), `"stream":true`)
}

func TestOpenAIGatewayService_OAuthLegacy_GroupForceOpenAIFastInjectsMissingTier(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	inputBody := []byte(`{"model":"gpt-5.6-sol","stream":false,"input":[{"type":"text","text":"hi"}]}`)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_group_fast_legacy"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}}
	svc := newOpenAIGatewayServiceWithSettings(t, DefaultOpenAIFastPolicySettings())
	svc.cfg = &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}}
	svc.httpUpstream = upstream
	account := &Account{
		ID: 123, Name: "acc", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:       map[string]any{"openai_passthrough": false, "openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeOff},
		Status:      StatusActive, Schedulable: true, RateMultiplier: f64p(1),
	}
	ctx := context.WithValue(context.Background(), ctxkey.Group, &Group{
		ID: 7, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, ForceOpenAIFast: true,
	})

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(ctx, c, account, inputBody)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, OpenAIFastTierPriority, gjson.GetBytes(upstream.decodedBody(t, 0), "service_tier").String())
	require.NotNil(t, result.ServiceTier)
	require.Equal(t, OpenAIFastTierPriority, *result.ServiceTier)
}

func TestOpenAIGatewayService_OAuthLegacy_GroupForceStillHonorsGlobalFilter(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	inputBody := []byte(`{"model":"gpt-5.6-sol","stream":false,"input":[{"type":"text","text":"hi"}]}`)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_group_fast_filter"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}}
	svc := newOpenAIGatewayServiceWithSettings(t, openAIFastFilterPriorityPolicy())
	svc.cfg = &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}}
	svc.httpUpstream = upstream
	account := &Account{
		ID: 123, Name: "acc", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:       map[string]any{"openai_passthrough": false, "openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeOff},
		Status:      StatusActive, Schedulable: true, RateMultiplier: f64p(1),
	}
	ctx := context.WithValue(context.Background(), ctxkey.Group, &Group{
		ID: 7, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, ForceOpenAIFast: true,
	})

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(ctx, c, account, inputBody)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.False(t, gjson.GetBytes(upstream.decodedBody(t, 0), "service_tier").Exists())
	require.Nil(t, result.ServiceTier)
}

func TestOpenAIGatewayService_OAuthLegacy_UpstreamRequestIgnoresClientCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	reqCtx, cancel := context.WithCancel(context.Background())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil)).WithContext(reqCtx)
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	cancel()

	originalBody := []byte(`{"model":"gpt-5.2","stream":false,"store":true,"input":[{"type":"text","text":"hi"}]}`)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_legacy_ctx"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1}}}`,
			"",
			"data: [DONE]",
			"",
		}, "\n"))),
	}}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": false, "openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeOff},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(reqCtx, c, account, originalBody)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, upstream.lastReq)
	require.NoError(t, upstream.lastReq.Context().Err())
}

func TestOpenAIGatewayService_OAuthLegacy_CompositeCodexUAUsesCodexOriginator(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	// 复合 UA（前缀不是 codex_cli_rs），历史实现会误判为非 Codex 并走 opencode。
	c.Request.Header.Set("User-Agent", "Mozilla/5.0 codex_cli_rs/0.1.0")

	inputBody := []byte(`{"model":"gpt-5.2","stream":true,"store":false,"input":[{"type":"text","text":"hi"}]}`)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}
	upstream := &httpUpstreamRecorder{resp: resp}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}

	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": false},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, inputBody)
	require.NoError(t, err)
	require.NotNil(t, upstream.lastReq)
	// 浏览器型复合 UA 被替换为默认 Codex TUI UA，
	// originator 随最终 UA 配套（issue #3901）。
	require.Equal(t, openAIForwardFixtureUserAgent(t, account, "windows"), upstream.lastReq.Header.Get("User-Agent"))
	require.Equal(t, openai.CodexDefaultOriginator, upstream.lastReq.Header.Get("originator"))
	require.NotEqual(t, "opencode", upstream.lastReq.Header.Get("originator"))
}

func TestOpenAIGatewayService_OAuthPassthrough_ResponseHeadersAllowXCodex(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")

	originalBody := []byte(`{"model":"gpt-5.2","stream":true,"input":[{"type":"text","text":"hi"}]}`)

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("x-request-id", "rid")
	headers.Set("x-codex-primary-used-percent", "12")
	headers.Set("x-codex-secondary-used-percent", "34")
	headers.Set("x-codex-primary-window-minutes", "300")
	headers.Set("x-codex-secondary-window-minutes", "10080")
	headers.Set("x-codex-primary-reset-after-seconds", "1")

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     headers,
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`data: {"type":"response.output_text.delta","delta":"h"}`,
			"",
			`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"input_tokens_details":{"cached_tokens":0}}}}`,
			"",
			"data: [DONE]",
			"",
		}, "\n"))),
	}
	upstream := &httpUpstreamRecorder{resp: resp}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}

	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, originalBody)
	require.NoError(t, err)

	require.Equal(t, "12", rec.Header().Get("x-codex-primary-used-percent"))
	require.Equal(t, "34", rec.Header().Get("x-codex-secondary-used-percent"))
}

func TestOpenAIGatewayService_OAuthPassthrough_UpstreamErrorIncludesPassthroughFlag(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")

	originalBody := []byte(`{"model":"gpt-5.2","stream":false,"input":[{"type":"text","text":"hi"}]}`)

	resp := &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"bad"}}`)),
	}
	upstream := &httpUpstreamRecorder{resp: resp}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}

	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, originalBody)
	require.Error(t, err)
	require.True(t, c.Writer.Written(), "非 429/529 的 passthrough 错误应直接写回客户端")
	require.Equal(t, http.StatusBadRequest, rec.Code)

	// should append an upstream error event with passthrough=true
	v, ok := c.Get(OpsUpstreamErrorsKey)
	require.True(t, ok)
	arr, ok := v.([]*OpsUpstreamErrorEvent)
	require.True(t, ok)
	require.NotEmpty(t, arr)
	require.True(t, arr[len(arr)-1].Passthrough)
	require.Equal(t, "http_error", arr[len(arr)-1].Kind)
}

func TestOpenAIGatewayService_APIKeyPassthrough_RebuildsUpstreamErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name           string
		statusCode     int
		contentType    string
		responseBody   string
		retryAfter     string
		wantStatus     int
		wantMessage    string
		wantRetryAfter string
	}{
		{
			name:           "upstream forbidden is reported as gateway failure",
			statusCode:     http.StatusForbidden,
			contentType:    "text/html; charset=UTF-8",
			responseBody:   `<!DOCTYPE html><title>secret-upstream.example denied the request</title>`,
			retryAfter:     "17",
			wantStatus:     http.StatusBadGateway,
			wantMessage:    "Upstream access denied",
			wantRetryAfter: "17",
		},
		{
			name:         "upstream unauthorized is reported as gateway failure",
			statusCode:   http.StatusUnauthorized,
			contentType:  "application/json",
			responseBody: `{"error":{"message":"invalid secret-upstream.example token","type":"authentication_error","code":"invalid_api_key","param":"api_key"},"rate_limit":{"remaining":0}}`,
			wantStatus:   http.StatusBadGateway,
			wantMessage:  "Upstream authentication failed",
		},
		// 瞬时 5xx（500/502/503/504/520-524）对 API-key 账号已改走多账号
		// failover（见 APIKeyPassthrough_Transient5xxTriggersFailover），此处
		// 改用非瞬时 5xx 状态码，继续覆盖净化重建路径。
		{
			name:         "html 5xx",
			statusCode:   530,
			contentType:  "text/html; charset=UTF-8",
			responseBody: `<!DOCTYPE html><title>secret-upstream.example | 530: Origin DNS error</title>`,
			wantStatus:   530,
			wantMessage:  "Upstream service temporarily unavailable",
		},
		{
			name:         "structured 5xx",
			statusCode:   http.StatusNotImplemented,
			contentType:  "application/json",
			responseBody: `{"error":{"message":"secret-upstream.example internal failure"}}`,
			wantStatus:   http.StatusNotImplemented,
			wantMessage:  "Upstream service temporarily unavailable",
		},
		{
			name:         "unstructured 4xx",
			statusCode:   http.StatusBadRequest,
			contentType:  "text/plain",
			responseBody: `proxy secret-upstream.example rejected the request`,
			wantStatus:   http.StatusBadRequest,
			wantMessage:  "Upstream request failed",
		},
		{
			name:         "malicious valid json 4xx",
			statusCode:   http.StatusBadRequest,
			contentType:  "application/json",
			responseBody: `{"error":{"message":"secret-upstream.example invalid parameter","type":"invalid_request_error","code":"upstream_secret_code","param":"private_field","internal_token":"sk-upstream-secret"},"rate_limit":{"remaining":0,"reset":"internal-window"},"debug":{"admin":"root"},"redirect":"https://secret-upstream.example/admin"}`,
			retryAfter:   "not-a-valid-delay",
			wantStatus:   http.StatusBadRequest,
			wantMessage:  "Upstream request failed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")

			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: tt.statusCode,
				Header: http.Header{
					"Content-Type":                 []string{tt.contentType},
					"Location":                     []string{"https://secret-upstream.example/admin"},
					"Retry-After":                  []string{tt.retryAfter},
					"Server":                       []string{"secret-upstream-proxy"},
					"Set-Cookie":                   []string{"admin_token=secret"},
					"WWW-Authenticate":             []string{`Bearer realm="secret-upstream.example"`},
					"X-Admin-Debug":                []string{"internal-route=secret-upstream.example"},
					"X-Codex-Primary-Used-Percent": []string{"99"},
					"x-request-id":                 []string{"rid-sensitive-upstream"},
				},
				Body: io.NopCloser(strings.NewReader(tt.responseBody)),
			}}
			svc := &OpenAIGatewayService{
				cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
				httpUpstream: upstream,
			}
			account := &Account{
				ID:          124,
				Name:        "sensitive-upstream",
				Platform:    PlatformOpenAI,
				Type:        AccountTypeAPIKey,
				Concurrency: 1,
				Credentials: map[string]any{
					"api_key":  "sk-test",
					"base_url": "https://secret-upstream.example",
				},
				Extra:       map[string]any{"openai_passthrough": true},
				Status:      StatusActive,
				Schedulable: true,
			}
			requestBody := []byte(`{"model":"gpt-5.2","stream":false,"input":"hello"}`)

			authorizeOpenAIForwardFixture(svc, account)
			_, err := svc.Forward(context.Background(), c, account, requestBody)

			require.Error(t, err)
			require.Equal(t, tt.wantStatus, rec.Code)
			opsValue, ok := c.Get(OpsUpstreamErrorsKey)
			require.True(t, ok)
			opsEvents, ok := opsValue.([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.NotEmpty(t, opsEvents)
			require.Equal(t, tt.statusCode, opsEvents[len(opsEvents)-1].UpstreamStatusCode)
			require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
			require.Equal(t, tt.wantRetryAfter, rec.Header().Get("Retry-After"))
			for _, key := range []string{
				"Location",
				"Server",
				"Set-Cookie",
				"WWW-Authenticate",
				"X-Admin-Debug",
				"X-Codex-Primary-Used-Percent",
				"X-Request-Id",
			} {
				require.Empty(t, rec.Header().Values(key), "sensitive upstream header %s must be dropped", key)
			}
			require.Equal(t, "upstream_error", gjson.Get(rec.Body.String(), "error.type").String())
			require.Equal(t, tt.wantMessage, gjson.Get(rec.Body.String(), "error.message").String())
			require.False(t, gjson.Get(rec.Body.String(), "error.code").Exists())
			require.False(t, gjson.Get(rec.Body.String(), "error.param").Exists())
			require.False(t, gjson.Get(rec.Body.String(), "rate_limit").Exists())
			require.NotContains(t, rec.Body.String(), "secret-upstream.example")
			require.NotContains(t, rec.Body.String(), "sk-upstream-secret")
			require.NotContains(t, err.Error(), "secret-upstream.example")
		})
	}
}

func TestWriteOpenAIPassthroughErrorHeaders_StrictRetryAfter(t *testing.T) {
	now := time.Now().UTC()
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "positive delay seconds", raw: "17", want: true},
		{name: "fractional delay", raw: "1.5"},
		{name: "scientific notation", raw: "1e3"},
		{name: "explicit plus sign", raw: "+17"},
		{name: "zero", raw: "0"},
		{name: "negative delay", raw: "-1"},
		{name: "uint64 overflow", raw: "18446744073709551616"},
		{name: "future http date", raw: now.Add(time.Hour).Format(http.TimeFormat), want: true},
		{name: "past http date", raw: now.Add(-time.Hour).Format(http.TimeFormat)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dst := http.Header{"Retry-After": []string{"stale"}}
			writeOpenAIPassthroughErrorHeaders(dst, http.Header{"Retry-After": []string{tt.raw}})
			if tt.want {
				require.Equal(t, tt.raw, dst.Get("Retry-After"))
			} else {
				require.Empty(t, dst.Get("Retry-After"))
			}
		})
	}
}

func TestOpenAIGatewayService_APIKeyPassthrough_CompactErrorBeforeKeepaliveIsSingleJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", bytes.NewReader(nil))
	MarkOpenAICompactClientStream(c)
	stop := StartOpenAICompactSSEKeepalive(c, time.Hour)
	defer stop()

	svc := &OpenAIGatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"secret-upstream.example invalid request"}}`)),
		}},
	}
	account := &Account{
		ID: 125, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://secret-upstream.example"},
		Extra:       map[string]any{"openai_passthrough": true}, Status: StatusActive, Schedulable: true,
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.2","input":"hello"}`))

	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.True(t, gjson.Valid(rec.Body.String()))
	require.Equal(t, "upstream_error", gjson.Get(rec.Body.String(), "error.type").String())
	require.NotContains(t, rec.Body.String(), "event:")
	require.NotContains(t, rec.Body.String(), ": keepalive")
	require.NotContains(t, rec.Body.String(), "secret-upstream.example")
}

func TestOpenAIGatewayService_APIKeyPassthrough_CompactErrorAfterKeepaliveIsFailedSSE(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", bytes.NewReader(nil))
	MarkOpenAICompactClientStream(c)
	stop := StartOpenAICompactSSEKeepalive(c, keepaliveTestInterval)
	defer stop()
	waitForKeepaliveBeats()

	svc := &OpenAIGatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"secret-upstream.example invalid request"}}`)),
		}},
	}
	account := &Account{
		ID: 126, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://secret-upstream.example"},
		Extra:       map[string]any{"openai_passthrough": true}, Status: StatusActive, Schedulable: true,
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.2","input":"hello"}`))

	require.Error(t, err)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Result().Header.Get("Content-Type"), "text/event-stream")
	events := parseCompactBridgeSSE(t, stripKeepaliveComments(rec.Body.String()))
	require.Len(t, events, 1)
	require.Equal(t, "response.failed", events[0][0])
	require.Equal(t, "failed", gjson.Get(events[0][1], "response.status").String())
	require.Equal(t, "upstream_error", gjson.Get(events[0][1], "response.error.code").String())
	require.Equal(t, "Upstream request failed", gjson.Get(events[0][1], "response.error.message").String())
	require.NotContains(t, rec.Body.String(), "secret-upstream.example")
}

func TestOpenAIGatewayService_OpenAIPassthrough_RetryableStatusesTriggerFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	originalBody := []byte(`{"model":"gpt-5.2","stream":false,"instructions":"local-test-instructions","input":[{"type":"text","text":"hi"}]}`)

	newAccount := func(accountType string) *Account {
		account := &Account{
			ID:             123,
			Name:           "acc",
			Platform:       PlatformOpenAI,
			Type:           accountType,
			Concurrency:    1,
			Extra:          map[string]any{"openai_passthrough": true},
			Status:         StatusActive,
			Schedulable:    true,
			RateMultiplier: f64p(1),
		}
		switch accountType {
		case AccountTypeOAuth:
			account.Credentials = map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"}
		case AccountTypeAPIKey:
			account.Credentials = map[string]any{"api_key": "sk-test"}
		}
		return account
	}

	testCases := []struct {
		name           string
		accountType    string
		statusCode     int
		body           string
		expectFailover bool
		assertRepo     func(t *testing.T, repo *openAIPassthroughFailoverRepo, start time.Time)
	}{
		{
			name:        "oauth_429_rate_limit",
			accountType: AccountTypeOAuth,
			statusCode:  http.StatusTooManyRequests,
			body: func() string {
				resetAt := time.Now().Add(7 * 24 * time.Hour).Unix()
				return fmt.Sprintf(`{"error":{"message":"The usage limit has been reached","type":"usage_limit_reached","resets_at":%d}}`, resetAt)
			}(),
			expectFailover: true,
			assertRepo: func(t *testing.T, repo *openAIPassthroughFailoverRepo, _ time.Time) {
				require.Len(t, repo.rateLimitCalls, 1)
				require.Empty(t, repo.overloadCalls)
				require.True(t, time.Until(repo.rateLimitCalls[0]) > 24*time.Hour)
			},
		},
		{
			name:           "oauth_529_overload",
			accountType:    AccountTypeOAuth,
			statusCode:     529,
			body:           `{"error":{"message":"server overloaded","type":"server_error"}}`,
			expectFailover: true,
			assertRepo: func(t *testing.T, repo *openAIPassthroughFailoverRepo, start time.Time) {
				require.Empty(t, repo.rateLimitCalls)
				require.Len(t, repo.overloadCalls, 1)
				require.WithinDuration(t, start.Add(10*time.Minute), repo.overloadCalls[0], 5*time.Second)
			},
		},
		{
			name:           "oauth_502_bad_gateway",
			accountType:    AccountTypeOAuth,
			statusCode:     http.StatusBadGateway,
			body:           `{"error":{"message":"bad gateway","type":"server_error"}}`,
			expectFailover: false,
			assertRepo: func(t *testing.T, repo *openAIPassthroughFailoverRepo, _ time.Time) {
				require.Empty(t, repo.rateLimitCalls)
				require.Empty(t, repo.overloadCalls)
			},
		},
		{
			name:           "oauth_503_unavailable",
			accountType:    AccountTypeOAuth,
			statusCode:     http.StatusServiceUnavailable,
			body:           `{"error":{"message":"service unavailable","type":"server_error"}}`,
			expectFailover: false,
			assertRepo: func(t *testing.T, repo *openAIPassthroughFailoverRepo, _ time.Time) {
				require.Empty(t, repo.rateLimitCalls)
				require.Empty(t, repo.overloadCalls)
			},
		},
		{
			name:           "oauth_504_gateway_timeout",
			accountType:    AccountTypeOAuth,
			statusCode:     http.StatusGatewayTimeout,
			body:           `{"error":{"message":"gateway timeout","type":"server_error"}}`,
			expectFailover: false,
			assertRepo: func(t *testing.T, repo *openAIPassthroughFailoverRepo, _ time.Time) {
				require.Empty(t, repo.rateLimitCalls)
				require.Empty(t, repo.overloadCalls)
			},
		},
		{
			name:        "apikey_429_rate_limit",
			accountType: AccountTypeAPIKey,
			statusCode:  http.StatusTooManyRequests,
			body: func() string {
				resetAt := time.Now().Add(7 * 24 * time.Hour).Unix()
				return fmt.Sprintf(`{"error":{"message":"The usage limit has been reached","type":"usage_limit_reached","resets_at":%d}}`, resetAt)
			}(),
			expectFailover: true,
			assertRepo: func(t *testing.T, repo *openAIPassthroughFailoverRepo, _ time.Time) {
				require.Len(t, repo.rateLimitCalls, 1)
				require.Empty(t, repo.overloadCalls)
				require.True(t, time.Until(repo.rateLimitCalls[0]) > 24*time.Hour)
			},
		},
		{
			name:           "apikey_529_overload",
			accountType:    AccountTypeAPIKey,
			statusCode:     529,
			body:           `{"error":{"message":"server overloaded","type":"server_error"}}`,
			expectFailover: true,
			assertRepo: func(t *testing.T, repo *openAIPassthroughFailoverRepo, start time.Time) {
				require.Empty(t, repo.rateLimitCalls)
				require.Len(t, repo.overloadCalls, 1)
				require.WithinDuration(t, start.Add(10*time.Minute), repo.overloadCalls[0], 5*time.Second)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")

			resp := &http.Response{
				StatusCode: tc.statusCode,
				Header: http.Header{
					"Content-Type": []string{"application/json"},
					"x-request-id": []string{"rid-failover"},
				},
				Body: io.NopCloser(strings.NewReader(tc.body)),
			}
			upstream := &httpUpstreamRecorder{resp: resp}
			repo := &openAIPassthroughFailoverRepo{}
			rateSvc := &RateLimitService{
				accountRepo: repo,
				cfg: &config.Config{
					RateLimit: config.RateLimitConfig{OverloadCooldownMinutes: 10},
				},
			}

			svc := &OpenAIGatewayService{
				cfg:              &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
				httpUpstream:     upstream,
				rateLimitService: rateSvc,
			}

			account := newAccount(tc.accountType)
			start := time.Now()
			authorizeOpenAIForwardFixture(svc, account)
			_, err := svc.Forward(context.Background(), c, account, originalBody)
			require.Error(t, err)

			var failoverErr *UpstreamFailoverError
			if tc.expectFailover {
				require.ErrorAs(t, err, &failoverErr)
				require.Equal(t, tc.statusCode, failoverErr.StatusCode)
				require.False(t, c.Writer.Written(), "retryable passthrough 错误应返回 failover 错误给上层换号，而不是直接向客户端写响应")
			} else {
				require.False(t, errors.As(err, &failoverErr))
				require.True(t, c.Writer.Written(), "非 failover 的 passthrough http 错误应直接写回客户端")
				require.Equal(t, tc.statusCode, rec.Code)
			}

			v, ok := c.Get(OpsUpstreamErrorsKey)
			require.True(t, ok)
			arr, ok := v.([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.NotEmpty(t, arr)
			require.True(t, arr[len(arr)-1].Passthrough)
			if tc.expectFailover {
				require.Equal(t, "failover", arr[len(arr)-1].Kind)
			} else {
				require.Equal(t, "http_error", arr[len(arr)-1].Kind)
			}
			require.Equal(t, tc.statusCode, arr[len(arr)-1].UpstreamStatusCode)

			tc.assertRepo(t, repo, start)
		})
	}
}

func TestOpenAIGatewayService_APIKeyPassthrough_Transient5xxTriggersFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// Default prompt injection is covered separately; this test preserves retry bytes.
	requestBody := []byte(`{"model":"gpt-5.2","stream":false,"input":"hello","instructions":"fixture instructions"}`)

	for _, statusCode := range []int{
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
		520, 521, 522, 523, 524,
	} {
		t.Run(fmt.Sprintf("status_%d", statusCode), func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")

			upstreamBody := fmt.Sprintf(`{"error":{"message":"temporary upstream failure","status":%d}}`, statusCode)
			body := &passthroughCloseTrackingReadCloser{Reader: strings.NewReader(upstreamBody)}
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: statusCode,
				Header: http.Header{
					"Content-Type": []string{"application/json"},
					"X-Request-Id": []string{"rid-api-key-5xx"},
				},
				Body: body,
			}}
			svc := &OpenAIGatewayService{
				cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
				httpUpstream: upstream,
			}
			disableOpenAIForwardFixtureNormalization(svc)
			account := &Account{
				ID:          124,
				Name:        "api-key-transient-5xx",
				Platform:    PlatformOpenAI,
				Type:        AccountTypeAPIKey,
				Concurrency: 1,
				Credentials: map[string]any{
					"api_key":  "sk-test",
					"base_url": "https://api.example.test",
				},
				Extra:       map[string]any{"openai_passthrough": true},
				Status:      StatusActive,
				Schedulable: true,
			}

			authorizeOpenAIForwardFixture(svc, account)
			result, err := svc.Forward(context.Background(), c, account, requestBody)

			require.Nil(t, result, "failed attempts must not report usage or success metadata")
			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.Equal(t, statusCode, failoverErr.StatusCode)
			require.JSONEq(t, upstreamBody, string(failoverErr.ResponseBody))
			require.Equal(t, "rid-api-key-5xx", failoverErr.ResponseHeaders.Get("x-request-id"))
			require.False(t, c.Writer.Written(), "failover must happen before downstream output is committed")
			require.True(t, body.closed, "the failed upstream response body must be closed")
			require.Equal(t, requestBody, upstream.lastBody, "the request body remains available for the outer account retry")

			value, ok := c.Get(OpsUpstreamErrorsKey)
			require.True(t, ok)
			events, ok := value.([]*OpsUpstreamErrorEvent)
			require.True(t, ok)
			require.NotEmpty(t, events)
			require.Equal(t, "failover", events[len(events)-1].Kind)
			require.Equal(t, account.ID, events[len(events)-1].AccountID)
		})
	}
}

func TestOpenAIGatewayService_APIKeyPassthrough_ContextWindow502DoesNotFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))

	const upstreamBody = `{"error":{"message":"Your input exceeds the context window of this model. Please adjust your input and try again.","type":"upstream_error"}}`
	body := &passthroughCloseTrackingReadCloser{Reader: strings.NewReader(upstreamBody)}
	svc := &OpenAIGatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusBadGateway,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       body,
		}},
	}
	account := &Account{
		ID: 127, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-test", "base_url": "https://api.example.test"},
		Extra:       map[string]any{"openai_passthrough": true}, Status: StatusActive, Schedulable: true,
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.2","input":"hello"}`))

	require.Nil(t, result)
	require.Error(t, err)
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "context-window errors are deterministic request failures")
	require.True(t, c.Writer.Written())
	require.Equal(t, http.StatusBadGateway, rec.Code)
	require.Contains(t, rec.Body.String(), "exceeds the context window")
	require.True(t, body.closed)
}

func TestOpenAIGatewayService_APIKeyPassthrough_PoolModeConfigured5xxRetriesSameAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))

	svc := &OpenAIGatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusBadGateway,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"temporary upstream failure"}}`)),
		}},
	}
	account := &Account{
		ID: 128, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
		Credentials: map[string]any{
			"api_key":                      "sk-test",
			"base_url":                     "https://api.example.test",
			"pool_mode":                    true,
			"pool_mode_retry_status_codes": []any{float64(http.StatusBadGateway)},
		},
		Extra: map[string]any{"openai_passthrough": true}, Status: StatusActive, Schedulable: true,
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.2","input":"hello"}`))

	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.True(t, failoverErr.RetryableOnSameAccount)
	require.False(t, c.Writer.Written())
}

func TestOpenAIGatewayService_APIKeyPassthrough_PoolModeAuthErrorsTriggerFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name        string
		statusCode  int
		credentials map[string]any
	}{
		{
			name:       "configured_401",
			statusCode: http.StatusUnauthorized,
			credentials: map[string]any{
				"pool_mode_retry_status_codes": []any{float64(http.StatusUnauthorized)},
			},
		},
		{
			name:        "default_403",
			statusCode:  http.StatusForbidden,
			credentials: map[string]any{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))

			upstreamBody := `{"error":{"message":"upstream credential rejected"}}`
			svc := &OpenAIGatewayService{
				cfg:              &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
				rateLimitService: NewRateLimitService(transientCooldownAccountRepo{}, nil, &config.Config{}, nil, nil),
				httpUpstream: &httpUpstreamRecorder{resp: &http.Response{
					StatusCode: tt.statusCode,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(upstreamBody)),
				}},
			}
			credentials := map[string]any{
				"api_key":   "sk-test",
				"base_url":  "https://api.example.test",
				"pool_mode": true,
			}
			for key, value := range tt.credentials {
				credentials[key] = value
			}
			account := &Account{
				ID: 129, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Concurrency: 1,
				Credentials: credentials,
				Extra:       map[string]any{"openai_passthrough": true}, Status: StatusActive, Schedulable: true,
			}

			authorizeOpenAIForwardFixture(svc, account)
			_, err := svc.Forward(context.Background(), c, account, []byte(`{"model":"gpt-5.2","input":"hello"}`))

			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.Equal(t, tt.statusCode, failoverErr.StatusCode)
			require.True(t, failoverErr.RetryableOnSameAccount)
			require.False(t, c.Writer.Written(), "pool-mode auth failure must fail over before committing a response")
			require.False(t, IsResponseCommitted(c))
		})
	}
}

func TestOpenAIGatewayService_OpenAIPassthrough_CompactNetworkErrorsTriggerFailover(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name           string
		resp           *http.Response
		err            error
		expectFailover bool
	}{
		{
			name:           "request_error",
			err:            errors.New("stream disconnected before completion"),
			expectFailover: true,
		},
		{
			name: "read_error",
			resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid-compact"}},
				Body:       passthroughErrReadCloser{err: io.ErrUnexpectedEOF},
			},
			expectFailover: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", bytes.NewReader(nil))
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")

			upstream := &httpUpstreamRecorder{resp: tt.resp, err: tt.err}
			svc := &OpenAIGatewayService{
				cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
				httpUpstream: upstream,
			}
			account := &Account{
				ID:             123,
				Name:           "acc",
				Platform:       PlatformOpenAI,
				Type:           AccountTypeOAuth,
				Concurrency:    1,
				Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
				Extra:          map[string]any{"openai_passthrough": true},
				Status:         StatusActive,
				Schedulable:    true,
				RateMultiplier: f64p(1),
			}
			body := []byte(`{"model":"gpt-5.5","instructions":"local-test-instructions","input":[{"type":"text","text":"compact me"}]}`)

			authorizeOpenAIForwardFixture(svc, account)
			_, err := svc.Forward(context.Background(), c, account, body)
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			if tt.expectFailover {
				require.ErrorAs(t, err, &failoverErr)
				require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
				require.False(t, c.Writer.Written(), "compact 网络错误应交给外层 failover，而不是直接写回客户端")
			} else {
				require.False(t, errors.As(err, &failoverErr))
				require.ErrorIs(t, err, io.ErrUnexpectedEOF)
				require.False(t, c.Writer.Written())
			}
		})
	}
}

func TestOpenAIGatewayService_OAuthPassthrough_NonCodexUAFallbackToCodexUA(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	// Non-Codex UA
	c.Request.Header.Set("User-Agent", "curl/8.0")

	inputBody := []byte(`{"model":"gpt-5.2","stream":false,"store":true,"input":[{"type":"text","text":"hi"}]}`)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}
	upstream := &httpUpstreamRecorder{resp: resp}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}

	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, inputBody)
	require.NoError(t, err)
	sentBody := upstream.decodedBody(t, 0)
	require.Equal(t, false, gjson.GetBytes(sentBody, "store").Bool())
	require.Equal(t, true, gjson.GetBytes(sentBody, "stream").Bool())
	require.Equal(t, openAIForwardFixtureUserAgent(t, account, "windows"), upstream.lastReq.Header.Get("User-Agent"))
}

// 透传模式的 OAuth 与非透传一致：官方客户端身份同样被强制统一为网关规范身份，
// originator 与 UA 首段天然配套，不会出现历史上 originator/UA 错配被上游 404 的形态
// （issue #3901）。
func TestOpenAIGatewayService_OAuthPassthrough_OfficialIdentityUnified(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const tuiUA = "codex_vscode/0.140.2 (Mac OS X 14.0; arm64) vscode (codex_vscode; 0.140.2)"

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", tuiUA)
	// 客户端携带错配的 originator，也必须按最终 UA 重配。
	c.Request.Header.Set("originator", "codex_cli_rs")

	inputBody := []byte(`{"model":"gpt-5.2","stream":false,"store":true,"input":[{"type":"text","text":"hi"}]}`)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}
	upstream := &httpUpstreamRecorder{resp: resp}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}

	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, inputBody)
	require.NoError(t, err)
	require.NotNil(t, upstream.lastReq)
	require.Equal(t, openAIForwardFixtureUserAgent(t, account, "macos"), upstream.lastReq.Header.Get("User-Agent"))
	require.Equal(t, openai.CodexDefaultOriginator, upstream.lastReq.Header.Get("originator"))
	require.Equal(t, codexCLIVersion, upstream.lastReq.Header.Get("version"))
}

// 透传模式下真实 TUI 客户端的身份同样由最终 OAuth plan 统一。
func TestOpenAIGatewayService_OAuthPassthrough_CodexTuiIdentityUnified(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex-tui/0.140.2 (Mac OS X 14.0; arm64) iTerm (codex-tui; 0.140.2)")
	c.Request.Header.Set("originator", "codex-tui")

	inputBody := []byte(`{"model":"gpt-5.2","stream":false,"store":true,"input":[{"type":"text","text":"hi"}]}`)

	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}

	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, inputBody)
	require.NoError(t, err)
	require.NotNil(t, upstream.lastReq)
	require.Equal(t, openAIForwardFixtureUserAgent(t, account, "macos"), upstream.lastReq.Header.Get("User-Agent"))
	require.Equal(t, openai.CodexDefaultOriginator, upstream.lastReq.Header.Get("originator"))
	require.Equal(t, codexCLIVersion, upstream.lastReq.Header.Get("version"))
}

func TestOpenAIGatewayService_CodexCLIOnly_RejectsNonCodexClient(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "curl/8.0")

	inputBody := []byte(`{"model":"gpt-5.2","stream":false,"store":true,"input":[{"type":"text","text":"hi"}]}`)

	svc := &OpenAIGatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
	}

	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true, "codex_cli_only": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, inputBody)
	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), "Codex official clients")
}

func TestOpenAIGatewayService_CodexCLIOnly_AllowOfficialClientFamilies(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name       string
		ua         string
		originator string
	}{
		{name: "codex_cli_rs", ua: "codex_cli_rs/0.99.0", originator: ""},
		{name: "codex_vscode", ua: "codex_vscode/1.0.0", originator: ""},
		{name: "codex_app", ua: "codex_app/2.1.0", originator: ""},
		// req②：codex_cli_only 下 UA 须能解析出引擎版本；originator 命中路径用可解析的非官方前缀 UA。
		{name: "originator_codex_chatgpt_desktop", ua: "myterm/0.141.0", originator: "codex_chatgpt_desktop"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
			c.Request.Header.Set("User-Agent", tt.ua)
			if tt.originator != "" {
				c.Request.Header.Set("originator", tt.originator)
			}
			// 引擎指纹头：真实官方客户端必带。本测试用 nil settingService 构造 gateway，
			// detectCodexClientRestriction 会兜底默认种子指纹信号（只勾 x-codex-），与生产默认策略一致，
			// 故官方家族也须携带 x-codex-* 才能过门（对齐 TestDetect_EngineFingerprintSignals）。
			c.Request.Header.Set("x-codex-window-id", "1")

			inputBody := []byte(`{"model":"gpt-5.2","stream":false,"store":true,"input":[{"type":"text","text":"hi"}]}`)

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
				Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
			}
			upstream := &httpUpstreamRecorder{resp: resp}

			svc := &OpenAIGatewayService{
				cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
				httpUpstream: upstream,
			}

			account := &Account{
				ID:             123,
				Name:           "acc",
				Platform:       PlatformOpenAI,
				Type:           AccountTypeOAuth,
				Concurrency:    1,
				Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
				Extra:          map[string]any{"openai_passthrough": true, "codex_cli_only": true},
				Status:         StatusActive,
				Schedulable:    true,
				RateMultiplier: f64p(1),
			}

			authorizeOpenAIForwardFixture(svc, account)
			_, err := svc.Forward(context.Background(), c, account, inputBody)
			require.NoError(t, err)
			require.NotNil(t, upstream.lastReq)
		})
	}
}

func TestOpenAIGatewayService_OAuthPassthrough_StreamingSetsFirstTokenMs(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")

	originalBody := []byte(`{"model":"gpt-5.2","stream":true,"service_tier":"fast","input":[{"type":"text","text":"hi"}]}`)

	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"h"}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
		Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
	}
	upstream := &httpUpstreamRecorder{resp: resp}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}

	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	start := time.Now()
	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, originalBody)
	require.NoError(t, err)
	// sanity: duration after start
	require.GreaterOrEqual(t, time.Since(start), time.Duration(0))
	require.NotNil(t, result.FirstTokenMs)
	require.GreaterOrEqual(t, *result.FirstTokenMs, 0)
	require.NotNil(t, result.ServiceTier)
	require.Equal(t, "priority", *result.ServiceTier)
}

func TestOpenAIGatewayService_OAuthPassthrough_StreamClientDisconnectStillCollectsUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	// 首次写入成功，后续写入失败，模拟客户端中途断开。
	c.Writer = &failingGinWriter{ResponseWriter: c.Writer, failAfter: 1}

	originalBody := []byte(`{"model":"gpt-5.2","stream":true,"input":[{"type":"text","text":"hi"}]}`)

	upstreamSSE := strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"h"}`,
		"",
		`data: {"type":"response.completed","response":{"usage":{"input_tokens":11,"output_tokens":7,"input_tokens_details":{"cached_tokens":3}}}}`,
		"",
		"data: [DONE]",
		"",
	}, "\n")
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid"}},
		Body:       io.NopCloser(strings.NewReader(upstreamSSE)),
	}
	upstream := &httpUpstreamRecorder{resp: resp}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}

	account := &Account{
		ID:             123,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, originalBody)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Stream)
	require.NotNil(t, result.FirstTokenMs)
	require.Equal(t, 11, result.Usage.InputTokens)
	require.Equal(t, 7, result.Usage.OutputTokens)
	require.Equal(t, 3, result.Usage.CacheReadInputTokens)
}

func TestOpenAIGatewayService_APIKeyPassthrough_PreservesBodyAndUsesResponsesEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "curl/8.0")
	c.Request.Header.Set("X-Test", "keep")
	c.Request.Header.Set("x-codex-beta-features", "remote_compaction_v2")
	c.Request.Header.Set("X-Codex-Window-ID", "window-passthrough")
	c.Request.Header.Set("X-Codex-Installation-ID", "installation-passthrough")

	originalBody := []byte(`{"model":"gpt-5.2","stream":false,"service_tier":"flex","max_output_tokens":128,"input":[{"type":"text","text":"hi"}]}`)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "x-request-id": []string{"rid"}},
		Body:       io.NopCloser(strings.NewReader(`{"model":"gpt-5.2-account","service_tier":"priority","output":[],"usage":{"input_tokens":1,"output_tokens":1,"input_tokens_details":{"cached_tokens":0}}}`)),
	}
	upstream := &httpUpstreamRecorder{resp: resp}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}
	disableOpenAIForwardFixtureNormalization(svc)

	account := &Account{
		ID:          456,
		Name:        "apikey-acc",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":       "sk-api-key",
			"base_url":      "https://api.openai.com",
			"model_mapping": map[string]any{"gpt-5.2": "gpt-5.2-account"},
		},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	result, err := svc.Forward(context.Background(), c, account, originalBody)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, result.ServiceTier)
	require.Equal(t, "flex", *result.ServiceTier)
	require.Equal(t, "priority", result.UpstreamResponseServiceTier)
	require.False(t, ApplyOpenAIServiceTierBillingResolution(account, result).Downgraded)
	require.Equal(t, "flex", *result.ServiceTier, "observed priority must not raise passthrough billing")
	require.NotNil(t, upstream.lastReq)
	// Missing instructions are the only additional content field introduced by
	// the shared final wire projector; caller input and decoding precision stay intact.
	expectedBody, err := sjson.SetBytes(originalBody, "instructions", defaultCodexSynthInstructions("gpt-5.2"))
	require.NoError(t, err)
	require.Equal(t, expectedBody, upstream.lastBody)
	require.Equal(t, defaultCodexSynthInstructions("gpt-5.2"), gjson.GetBytes(upstream.lastBody, "instructions").String())
	require.Equal(t, "https://api.openai.com/v1/responses", upstream.lastReq.URL.String())
	require.Equal(t, "Bearer sk-api-key", upstream.lastReq.Header.Get("Authorization"))
	// Safe identity pairing still replaces an unrecognized client UA when
	// optional fingerprint normalization is disabled.
	require.Equal(t, codexCLIUserAgent, upstream.lastReq.Header.Get("User-Agent"))
	require.Equal(t, "remote_compaction_v2", upstream.lastReq.Header.Get("x-codex-beta-features"))
	require.Equal(t, "window-passthrough", upstream.lastReq.Header.Get("X-Codex-Window-ID"))
	// Caller installation IDs are never used as an account-owned identity.
	require.Empty(t, upstream.lastReq.Header.Get("X-Codex-Installation-ID"))
	require.Empty(t, upstream.lastReq.Header.Get("X-Test"))
}

func TestOpenAIGatewayService_OAuthPassthrough_WarnOnTimeoutHeadersForStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logSink, restore := captureStructuredLog(t)
	defer restore()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	c.Request.Header.Set("x-stainless-timeout", "10000")

	originalBody := []byte(`{"model":"gpt-5.2","stream":true,"input":[{"type":"text","text":"hi"}]}`)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"rid-timeout"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}
	upstream := &httpUpstreamRecorder{resp: resp}
	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:             321,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, originalBody)
	require.NoError(t, err)
	require.True(t, logSink.ContainsMessage("检测到超时相关请求头，将按配置过滤以降低断流风险"))
	require.True(t, logSink.ContainsFieldValue("timeout_headers", "x-stainless-timeout=10000"))
}

func TestOpenAIGatewayService_OAuthPassthrough_InfoWhenStreamEndsWithoutDone(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logSink, restore := captureStructuredLog(t)
	defer restore()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")

	originalBody := []byte(`{"model":"gpt-5.2","stream":true,"input":[{"type":"text","text":"hi"}]}`)
	// 注意：刻意不发送 [DONE]，模拟上游中途断流。
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"rid-truncate"}},
		Body:       io.NopCloser(strings.NewReader("data: {\"type\":\"response.output_text.delta\",\"delta\":\"h\"}\n\n")),
	}
	upstream := &httpUpstreamRecorder{resp: resp}
	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:             654,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, originalBody)
	require.EqualError(t, err, "stream usage incomplete: missing terminal event")
	require.True(t, logSink.ContainsMessage("上游流在未收到 [DONE] 时结束，疑似断流"))
	require.True(t, logSink.ContainsMessageAtLevel("上游流在未收到 [DONE] 时结束，疑似断流", "info"))
	require.True(t, logSink.ContainsFieldValue("upstream_request_id", "rid-truncate"))
}

func TestOpenAIGatewayService_OAuthPassthrough_DefaultFiltersTimeoutHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	c.Request.Header.Set("x-stainless-timeout", "120000")
	c.Request.Header.Set("X-Test", "keep")

	originalBody := []byte(`{"model":"gpt-5.2","stream":true,"input":[{"type":"text","text":"hi"}]}`)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"rid-filter-default"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"input_tokens_details":{"cached_tokens":0}}}}`,
			"",
			"data: [DONE]",
			"",
		}, "\n"))),
	}
	upstream := &httpUpstreamRecorder{resp: resp}
	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:             111,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, originalBody)
	require.NoError(t, err)
	require.NotNil(t, upstream.lastReq)
	require.Empty(t, upstream.lastReq.Header.Get("x-stainless-timeout"))
	require.Empty(t, upstream.lastReq.Header.Get("X-Test"))
}

func TestOpenAIGatewayService_OAuthPassthrough_AllowTimeoutHeadersWhenConfigured(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
	c.Request.Header.Set("x-stainless-timeout", "120000")
	c.Request.Header.Set("X-Test", "keep")

	originalBody := []byte(`{"model":"gpt-5.2","stream":true,"input":[{"type":"text","text":"hi"}]}`)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{"rid-filter-allow"}},
		Body: io.NopCloser(strings.NewReader(strings.Join([]string{
			`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1,"input_tokens_details":{"cached_tokens":0}}}}`,
			"",
			"data: [DONE]",
			"",
		}, "\n"))),
	}
	upstream := &httpUpstreamRecorder{resp: resp}
	svc := &OpenAIGatewayService{
		cfg: &config.Config{Gateway: config.GatewayConfig{
			ForceCodexCLI:                        false,
			OpenAIPassthroughAllowTimeoutHeaders: true,
		}},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:             222,
		Name:           "acc",
		Platform:       PlatformOpenAI,
		Type:           AccountTypeOAuth,
		Concurrency:    1,
		Credentials:    map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:          map[string]any{"openai_passthrough": true},
		Status:         StatusActive,
		Schedulable:    true,
		RateMultiplier: f64p(1),
	}

	authorizeOpenAIForwardFixture(svc, account)
	_, err := svc.Forward(context.Background(), c, account, originalBody)
	require.NoError(t, err)
	require.NotNil(t, upstream.lastReq)
	require.Equal(t, "120000", upstream.lastReq.Header.Get("x-stainless-timeout"))
	require.Empty(t, upstream.lastReq.Header.Get("X-Test"))
}

func useOpenAIUltrafastCatalogFixture(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"models":[{"slug":"gpt-6.1-sol","service_tiers":[{"id":"ultrafast"}]}]}`)
	}))
	t.Cleanup(server.Close)
	original := chatgptCodexModelsURL
	chatgptCodexModelsURL = server.URL
	t.Cleanup(func() { chatgptCodexModelsURL = original })
}

func TestOpenAIGatewayService_OAuthPassthrough_GroupForceOpenAIUltrafastOverridesClientTier(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useOpenAIUltrafastCatalogFixture(t)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.144.1")
	body := []byte(`{"model":"gpt-6.1-sol","stream":true,"instructions":"test","input":"hi","service_tier":"priority"}`)
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
	}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
	account := &Account{
		ID: 123, Name: "oauth", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:       map[string]any{"openai_passthrough": true}, Status: StatusActive, Schedulable: true,
		RateMultiplier: f64p(1),
	}
	authorizeOpenAIForwardFixture(svc, account)
	ctx := context.WithValue(context.Background(), ctxkey.Group, &Group{
		ID: 7, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, ForceOpenAIUltrafast: true,
	})

	result, err := svc.Forward(ctx, c, account, body)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, OpenAIFastTierUltrafast, gjson.GetBytes(upstream.decodedBody(t, 0), "service_tier").String())
	require.NotNil(t, result.ServiceTier)
	require.Equal(t, OpenAIFastTierUltrafast, *result.ServiceTier)
}

func TestOpenAIGatewayService_OAuthLegacy_GroupForceOpenAIUltrafast(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useOpenAIUltrafastCatalogFixture(t)
	account := &Account{
		ID: 123, Name: "acc", Platform: PlatformOpenAI, Type: AccountTypeOAuth, Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-acc"},
		Extra:       map[string]any{"openai_passthrough": false, "openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeOff},
		Status:      StatusActive, Schedulable: true, RateMultiplier: f64p(1),
	}
	ctx := context.WithValue(context.Background(), ctxkey.Group, &Group{
		ID: 7, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, ForceOpenAIUltrafast: true,
	})
	forward := func(t *testing.T, settings *OpenAIFastPolicySettings, inputBody []byte) (*OpenAIForwardResult, *httpUpstreamRecorder, error) {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
		c.Request.Header.Set("User-Agent", "codex_cli_rs/0.1.0")
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_group_ultrafast_legacy"}},
			Body:       io.NopCloser(strings.NewReader("data: [DONE]\n\n")),
		}}
		svc := newOpenAIGatewayServiceWithSettings(t, settings)
		svc.cfg = &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}}
		svc.httpUpstream = upstream
		authorizeOpenAIForwardFixture(svc, account)
		result, err := svc.Forward(ctx, c, account, inputBody)
		return result, upstream, err
	}

	t.Run("injects missing tier", func(t *testing.T) {
		result, upstream, err := forward(t, DefaultOpenAIFastPolicySettings(),
			[]byte(`{"model":"gpt-6.1-sol","stream":false,"input":[{"type":"text","text":"hi"}]}`))
		require.NoError(t, err)
		require.Equal(t, OpenAIFastTierUltrafast, gjson.GetBytes(upstream.decodedBody(t, 0), "service_tier").String())
		require.NotNil(t, result.ServiceTier)
		require.Equal(t, OpenAIFastTierUltrafast, *result.ServiceTier)
	})

	t.Run("overrides client priority", func(t *testing.T) {
		result, upstream, err := forward(t, DefaultOpenAIFastPolicySettings(),
			[]byte(`{"model":"gpt-6.1-sol","stream":false,"service_tier":"fast","input":[{"type":"text","text":"hi"}]}`))
		require.NoError(t, err)
		require.Equal(t, OpenAIFastTierUltrafast, gjson.GetBytes(upstream.decodedBody(t, 0), "service_tier").String())
		require.NotNil(t, result.ServiceTier)
		require.Equal(t, OpenAIFastTierUltrafast, *result.ServiceTier)
	})

	t.Run("global ultrafast filter remains authoritative", func(t *testing.T) {
		result, upstream, err := forward(t, &OpenAIFastPolicySettings{Rules: []OpenAIFastPolicyRule{{
			ServiceTier: OpenAIFastTierUltrafast, Action: BetaPolicyActionFilter, Scope: BetaPolicyScopeAll,
		}}}, []byte(`{"model":"gpt-6.1-sol","stream":false,"input":[{"type":"text","text":"hi"}]}`))
		require.NoError(t, err)
		require.False(t, gjson.GetBytes(upstream.decodedBody(t, 0), "service_tier").Exists())
		require.Nil(t, result.ServiceTier)
	})

	t.Run("global force_priority downgrades the forced ultrafast", func(t *testing.T) {
		result, upstream, err := forward(t, &OpenAIFastPolicySettings{Rules: []OpenAIFastPolicyRule{{
			ServiceTier: OpenAIFastTierUltrafast, Action: OpenAIFastPolicyActionForcePriority, Scope: BetaPolicyScopeAll,
		}}}, []byte(`{"model":"gpt-6.1-sol","stream":false,"input":[{"type":"text","text":"hi"}]}`))
		require.NoError(t, err)
		require.Equal(t, OpenAIFastTierPriority, gjson.GetBytes(upstream.decodedBody(t, 0), "service_tier").String())
		require.NotNil(t, result.ServiceTier)
		require.Equal(t, OpenAIFastTierPriority, *result.ServiceTier)
	})

	t.Run("global ultrafast block rejects with 403", func(t *testing.T) {
		_, upstream, err := forward(t, &OpenAIFastPolicySettings{Rules: []OpenAIFastPolicyRule{{
			ServiceTier: OpenAIFastTierUltrafast, Action: BetaPolicyActionBlock, Scope: BetaPolicyScopeAll,
		}}}, []byte(`{"model":"gpt-6.1-sol","stream":false,"input":[{"type":"text","text":"hi"}]}`))
		var blocked *OpenAIFastBlockedError
		require.ErrorAs(t, err, &blocked)
		require.Nil(t, upstream.lastReq)
	})
}

func TestResponsesCacheableCodexDefaults(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var cacheKey string
	const update = `{"type":"configuration_update","reasoning":{"effort":"high"}}`
	const user = `{"type":"message","role":"user","content":"hi"}`
	const developer = `{"type":"message","role":"developer","content":"custom"}`
	const system = `{"type":"message","role":"system","content":"custom"}`
	for _, tc := range []struct {
		name, model, fields, wantRole, wantText, wantInstructions string
		count                                                     int
	}{
		{"ordinary", "gpt-6.3-astra", `"input":[{"role":"user","content":"hi"}]`, "developer", "base", "", 2},
		{"continuation", "gpt-6.3-astra", `"previous_response_id":"resp_prior","input":[` + user + `]`, "user", "hi", "", 1},
		{"tool output", "gpt-6.2-sol", `"input":[{"type":"function_call","name":"lookup","call_id":"call_1","arguments":"{}"},{"type":"function_call_output","call_id":"call_1","output":"ok"}]`, "", "", "", 2},
		{"string", "gpt-6.2-sol", `"input":"hi"`, "developer", "base", "", 2},
		{"client base", "gpt-6.3-astra", `"input":[{"role":"developer","content":[{"type":"input_text","text":"custom"}]},{"role":"user","content":"hi"}]`, "developer", "custom", "", 2},
		{"update before user", "gpt-6.3-astra", `"input":[` + update + `,` + user + `]`, "developer", "base", "", 3},
		{"update before client base", "gpt-6.3-astra", `"input":[` + update + `,` + developer + `,` + user + `]`, "developer", "custom", "", 3},
		{"update before system", "gpt-6.3-astra", `"input":[` + update + `,` + system + `,` + user + `]`, "developer", "custom", "", 3},
		{"sol update before user", "gpt-6.2-sol", `"input":[` + update + `,` + user + `]`, "developer", "base", "", 3},
		{"sol update before client base", "gpt-6.2-sol", `"input":[` + update + `,` + developer + `,` + user + `]`, "developer", "custom", "", 3},
		{"sol update before system", "gpt-6.2-sol", `"input":[` + update + `,` + system + `,` + user + `]`, "developer", "custom", "", 3},
		{"append", "gpt-6.3-astra", `"input":[{"role":"user","content":"hi"},{"role":"assistant","content":"OK"},{"role":"user","content":"again"}]`, "developer", "base", "", 4},
		{"explicit", "gpt-6.3-astra", `"instructions":"current turn","input":"hi"`, "user", "hi", "current turn", 1},
		{"legacy", "gpt-6.1-sol", `"input":"hi"`, "user", "hi", "base", 1},
		{"legacy system", "gpt-6.1-sol", `"instructions":"current turn","input":[{"role":"system","content":"custom"},{"role":"user","content":"hi"}]`, "user", "hi", "custom\n\ncurrent turn", 1},
		{"system", "gpt-6.2-astra", `"input":[{"role":"system","content":"custom"},{"role":"user","content":"hi"}]`, "developer", "custom", "", 2},
		{"system with explicit instructions", "gpt-6.3-astra", `"instructions":"current turn","input":[{"role":"system","content":"custom"},{"role":"user","content":"hi"}]`, "developer", "custom", "current turn", 2},
		{"system json object", "gpt-6.2-sol", `"text":{"format":{"type":"json_object"}},"input":[{"role":"system","content":"Return JSON."},{"role":"user","content":"hi"}]`, "developer", "Return JSON.", "", 2},
		{"mid-turn system after user", "gpt-6.3-astra", `"input":[{"role":"user","content":"hi"},{"role":"system","content":"mid reminder"}]`, "developer", "base", "", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\ndata: [DONE]\n\n")),
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			account := &Account{
				ID: 123, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
				Credentials: map[string]any{"access_token": "test"},
				Extra:       map[string]any{"openai_oauth_responses_websockets_v2_mode": OpenAIWSIngressModeOff},
			}
			svc.accountRepo = newAuthorizedOpenAIOAuthTestRepo(account)
			_, err := svc.Forward(context.Background(), c, account, []byte(fmt.Sprintf(`{"model":%q,"stream":true,"prompt_cache_key":"stable",%s}`, tc.model, tc.fields)))
			require.NoError(t, err)
			out := gjson.ParseBytes(upstream.decodedBody(t, 0))
			base := defaultCodexSynthInstructions(tc.model)
			if tc.wantInstructions == "base" {
				tc.wantInstructions = base
			}
			if tc.wantText == "base" {
				tc.wantText = base
			}
			require.True(t, out.Get("instructions").String() == tc.wantInstructions, "unexpected top-level instructions (%d bytes)", len(out.Get("instructions").String()))
			items := out.Get("input").Array()
			require.Len(t, items, tc.count)
			if tc.name == "tool output" {
				require.Equal(t, "function_call", items[0].Get("type").String())
				require.Equal(t, "function_call_output", items[1].Get("type").String())
				require.Equal(t, "ok", items[1].Get("output").String())
			}
			if gjson.Get("{"+tc.fields+"}", "input.0.type").String() == responsesConfigurationUpdate {
				require.JSONEq(t, update, items[0].Raw)
				require.JSONEq(t, user, items[2].Raw)
				items = items[1:]
			}
			require.Equal(t, tc.wantRole, items[0].Get("role").String())
			content := items[0].Get("content")
			if content.IsArray() {
				content = content.Get("0.text")
			}
			require.True(t, tc.wantText == content.String())
			if tc.name == "mid-turn system after user" {
				require.Equal(t, "developer", items[2].Get("role").String())
				require.Equal(t, "mid reminder", items[2].Get("content").String())
			}
			key := out.Get("prompt_cache_key").String()
			require.NotEmpty(t, key)
			require.Equal(t, upstream.lastReq.Header.Get("session-id"), key)
			if cacheKey == "" {
				cacheKey = key
			}
			require.Equal(t, cacheKey, key)
		})
	}
}

func TestOpenAIGatewayService_OAuthPassthrough_PopulatesUpstreamModel(t *testing.T) {
	gin.SetMode(gin.TestMode)

	for _, stream := range []bool{true, false} {
		name := "stream"
		if !stream {
			name = "non-stream"
		}
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
			c.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.3")
			c.Request.Header.Set("Content-Type", "application/json")

			sse := strings.Join([]string{
				`event: response.completed`,
				`data: {"type":"response.completed","response":{"id":"resp_pass_model","model":"gpt-6.3-astra","status":"completed","output":[],"usage":{"input_tokens":12,"output_tokens":5}}}`,
				``,
				``,
			}, "\n")
			upstream := &httpUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_pass_model"}},
				Body:       io.NopCloser(strings.NewReader(sse)),
			}}

			svc := &OpenAIGatewayService{
				cfg:          &config.Config{Gateway: config.GatewayConfig{ForceCodexCLI: false}},
				httpUpstream: upstream,
			}
			account := &Account{
				ID:          42,
				Name:        "openai-oauth-passthrough",
				Platform:    PlatformOpenAI,
				Type:        AccountTypeOAuth,
				Concurrency: 1,
				Credentials: map[string]any{
					"access_token":       "oauth-token",
					"chatgpt_account_id": "chatgpt-acc",
				},
				Extra:       map[string]any{"openai_passthrough": true},
				Status:      StatusActive,
				Schedulable: true,
			}

			body := []byte(fmt.Sprintf(`{"model":"gpt-6.3-astra","stream":%t,"instructions":"test","input":[{"type":"text","text":"hi"}]}`, stream))
			result, err := svc.Forward(context.Background(), c, account, body)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, "gpt-6.3-astra", result.Model)
			require.Equal(t, "gpt-6.3-astra", result.UpstreamModel)
			require.Equal(t, "gpt-6.3-astra", result.UpstreamResponseModel)
			opsModel, exists := c.Get(OpsUpstreamModelKey)
			require.True(t, exists)
			require.Equal(t, "gpt-6.3-astra", opsModel)
		})
	}
}

func TestOpenAIGatewayService_OAuthPassthrough_CompactFallbackUpdatesUpstreamModelAndResetsObserver(t *testing.T) {
	gin.SetMode(gin.TestMode)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(nil))
	c.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.3")
	c.Request.Header.Set("Content-Type", "application/json")
	MarkOpenAINativeCompactionV2(c)

	failedSSE := "event: response.failed\n" +
		`data: {"type":"response.failed","response":{"id":"resp_fail","model":"gpt-5.5","status":"failed","error":{"code":"model_not_found","message":"model not found"}}}` + "\n\n"
	succeededSSE := "event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_ok","model":"gpt-5.4","status":"completed","output":[],"usage":{"input_tokens":8,"output_tokens":3}}}` + "\n\n"
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_fail"}},
			Body:       io.NopCloser(strings.NewReader(failedSSE)),
		},
		{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_ok"}},
			Body:       io.NopCloser(strings.NewReader(succeededSSE)),
		},
	}}

	svc := &OpenAIGatewayService{
		cfg:          &config.Config{Gateway: config.GatewayConfig{OpenAICompactModel: "gpt-5.4"}},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:          43,
		Name:        "openai-oauth-compact-fallback",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{
			"access_token":       "oauth-token",
			"chatgpt_account_id": "chatgpt-acc",
		},
		Extra:       map[string]any{"openai_passthrough": true},
		Status:      StatusActive,
		Schedulable: true,
	}

	body := []byte(`{"model":"gpt-5.5","stream":true,"instructions":"compact","input":[{"type":"compaction_trigger"}]}`)
	result, err := svc.Forward(context.Background(), c, account, body)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.bodies, 2)
	require.Equal(t, "gpt-5.5", gjson.GetBytes(upstream.decodedBody(t, 0), "model").String())
	require.Equal(t, "gpt-5.4", gjson.GetBytes(upstream.decodedBody(t, 1), "model").String())
	require.Equal(t, "gpt-5.5", result.Model)
	require.Equal(t, "gpt-5.4", result.UpstreamModel)
	require.Equal(t, "gpt-5.4", result.UpstreamResponseModel)
	require.False(t, result.UpstreamResponseModelConflict)
	mismatch := upstreamModelMismatch(result.UpstreamModel, result.UpstreamResponseModel)
	require.NotNil(t, mismatch)
	require.False(t, *mismatch)
}
