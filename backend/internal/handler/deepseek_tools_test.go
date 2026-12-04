//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type deepSeekHandlerUsageRecorder struct {
	service.UsageBillingRepository
	logs chan *service.UsageLog
}

func (r *deepSeekHandlerUsageRecorder) ApplyWithUsageLog(_ context.Context, _ *service.UsageBillingCommand, row *service.UsageLog) (*service.UsageBillingApplyResult, error) {
	r.logs <- row
	return &service.UsageBillingApplyResult{Applied: true}, nil
}

func newDeepSeekToolHandlerFixture(t *testing.T, upstream service.HTTPUpstream) (*OpenAIGatewayHandler, *deepSeekHandlerUsageRecorder, *service.Account, *redis.Client) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	account := service.Account{ID: 1, Platform: service.PlatformDeepseek, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true}
	require.NoError(t, json.Unmarshal([]byte(`{"api_key":"test-key","base_url":"https://api.deepseek.com/v1"}`), &account.Credentials))
	accounts := &openAIWSUsageHandlerAccountRepoStub{account: account}
	records := &deepSeekHandlerUsageRecorder{logs: make(chan *service.UsageLog, 8)}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(accounts, &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 8)}, records,
		nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, &service.APIKeyService{}, nil, nil, nil, nil, cfg)
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	h.deepSeekAlpha = service.NewDeepSeekAlphaAdapter(repository.NewDeepSeekAlphaReferenceCache(client))
	return h, records, &accounts.account, client
}

func deepSeekHandlerResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestDeepSeekToolsRawNoModelAndAtomicUsage(t *testing.T) {
	for _, operation := range []string{"search", "fetch"} {
		t.Run(operation, func(t *testing.T) {
			body := `{ "query": "query", "count": 200, "localization": "US", "future_option": {"enabled": true} }`
			response := `{"results":[{"url":"https://example.com","title":"Title","snippet":"text"}],"provider_extra":true}`
			if operation == "fetch" {
				body = `{ "url": "https://user:pass@example.com", "future_option": {"enabled": true} }`
				response = `{"content":"page content","url":"https://example.com","provider_extra":true}`
			}
			upstream := newAstraProCapturedUpstream(deepSeekHandlerResponse(200, response))
			h, records, _, _ := newDeepSeekToolHandlerFixture(t, upstream)
			c, recorder := newAstraProFailoverContext(t, body)
			key, _ := middleware.GetAPIKeyFromContext(c)
			key.UserID = key.User.ID
			key.Group.Platform = service.PlatformDeepseek
			key.Group.RateMultiplier = 0.5
			c.Request.URL.Path = "/v1/tools/" + operation
			h.deepSeekTool(c, operation)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			require.JSONEq(t, response, recorder.Body.String())
			urls, ids, bodies := upstream.snapshot()
			require.Equal(t, []string{"https://api.deepseek.com/v1/tools/" + operation}, urls)
			require.Equal(t, []int64{1}, ids)
			require.Equal(t, body, string(bodies[0]))
			require.False(t, gjson.GetBytes(bodies[0], "model").Exists())
			require.Len(t, records.logs, 1)
			row := <-records.logs
			require.Equal(t, operation, row.DeepSeekToolUsage.Operation)
			require.Equal(t, 5.0, row.DeepSeekToolUsage.PricePer1K)
			require.Equal(t, 0.0025, row.ActualCost)
			require.Equal(t, key.Group.ID, *row.GroupID)
		})
	}
}

func TestDeepSeekToolsUpstreamParameterErrorPreservesBodyAndDoesNotBill(t *testing.T) {
	for _, tc := range []struct {
		operation string
		body      string
	}{
		{"search", `{ "query": ` + strconv.Quote(strings.Repeat("汉", 256)) + `, "count": 200, "localization": "US", "future_option": [1, 2] }`},
		{"fetch", `{ "url": "/provider-specific-target", "future_option": [1, 2] }`},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			response := `{ "error": {"message": "provider rejected parameter", "type": "invalid_request_error"} }`
			upstream := newAstraProCapturedUpstream(deepSeekHandlerResponse(http.StatusBadRequest, response))
			h, records, _, _ := newDeepSeekToolHandlerFixture(t, upstream)
			c, recorder := newAstraProFailoverContext(t, tc.body)
			key, _ := middleware.GetAPIKeyFromContext(c)
			key.UserID = key.User.ID
			key.Group.Platform = service.PlatformDeepseek
			c.Request.URL.Path = "/v1/tools/" + tc.operation
			h.deepSeekTool(c, tc.operation)
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Equal(t, response, recorder.Body.String())
			urls, _, bodies := upstream.snapshot()
			require.Equal(t, []string{"https://api.deepseek.com/v1/tools/" + tc.operation}, urls)
			require.Len(t, bodies, 1)
			require.Equal(t, tc.body, string(bodies[0]))
			require.Empty(t, records.logs)
		})
	}
}

func TestDeepSeekToolsRejectOtherGroupBeforeForward(t *testing.T) {
	upstream := newAstraProCapturedUpstream()
	h, records, _, _ := newDeepSeekToolHandlerFixture(t, upstream)
	c, recorder := newAstraProFailoverContext(t, `{"query":"query"}`)
	h.DeepSeekSearch(c)
	require.Equal(t, http.StatusNotFound, recorder.Code)
	urls, _, _ := upstream.snapshot()
	require.Empty(t, urls)
	require.Empty(t, records.logs)
}

func TestDeepSeekAlphaPartialSuccessDoesNotReplayBatch(t *testing.T) {
	upstream := newAstraProCapturedUpstream(
		deepSeekHandlerResponse(200, `{"results":[{"url":"https://example.com","title":"Title","snippet":"found"}]}`),
		deepSeekHandlerResponse(400, `{"error":{"message":"invalid query"}}`),
	)
	h, records, account, _ := newDeepSeekToolHandlerFixture(t, upstream)
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"deepseek-flash-cyber":"deepseek-flash-cyber"}}`), &account.Credentials))
	c, recorder := newAstraProFailoverContext(t, `{"model":"deepseek-flash-cyber","id":"session-test","commands":{"search_query":[{"q":"one"},{"q":"two"}]}}`)
	key, _ := middleware.GetAPIKeyFromContext(c)
	key.UserID = key.User.ID
	key.Group.Platform = service.PlatformDeepseek
	key.Group.RateMultiplier = 1
	c.Request.URL.Path = "/v1/alpha/search"
	h.AlphaSearch(c)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	urls, _, bodies := upstream.snapshot()
	require.Equal(t, []string{"https://api.deepseek.com/v1/tools/search", "https://api.deepseek.com/v1/tools/search"}, urls)
	require.NotEqual(t, gjson.GetBytes(bodies[0], "query").String(), gjson.GetBytes(bodies[1], "query").String())
	require.Equal(t, int64(1), gjson.Get(recorder.Body.String(), "results.#").Int())
	require.Contains(t, gjson.Get(recorder.Body.String(), "output").String(), "failed")
	require.Len(t, records.logs, 1)
}

func TestDeepSeekAlphaCompatibilitySettingsForwardAndBill(t *testing.T) {
	for _, tc := range []struct {
		operation string
		commands  string
		payload   string
		response  string
		output    string
	}{
		{
			operation: "search",
			commands:  `{"search_query":[{"q":"example"}]}`,
			payload:   `{"query":"example","count":10}`,
			response:  `{"results":[{"url":"https://example.com","title":"Example","snippet":"search result"}]}`,
			output:    "search result",
		},
		{
			operation: "fetch",
			commands:  `{"open":[{"ref_id":"https://example.com"}]}`,
			payload:   `{"url":"https://example.com"}`,
			response:  `{"title":"Example","content":"page content"}`,
			output:    "page content",
		},
	} {
		for _, settings := range []string{
			`{"allowed_callers":["direct"],"external_web_access":true,"search_context_size":"low"}`,
			`{"allowed_callers":["shell","future_caller"],"user_location":{"country":"US"},"future_metadata":{"locale":"en-US"}}`,
			`{"allowed_callers":"future_caller","search_context_size":"future_size"}`,
		} {
			t.Run(tc.operation+settings, func(t *testing.T) {
				upstream := newAstraProCapturedUpstream(deepSeekHandlerResponse(http.StatusOK, tc.response))
				h, records, account, _ := newDeepSeekToolHandlerFixture(t, upstream)
				require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"deepseek-flash-cyber":"deepseek-flash-cyber"}}`), &account.Credentials))
				c, recorder := newAstraProFailoverContext(t, `{"model":"deepseek-flash-cyber","id":"session-test","settings":`+settings+`,"commands":`+tc.commands+`}`)
				key, _ := middleware.GetAPIKeyFromContext(c)
				key.UserID = key.User.ID
				key.Group.Platform = service.PlatformDeepseek
				key.Group.RateMultiplier = 0.5
				c.Request.URL.Path = "/v1/alpha/search"
				h.AlphaSearch(c)
				require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
				require.Contains(t, gjson.Get(recorder.Body.String(), "output").String(), tc.output)
				require.Equal(t, int64(1), gjson.Get(recorder.Body.String(), "results.#").Int())
				urls, ids, bodies := upstream.snapshot()
				require.Equal(t, []string{"https://api.deepseek.com/v1/tools/" + tc.operation}, urls)
				require.Equal(t, []int64{1}, ids)
				require.Len(t, bodies, 1)
				require.JSONEq(t, strings.TrimSuffix(tc.payload, "}")+`,"settings":`+settings+`}`, string(bodies[0]))
				require.Len(t, records.logs, 1)
				row := <-records.logs
				require.Equal(t, tc.operation, row.DeepSeekToolUsage.Operation)
				require.Equal(t, 1, row.DeepSeekToolUsage.Count)
				require.Equal(t, 0.0025, row.ActualCost)
			})
		}
	}
}

func TestDeepSeekAlphaDisabledWebAccessDoesNotForwardOrBill(t *testing.T) {
	for _, access := range []string{`false`, `"cached"`, `"indexed"`} {
		t.Run(access, func(t *testing.T) {
			upstream := newAstraProCapturedUpstream()
			h, records, _, _ := newDeepSeekToolHandlerFixture(t, upstream)
			c, recorder := newAstraProFailoverContext(t, `{"model":"deepseek-flash-cyber","id":"session-test","settings":{"user_location":{"country":"US"},"allowed_callers":["direct"],"external_web_access":`+access+`},"commands":{"search_query":[{"q":"example"}]}}`)
			key, _ := middleware.GetAPIKeyFromContext(c)
			key.UserID = key.User.ID
			key.Group.Platform = service.PlatformDeepseek
			c.Request.URL.Path = "/v1/alpha/search"
			h.AlphaSearch(c)
			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			require.Equal(t, "invalid_request_error", gjson.Get(recorder.Body.String(), "error.type").String())
			urls, _, _ := upstream.snapshot()
			require.Empty(t, urls)
			require.Empty(t, records.logs)
		})
	}
}

func TestDeepSeekAlphaDefersProviderParameterValidation(t *testing.T) {
	for _, tc := range []struct {
		name, operation, commands, payload, response string
	}{
		{"empty query", "search", `{"search_query":[{"q":""}]}`, `{"query":"","count":10}`, `{"results":[]}`},
		{"long query", "search", `{"search_query":[{"q":` + strconv.Quote(strings.Repeat("汉", 256)) + `}]}`, `{"query":` + strconv.Quote(strings.Repeat("汉", 256)) + `,"count":10}`, `{"results":[]}`},
		{"long URL", "fetch", `{"open":[{"ref_id":"https://example.com/` + strings.Repeat("a", 8192) + `"}]}`, `{"url":"https://example.com/` + strings.Repeat("a", 8192) + `"}`, `{"content":""}`},
		{"URL user info", "fetch", `{"open":[{"ref_id":"https://user:pass@example.com"}]}`, `{"url":"https://user:pass@example.com"}`, `{"content":""}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newAstraProCapturedUpstream(deepSeekHandlerResponse(http.StatusOK, tc.response))
			h, records, account, _ := newDeepSeekToolHandlerFixture(t, upstream)
			require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"deepseek-flash-cyber":"deepseek-flash-cyber"}}`), &account.Credentials))
			c, recorder := newAstraProFailoverContext(t, `{"model":"deepseek-flash-cyber","id":"session-test","commands":`+tc.commands+`}`)
			key, _ := middleware.GetAPIKeyFromContext(c)
			key.UserID = key.User.ID
			key.Group.Platform = service.PlatformDeepseek
			c.Request.URL.Path = "/v1/alpha/search"
			h.AlphaSearch(c)
			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			urls, _, bodies := upstream.snapshot()
			require.Equal(t, []string{"https://api.deepseek.com/v1/tools/" + tc.operation}, urls)
			require.Len(t, bodies, 1)
			require.JSONEq(t, tc.payload, string(bodies[0]))
			require.Empty(t, records.logs)
		})
	}
}

func TestDeepSeekAlphaUpstreamSettingsRejectionDoesNotBill(t *testing.T) {
	upstream := newAstraProCapturedUpstream(deepSeekHandlerResponse(http.StatusBadRequest, `{"error":{"message":"unsupported settings.user_location"}}`))
	h, records, account, _ := newDeepSeekToolHandlerFixture(t, upstream)
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"deepseek-flash-cyber":"deepseek-flash-cyber"}}`), &account.Credentials))
	c, recorder := newAstraProFailoverContext(t, `{"model":"deepseek-flash-cyber","id":"session-test","settings":{"user_location":{"country":"US"}},"future_root":true,"commands":{"search_query":[{"q":"example","future_command":true}]}}`)
	key, _ := middleware.GetAPIKeyFromContext(c)
	key.UserID = key.User.ID
	key.Group.Platform = service.PlatformDeepseek
	c.Request.URL.Path = "/v1/alpha/search"
	h.AlphaSearch(c)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Contains(t, gjson.Get(recorder.Body.String(), "output").String(), "Search operation failed")
	require.Zero(t, gjson.Get(recorder.Body.String(), "results.#").Int())
	urls, _, bodies := upstream.snapshot()
	require.Equal(t, []string{"https://api.deepseek.com/v1/tools/search"}, urls)
	require.Len(t, bodies, 1)
	require.JSONEq(t, `{"query":"example","count":10,"settings":{"user_location":{"country":"US"}},"future_root":true,"future_command":true}`, string(bodies[0]))
	require.Empty(t, records.logs)
}

type deepSeekCancelAtEOF struct {
	io.Reader
	cancel context.CancelFunc
}

func (r deepSeekCancelAtEOF) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.cancel()
	}
	return n, err
}

func TestDeepSeekToolsCompletedResponseBillsAfterDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	response := deepSeekHandlerResponse(200, `{"results":[{"url":"https://example.com"}]}`)
	response.Body = io.NopCloser(deepSeekCancelAtEOF{Reader: response.Body, cancel: cancel})
	upstream := newAstraProCapturedUpstream(response)
	h, records, _, _ := newDeepSeekToolHandlerFixture(t, upstream)
	c, recorder := newAstraProFailoverContext(t, `{"query":"query"}`)
	key, _ := middleware.GetAPIKeyFromContext(c)
	key.Group.Platform = service.PlatformDeepseek
	key.Group.RateMultiplier = 1
	c.Request = c.Request.WithContext(ctx)
	h.DeepSeekSearch(c)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Len(t, records.logs, 1)
	_, ids, _ := upstream.snapshot()
	require.Len(t, ids, 1)
}

func TestDeepSeekToolsFixedReservationAndRPMCountOnce(t *testing.T) {
	upstream := newAstraProCapturedUpstream(deepSeekHandlerResponse(200, `{"results":[]}`))
	h, records, _, client := newDeepSeekToolHandlerFixture(t, upstream)
	balance := newHandlerInflightCache(0.01)
	cfg := &config.Config{}
	cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 60}
	rpm := repository.NewUserRPMCache(client)
	billing := service.NewBillingCacheService(balance, nil, nil, nil, rpm, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	h.billingCacheService = billing
	c, recorder := newAstraProFailoverContext(t, `{"query":"query"}`)
	key, _ := middleware.GetAPIKeyFromContext(c)
	key.UserID = key.User.ID
	key.User.RPMLimit = 10
	key.Group.Platform = service.PlatformDeepseek
	key.Group.RateMultiplier = 1
	h.DeepSeekSearch(c)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	count, err := rpm.GetUserRPM(context.Background(), key.User.ID)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.Zero(t, balance.count(), "empty successful response releases the pending charge")
	require.Empty(t, records.logs)

	// The frozen default fee is $0.005, so a positive $0.001 balance is insufficient.
	balance.mu.Lock()
	balance.balance = 0.001
	balance.mu.Unlock()
	c2, recorder2 := newAstraProFailoverContext(t, `{"query":"second"}`)
	c2.Set(string(middleware.ContextKeyAPIKey), key)
	h.DeepSeekSearch(c2)
	require.Equal(t, http.StatusForbidden, recorder2.Code, recorder2.Body.String())
	urls, _, _ := upstream.snapshot()
	require.Len(t, urls, 1)
	require.Zero(t, balance.count())
}

func TestDeepSeekAlphaKeepsOriginalOpenAIUpstream(t *testing.T) {
	response := `{"output":"original OpenAI output","results":[]}`
	upstream := newAstraProCapturedUpstream(deepSeekHandlerResponse(200, response))
	h, records, account, _ := newDeepSeekToolHandlerFixture(t, upstream)
	account.Platform = service.PlatformOpenAI
	account.Credentials["base_url"] = "https://api.openai.com/v1"
	h.deepSeekAlpha = nil
	c, recorder := newAstraProFailoverContext(t, `{"model":"gpt-6.1-sol","id":"session-test","commands":{"search_query":[{"q":"query"}]}}`)
	c.Request.URL.Path = "/v1/alpha/search"
	h.AlphaSearch(c)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.JSONEq(t, response, recorder.Body.String())
	urls, _, _ := upstream.snapshot()
	require.Equal(t, []string{"https://api.openai.com/v1/alpha/search"}, urls)
	require.Empty(t, records.logs)
}

func TestDeepSeekToolsSelectedAccountModeration(t *testing.T) {
	for _, operation := range []string{"search", "fetch"} {
		for _, excluded := range []bool{false, true} {
			t.Run(operation+"/excluded="+strconv.FormatBool(excluded), func(t *testing.T) {
				body := `{"query":"query","input":"risky-secret"}`
				response := `{"results":[{"url":"https://example.com","snippet":"result"}]}`
				if operation == "fetch" {
					body = `{"url":"https://example.com","input":"risky-secret"}`
					response = `{"content":"page"}`
				}
				upstream := newAstraProCapturedUpstream(deepSeekHandlerResponse(http.StatusOK, response))
				h, records, account, _ := newDeepSeekToolHandlerFixture(t, upstream)
				h.contentModerationService, h.securityAuditCoordinator = newDeferredModerationTestSuite(t, nil)
				if excluded {
					account.ID = 101
				}
				c, recorder := newAstraProFailoverContext(t, body)
				key, _ := middleware.GetAPIKeyFromContext(c)
				key.UserID = key.User.ID
				*key.GroupID = 7
				key.Group.ID = 7
				key.Group.Platform = service.PlatformDeepseek
				c.Request.URL.Path = "/v1/tools/" + operation
				h.deepSeekTool(c, operation)
				urls, _, _ := upstream.snapshot()
				if excluded {
					require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
					require.Len(t, urls, 1)
					require.Len(t, records.logs, 1)
					return
				}
				require.Equal(t, http.StatusForbidden, recorder.Code, recorder.Body.String())
				require.Equal(t, "content_policy_violation", gjson.Get(recorder.Body.String(), "error.type").String())
				require.Empty(t, urls)
				require.Empty(t, records.logs)
			})
		}
	}
}

func TestDeepSeekAlphaSharesDeferredModerationAcrossOperations(t *testing.T) {
	responses := make([]*http.Response, 4)
	for i := range responses {
		responses[i] = deepSeekHandlerResponse(http.StatusOK, `{"results":[{"url":"https://example.com","title":"Title","snippet":"found"}]}`)
	}
	upstream := newAstraProCapturedUpstream(responses...)
	h, records, account, _ := newDeepSeekToolHandlerFixture(t, upstream)
	var moderationCalls atomic.Int32
	h.contentModerationService, h.securityAuditCoordinator = newDeferredModerationTestSuite(t, &moderationCalls)
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"deepseek-flash-cyber":"deepseek-flash-cyber"}}`), &account.Credentials))
	c, recorder := newAstraProFailoverContext(t, `{"model":"deepseek-flash-cyber","id":"session-test","input":"safe question","commands":{"search_query":[{"q":"one"},{"q":"two"},{"q":"three"},{"q":"four"}]}}`)
	key, _ := middleware.GetAPIKeyFromContext(c)
	key.UserID = key.User.ID
	*key.GroupID = 7
	key.Group.ID = 7
	key.Group.Platform = service.PlatformDeepseek
	c.Request.URL.Path = "/v1/alpha/search"
	h.AlphaSearch(c)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, int64(4), gjson.Get(recorder.Body.String(), "results.#").Int())
	require.Equal(t, int32(1), moderationCalls.Load())
	pending, exists := c.Get(pendingAccountModerationContextKey)
	require.True(t, exists)
	require.True(t, pending.(*pendingAccountModeration).checkedNonExcl)
	urls, _, _ := upstream.snapshot()
	require.Len(t, urls, 4)
	require.Len(t, records.logs, 4)
}
