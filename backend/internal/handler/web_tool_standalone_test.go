//go:build unit

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

const standaloneAlphaBody = `{"model":"deepseek-flash-cyber","id":"client-session","commands":{"search_query":[{"q":"first","recency":7},{"q":"second"}],"response_length":"short"},"settings":{"search_context_size":"low","future_option":true},"max_output_tokens":300,"input":[{"role":"user","content":"private conversation"}]}`

func standaloneRequest(t *testing.T, exec *webExecution, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	settings, err := json.Marshal(exec.cfg)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(`{"web_tool_delegation":`+string(settings)+`}`), &exec.primary.Extra))
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("X-Client-Request-Id", "source-only")
	c.Set(string(middleware.ContextKeyAPIKey), exec.key)
	c.Set(string(middleware.ContextKeyUser), exec.subject)
	switch path {
	case "/v1/alpha/search":
		exec.handler.AlphaSearch(c)
	case "/v1/tools/search":
		exec.handler.DeepSeekSearch(c)
	case "/v1/tools/fetch":
		exec.handler.DeepSeekFetch(c)
	default:
		t.Fatal("unexpected test endpoint")
	}
	return rec
}

func TestStandaloneAlphaDelegatesNativeBatch(t *testing.T) {
	const response = `{ "output":"search results","results":[{"type":"future","ref_id":"ref1"}],"encrypted_output":"opaque","other":123 }`
	up := &webToolTestUpstream{responses: []*http.Response{
		deepSeekHandlerResponse(200, response), deepSeekHandlerResponse(200, response), deepSeekHandlerResponse(200, response),
	}}
	exec, records, direct := testWebExecution(t, service.PlatformOpenAI, up)
	exec.primary.Platform, exec.key.Group.Platform = service.PlatformOpenAI, service.PlatformOpenAI
	exec.cfg.Provider, exec.cfg.OpenAIModel = "openai", "gpt-6.3-astra"
	for i, body := range []string{
		standaloneAlphaBody,
		`{"model":"deepseek-flash-cyber","id":"client-session","commands":{"open":[{"ref_id":"ref1"}]}}`,
		strings.Replace(standaloneAlphaBody, "client-session", "other-session", 1),
	} {
		rec := standaloneRequest(t, exec, "/v1/alpha/search", body)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, response, rec.Body.String())
		require.Len(t, up.ids, i+1)
		require.Equal(t, int64(32), up.ids[i])
		require.Equal(t, "/v1/alpha/search", up.paths[i])
		require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(up.bodies[i], "model").Str)
		require.JSONEq(t, gjson.Get(body, "commands").Raw, gjson.GetBytes(up.bodies[i], "commands").Raw)
		require.NotContains(t, string(up.bodies[i]), "private conversation")
		require.NotContains(t, string(up.bodies[i]), "client-session")
		require.Empty(t, up.headers[i].Get("X-Client-Request-Id"))
		require.Empty(t, direct.created)
		require.Len(t, records.logs, 1)
		row := <-records.logs
		require.Equal(t, exec.key.ID, row.APIKeyID)
		require.Equal(t, exec.key.GroupID, row.GroupID)
		require.Equal(t, int64(32), row.AccountID)
		require.Equal(t, "/v1/alpha/search", *row.InboundEndpoint)
		require.Equal(t, "/v1/alpha/search", *row.UpstreamEndpoint)
		require.Equal(t, int64(72), row.WebToolDelegation.TargetGroupID)
		require.InDelta(t, 0.025, row.ActualCost, 1e-9)
	}
	require.True(t, gjson.GetBytes(up.bodies[0], "settings.future_option").Bool())
	require.Equal(t, int64(300), gjson.GetBytes(up.bodies[0], "max_output_tokens").Int())
	id := gjson.GetBytes(up.bodies[0], "id").Str
	require.NotEmpty(t, id)
	require.Equal(t, id, gjson.GetBytes(up.bodies[1], "id").Str)
	require.NotEqual(t, id, gjson.GetBytes(up.bodies[2], "id").Str)
}

func TestStandaloneAlphaHostedFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		allow      bool
		status     int
		wantHosted bool
	}{
		{"unsupported", true, 404, true},
		{"fallback disabled", false, 404, false},
		{"policy error", true, 403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const capKey = "32:alpha:search:gpt-5.6-sol"
			unavailableWebTools.Delete(capKey)
			t.Cleanup(func() { unavailableWebTools.Delete(capKey) })
			completed := `{"type":"response.completed","response":{"id":"resp_web","status":"completed","model":"gpt-5.6-sol","output":[{"id":"s1","type":"web_search_call","status":"completed","action":{"type":"search","sources":[{"url":"https://example.org/","title":"News"}]}},{"type":"message","content":[{"type":"output_text","text":"news content"}]}],"usage":{"input_tokens":100,"output_tokens":50,"total_tokens":150}}}`
			sse := deepSeekHandlerResponse(200, "data: "+completed+"\n\ndata: [DONE]\n\n")
			sse.Header.Set("Content-Type", "text/event-stream")
			up := &webToolTestUpstream{responses: []*http.Response{deepSeekHandlerResponse(tc.status, `{"error":{"message":"not available"}}`), sse}}
			exec, records, direct := testWebExecution(t, service.PlatformOpenAI, up)
			exec.primary.Platform, exec.key.Group.Platform = service.PlatformOpenAI, service.PlatformOpenAI
			exec.cfg.AllowModelFallback = tc.allow
			rec := standaloneRequest(t, exec, "/v1/alpha/search", standaloneAlphaBody)
			require.Empty(t, direct.created)
			if !tc.wantHosted {
				require.GreaterOrEqual(t, rec.Code, 400)
				require.Equal(t, []int64{32}, up.ids)
				require.Empty(t, records.logs)
				return
			}
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, []int64{32, 32}, up.ids)
			require.Equal(t, []string{"/v1/alpha/search", "/v1/responses"}, up.paths)
			require.Contains(t, string(up.bodies[1]), "first")
			require.Contains(t, string(up.bodies[1]), "second")
			require.NotContains(t, string(up.bodies[1]), "private conversation")
			require.Equal(t, int64(300), gjson.GetBytes(up.bodies[1], "max_output_tokens").Int())
			require.Equal(t, "news content", gjson.Get(rec.Body.String(), "output").Str)
			require.Equal(t, "https://example.org/", gjson.Get(rec.Body.String(), "results.0.url").Str)
			require.Len(t, records.logs, 1)
			row := <-records.logs
			require.Equal(t, "hosted", row.WebToolDelegation.Mode)
			require.Equal(t, 1, row.WebToolDelegation.Calls)
			require.Greater(t, row.WebToolDelegation.TokenCost, 0.0)
			require.InDelta(t, row.WebToolDelegation.TokenCost+0.025, row.ActualCost, 1e-9)
		})
	}
}

func TestStandaloneAlphaOAuthTarget(t *testing.T) {
	target := newPinnedCodexAccount(19, service.StatusActive, true, false)
	target.Type, target.GroupIDs, target.Concurrency = service.AccountTypeOAuth, []int64{72}, 0
	require.NoError(t, json.Unmarshal([]byte(`{"access_token":"test-token","chatgpt_account_id":"test-chat","model_mapping":{"gpt-6.3-astra":"gpt-6.3-astra"}}`), &target.Credentials))
	up := &webToolTestUpstream{responses: []*http.Response{deepSeekHandlerResponse(200, `{"output":"ok","results":[]}`)}}
	exec, records, _ := testWebExecution(t, service.PlatformOpenAI, up, target)
	exec.primary.Platform, exec.key.Group.Platform = service.PlatformOpenAI, service.PlatformOpenAI
	exec.cfg.Provider, exec.cfg.OpenAIModel = "openai", "gpt-6.3-astra"
	rec := standaloneRequest(t, exec, "/v1/alpha/search", standaloneAlphaBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []int64{target.ID}, up.ids)
	require.Equal(t, "/backend-api/codex/alpha/search", up.paths[0])
	require.Equal(t, exec.cfg.OpenAIModel, gjson.GetBytes(up.bodies[0], "model").Str)
	require.Equal(t, "second", gjson.GetBytes(up.bodies[0], "commands.search_query.1.q").Str)
	require.Len(t, records.logs, 1)
	require.Equal(t, target.ID, (<-records.logs).AccountID)
}

func TestStandaloneDelegationReservesOnlyTargetPrice(t *testing.T) {
	for _, path := range []string{"/v1/tools/search", "/v1/alpha/search"} {
		t.Run(path, func(t *testing.T) {
			const directResponse = `{"results":[{"url":"https://example.org/","snippet":"news"}]}`
			up := &webToolTestUpstream{responses: []*http.Response{deepSeekHandlerResponse(200, directResponse)}}
			exec, records, _ := testWebExecution(t, service.PlatformDeepseek, up)
			client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
			t.Cleanup(func() { _ = client.Close() })
			body := `{"query":"news"}`
			if path == "/v1/alpha/search" {
				exec.primary.Platform, exec.key.Group.Platform = service.PlatformOpenAI, service.PlatformOpenAI
				body = `{"id":"session","model":"deepseek-flash-cyber","commands":{"search_query":[{"q":"news"}]}}`
				exec.handler.deepSeekAlpha = service.NewDeepSeekAlphaAdapter(repository.NewDeepSeekAlphaReferenceCache(client))
			}
			rpm := repository.NewUserRPMCache(client)
			balance := newHandlerInflightCache(0.0061)
			cfg := &config.Config{}
			cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 60, FailClosedOnUnpriced: true}
			billing := service.NewBillingCacheService(balance, nil, nil, nil, rpm, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			exec.handler.billingCacheService = billing
			exec.key.User.RPMLimit = 10
			expensive := 100.0
			exec.key.Group.DeepSeekSearchPricePer1K = &expensive
			exec.key.Group.WebSearchPricePerCall = &expensive
			rec := standaloneRequest(t, exec, path, body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Len(t, records.logs, 1)
			require.InDelta(t, 0.006, (<-records.logs).ActualCost, 1e-9)
			count, err := rpm.GetUserRPM(t.Context(), exec.key.UserID)
			require.NoError(t, err)
			require.Equal(t, 1, count)
			require.Zero(t, balance.count())
			balance.mu.Lock()
			balance.balance = 0.005
			balance.mu.Unlock()
			rec = standaloneRequest(t, exec, path, body)
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			require.Equal(t, []int64{32}, up.ids)
			require.Zero(t, balance.count())
			require.Empty(t, records.logs)
		})
	}
}

func TestStandaloneDeepSeekDelegation(t *testing.T) {
	for _, tc := range []struct {
		name, platform, operation, body, response, field, want string
	}{
		{"native search", "deepseek", "search", `{ "query":"news","count":9,"extension":true }`, `{ "results":[{"url":"https://example.org/","snippet":"news"}],"extension":42 }`, "extension", "42"},
		{"native fetch", "deepseek", "fetch", `{"url":"https://example.org/","custom":true}`, `{ "content":"page","extension":42 }`, "content", "page"},
		{"openai search", "openai", "search", `{"query":"news","settings":{"search_context_size":"high"}}`, `{"output":"text","results":[{"type":"text_result","title":"News","url":"https://example.org/","snippet":"news"}]}`, "results.0.snippet", "news"},
		{"openai fetch", "openai", "fetch", `{"url":"https://example.org/"}`, `{"output":"page"}`, "content", "page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &webToolTestUpstream{responses: []*http.Response{deepSeekHandlerResponse(200, tc.response)}}
			exec, records, direct := testWebExecution(t, tc.platform, up)
			path := "/v1/tools/" + tc.operation
			rec := standaloneRequest(t, exec, path, tc.body)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, []int64{32}, up.ids)
			require.Equal(t, tc.want, gjson.Get(rec.Body.String(), tc.field).String())
			require.Empty(t, direct.created)
			require.Len(t, records.logs, 1)
			row := <-records.logs
			require.Equal(t, int64(32), row.AccountID)
			require.Equal(t, path, *row.InboundEndpoint)
			require.Equal(t, tc.operation, row.WebToolDelegation.Operation)
			require.Equal(t, int64(72), row.WebToolDelegation.TargetGroupID)
			if tc.platform == service.PlatformDeepseek {
				require.Equal(t, path, up.paths[0])
				require.Equal(t, tc.body, string(up.bodies[0]))
				require.Equal(t, tc.response, rec.Body.String())
				return
			}
			require.Equal(t, "/v1/alpha/search", up.paths[0])
			require.Equal(t, exec.cfg.OpenAIModel, gjson.GetBytes(up.bodies[0], "model").Str)
			if tc.operation == "search" {
				require.Equal(t, "news", gjson.GetBytes(up.bodies[0], "commands.search_query.0.q").Str)
				require.Equal(t, "high", gjson.GetBytes(up.bodies[0], "settings.search_context_size").Str)
			}
			if tc.operation == "fetch" {
				require.Equal(t, "https://example.org/", gjson.GetBytes(up.bodies[0], "commands.open.0.ref_id").Str)
			}
		})
	}
}

func TestStandaloneDeepSeekSameGroupParameterError(t *testing.T) {
	const body = `{ "url": "/provider-specific-target", "custom": [1,2] }`
	const rejected = `{ "error": {"type":"invalid_request_error","message":"invalid url"} }`
	up := &webToolTestUpstream{responses: []*http.Response{deepSeekHandlerResponse(http.StatusBadRequest, rejected)}}
	exec, records, direct := testWebExecution(t, service.PlatformDeepseek, up)
	exec.cfg.TargetGroupID = 0
	rec := standaloneRequest(t, exec, "/v1/tools/fetch", body)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Equal(t, rejected, rec.Body.String())
	require.Equal(t, []int64{32}, up.ids)
	require.Equal(t, body, string(up.bodies[0]))
	require.Empty(t, records.logs)
	require.Empty(t, direct.created)
}

func TestStandaloneDeepSeekAlphaKeepsTextOnlyAnswer(t *testing.T) {
	up := &webToolTestUpstream{responses: []*http.Response{deepSeekHandlerResponse(200, `{"output":"provider text"}`)}}
	exec, records, direct := testWebExecution(t, service.PlatformOpenAI, up)
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	exec.handler.deepSeekAlpha = service.NewDeepSeekAlphaAdapter(repository.NewDeepSeekAlphaReferenceCache(client))
	rec := standaloneRequest(t, exec, "/v1/alpha/search", `{"model":"deepseek-flash-cyber","id":"session","commands":{"search_query":[{"q":"news"}]},"input":"private conversation"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []int64{32}, up.ids)
	require.NotContains(t, string(up.bodies[0]), "private conversation")
	require.Contains(t, gjson.Get(rec.Body.String(), "output").Str, "provider text")
	require.Len(t, records.logs, 1)
	require.Empty(t, direct.created)
}

func TestStandaloneAlphaDelegatedDeepSeekReferences(t *testing.T) {
	up := &webToolTestUpstream{responses: []*http.Response{
		deepSeekHandlerResponse(200, `{"results":[{"title":"News","url":"https://example.org/","snippet":"item"}]}`),
		deepSeekHandlerResponse(200, `{"content":"opened"}`),
	}}
	exec, records, _ := testWebExecution(t, service.PlatformDeepseek, up)
	exec.primary.Platform, exec.key.Group.Platform = service.PlatformOpenAI, service.PlatformOpenAI
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	exec.handler.deepSeekAlpha = service.NewDeepSeekAlphaAdapter(repository.NewDeepSeekAlphaReferenceCache(client))
	const path = "/v1/alpha/search"
	rec := standaloneRequest(t, exec, path, `{"model":"deepseek-flash-cyber","id":"session-1","commands":{"search_query":[{"q":"news"}]},"input":"private conversation","settings":{"future":7}}`)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	ref := gjson.Get(rec.Body.String(), "results.0.ref_id").Str
	require.NotEmpty(t, ref)
	other := standaloneRequest(t, exec, path, `{"model":"deepseek-flash-cyber","id":"session-2","commands":{"open":[{"ref_id":"`+ref+`"}]}}`)
	require.Equal(t, http.StatusBadRequest, other.Code, other.Body.String())
	require.Len(t, up.ids, 1)
	rec = standaloneRequest(t, exec, path, `{"model":"deepseek-flash-cyber","id":"session-1","commands":{"open":[{"ref_id":"`+ref+`"}]}}`)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "opened")
	require.Equal(t, []int64{32, 32}, up.ids)
	require.Equal(t, []string{"/v1/tools/search", "/v1/tools/fetch"}, up.paths)
	require.NotContains(t, string(up.bodies[0]), "private conversation")
	require.Equal(t, int64(7), gjson.GetBytes(up.bodies[0], "settings.future").Int())
	require.Equal(t, "https://example.org/", gjson.GetBytes(up.bodies[1], "url").Str)
	require.Len(t, records.logs, 2)
}

func TestStandaloneAlphaDelegatedPartialBatch(t *testing.T) {
	up := newAstraProCapturedUpstream(
		deepSeekHandlerResponse(200, `{"results":[{"url":"https://example.org/","snippet":"found"}]}`),
		deepSeekHandlerResponse(400, `{"error":{"message":"query failed"}}`),
	)
	exec, records, direct := testWebExecution(t, service.PlatformDeepseek, up)
	exec.primary.Platform, exec.key.Group.Platform = service.PlatformOpenAI, service.PlatformOpenAI
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	exec.handler.deepSeekAlpha = service.NewDeepSeekAlphaAdapter(repository.NewDeepSeekAlphaReferenceCache(client))
	rec := standaloneRequest(t, exec, "/v1/alpha/search", standaloneAlphaBody)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "found")
	require.Contains(t, rec.Body.String(), "failed")
	_, ids, _ := up.snapshot()
	require.Equal(t, []int64{32, 32}, ids)
	require.Len(t, records.logs, 1)
	require.Empty(t, direct.created)
}
