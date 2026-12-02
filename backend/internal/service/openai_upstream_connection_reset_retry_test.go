package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Issue #8933: a CDN reset of one upstream HTTP/2 connection fails every stream
// multiplexed on it. When the reset lands after the connection was established
// but before any byte reaches the client, Forward must replay the request once on
// the same account instead of failing the account over. These tests pin the
// retry window: pre-output reset retried once, post-output reset not retried,
// timeout/cancel not retried, and a non-replayable body not retried.

const openAIResetRetryCompletedStream = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"resp_reset_retry","status":"in_progress"}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","delta":"recovered","output_index":0}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","response":{"id":"resp_reset_retry","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"recovered"}]}],"usage":{"input_tokens":5,"output_tokens":2}}}` + "\n\n"

// openAIResetRetryUpstream scripts one upstream outcome per attempt and records
// the request bodies so a replay can be compared with the original attempt.
type openAIResetRetryUpstream struct {
	responses []*http.Response
	errors    []error

	requests []*http.Request
	bodies   [][]byte
}

func (u *openAIResetRetryUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	attempt := len(u.requests)
	u.requests = append(u.requests, req)
	if req.Body != nil {
		body, readErr := io.ReadAll(req.Body)
		if readErr == nil {
			u.bodies = append(u.bodies, append([]byte(nil), body...))
			_ = req.Body.Close()
			req.Body = io.NopCloser(bytes.NewReader(body))
		}
	}

	if attempt < len(u.errors) && u.errors[attempt] != nil {
		return nil, u.errors[attempt]
	}
	if attempt < len(u.responses) {
		return u.responses[attempt], nil
	}
	return nil, errors.New("unexpected upstream attempt")
}

func (u *openAIResetRetryUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, accountConcurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, accountConcurrency)
}

func newOpenAIResetRetryForward(t *testing.T, upstream HTTPUpstream, ctx context.Context) (*gin.Context, *httptest.ResponseRecorder, []byte, *OpenAIGatewayService) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	body := []byte(`{"model":"gpt-5.5","stream":true,"input":[{"type":"message","role":"user","content":"hi"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	if ctx == nil {
		ctx = context.Background()
	}
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)
	c.Request.Header.Set("Content-Type", "application/json")
	return c, rec, body, &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
}

func newOpenAIResetRetryAccount() *Account {
	return &Account{
		ID:          8933,
		Name:        "openai-oauth",
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 1,
		Credentials: map[string]any{"access_token": "oauth-token", "chatgpt_account_id": "chatgpt-account"},
		Status:      StatusActive,
		Schedulable: true,
	}
}

func openAIResetRetryStreamResponse(requestID string, body io.ReadCloser) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "X-Request-Id": []string{requestID}},
		Body:       body,
	}
}

// 首字节前连接被重置：同账号重放一次后成功，客户端拿到完整响应。
func TestOpenAIForwardRetriesConnectionResetBeforeOutputOnSameAccount(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &openAIResetRetryUpstream{
		responses: []*http.Response{
			openAIResetRetryStreamResponse("rid-reset-before-output", &openAIStreamReadThenErrorCloser{
				reader: strings.NewReader(""),
				err:    syscall.ECONNRESET,
			}),
			openAIResetRetryStreamResponse("rid-retry-ok", io.NopCloser(strings.NewReader(openAIResetRetryCompletedStream))),
		},
	}
	c, rec, body, svc := newOpenAIResetRetryForward(t, upstream, nil)

	result, err := svc.Forward(c.Request.Context(), c, newOpenAIResetRetryAccount(), body)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.requests, 2, "reset before any client byte must be replayed exactly once")
	require.Equal(t, upstream.requests[0].URL.String(), upstream.requests[1].URL.String(),
		"the replay must stay on the same upstream endpoint/account")
	require.Len(t, upstream.bodies, 2)
	require.Equal(t, upstream.bodies[0], upstream.bodies[1], "the replay must resend the original request body")
	require.Equal(t, 5, result.Usage.InputTokens)
	require.Contains(t, rec.Body.String(), "response.completed")
	require.NotContains(t, rec.Body.String(), "upstream_stream_read_error")
}

// 响应头到达前 TCP 连接被重置（issue 中 146/147 的形态）：同账号重放一次后成功。
func TestOpenAIForwardRetriesTransportConnectionResetBeforeResponseHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &openAIResetRetryUpstream{
		errors: []error{syscall.ECONNRESET, nil},
		responses: []*http.Response{
			nil,
			openAIResetRetryStreamResponse("rid-retry-after-header-reset", io.NopCloser(strings.NewReader(openAIResetRetryCompletedStream))),
		},
	}
	c, rec, body, svc := newOpenAIResetRetryForward(t, upstream, nil)

	result, err := svc.Forward(c.Request.Context(), c, newOpenAIResetRetryAccount(), body)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, upstream.requests, 2, "a reset before response headers must be replayed exactly once")
	require.Len(t, upstream.bodies, 2)
	require.Equal(t, upstream.bodies[0], upstream.bodies[1], "the replay must resend the original request body")
	require.Equal(t, 5, result.Usage.InputTokens)
	require.Contains(t, rec.Body.String(), "response.completed")
}

// 重放本身再次被重置：整个请求只多试一次，随后按原错误返回 failover。
func TestOpenAIForwardRetriesConnectionResetOnlyOnce(t *testing.T) {
	gin.SetMode(gin.TestMode)
	newResetResponse := func(requestID string) *http.Response {
		return openAIResetRetryStreamResponse(requestID, &openAIStreamReadThenErrorCloser{
			reader: strings.NewReader(""),
			err:    syscall.ECONNRESET,
		})
	}
	upstream := &openAIResetRetryUpstream{responses: []*http.Response{
		newResetResponse("rid-reset-first"),
		newResetResponse("rid-reset-second"),
	}}
	c, _, body, svc := newOpenAIResetRetryForward(t, upstream, nil)

	_, err := svc.Forward(c.Request.Context(), c, newOpenAIResetRetryAccount(), body)

	var failoverErr *UpstreamFailoverError
	require.ErrorAs(t, err, &failoverErr)
	require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
	require.Len(t, upstream.requests, 2, "a second reset must not start a third attempt")
}

// 已经向客户端写出字节后再重置：SSE 无法续传，不得重放（回归）。
func TestOpenAIForwardDoesNotRetryConnectionResetAfterClientOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &openAIResetRetryUpstream{
		responses: []*http.Response{
			openAIResetRetryStreamResponse("rid-reset-after-output", &openAIStreamReadThenErrorCloser{
				reader: strings.NewReader("event: response.output_text.delta\n" +
					`data: {"type":"response.output_text.delta","delta":"partial","output_index":0}` + "\n\n"),
				err: syscall.ECONNRESET,
			}),
		},
	}
	c, rec, body, svc := newOpenAIResetRetryForward(t, upstream, nil)

	_, err := svc.Forward(c.Request.Context(), c, newOpenAIResetRetryAccount(), body)

	require.Error(t, err)
	require.Contains(t, err.Error(), "stream read error")
	var failoverErr *UpstreamFailoverError
	require.False(t, errors.As(err, &failoverErr), "a post-output reset cannot be replayed")
	require.Len(t, upstream.requests, 1, "no replay once bytes reached the client")
	require.Contains(t, rec.Body.String(), "partial")
}

// 超时 / 客户端取消不是共享连接被重置，不得重放。
func TestOpenAIForwardDoesNotRetryConnectionResetOnTimeoutOrCancel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	timeoutErr := &url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: &net.OpError{
		Op: "read", Net: "tcp", Err: openAIResetRetryTimeoutError{},
	}}
	for _, tc := range []struct {
		name string
		err  error
		ctx  context.Context
	}{
		{name: "deadline_exceeded", err: &url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: context.DeadlineExceeded}},
		{name: "network_timeout", err: timeoutErr},
		{name: "client_canceled", err: &url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: syscall.ECONNRESET}, ctx: canceledOpenAIResetRetryContext()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &openAIResetRetryUpstream{
				errors: []error{tc.err},
				responses: []*http.Response{
					openAIResetRetryStreamResponse("rid-unused", io.NopCloser(strings.NewReader(openAIResetRetryCompletedStream))),
				},
			}
			c, _, body, svc := newOpenAIResetRetryForward(t, upstream, tc.ctx)

			_, err := svc.Forward(c.Request.Context(), c, newOpenAIResetRetryAccount(), body)

			require.Error(t, err)
			require.Len(t, upstream.requests, 1, "timeout/cancel must not be replayed")
		})
	}
}

// The gateway retains a replayable request while transport observers clone it.
// Exercise the guard on a truly one-shot request, rather than clearing GetBody
// on a transport-owned clone that cannot change the gateway's retained body.
func TestOpenAIResetRetryRejectsNonReplayableBody(t *testing.T) {
	c, _, _, _ := newOpenAIResetRetryForward(t, &openAIResetRetryUpstream{}, nil)
	req, err := http.NewRequest(http.MethodPost, "https://upstream.example/v1/responses", io.NopCloser(strings.NewReader("{}")))
	require.NoError(t, err)
	require.Nil(t, req.GetBody)
	require.False(t, openAIUpstreamResetRetryAllowed(c, req, c.Request.Context(), OpenAICompactKeepaliveAdjustedWrittenSize(c), true))
}

func TestOpenAIUpstreamConnectionResetClassifier(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "econnreset", err: syscall.ECONNRESET, want: true},
		{name: "wrapped_econnreset", err: &url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: &net.OpError{
			Op: "read", Net: "tcp", Err: syscall.ECONNRESET,
		}}, want: true},
		{name: "unexpected_eof", err: io.ErrUnexpectedEOF, want: true},
		{name: "http2_connection_lost", err: errors.New("http2: client connection lost"), want: true},
		{name: "http2_goaway", err: errors.New("http2: server sent GOAWAY and closed the connection; LastStreamID=3"), want: true},
		{name: "http2_stream_error", err: errors.New("stream error: stream ID 5; INTERNAL_ERROR"), want: true},
		{name: "context_canceled", err: context.Canceled, want: false},
		{name: "deadline_exceeded", err: context.DeadlineExceeded, want: false},
		{name: "timeout_text", err: errors.New("http2: timeout awaiting response headers"), want: false},
		{name: "connection_refused", err: errors.New("dial tcp 192.0.2.1:443: connect: connection refused"), want: false},
		{name: "dial_reset", err: &url.Error{Op: "Post", URL: "https://upstream.example/v1/responses", Err: &net.OpError{
			Op: "dial", Net: "tcp", Err: syscall.ECONNRESET,
		}}, want: false},
		{name: "dns", err: errors.New(`lookup upstream.example: no such host`), want: false},
		{name: "unrelated", err: errors.New("boom"), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, isOpenAIUpstreamConnectionResetError(tc.err))
		})
	}
}

type openAIResetRetryTimeoutError struct{}

func (openAIResetRetryTimeoutError) Error() string   { return "i/o timeout" }
func (openAIResetRetryTimeoutError) Timeout() bool   { return true }
func (openAIResetRetryTimeoutError) Temporary() bool { return true }

func canceledOpenAIResetRetryContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// 流式读错误在首字节前才标记为可由 Forward 重放；其他读错误保持原有 failover 语义。
func TestOpenAIStreamReadErrorMarksConnectionResetOnlyBeforeOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name      string
		payload   string
		err       error
		wantReset bool
	}{
		{name: "reset_before_output", payload: "", err: syscall.ECONNRESET, wantReset: true},
		{name: "unexpected_eof_before_output", payload: "", err: io.ErrUnexpectedEOF, wantReset: true},
		{name: "other_read_error", payload: "", err: errors.New("boom"), wantReset: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			svc := &OpenAIGatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
			resp := openAIResetRetryStreamResponse("rid-stream-reset", &openAIStreamReadThenErrorCloser{
				reader: strings.NewReader(tc.payload),
				err:    tc.err,
			})

			_, err := svc.handleStreamingResponse(c.Request.Context(), resp, c, newOpenAIResetRetryAccount(), time.Now(), "gpt-5.5", "gpt-5.5")

			var failoverErr *UpstreamFailoverError
			require.ErrorAs(t, err, &failoverErr)
			require.Equal(t, tc.wantReset, failoverErr.ConnectionResetBeforeOutput)
			require.False(t, c.Writer.Written(), "no client-visible byte before the first output")
		})
	}
}

func TestOpenAIForwardConnectionResetBudgetSurvivesAccountSwitch(t *testing.T) {
	upstream := &openAIResetRetryUpstream{errors: []error{syscall.ECONNRESET, syscall.ECONNRESET, syscall.ECONNRESET}}
	c, _, body, svc := newOpenAIResetRetryForward(t, upstream, nil)
	first := newOpenAIResetRetryAccount()
	_, err := svc.Forward(c.Request.Context(), c, first, body)
	var failover *UpstreamFailoverError
	require.ErrorAs(t, err, &failover)
	require.True(t, failover.TransportFailure)
	require.Len(t, upstream.requests, 2)

	second := newOpenAIResetRetryAccount()
	second.ID++
	_, err = svc.Forward(c.Request.Context(), c, second, body)
	require.ErrorAs(t, err, &failover)
	require.True(t, failover.TransportFailure)
	require.Len(t, upstream.requests, 3, "a later Forward must not regain the reset replay")
	require.True(t, first.Schedulable)
	require.True(t, second.Schedulable)
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(first))
	require.False(t, svc.isOpenAIAccountRuntimeBlocked(second))
}

func TestOpenAIForwardConnectionResetKeepsSentPluginNoReplay(t *testing.T) {
	upstream := &openAIResetRetryUpstream{errors: []error{
		&PluginTransportError{Code: "transport_error", RequestSent: true, cause: syscall.ECONNRESET},
	}}
	c, _, body, svc := newOpenAIResetRetryForward(t, upstream, nil)
	_, err := svc.Forward(c.Request.Context(), c, newOpenAIResetRetryAccount(), body)
	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover))
	require.Len(t, upstream.requests, 1)
	require.False(t, openAIUpstreamResetRetryBudgetForRequest(c).Load())
}

func TestOpenAIForwardConnectionResetPreservesAttributionAttempt(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint(stream), func(t *testing.T) {
			upstream := &openAIResetRetryUpstream{errors: []error{syscall.ECONNRESET}}
			if stream {
				upstream.errors = nil
				upstream.responses = []*http.Response{openAIResetRetryStreamResponse("attribution-reset", &openAIStreamReadThenErrorCloser{
					reader: strings.NewReader(""), err: syscall.ECONNRESET,
				})}
			}
			ctx := context.WithValue(context.Background(), attributionExecutionContextKey{}, true)
			c, _, body, svc := newOpenAIResetRetryForward(t, upstream, ctx)
			_, err := svc.Forward(ctx, c, newOpenAIResetRetryAccount(), body)
			require.Error(t, err)
			require.Len(t, upstream.requests, 1)
			require.False(t, openAIUpstreamResetRetryBudgetForRequest(c).Load())
		})
	}
}

func TestOpenAIUpstreamResetRetryBudgetSharedAndAtomic(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	budget := openAIUpstreamResetRetryBudgetForRequest(c)
	require.Same(t, budget, openAIUpstreamResetRetryBudgetForRequest(c))
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if openAIUpstreamResetRetryBudgetForRequest(c).CompareAndSwap(false, true) {
				winners.Add(1)
			}
		})
	}
	wg.Wait()
	require.Equal(t, int32(1), winners.Load())
	other, _ := gin.CreateTestContext(httptest.NewRecorder())
	require.False(t, openAIUpstreamResetRetryBudgetForRequest(other).Load())
}
