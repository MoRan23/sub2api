package handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/webdelegate"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	cache "github.com/patrickmn/go-cache"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

type webExecution struct {
	handler      *OpenAIGatewayHandler
	key          *service.APIKey
	subscription *service.UserSubscription
	primary      *service.Account
	cfg          service.WebToolDelegationConfig
	parent       string
	inbound      string
	subject      middleware2.AuthSubject
}

type webRoute struct {
	platform   string
	mode       string
	path       string
	model      string
	capability service.OpenAIEndpointCapability
}

func (e *webExecution) routes(group *service.Group, q webdelegate.Query) []webRoute {
	allowed := func(platform string) bool {
		return (group.Platform == platform || group.Platform == service.PlatformComposite) &&
			(e.cfg.Provider == "auto" || e.cfg.Provider == platform)
	}
	var routes []webRoute
	if allowed(service.PlatformDeepseek) && q.Supports(webdelegate.Direct) {
		routes = append(routes, webRoute{service.PlatformDeepseek, webdelegate.Direct, "/v1/tools/" + q.Operation, "", service.OpenAIEndpointCapabilityDeepSeekTools})
	}
	if !allowed(service.PlatformOpenAI) || e.cfg.OpenAIModel == "" {
		return routes
	}
	if q.Supports(webdelegate.Alpha) {
		routes = append(routes, webRoute{service.PlatformOpenAI, webdelegate.Alpha, "/v1/alpha/search", e.cfg.OpenAIModel, service.OpenAIEndpointCapabilityAlphaSearch})
	}
	if e.cfg.AllowModelFallback && q.Supports(webdelegate.Hosted) {
		routes = append(routes, webRoute{service.PlatformOpenAI, webdelegate.Hosted, "/v1/responses", e.cfg.OpenAIModel, service.OpenAIEndpointCapabilityResponses})
	}
	return routes
}

// Only confirmed endpoint incompatibilities are cached. A quota, policy or
// transport error is not evidence that the account lacks a web capability.
var unavailableWebTools = cache.New(5*time.Minute, 5*time.Minute)

func unsupportedWebTool(status int, body []byte) bool {
	if status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented {
		return true
	}
	if status != http.StatusBadRequest {
		return false
	}
	message := strings.ToLower(string(body[:min(len(body), 4096)]))
	return strings.Contains(message, "no_matching_rule") ||
		(strings.Contains(message, "search") || strings.Contains(message, "fetch") || strings.Contains(message, "tool")) &&
			(strings.Contains(message, "unsupported") || strings.Contains(message, "not supported") ||
				strings.Contains(message, "not available") || strings.Contains(message, "does not support"))
}

func (e *webExecution) execute(parent context.Context, q webdelegate.Query, round int) webdelegate.Result {
	// Carry cancellation and quota ownership, but no request headers, sticky
	// bindings, source pricing, client IDs, history or source reservation.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stop := context.AfterFunc(parent, cancel)
	defer stop()
	if snap, ok := service.TotalQuotaSpendSnapshotFromContext(parent); ok {
		ctx = service.WithTotalQuotaSpendSnapshot(ctx, snap)
	}
	pricing, err := e.handler.gatewayService.ResolveWebToolPricing(ctx, e.key, e.cfg.TargetGroupID)
	if err != nil {
		return webdelegate.Result{Error: "target_unavailable"}
	}
	ctx = context.WithValue(ctx, ctxkey.Group, pricing.Group)
	ctx, pricing.At = e.handler.gatewayService.WithOpenAIRequestPricingContext(ctx, &pricing.Group.ID)
	return e.dispatch(ctx, pricing, q, round)
}

func (e *webExecution) dispatch(ctx context.Context, pricing *service.WebToolPricing, q webdelegate.Query, round int) webdelegate.Result {
	for _, route := range e.routes(pricing.Group, q) {
		if ctx.Err() != nil {
			break
		}
		if q.IsNative(webdelegate.Alpha) && route.mode == webdelegate.Direct {
			return e.alphaViaDeepSeek(ctx, pricing, q, round)
		}
		res, done := e.tryRoute(service.WithResolvedTargetPlatform(ctx, route.platform), pricing, route, q, round)
		if done {
			return res
		}
	}
	if ctx.Err() != nil {
		return webdelegate.Result{Error: "search_timeout"}
	}
	return webdelegate.Result{Error: "no_available_provider"}
}

// A false return means that the next compatible route may be tried. A
// successful physical call, a blocked request or a billing failure is final.
func (e *webExecution) tryRoute(ctx context.Context, pricing *service.WebToolPricing, route webRoute, q webdelegate.Query, round int) (webdelegate.Result, bool) {
	h := e.handler
	g := pricing.Group
	target := &service.APIKey{ID: e.key.ID, UserID: e.key.UserID, User: e.key.User, Group: g, GroupID: &g.ID}
	model := route.model
	if model != "" && g.Platform == service.PlatformComposite {
		decision, err := h.compositeResolver.Resolve(ctx, g.ID, model, service.CompositeRouteEndpointResponses)
		if err != nil || !decision.Matched || decision.TargetPlatform != route.platform {
			return webdelegate.Result{}, false
		}
		model = decision.UpstreamModel
	}
	var mapping service.ChannelMappingResult
	if model != "" {
		var restricted bool
		mapping, restricted = h.gatewayService.ResolveChannelMappingAndRestrict(ctx, &g.ID, model)
		if restricted || h.gatewayService.IsModelRestricted(ctx, g.ID, model) {
			return webdelegate.Result{}, false
		}
	}
	body := q.Payload(route.mode, openAIChannelForwardModel(mapping, model), uuid.NewString())
	session := ""
	if route.mode == webdelegate.Alpha && q.IsNative(webdelegate.Alpha) {
		session = gjson.GetBytes(body, "id").Str
	}
	if err := h.billingCacheService.CheckWebToolBudget(ctx, e.key.User, e.key, e.key.Group, e.subscription, route.platform); err != nil {
		return webdelegate.Result{Error: "budget_unavailable", Cause: &deepSeekToolBillingError{err}}, true
	}
	cost := pricing.UnitPrice(route.platform, q.Operation) * pricing.AppliedMultiplier()
	if route.mode == webdelegate.Hosted {
		estimate, _ := h.gatewayService.EstimateInflightReservation(ctx, target, tokenInflightEstimate(model, body))
		cost += estimate
	}
	reservation, err := h.billingCacheService.ReserveFixedCharge(ctx, e.key.User, e.key, e.key.Group, e.subscription, cost)
	if err != nil {
		return webdelegate.Result{Error: "budget_unavailable", Cause: &deepSeekToolBillingError{err}}, true
	}
	if reservation != nil {
		defer reservation.HandlerDone()
		ctx = service.WithInflightReservation(ctx, reservation)
	}
	excluded := map[int64]struct{}{e.primary.ID: {}}
	log := zap.L().With(zap.String("web_parent", e.parent), zap.Int64("target_group", g.ID), zap.String("mode", route.mode))
	attempts := 0
	for ctx.Err() == nil && attempts <= h.maxAccountSwitches {
		selection, _, err := h.gatewayService.SelectAccountWithSchedulerForCapability(ctx, &g.ID, "", session, model, excluded, service.OpenAIUpstreamTransportHTTPSSE, route.capability, false, false, false, route.platform)
		if err != nil || selection == nil || selection.Account == nil {
			break
		}
		account := selection.Account
		capKey := fmt.Sprintf("%d:%s:%s:%s", account.ID, route.mode, q.Operation, model)
		_, unavailable := unavailableWebTools.Get(capKey)
		_, duplicate := excluded[account.ID]
		excluded[account.ID] = struct{}{}
		if duplicate || unavailable || account.Platform != route.platform || account.IsCodexEngine() ||
			(route.mode == webdelegate.Alpha && account.IsOpenAIPersonalAccessToken()) ||
			!account.SupportsOpenAIEndpointCapability(route.capability) {
			if release := selectionReleaseFunc(selection); release != nil {
				release()
			}
			if duplicate {
				break
			}
			continue
		}
		// Never queue behind another request holding a main-model slot.
		if !selection.Acquired {
			if selection.WaitPlan == nil {
				continue
			}
			release, ok, err := h.concurrencyHelper.TryAcquireAccountSlot(ctx, account.ID, selection.WaitPlan.MaxConcurrency)
			if err != nil || !ok {
				continue
			}
			selection.Acquired, selection.ReleaseFunc = true, release
		}
		writer := newWebTurnWriter()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, route.path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		c := &gin.Context{Writer: writer, Request: req}
		c.Set(string(middleware2.ContextKeyAPIKey), target)
		setOpenAIClientTransportHTTP(c)
		started := false
		release, slot := h.acquireOpenAIAccountSlot(c, &g.ID, session, selection, false, &started, log, func(int, string, string, string) {})
		if slot != openAISlotAcquireOK {
			continue
		}
		attempts++
		res, done := func() (webdelegate.Result, bool) {
			if release != nil {
				defer release()
			}
			protocol := "deepseek_" + q.Operation
			if route.mode == webdelegate.Alpha {
				protocol = "openai_alpha_search"
			}
			if route.mode == webdelegate.Hosted {
				protocol = service.ContentModerationProtocolOpenAIResponses
			}
			if decision := h.checkSecurityAudit(c, log, target, e.subject, protocol, model, body); decision != nil && !decision.AllowNextStage {
				return webdelegate.Result{Error: "web_tool_blocked"}, true
			}
			if decision := checkSelectedAccountModeration(c, selection.Account.ID); decision != nil && !decision.AllowNextStage {
				return webdelegate.Result{Error: "web_tool_blocked"}, true
			}
			return e.forwardTool(c, writer, selection.Account, pricing, route, q, round, body, mapping, capKey, log)
		}()
		if done {
			return res, true
		}
	}
	return webdelegate.Result{}, false
}

func (e *webExecution) forwardTool(c *gin.Context, w *webTurnWriter, account *service.Account, pricing *service.WebToolPricing, route webRoute, q webdelegate.Query, round int, body []byte, mapping service.ChannelMappingResult, capKey string, log *zap.Logger) (webdelegate.Result, bool) {
	ctx := c.Request.Context()
	s := e.handler.gatewayService
	var result *service.OpenAIForwardResult
	var err error
	switch route.mode {
	case webdelegate.Direct:
		var resp *service.DeepSeekToolResponse
		resp, err = s.ForwardDeepSeekTool(ctx, c, account, q.Operation, body)
		if err == nil {
			w.status = resp.StatusCode
			w.body.Write(resp.Body)
			if resp.Billable {
				price := pricing.Group.GetDeepSeekSearchPricePer1K()
				if q.Operation == webdelegate.Fetch {
					price = pricing.Group.GetDeepSeekFetchPricePer1K()
				}
				usage := &service.DeepSeekToolUsage{CallID: resp.CallID, Operation: q.Operation, Count: 1, PricePer1K: price, RateMultiplier: pricing.AppliedMultiplier()}
				result = &service.OpenAIForwardResult{RequestID: usage.RequestID(), Model: "deepseek-" + q.Operation, Duration: resp.Duration, DeepSeekToolUsage: usage}
			}
		}
	case webdelegate.Alpha:
		result, err = s.ForwardAlphaSearch(ctx, c, account, body)
	case webdelegate.Hosted:
		result, err = s.Forward(ctx, c, account, body)
	}
	data := w.body.Bytes()
	status := w.status
	failed := err != nil || w.err != nil || status != http.StatusOK
	var answer webdelegate.Result
	var parseErr error
	calls := 1
	if route.mode == webdelegate.Hosted && status == http.StatusOK {
		answer, calls, parseErr = q.HostedResult(data)
		if failed && result == nil && len(data) > 0 {
			result = s.PartialHostedWebToolUsage(data, calls, openAIChannelForwardModel(mapping, route.model), account)
		}
	}
	if failed && result == nil {
		var failover *service.UpstreamFailoverError
		if errors.As(err, &failover) {
			status, data = failover.StatusCode, failover.ResponseBody
		}
		if status == http.StatusForbidden || service.GetOpsCyberPolicy(c) != nil {
			return webdelegate.Result{Error: "web_tool_blocked"}, true
		}
		if unsupportedWebTool(status, data) {
			unavailableWebTools.SetDefault(capKey, true)
			return webdelegate.Result{}, false
		}
		if route.mode == webdelegate.Direct && q.IsNative(route.mode) && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) {
			return webdelegate.Result{Error: "invalid_tool_request", Native: data, Cause: &deepSeekToolHTTPError{status, "DeepSeek rejected the tool request"}}, true
		}
		if failover != nil && ctx.Err() == nil {
			s.ReportOpenAIAccountScheduleResult(account, route.model, false, nil, err)
			return webdelegate.Result{}, false
		}
		return webdelegate.Result{Error: "search_failed"}, true
	}
	s.ReportOpenAIAccountScheduleResult(account, route.model, !failed, nil, err)
	if !failed && q.IsNative(route.mode) {
		answer.Native = data
		if route.mode == webdelegate.Alpha && (!gjson.ValidBytes(data) || gjson.GetBytes(data, "output").Type != gjson.String) {
			parseErr = errors.New("invalid standalone search response")
		}
	}
	if !failed && !q.IsNative(route.mode) && route.mode != webdelegate.Hosted {
		answer, parseErr = q.DirectResult(data)
	}
	if parseErr != nil {
		answer = webdelegate.Result{Error: "invalid_tool_result"}
	}
	if failed {
		answer = webdelegate.Result{Error: "search_failed"}
	}
	if result == nil {
		return answer, true
	}
	if route.mode != webdelegate.Direct {
		result.RequestID = "web_search:delegate:" + uuid.NewString()
	}
	result.WebToolDelegation = &service.WebToolDelegation{ParentID: e.parent, Round: round, Operation: q.Operation, Mode: route.mode, Calls: calls, Failure: answer.Error}
	snap, _ := service.TotalQuotaSpendSnapshotFromContext(ctx)
	billCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	err = s.RecordWebToolUsage(billCtx, service.OpenAIRecordUsageInput{
		Result: result, Account: account, APIKey: e.key, User: e.key.User, Subscription: e.subscription,
		APIKeyService: e.handler.apiKeyService, InboundEndpoint: e.inbound, UpstreamEndpoint: route.path,
		TotalQuotaSpendSnapshot: snap, ChannelUsageFields: mapping.ToUsageFields(route.model, result.UpstreamModel),
	}, pricing)
	if err != nil {
		log.Error("web_tool.billing_failed", zap.Int64("account_id", account.ID), zap.Error(err))
		return webdelegate.Result{Error: "billing_failed"}, true
	}
	return answer, true
}
