package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

type deepSeekToolRequest struct {
	handler         *OpenAIGatewayHandler
	request         *http.Request
	apiKey          *service.APIKey
	subscription    *service.UserSubscription
	subject         middleware2.AuthSubject
	model           string
	searchPrice     float64
	fetchPrice      float64
	multiplier      float64
	userAgent       string
	clientIP        string
	sessionID       string
	inboundEndpoint string
	log             *zap.Logger
	moderation      *pendingAccountModeration
}

type deepSeekToolHTTPError struct {
	status  int
	message string
}
type deepSeekToolBillingError struct{ error }

func (e *deepSeekToolHTTPError) Error() string { return e.message }

func (h *OpenAIGatewayHandler) DeepSeekSearch(c *gin.Context) { h.deepSeekTool(c, "search") }
func (h *OpenAIGatewayHandler) DeepSeekFetch(c *gin.Context)  { h.deepSeekTool(c, "fetch") }

func (h *OpenAIGatewayHandler) deepSeekTool(c *gin.Context, operation string) {
	streamStarted := false
	defer h.recoverResponsesPanic(c, &streamStarted)
	body, err := pkghttputil.ReadRequestBodyWithPrealloc(c.Request)
	if err != nil {
		if handleRequestBodyReadError(c, requestLogger(c, "handler.deepseek_tools"), err) {
			return
		}
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", "Failed to read request body")
		return
	}
	request, ok := h.prepareDeepSeekToolRequest(c, body, "")
	if !ok {
		return
	}
	response, err := request.perform(c.Request.Context(), operation, body)
	if response != nil {
		c.Data(response.StatusCode, "application/json", response.Body)
		return
	}
	h.writeDeepSeekToolError(c, err)
}

func (h *OpenAIGatewayHandler) deepSeekAlphaSearch(c *gin.Context, body []byte, model string) {
	if h.deepSeekAlpha == nil {
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Search reference storage is unavailable")
		return
	}
	request, ok := h.prepareDeepSeekToolRequest(c, body, model)
	if !ok {
		return
	}
	response, err := h.deepSeekAlpha.Execute(c.Request.Context(), service.DeepSeekAlphaScope{
		UserID: request.apiKey.UserID, APIKeyID: request.apiKey.ID, GroupID: request.apiKey.Group.ID,
	}, body, func(ctx context.Context, operation string, payload []byte) ([]byte, error) {
		result, err := request.perform(ctx, operation, payload)
		if err != nil {
			return nil, err
		}
		return result.Body, nil
	})
	if errors.Is(err, service.ErrDeepSeekAlphaReferenceStorageUnavailable) {
		h.errorResponse(c, http.StatusServiceUnavailable, "api_error", "Search reference storage is unavailable")
		return
	}
	if err != nil {
		h.errorResponse(c, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	c.JSON(http.StatusOK, response)
}

func (h *OpenAIGatewayHandler) prepareDeepSeekToolRequest(c *gin.Context, body []byte, model string) (*deepSeekToolRequest, bool) {
	apiKey, ok := middleware2.GetAPIKeyFromContext(c)
	if !ok || apiKey.Group == nil || apiKey.User == nil {
		h.errorResponse(c, http.StatusUnauthorized, "authentication_error", "Invalid API key")
		return nil, false
	}
	if apiKey.Group.Platform != service.PlatformDeepseek && apiKey.Group.Platform != service.PlatformComposite {
		h.errorResponse(c, http.StatusNotFound, "not_found_error", "DeepSeek tools require a DeepSeek or Composite group")
		return nil, false
	}
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		h.errorResponse(c, http.StatusInternalServerError, "api_error", "User context not found")
		return nil, false
	}
	reqLog := requestLogger(c, "handler.deepseek_tools", zap.Int64("user_id", subject.UserID), zap.Int64("api_key_id", apiKey.ID))
	if !h.ensureResponsesDependencies(c, reqLog) {
		return nil, false
	}
	c.Request = c.Request.WithContext(service.WithResolvedTargetPlatform(c.Request.Context(), service.PlatformDeepseek))
	setOpsRequestContext(c, model, false)
	setOpsEndpointContext(c, "", int16(service.RequestTypeSync))
	if decision := h.checkSecurityAudit(c, reqLog, apiKey, subject, "deepseek_tools", model, body); decision != nil && !decision.AllowNextStage {
		h.openAISecurityAuditError(c, decision)
		return nil, false
	}
	subscription, _ := middleware2.GetSubscriptionFromContext(c)
	pending, _ := c.Get(pendingAccountModerationContextKey)
	moderation, _ := pending.(*pendingAccountModeration)
	pricingAt := service.RequestPricingAtFromContext(c.Request.Context())
	if pricingAt.IsZero() {
		pricingAt = time.Now()
	}
	regular := h.gatewayService.ResolveUserGroupRateMultiplier(c.Request.Context(), subject.UserID, apiKey.Group.ID, apiKey.Group.RateMultiplier)
	return &deepSeekToolRequest{
		moderation: moderation,
		handler:    h, request: c.Request, apiKey: apiKey, subscription: subscription, subject: subject, model: model,
		searchPrice: apiKey.Group.GetDeepSeekSearchPricePer1K(), fetchPrice: apiKey.Group.GetDeepSeekFetchPricePer1K(),
		multiplier: apiKey.Group.BillingRatesAt(regular, pricingAt).Base,
		userAgent:  c.GetHeader("User-Agent"), clientIP: ip.GetClientIP(c), sessionID: service.ExtractClientSessionID(c), inboundEndpoint: GetInboundEndpoint(c), log: reqLog,
	}, true
}

func (r *deepSeekToolRequest) perform(ctx context.Context, operation string, body []byte) (*service.DeepSeekToolResponse, error) {
	h := r.handler
	// Each Alpha callback has its own Gin keys, request context and reservation.
	// These non-streaming helpers never access a response writer.
	c := &gin.Context{Request: r.request.WithContext(ctx)}
	if r.moderation != nil {
		c.Set(pendingAccountModerationContextKey, r.moderation)
	}
	c.Set(string(middleware2.ContextKeyAPIKey), r.apiKey)
	streamStarted := false
	userRelease, err := h.concurrencyHelper.AcquireUserSlotWithWait(c, r.apiKey.UserID, r.subject.Concurrency, false, &streamStarted)
	if err != nil {
		return nil, err
	}
	if userRelease != nil {
		defer userRelease()
	}
	if err := h.billingCacheService.CheckBillingEligibility(ctx, r.apiKey.User, r.apiKey, r.apiKey.Group, r.subscription, service.PlatformDeepseek); err != nil {
		return nil, &deepSeekToolBillingError{err}
	}
	price := r.searchPrice
	if operation == "fetch" {
		price = r.fetchPrice
	}
	var reservation *service.InflightReservation
	reserved := false
	excluded := make(map[int64]struct{})
	retries := make(map[int64]int)
	var retryWindows sameAccountRetryWindows
	switches := 0
	profitVetoes := 0
	var lastFailover *service.UpstreamFailoverError
	for {
		selection, _, err := h.gatewayService.SelectAccountWithSchedulerForCapability(ctx, r.apiKey.GroupID, "", "", r.model, excluded, service.OpenAIUpstreamTransportHTTPSSE, service.OpenAIEndpointCapabilityDeepSeekTools, false, false, false, service.PlatformDeepseek)
		if err != nil || selection == nil || selection.Account == nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if lastFailover != nil {
				return nil, lastFailover
			}
			return nil, &deepSeekToolHTTPError{http.StatusServiceUnavailable, "No available DeepSeek tool accounts"}
		}
		if decision := checkSelectedAccountModeration(c, selection.Account.ID); decision != nil && !decision.AllowNextStage {
			if release := selectionReleaseFunc(selection); release != nil {
				release()
			}
			return nil, &accountModerationBlockedError{decision: decision}
		}
		var slotErr error
		release, slot := h.acquireOpenAIAccountSlot(c, r.apiKey.GroupID, "", selection, false, &streamStarted, r.log, func(status int, _ string, _ string, message string) {
			slotErr = &deepSeekToolHTTPError{status, message}
		})
		if slot == openAISlotAcquireProfitVetoed {
			if !recordOpenAIProfitVeto(excluded, selection.Account.ID, &profitVetoes) {
				return nil, &deepSeekToolHTTPError{http.StatusServiceUnavailable, "No available DeepSeek tool accounts"}
			}
			continue
		}
		if slot != openAISlotAcquireOK {
			return nil, slotErr
		}
		account := selection.Account
		cfg, cfgErr := account.WebToolConfig()
		if cfgErr != nil || cfg.Enabled {
			if release != nil {
				release()
			}
			if cfgErr != nil {
				return nil, &deepSeekToolHTTPError{http.StatusServiceUnavailable, "Invalid web tool delegation settings"}
			}
			reservation.HandlerDone()
			if r.model != "" {
				// The Alpha adapter forwards extensions, including recent conversation input.
				body, _ = sjson.DeleteBytes(body, "input")
			}
			exec := webExecution{handler: h, key: r.apiKey, subscription: r.subscription, primary: account, cfg: cfg,
				subject: r.subject, parent: uuid.NewString(), inbound: r.inboundEndpoint}
			return exec.standalone(ctx, operation, body)
		}
		if !reserved {
			reservation, err = h.billingCacheService.ReserveFixedCharge(ctx, r.apiKey.User, r.apiKey, r.apiKey.Group, r.subscription, price/1000*r.multiplier)
			if err != nil {
				if release != nil {
					release()
				}
				return nil, &deepSeekToolBillingError{err}
			}
			reserved = true
			if reservation != nil {
				defer reservation.HandlerDone()
				ctx = service.WithInflightReservation(ctx, reservation)
				c.Request = c.Request.WithContext(ctx)
			}
		}
		result, err := func() (*service.DeepSeekToolResponse, error) {
			if release != nil {
				defer release()
			}
			return h.gatewayService.ForwardDeepSeekTool(ctx, c, account, operation, body)
		}()
		if err == nil {
			if result.StatusCode == http.StatusOK {
				h.gatewayService.ReportOpenAIAccountScheduleResult(account, r.model, true, nil)
			}
			if result.Billable {
				evidence := &service.DeepSeekToolUsage{CallID: result.CallID, Operation: operation, Count: 1, PricePer1K: price, RateMultiplier: r.multiplier}
				model := r.model
				if model == "" {
					model = "deepseek-" + operation
				}
				h.submitFrozenOpenAIUsageRecord(ctx, &service.OpenAIRecordUsageInput{
					Result: &service.OpenAIForwardResult{RequestID: evidence.RequestID(), Model: model, Duration: result.Duration, DeepSeekToolUsage: evidence},
					APIKey: r.apiKey, User: r.apiKey.User, Account: account, Subscription: r.subscription, APIKeyService: h.apiKeyService,
					InboundEndpoint: r.inboundEndpoint, UpstreamEndpoint: "/v1/tools/" + operation, UserAgent: r.userAgent, IPAddress: r.clientIP, SessionID: r.sessionID, QuotaPlatform: service.PlatformDeepseek,
				}, usageRecordTaskOptions{component: "handler.deepseek_tools", failureEvent: "deepseek_tools.record_usage_failed", model: model, mandatory: true})
			}
			if result.StatusCode != http.StatusOK {
				return result, &deepSeekToolHTTPError{result.StatusCode, fmt.Sprintf("DeepSeek %s returned HTTP %d", operation, result.StatusCode)}
			}
			return result, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var failover *service.UpstreamFailoverError
		if !errors.As(err, &failover) {
			return nil, err
		}
		h.gatewayService.ReportOpenAIAccountScheduleResult(account, r.model, false, nil, err)
		if failover.RetryableOnSameAccount && retryWindows.allow(account.ID, failover, retries[account.ID], account.GetPoolModeRetryCount()) {
			retries[account.ID]++
			if waitSameAccountRetry(ctx, failover, sameAccountRetryDelayFor(failover, retries[account.ID])) {
				continue
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		excluded[account.ID] = struct{}{}
		lastFailover = failover
		if switches >= h.maxAccountSwitches {
			return nil, failover
		}
		switches++
		h.gatewayService.RecordOpenAIAccountSwitch()
	}
}

func (h *OpenAIGatewayHandler) writeDeepSeekToolError(c *gin.Context, err error) {
	var moderation *accountModerationBlockedError
	if errors.As(err, &moderation) {
		h.openAISecurityAuditError(c, moderation.decision)
		return
	}
	var upstream *service.UpstreamFailoverError
	if errors.As(err, &upstream) {
		h.handleFailoverExhausted(c, upstream, false)
		return
	}
	var local *deepSeekToolHTTPError
	if errors.As(err, &local) {
		h.errorResponse(c, local.status, "api_error", local.message)
		return
	}
	var billing *deepSeekToolBillingError
	if errors.As(err, &billing) {
		status, code, message, retryAfter := billingErrorDetails(billing.error)
		if retryAfter > 0 {
			c.Header("Retry-After", strconv.Itoa(retryAfter))
		}
		h.errorResponse(c, status, code, message)
		return
	}
	var concurrencyErr *ConcurrencyError
	var queueErr *WaitQueueFullError
	if errors.As(err, &concurrencyErr) || errors.As(err, &queueErr) {
		h.handleConcurrencyError(c, err, "user", false)
		return
	}
	h.errorResponse(c, http.StatusBadGateway, "upstream_error", "DeepSeek tool request failed")
}
