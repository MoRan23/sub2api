//go:build unit

package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCodexEngineCompositePoolHTTPBilling(t *testing.T) {
	for _, tc := range []struct {
		name, path, body string
		generic          func(*GatewayHandler, *gin.Context)
		openAI           func(*OpenAIGatewayHandler, *gin.Context)
	}{
		{"responses", "/v1/responses", `{"model":"my-model","input":"hello","unknown":9007199254740993123}`, (*GatewayHandler).Responses, (*OpenAIGatewayHandler).Responses},
		{"messages", "/v1/messages", `{"model":"my-model","max_tokens":64,"messages":[{"role":"user","content":"hello"}],"unknown":9007199254740993123}`, (*GatewayHandler).Messages, (*OpenAIGatewayHandler).Messages},
		{"chat", "/v1/chat/completions", `{"model":"my-model","messages":[{"role":"user","content":"hello"}],"unknown":9007199254740993123}`, (*GatewayHandler).ChatCompletions, (*OpenAIGatewayHandler).ChatCompletions},
	} {
		for _, generic := range []bool{true, false} {
			name := tc.name + "/openai_pool"
			if generic {
				name = tc.name + "/cross_family_pool"
			}
			t.Run(name, func(t *testing.T) {
				account := poolOpenAIAccount(44101, 41011, 0)
				account.Extra = map[string]any{service.OpenAIAPIKeyModeExtraKey: "codex_engine"}
				h := newCompositePoolMessagesHarness(t, []*service.Account{account})
				h.group.AllowMessagesDispatch = true
				jobs := make(chan *service.CodexEngineBillingJob, 1)
				gateway := newEngineBillingHandlerGateway(t, openAIImagesFailoverAccountRepo{accounts: []service.Account{*account}}, h.usageRepo, h.handler.cfg, h.openAIUpstream, func(job *service.CodexEngineBillingJob) { jobs <- job })
				h.handler.openAIGatewayService = gateway
				h.handler.openAIHandler.gatewayService = gateway
				h.openAIUpstream.respond = func(compositePoolUpstreamCall, int) *http.Response {
					return openAIResponsesOKResponse("gpt-5.4", 5, 3)
				}

				candidates := []string{service.PlatformOpenAI, service.PlatformGrok}
				if generic {
					candidates = []string{service.PlatformAnthropic, service.PlatformOpenAI}
				}
				c, rec := h.newRequest(t, tc.path, tc.body, candidates...)
				key, ok := middleware.GetAPIKeyFromContext(c)
				require.True(t, ok)
				key.ID, key.UserID, key.User.ID = 99, 100, 100
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 100, Concurrency: 10})
				if generic {
					tc.generic(h.handler, c)
				}
				if !generic {
					openAIHandler := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(&fakeConcurrencyCache{}), h.handler.billingCacheService, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, h.handler.cfg), nil, nil, nil, nil, h.handler.cfg)
					tc.openAI(openAIHandler, c)
				}

				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				require.Len(t, jobs, 1, "the physical Engine request must persist its billing context")
				job := <-jobs
				require.Equal(t, service.PlatformOpenAI, gjson.GetBytes(job.Snapshot, "quota_platform").String())
				require.Equal(t, key.Group.ID, gjson.GetBytes(job.Snapshot, "group_id").Int())
				require.Equal(t, "my-model", gjson.GetBytes(job.Snapshot, "requested_model").String())
				require.Equal(t, service.HashUsageRequestPayload([]byte(tc.body)), gjson.GetBytes(job.Snapshot, "request_payload_hash").String())
				require.True(t, service.GenericCompositePoolActive(c.Request.Context()), "attempt billing must not pin the canonical pool context")
				calls := h.openAIUpstream.snapshot()
				require.Len(t, calls, 1)
				require.Equal(t, tc.path, calls[0].Path)
				require.Equal(t, "9007199254740993123", gjson.GetBytes(calls[0].Body, "unknown").Raw)
			})
		}
	}
}

func TestCodexEngineCompositePoolWebSocketBilling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := &compositePoolFakeUpstream{respond: func(compositePoolUpstreamCall, int) *http.Response {
		return openAIResponsesSSEOKResponse("gpt-5.4")
	}}
	h := newEngineCyberUsageHandler(t, upstream, nil)
	h.cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	h.cfg.Gateway.OpenAIWS.IngressModeDefault = service.OpenAIWSIngressModeHTTPBridge
	h.concurrencyHelper = NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatComment, 0)
	account := poolOpenAIAccount(1, 3132, 0)
	account.Extra = map[string]any{service.OpenAIAPIKeyModeExtraKey: "codex_engine"}
	jobs := make(chan *service.CodexEngineBillingJob, 2)
	h.gatewayService = newEngineBillingHandlerGateway(t, openAIImagesFailoverAccountRepo{accounts: []service.Account{*account}}, nil, h.cfg, upstream, func(job *service.CodexEngineBillingJob) { jobs <- job })
	h.compositeResolver = service.NewCompositeRouteResolver(nil)
	h.compositeResolver.SetModelOwnershipResolver(func(context.Context, int64, string) (service.CompositeModelOwnership, error) {
		return service.CompositeModelOwnership{Matched: true, CandidatePlatforms: []string{service.PlatformOpenAI, service.PlatformGrok}, RequiredClaimStrength: service.CompositeClaimExplicit}, nil
	})
	authContext, _ := newAstraProFailoverContext(t, `{}`)
	key, ok := middleware.GetAPIKeyFromContext(authContext)
	require.True(t, ok)
	key.Group.Platform = service.PlatformComposite
	key.UserID, key.Key, key.Status, key.User.Status = key.User.ID, "sk-engine-pool-ws", service.StatusActive, service.StatusActive
	h.apiKeyService = service.NewAPIKeyService(&wsTurnAuthorizationStaticRepo{key: key}, nil, nil, nil, nil, nil, h.cfg)
	done := make(chan bool, 1)
	router := gin.New()
	router.GET("/v1/responses", func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), key)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 100})
		h.ResponsesWebSocket(c)
		done <- service.GenericCompositePoolActive(c.Request.Context())
	})
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	require.NoError(t, err)
	defer client.CloseNow()
	for range 2 {
		require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"my-model","input":"hello"}`)))
		_, event, err := client.Read(ctx)
		require.NoError(t, err)
		require.Equal(t, "response.completed", gjson.GetBytes(event, "type").String())
		require.NotEmpty(t, jobs)
		job := <-jobs
		require.Equal(t, service.PlatformOpenAI, gjson.GetBytes(job.Snapshot, "quota_platform").String())
		require.Equal(t, key.Group.ID, gjson.GetBytes(job.Snapshot, "group_id").Int())
		require.Equal(t, "my-model", gjson.GetBytes(job.Snapshot, "requested_model").String())
	}
	_ = client.CloseNow()
	select {
	case poolActive := <-done:
		require.True(t, poolActive, "per-turn billing must not pin the canonical pool context")
	case <-ctx.Done():
		t.Fatal("WebSocket handler did not finish")
	}
	require.Len(t, upstream.snapshot(), 2)
}
