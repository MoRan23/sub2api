package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/google/uuid"
)

// DeepSeekToolUsage describes one completed, nonempty independent tool response.
// Prices and the effective user multiplier are frozen before the upstream call.
type DeepSeekToolUsage struct {
	CallID         string  `json:"call_id"`
	Operation      string  `json:"operation"`
	Count          int     `json:"count"`
	PricePer1K     float64 `json:"price_per_1k"`
	RateMultiplier float64 `json:"rate_multiplier"`
}

func (u *DeepSeekToolUsage) RequestID() string {
	return "deepseek-" + u.Operation + ":" + u.CallID
}

func (u *DeepSeekToolUsage) Cost() (*CostBreakdown, error) {
	if u == nil || (u.Operation != "search" && u.Operation != "fetch") || u.Count != 1 {
		return nil, errors.New("invalid DeepSeek tool billing operation")
	}
	if id, err := uuid.Parse(u.CallID); err != nil || id.String() != u.CallID {
		return nil, errors.New("invalid DeepSeek tool call ID")
	}
	for _, value := range []float64{u.PricePer1K, u.RateMultiplier} {
		if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
			return nil, errors.New("invalid DeepSeek tool billing price or multiplier")
		}
	}
	total := u.PricePer1K / 1000
	actual := total * u.RateMultiplier
	if math.IsInf(actual, 0) {
		return nil, errors.New("DeepSeek tool billing amount overflow")
	}
	return &CostBreakdown{TotalCost: total, ActualCost: actual, BillingMode: "per_request"}, nil
}

func (s *OpenAIGatewayService) recordDeepSeekToolUsage(ctx context.Context, input *OpenAIRecordUsageInput) error {
	if input.User == nil || input.APIKey == nil || input.Account == nil {
		return errors.New("DeepSeek tool billing requires user, key and account")
	}
	if input.Account.Platform != PlatformDeepseek || input.Account.Type != AccountTypeAPIKey || input.Result.GrokSafetyRejection != nil {
		return errors.New("DeepSeek tool billing requires a DeepSeek API key account")
	}
	evidence := *input.Result.DeepSeekToolUsage
	cost, err := evidence.Cost()
	if err != nil {
		return err
	}
	accountRate := input.Account.BillingRateMultiplier()
	if accountRate < 0 || math.IsNaN(accountRate) || math.IsInf(accountRate, 0) || math.IsInf(cost.TotalCost*accountRate, 0) {
		return errors.New("invalid DeepSeek account billing multiplier")
	}
	isSubscription := input.Subscription != nil && input.APIKey.Group != nil && input.APIKey.Group.IsSubscriptionType()
	billingType := BillingTypeBalance
	if isSubscription {
		billingType = BillingTypeSubscription
	}
	model := strings.TrimSpace(input.Result.Model)
	if model == "" {
		model = "deepseek-" + evidence.Operation
	}
	requestedModel := model
	if input.OriginalModel != "" {
		requestedModel = input.OriginalModel
	}
	durationMs := int(input.Result.Duration.Milliseconds())
	usage := &UsageLog{
		WebToolDelegation: input.Result.WebToolDelegation,
		UserID:            input.User.ID, APIKeyID: input.APIKey.ID, AccountID: input.Account.ID,
		RequestID: evidence.RequestID(), Model: model, RequestedModel: requestedModel,
		GroupID: input.APIKey.GroupID, BillingType: billingType,
		TotalCost: cost.TotalCost, ActualCost: cost.ActualCost, RateMultiplier: evidence.RateMultiplier,
		AccountRateMultiplier: &accountRate, AccountStatsCost: &cost.TotalCost,
		BillingMode: &cost.BillingMode, DeepSeekToolUsage: &evidence,
		DurationMs: &durationMs, CreatedAt: time.Now(),
		InboundEndpoint:  optionalTrimmedStringPtr(input.InboundEndpoint),
		UpstreamEndpoint: optionalTrimmedStringPtr(input.UpstreamEndpoint),
		UpstreamModel:    optionalTrimmedStringPtr(input.Result.UpstreamModel),
		UserAgent:        optionalTrimmedStringPtr(input.UserAgent), IPAddress: optionalTrimmedStringPtr(input.IPAddress),
		SessionID: optionalTrimmedStringPtr(input.SessionID), ChannelID: optionalInt64Ptr(input.ChannelID),
		ModelMappingChain: optionalTrimmedStringPtr(input.ModelMappingChain),
	}
	if input.Subscription != nil {
		usage.SubscriptionID = &input.Subscription.ID
	}
	if input.TotalQuotaSpendSnapshot != nil {
		ctx = WithTotalQuotaSpendSnapshot(ctx, input.TotalQuotaSpendSnapshot)
	}
	simpleKeyLimits := simpleModeKeyRateLimitBillingEnabled(s.cfg, input.APIKey)
	recordOnly := s.cfg != nil && s.cfg.RunMode == config.RunModeSimple && !simpleKeyLimits
	_, err = applyUsageBilling(ctx, evidence.RequestID(), usage, &postUsageBillingParams{
		Cost: cost, User: input.User, APIKey: input.APIKey, Account: input.Account,
		Subscription: input.Subscription, IsSubscriptionBill: isSubscription && !simpleKeyLimits,
		AccountRateMultiplier: accountRate, APIKeyService: input.APIKeyService,
		Platform: PlatformDeepseek, AtomicUsageLog: true, RecordOnly: recordOnly,
		SimpleModeKeyRateLimitOnly: simpleKeyLimits,
		RequestPayloadHash:         fmt.Sprintf("deepseek:%s:%g:%g", evidence.Operation, evidence.PricePer1K, evidence.RateMultiplier),
	}, s.billingDeps(), s.usageBillingRepo)
	return err
}
