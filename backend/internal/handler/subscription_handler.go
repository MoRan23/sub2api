package handler

import (
	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// SubscriptionSummaryItem represents a subscription item in summary
type SubscriptionSummaryItem struct {
	ID                   int64   `json:"id"`
	GroupID              int64   `json:"group_id"`
	GroupName            string  `json:"group_name"`
	Status               string  `json:"status"`
	DailyUsedUSD         float64 `json:"daily_used_usd,omitempty"`
	DailyLimitUSD        float64 `json:"daily_limit_usd,omitempty"`
	WeeklyUsedUSD        float64 `json:"weekly_used_usd,omitempty"`
	WeeklyLimitUSD       float64 `json:"weekly_limit_usd,omitempty"`
	MonthlyUsedUSD       float64 `json:"monthly_used_usd,omitempty"`
	MonthlyLimitUSD      float64 `json:"monthly_limit_usd,omitempty"`
	TotalLimitUSD        float64 `json:"total_limit_usd,omitempty"`
	TotalUsedUSD         float64 `json:"total_used_usd,omitempty"`
	TotalRemainingUSD    float64 `json:"total_remaining_usd,omitempty"`
	NextExpiringQuotaUSD float64 `json:"next_expiring_quota_usd,omitempty"`
	NextQuotaExpireAt    *string `json:"next_quota_expire_at,omitempty"`
	ExpiresAt            *string `json:"expires_at,omitempty"`
}

// SubscriptionProgressInfo represents subscription with progress info
type SubscriptionProgressInfo struct {
	Subscription *dto.UserSubscription         `json:"subscription"`
	Progress     *service.SubscriptionProgress `json:"progress"`
}

// SubscriptionHandler handles user subscription operations
type SubscriptionHandler struct {
	apiKeyService       *service.APIKeyService
	subscriptionService *service.SubscriptionService
}

// NewSubscriptionHandler creates a new user subscription handler
func NewSubscriptionHandler(subscriptionService *service.SubscriptionService, keys *service.APIKeyService) *SubscriptionHandler {
	return &SubscriptionHandler{
		apiKeyService:       keys,
		subscriptionService: subscriptionService,
	}
}

// List handles listing current user's subscriptions
// GET /api/v1/subscriptions
func (h *SubscriptionHandler) List(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not found in context")
		return
	}

	subscriptions, err := h.subscriptionService.ListUserSubscriptions(c.Request.Context(), subject.UserID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	h.writeSubscriptions(c, subscriptions)
}

// GetActive handles getting current user's active subscriptions
// GET /api/v1/subscriptions/active
func (h *SubscriptionHandler) GetActive(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not found in context")
		return
	}

	subscriptions, err := h.subscriptionService.ListActiveUserSubscriptions(c.Request.Context(), subject.UserID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	h.writeSubscriptions(c, subscriptions)
}

func (h *SubscriptionHandler) writeSubscriptions(c *gin.Context, subscriptions []service.UserSubscription) {
	schedule := groupSchedules(c, h.apiKeyService)
	out := make([]dto.UserSubscription, 0, len(subscriptions))
	for i := range subscriptions {
		sub := dto.UserSubscriptionFromService(&subscriptions[i]).Localized(c.GetHeader("Accept-Language"))
		if sub.Group != nil {
			sub.Group.RateSchedule = schedule(subscriptions[i].Group)
		}
		out = append(out, *sub)
	}
	response.Success(c, out)
}

// GetProgress handles getting subscription progress for current user
// GET /api/v1/subscriptions/progress
func (h *SubscriptionHandler) GetProgress(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not found in context")
		return
	}

	// Get all active subscriptions with progress
	subscriptions, err := h.subscriptionService.ListActiveUserSubscriptions(c.Request.Context(), subject.UserID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	schedule := groupSchedules(c, h.apiKeyService)
	result := make([]SubscriptionProgressInfo, 0, len(subscriptions))
	for i := range subscriptions {
		sub := &subscriptions[i]
		progress, err := h.subscriptionService.ProgressForSubscription(c.Request.Context(), sub)
		if err != nil {
			// Skip subscriptions with errors
			continue
		}
		if sub.Group != nil {
			progress.GroupName = sub.Group.I18n.LocalizeName(c.GetHeader("Accept-Language"), progress.GroupName)
		}
		subscription := dto.UserSubscriptionFromService(sub).Localized(c.GetHeader("Accept-Language"))
		if subscription.Group != nil {
			subscription.Group.RateSchedule = schedule(sub.Group)
		}
		result = append(result, SubscriptionProgressInfo{
			Subscription: subscription,
			Progress:     progress,
		})
	}

	response.Success(c, result)
}

// GetSummary handles getting a summary of current user's subscription status
// GET /api/v1/subscriptions/summary
func (h *SubscriptionHandler) GetSummary(c *gin.Context) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not found in context")
		return
	}

	// Get all active subscriptions
	subscriptions, err := h.subscriptionService.ListActiveUserSubscriptions(c.Request.Context(), subject.UserID)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	var totalUsed float64
	items := make([]SubscriptionSummaryItem, 0, len(subscriptions))

	for _, sub := range subscriptions {
		item := SubscriptionSummaryItem{
			ID:             sub.ID,
			GroupID:        sub.GroupID,
			Status:         sub.Status,
			DailyUsedUSD:   sub.DailyUsageUSD,
			WeeklyUsedUSD:  sub.WeeklyUsageUSD,
			MonthlyUsedUSD: sub.MonthlyUsageUSD,
		}

		// Add group info if preloaded
		if sub.Group != nil {
			item.GroupName = sub.Group.I18n.LocalizeName(c.GetHeader("Accept-Language"), sub.Group.Name)
			if sub.Group.DailyLimitUSD != nil {
				item.DailyLimitUSD = *sub.Group.DailyLimitUSD
			}
			if sub.Group.WeeklyLimitUSD != nil {
				item.WeeklyLimitUSD = *sub.Group.WeeklyLimitUSD
			}
			if sub.Group.MonthlyLimitUSD != nil {
				item.MonthlyLimitUSD = *sub.Group.MonthlyLimitUSD
			}
		}
		item.TotalLimitUSD = sub.TotalLimitUSD
		item.TotalUsedUSD = sub.TotalUsedUSD
		item.TotalRemainingUSD = sub.TotalRemainingUSD
		item.NextExpiringQuotaUSD = sub.NextExpiringQuotaUSD
		if sub.NextQuotaExpireAt != nil {
			formatted := sub.NextQuotaExpireAt.Format("2006-01-02T15:04:05Z07:00")
			item.NextQuotaExpireAt = &formatted
		}

		// Format expiration time
		if sub.ExpiresAt != nil {
			formatted := sub.ExpiresAt.Format("2006-01-02T15:04:05Z07:00")
			item.ExpiresAt = &formatted
		}

		if sub.Group != nil && sub.Group.IsTotalQuotaSubscriptionType() {
			totalUsed += sub.TotalUsedUSD
		} else {
			totalUsed += sub.MonthlyUsageUSD
		}

		items = append(items, item)
	}

	summary := struct {
		ActiveCount   int                       `json:"active_count"`
		TotalUsedUSD  float64                   `json:"total_used_usd"`
		Subscriptions []SubscriptionSummaryItem `json:"subscriptions"`
	}{
		ActiveCount:   len(subscriptions),
		TotalUsedUSD:  totalUsed,
		Subscriptions: items,
	}

	response.Success(c, summary)
}
