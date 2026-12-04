package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDeepSeekToolResponseBillable(t *testing.T) {
	tests := []struct {
		name, operation, body string
		billable, invalid     bool
	}{
		{"search one", "search", `{"results":[{"url":"https://example.com"}]}`, true, false},
		{"search multiple", "search", `{"results":[{"url":"https://example.com"},{"url":"https://other.example"}]}`, true, false},
		{"search empty", "search", `{"results":[]}`, false, false},
		{"search missing", "search", `{}`, false, true},
		{"search null", "search", `{"results":null}`, false, true},
		{"search error", "search", `{"error":{"message":"failed"}}`, false, true},
		{"search results with error", "search", `{"error":{"message":"failed"},"results":[{"url":"https://example.com"}]}`, false, true},
		{"search null error", "search", `{"error":null,"results":[{"url":"https://example.com"}]}`, true, false},
		{"search wrong array", "search", `{"results":{}}`, false, true},
		{"search string result", "search", `{"results":["not a result"]}`, false, true},
		{"search null result", "search", `{"results":[null]}`, false, true},
		{"search truncated", "search", `{"results":[{"url":"https://example.com"}`, false, true},
		{"fetch content", "fetch", `{"title":"Page","content":"body"}`, true, false},
		{"fetch content with error", "fetch", `{"error":{"message":"failed"},"content":"partial body"}`, false, true},
		{"fetch null error", "fetch", `{"error":null,"content":"body"}`, true, false},
		{"fetch empty", "fetch", `{"content":""}`, false, false},
		{"fetch whitespace", "fetch", `{"content":" \n\t "}`, false, false},
		{"fetch null", "fetch", `{"content":null}`, false, true},
		{"fetch missing", "fetch", `{"title":"Page"}`, false, true},
		{"fetch wrong type", "fetch", `{"content":4}`, false, true},
		{"fetch malformed", "fetch", `<html>error</html>`, false, true},
		{"unknown", "other", `{}`, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			billable, err := deepSeekToolResponseBillable(tt.operation, []byte(tt.body))
			require.Equal(t, tt.billable, billable)
			if tt.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func deepSeekToolTestAccount(t *testing.T, baseURL string) *Account {
	t.Helper()
	account := &Account{ID: 73, Platform: PlatformDeepseek, Type: AccountTypeAPIKey, Status: StatusActive, Concurrency: 1}
	require.NoError(t, json.Unmarshal([]byte(`{"api_key":"sk-deepseek-test","base_url":`+strconv.Quote(baseURL)+`}`), &account.Credentials))
	return account
}

func deepSeekToolTestContext(body string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/tools/search", strings.NewReader(body))
	return c
}

func TestForwardDeepSeekToolPreservesWireAndUniqueCalls(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, baseURL := range []string{"https://api.deepseek.com", "https://api.deepseek.com/", "https://api.deepseek.com/v1", "https://api.deepseek.com/v1/"} {
		t.Run(baseURL, func(t *testing.T) {
			account := deepSeekToolTestAccount(t, baseURL)
			account.ProxyID = new(int64(5))
			account.Proxy = &Proxy{ID: 5, Protocol: "http", Host: "proxy.example", Port: 8080, Status: StatusActive}
			upstreamBody := `{ "results": [{"title":"Page","url":"https://example.com","future_field":true}] }`
			closed := &passthroughCloseTrackingReadCloser{Reader: strings.NewReader(upstreamBody)}
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: make(http.Header), Body: closed}}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			body := `{"query":"example","count":10,"unknown":true}`
			context := deepSeekToolTestContext(body)
			context.Request.Header.Set("X-Request-ID", "client-same")
			first, err := gateway.ForwardDeepSeekTool(context.Request.Context(), context, account, "search", []byte(body))
			require.NoError(t, err)
			require.True(t, first.Billable)
			require.Equal(t, upstreamBody, string(first.Body))
			require.Equal(t, "https://api.deepseek.com/v1/tools/search", upstream.lastReq.URL.String())
			require.Equal(t, "Bearer sk-deepseek-test", upstream.lastReq.Header.Get("Authorization"))
			require.Equal(t, "application/json", upstream.lastReq.Header.Get("Content-Type"))
			require.Equal(t, body, string(upstream.lastBody))
			require.Equal(t, "http://proxy.example:8080", upstream.lastProxyURL)
			require.True(t, closed.closed)
			require.False(t, context.Writer.Written())
			_, err = uuid.Parse(first.CallID)
			require.NoError(t, err)
			upstream.resp.Body = io.NopCloser(strings.NewReader(`{"content":"page"}`))
			second, err := gateway.ForwardDeepSeekTool(context.Request.Context(), context, account, "fetch", []byte(`{"url":"https://target.example/page"}`))
			require.NoError(t, err)
			require.True(t, second.Billable)
			require.NotEqual(t, first.CallID, second.CallID)
			require.Equal(t, "https://api.deepseek.com/v1/tools/fetch", upstream.lastReq.URL.String())
			require.Equal(t, 2, len(upstream.requests))
		})
	}
}

func TestForwardDeepSeekToolOnlyCompleteNonemptyHTTP200Bills(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tests := []struct {
		name              string
		status            int
		operation, body   string
		billable, invalid bool
	}{
		{"success", 200, "search", `{"results":[{"url":"https://example.com"}]}`, true, false},
		{"empty", 200, "search", `{"results":[]}`, false, false},
		{"no results", 200, "search", `{}`, false, true},
		{"results with error", 200, "search", `{"error":{"message":"failed"},"results":[{}]}`, false, true},
		{"content with error", 200, "fetch", `{"error":{"message":"failed"},"content":"body"}`, false, true},
		{"malformed", 200, "search", `{invalid`, false, true},
		{"truncated", 200, "fetch", `{"content":"page`, false, true},
		{"HTTP 201 not billed", 201, "fetch", `{"content":"page"}`, false, false},
		{"redirect", 302, "search", `{"results":[{"url":"https://example.com"}]}`, false, false},
		{"bad request", 400, "search", `{"error":{"message":"bad query"}}`, false, false},
		{"cyber", 403, "search", `{"error":{"code":"cyber_policy","message":"blocked"}}`, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: tt.status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tt.body))}}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			result, err := gateway.ForwardDeepSeekTool(context.Background(), deepSeekToolTestContext(`{}`), deepSeekToolTestAccount(t, "https://api.deepseek.com"), tt.operation, []byte(`{}`))
			if tt.invalid {
				require.Error(t, err)
				require.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.billable, result.Billable)
			require.Equal(t, tt.body, string(result.Body))
			require.Len(t, upstream.requests, 1)
		})
	}
}

func TestForwardDeepSeekToolNetworkAndCyberDoNotPenalize(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, cyber := range []bool{false, true} {
		t.Run(strconv.FormatBool(cyber), func(t *testing.T) {
			account := deepSeekToolTestAccount(t, "https://api.deepseek.com")
			repository := &alphaSearchAccountStateRepo{account: account}
			upstream := &httpUpstreamRecorder{err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}}
			if cyber {
				upstream.err = nil
				upstream.resp = &http.Response{StatusCode: 403, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":"cyber_policy","message":"blocked"}}`))}
			}
			cfg := &config.Config{}
			gateway := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream, accountRepo: repository, rateLimitService: NewRateLimitService(repository, nil, cfg, nil, nil)}
			result, err := gateway.ForwardDeepSeekTool(context.Background(), deepSeekToolTestContext(`{}`), account, "search", []byte(`{"query":"q"}`))
			if cyber {
				require.NoError(t, err)
				require.False(t, result.Billable)
			}
			if !cyber {
				var failover *UpstreamFailoverError
				require.ErrorAs(t, err, &failover)
				require.True(t, failover.TransportFailure)
				require.Nil(t, result)
			}
			require.Zero(t, repository.setErrorCalls)
			require.Equal(t, StatusActive, account.Status)
			require.Nil(t, account.TempUnschedulableUntil)
			require.Len(t, upstream.requests, 1)
		})
	}
}

func TestForwardDeepSeekToolTruncatedReaderAndBodyLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, readFailure := range []bool{false, true} {
		cfg := &config.Config{}
		cfg.Gateway.UpstreamResponseReadMaxBytes = 16
		var reader io.ReadCloser = io.NopCloser(strings.NewReader(`{"content":"a page that is too large"}`))
		if readFailure {
			reader = passthroughErrReadCloser{err: io.ErrUnexpectedEOF}
		}
		upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: make(http.Header), Body: reader}}
		account := deepSeekToolTestAccount(t, "https://api.deepseek.com")
		repository := &alphaSearchAccountStateRepo{account: account}
		gateway := &OpenAIGatewayService{cfg: cfg, httpUpstream: upstream, accountRepo: repository, rateLimitService: NewRateLimitService(repository, nil, cfg, nil, nil)}
		result, err := gateway.ForwardDeepSeekTool(context.Background(), deepSeekToolTestContext(`{}`), account, "fetch", []byte(`{"url":"https://example.com"}`))
		require.Error(t, err)
		require.Nil(t, result)
		require.Zero(t, repository.setErrorCalls)
		require.Equal(t, StatusActive, account.Status)
		require.Nil(t, account.TempUnschedulableUntil)
		require.Len(t, upstream.requests, 1)
		var failover *UpstreamFailoverError
		if readFailure {
			require.ErrorAs(t, err, &failover)
			require.True(t, failover.TransportFailure)
			continue
		}
		require.ErrorIs(t, err, ErrUpstreamResponseBodyTooLarge)
		require.False(t, errors.As(err, &failover))
	}
}

func TestForwardDeepSeekToolReturnsRetryDecisionAfterOnePhysicalCall(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, status := range []int{429, 500, 503} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			account := deepSeekToolTestAccount(t, "https://api.deepseek.com")
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"try later"}}`))}}
			gateway := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
			ctx := deepSeekToolTestContext(`{}`)
			result, err := gateway.ForwardDeepSeekTool(context.Background(), ctx, account, "search", []byte(`{"query":"q"}`))
			require.Nil(t, result)
			var failover *UpstreamFailoverError
			require.ErrorAs(t, err, &failover)
			require.Equal(t, status, failover.StatusCode)
			require.Len(t, upstream.requests, 1)
			require.False(t, ctx.Writer.Written())
		})
	}
}
