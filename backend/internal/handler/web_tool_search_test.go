//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/webdelegate"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type webToolTestUpstream struct {
	service.HTTPUpstream
	paths     []string
	ids       []int64
	bodies    [][]byte
	headers   []http.Header
	responses []*http.Response
}

func (u *webToolTestUpstream) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	u.paths = append(u.paths, req.URL.Path)
	u.ids = append(u.ids, id)
	u.bodies = append(u.bodies, data)
	u.headers = append(u.headers, req.Header.Clone())
	if len(u.responses) == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	res := u.responses[0]
	u.responses = u.responses[1:]
	return res, nil
}

func testWebExecution(t *testing.T, platform string, upstream service.HTTPUpstream, others ...service.Account) (*webExecution, *deepSeekHandlerUsageRecorder, *openAIWSUsageHandlerUsageLogRepoStub) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{RunMode: config.RunModeSimple}
	cfg.Default.RateMultiplier = 1
	search, fetch, alpha := 12.0, 8.0, 0.05
	source := &service.Group{ID: 40, Platform: service.PlatformDeepseek, Name: "main group", RateMultiplier: 3, Status: service.StatusActive}
	target := &service.Group{ID: 72, Platform: platform, Name: "search group", RateMultiplier: 0.5, Status: service.StatusActive,
		DeepSeekSearchPricePer1K: &search, DeepSeekFetchPricePer1K: &fetch, WebSearchPricePerCall: &alpha}
	groups := &multiGroupStubRepo{byID: map[int64]*service.Group{source.ID: source, target.ID: target}}
	channels := service.NewChannelService(&openAIWSUsageHandlerChannelRepoStub{}, groups, nil, nil, nil)
	main := newPinnedCodexAccount(31, service.StatusActive, true, false)
	main.Platform = service.PlatformDeepseek
	main.Credentials["api_protocol"] = service.APIProtocolResponses
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"deepseek-flash-cyber":"deepseek-flash-cyber"}}`), &main.Credentials))
	main.Concurrency = 0
	main.GroupIDs = []int64{source.ID, target.ID}
	searcher := newPinnedCodexAccount(32, service.StatusActive, true, false)
	searcher.Platform = platform
	searcher.Concurrency = 0
	searcher.GroupIDs = []int64{source.ID, target.ID}
	accounts := &openAIWSFailoverHandlerAccountRepoStub{accounts: append([]service.Account{main, searcher}, others...)}
	records := &deepSeekHandlerUsageRecorder{logs: make(chan *service.UsageLog, 16)}
	usage := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 16)}
	billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewOpenAIGatewayService(accounts, usage, records, nil, nil, nil, nil, cfg, nil, nil,
		service.NewBillingService(cfg, nil), service.NewRateLimitService(accounts, nil, cfg, nil, nil), billing, upstream,
		&service.DeferredService{}, nil, nil, nil, channels, nil, nil, nil)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(nil), billing, &service.APIKeyService{}, nil, nil, nil, nil, cfg)
	key := &service.APIKey{ID: 11, UserID: 9, User: &service.User{ID: 9}, GroupID: &source.ID, Group: source}
	delegation := service.WebToolDelegationConfig{Enabled: true, TargetGroupID: target.ID, Provider: "auto", OpenAIModel: "gpt-5.6-sol", AllowModelFallback: true, MaxRounds: 5}
	exec := &webExecution{handler: h, key: key, primary: &accounts.accounts[0], cfg: delegation, parent: "parent", inbound: "/v1/responses", subject: middleware.AuthSubject{UserID: key.UserID}}
	return exec, records, usage
}

func TestWebToolDeepSeekGroupPricingAndEmptyResult(t *testing.T) {
	for _, tc := range []struct {
		operation string
		value     string
		response  string
		cost      float64
	}{
		{"search", "news", `{"results":[{"url":"https://example.org","title":"News","snippet":"source"}]}`, 0.006},
		{"search", "news", `{"results":[]}`, 0},
		{"fetch", "https://example.org", `{"content":"web page","url":"https://example.org"}`, 0.004},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			up := &webToolTestUpstream{responses: []*http.Response{deepSeekHandlerResponse(200, tc.response)}}
			exec, records, _ := testWebExecution(t, service.PlatformDeepseek, up)
			answer := exec.execute(context.Background(), webdelegate.Query{Operation: tc.operation, Value: tc.value}, 2)
			require.Empty(t, answer.Error)
			require.Equal(t, []int64{32}, up.ids)
			require.Equal(t, []string{"/v1/tools/" + tc.operation}, up.paths)
			require.Equal(t, int64(40), *exec.key.GroupID)
			if tc.cost == 0 {
				require.Empty(t, records.logs)
				return
			}
			require.Len(t, records.logs, 1)
			row := <-records.logs
			require.Equal(t, int64(32), row.AccountID)
			require.Equal(t, exec.key.ID, row.APIKeyID)
			require.Equal(t, exec.key.GroupID, row.GroupID)
			require.Equal(t, int64(72), row.WebToolDelegation.TargetGroupID)
			require.Equal(t, tc.operation, row.WebToolDelegation.Operation)
			require.Equal(t, "parent", row.WebToolDelegation.ParentID)
			require.InDelta(t, tc.cost, row.WebToolDelegation.ToolCost, 1e-9)
			require.InDelta(t, tc.cost, row.ActualCost, 1e-9)
		})
	}
}

func TestWebToolSameGroupSkipsUnsupportedAccountOnlyForSearch(t *testing.T) {
	other := newPinnedCodexAccount(33, service.StatusActive, true, false)
	other.Platform, other.Concurrency, other.GroupIDs = service.PlatformDeepseek, 0, []int64{40}
	for _, key := range []string{"32:deepseek:search:", "33:deepseek:search:"} {
		unavailableWebTools.Delete(key)
		t.Cleanup(func() { unavailableWebTools.Delete(key) })
	}
	const results = `{"results":[{"url":"https://example.org","title":"News"}]}`
	up := &webToolTestUpstream{responses: []*http.Response{
		deepSeekHandlerResponse(404, `{"error":{"message":"search not available"}}`),
		deepSeekHandlerResponse(200, results),
		deepSeekHandlerResponse(200, results),
	}}
	exec, records, _ := testWebExecution(t, service.PlatformDeepseek, up, other)
	exec.cfg.TargetGroupID = 0
	for i := 1; i <= 2; i++ {
		result := exec.execute(t.Context(), webdelegate.Query{Operation: "search", Value: "news"}, i)
		require.Empty(t, result.Error, up.ids)
		require.Len(t, result.Sources, 1)
	}
	require.Len(t, up.ids, 3)
	require.NotContains(t, up.ids, exec.primary.ID)
	require.NotEqual(t, up.ids[0], up.ids[1])
	require.Equal(t, up.ids[1], up.ids[2])
	require.Len(t, records.logs, 2)
	for range 2 {
		row := <-records.logs
		require.Equal(t, up.ids[1], row.AccountID)
		require.Equal(t, *exec.key.GroupID, row.WebToolDelegation.TargetGroupID)
	}
	for _, key := range []string{"32:deepseek:fetch:", "33:deepseek:fetch:"} {
		_, skipped := unavailableWebTools.Get(key)
		require.False(t, skipped)
	}
}

func TestWebToolPrefersAlphaThenHostedAndBillsActions(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		up := &webToolTestUpstream{responses: []*http.Response{deepSeekHandlerResponse(200, `{"output":"one result"}`)}}
		if hosted {
			message := `{"type":"response.completed","response":{"id":"resp_web","status":"completed","model":"gpt-5.6-sol","output":[{"id":"s1","type":"web_search_call","status":"completed","action":{"type":"search"}},{"id":"s2","type":"web_search_call","status":"completed","action":{"type":"search"}},{"id":"p3","type":"web_search_call","action":{"type":"open_page","url":"https://example.org"}},{"type":"message","content":[{"type":"output_text","text":"one result"}]}],"usage":{"input_tokens":100,"output_tokens":50,"total_tokens":150}}}`
			sse := deepSeekHandlerResponse(200, "data: "+message+"\n\ndata: [DONE]\n\n")
			sse.Header.Set("Content-Type", "text/event-stream")
			up.responses = []*http.Response{deepSeekHandlerResponse(404, `{"error":{"message":"search unsupported"}}`), sse}
		}
		exec, records, _ := testWebExecution(t, service.PlatformOpenAI, up)
		unavailableWebTools.Delete("32:alpha:search:gpt-5.6-sol")
		t.Cleanup(func() { unavailableWebTools.Delete("32:alpha:search:gpt-5.6-sol") })
		answer := exec.execute(context.Background(), webdelegate.Query{Operation: "search", Value: "news"}, 1)
		require.Empty(t, answer.Error, up.paths)
		require.Equal(t, "one result", answer.Text)
		require.Len(t, records.logs, 1)
		row := <-records.logs
		require.Equal(t, int64(40), *row.GroupID)
		require.Equal(t, int64(72), row.WebToolDelegation.TargetGroupID)
		require.Equal(t, 0.5, row.RateMultiplier)
		if !hosted {
			require.Equal(t, []string{"/v1/alpha/search"}, up.paths)
			require.Equal(t, "news", gjson.GetBytes(up.bodies[0], "commands.search_query.0.q").String())
			require.InDelta(t, 0.025, row.ActualCost, 1e-9)
			continue
		}
		require.Equal(t, []string{"/v1/alpha/search", "/v1/responses"}, up.paths)
		require.Equal(t, 2, row.WebToolDelegation.Calls)
		require.Greater(t, row.WebToolDelegation.TokenCost, 0.0)
		require.InDelta(t, 0.05, row.WebToolDelegation.ToolCost, 1e-9)
		require.InDelta(t, row.WebToolDelegation.TokenCost+0.05, row.ActualCost, 1e-9)
	}
}

func TestWebToolInterruptedHostedCallKeepsOnlyConfirmedCost(t *testing.T) {
	action := `{"type":"web_search_call","id":"s1","status":"completed","action":{"type":"search"}}`
	message := `data: {"type":"response.output_item.done","item":` + action + "}\n\n" +
		`data: {"type":"response.output_text.delta","delta":"partial text","usage":{"input_tokens":101,"output_tokens":7}}` + "\n\n"
	sse := deepSeekHandlerResponse(200, message)
	sse.Header.Set("Content-Type", "text/event-stream")
	up := &webToolTestUpstream{responses: []*http.Response{sse}}
	exec, records, _ := testWebExecution(t, service.PlatformOpenAI, up)
	answer := exec.execute(t.Context(), webdelegate.Query{Operation: "search", Value: "news", CacheOnly: true}, 1)
	require.NotEmpty(t, answer.Error)
	require.Empty(t, answer.Text)
	require.Equal(t, []string{"/v1/responses"}, up.paths)
	require.Len(t, records.logs, 1)
	row := <-records.logs
	require.Equal(t, 1, row.WebToolDelegation.Calls)
	require.Equal(t, answer.Error, row.WebToolDelegation.Failure)
	require.InDelta(t, 0.025, row.WebToolDelegation.ToolCost, 1e-9)
	require.Equal(t, 101, row.InputTokens)
	require.Equal(t, 7, row.OutputTokens)
	require.Greater(t, row.WebToolDelegation.TokenCost, 0.0)
}

func TestWebToolResponsesActualTwoTurns(t *testing.T) {
	body := `{"model":"deepseek-flash-cyber","metadata":{"session_id":"private-session"},"input":"private question","tools":[{"type":"web_search"},{"type":"function","name":"web_search","parameters":{"type":"object"}}]}`
	up := &webToolTestUpstream{responses: []*http.Response{
		deepSeekHandlerResponse(200, `{"id":"res1","object":"response","status":"completed","model":"deepseek-flash-cyber","output":[{"type":"reasoning","id":"rs_a","content":[{"type":"reasoning_text","text":"prior"}]},{"type":"function_call","name":"sub2_web_search","call_id":"c1","arguments":"{\"query\":\"news\"}"}],"usage":{"input_tokens":100,"output_tokens":20,"total_tokens":120}}`),
		deepSeekHandlerResponse(200, `{"results":[{"url":"https://example.org","title":"News","snippet":"answer from web"}]}`),
		deepSeekHandlerResponse(200, `{"id":"res2","object":"response","status":"completed","model":"deepseek-flash-cyber","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"final"}]}],"usage":{"input_tokens":200,"output_tokens":10,"total_tokens":210}}`),
	}}
	exec, records, usage := testWebExecution(t, service.PlatformDeepseek, up)
	exec.cfg.TargetGroupID = 0
	data, err := json.Marshal(exec.cfg)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(`{"web_tool_delegation":`+string(data)+`}`), &exec.primary.Extra))
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	c.Request.Header.Set("Session-Id", "private-session")
	c.Request.Header.Set("Authorization", "Bearer client-only")
	c.Set(string(middleware.ContextKeyAPIKey), exec.key)
	c.Set(string(middleware.ContextKeyUser), exec.subject)
	exec.handler.Responses(c)
	require.Equal(t, 200, rec.Code, "%s paths=%v ids=%v errors=%v", rec.Body.String(), up.paths, up.ids, c.Errors)
	require.Equal(t, []int64{31, 32, 31}, up.ids, rec.Body.String())
	require.Equal(t, []string{"/v1/responses", "/v1/tools/search", "/v1/responses"}, up.paths)
	require.Equal(t, "sub2_web_search", gjson.GetBytes(up.bodies[0], "tools.0.name").String())
	require.Equal(t, "web_search", gjson.GetBytes(up.bodies[0], "tools.1.name").String())
	require.NotContains(t, string(up.bodies[0]), "deepseek_web_search")
	require.JSONEq(t, `{"query":"news"}`, string(up.bodies[1]))
	require.Empty(t, up.headers[1].Get("Session-Id"))
	require.NotEqual(t, "Bearer client-only", up.headers[1].Get("Authorization"))
	require.Contains(t, string(up.bodies[2]), "answer from web")
	require.Contains(t, string(up.bodies[2]), "prior")
	require.NotContains(t, rec.Body.String(), "sub2_web_search")
	require.Contains(t, rec.Body.String(), "web_search_call")
	require.Contains(t, rec.Body.String(), "final")
	require.Equal(t, int64(300), gjson.Get(rec.Body.String(), "usage.input_tokens").Int())
	require.Len(t, records.logs, 1)
	child := <-records.logs
	require.Equal(t, int64(40), child.WebToolDelegation.TargetGroupID)
	require.Len(t, usage.created, 2)
	first, second := <-usage.created, <-usage.created
	require.NotEqual(t, first.RequestID, second.RequestID)
	require.Equal(t, first.WebToolDelegation.ParentID, child.WebToolDelegation.ParentID)
	require.Equal(t, second.WebToolDelegation.ParentID, child.WebToolDelegation.ParentID)
}
