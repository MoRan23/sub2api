package repository

import (
	"errors"
	"math"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

func validateAtomicUsageEvidence(cmd *service.UsageBillingCommand, log *service.UsageLog) error {
	if evidence := log.DeepSeekToolUsage; evidence != nil {
		if log.GrokSafetyRejection != nil {
			return errors.New("ambiguous atomic billing evidence")
		}
		cost, err := evidence.Cost()
		if err != nil {
			return err
		}
		if cmd.RequestID != evidence.RequestID() || log.BillingMode == nil || *log.BillingMode != "per_request" ||
			log.TotalCost != cost.TotalCost || log.ActualCost != cost.ActualCost || log.RateMultiplier != evidence.RateMultiplier ||
			log.AccountRateMultiplier == nil || log.AccountStatsCost == nil || *log.AccountStatsCost != cost.TotalCost ||
			log.TotalTokens() != 0 || log.ImageCount != 0 || log.VideoCount != 0 || cmd.AccountType != service.AccountTypeAPIKey {
			return errors.New("DeepSeek tool billing evidence does not match usage")
		}
		accountRate := *log.AccountRateMultiplier
		if accountRate < 0 || math.IsNaN(accountRate) || math.IsInf(accountRate, 0) {
			return errors.New("invalid DeepSeek tool account rate")
		}
		actual := service.QuantizeUsageBillingAmount(cost.ActualCost)
		account := service.QuantizeUsageBillingAmount(cost.TotalCost * accountRate)
		for _, amount := range []float64{cmd.BalanceCost, cmd.SubscriptionCost, cmd.APIKeyQuotaCost, cmd.APIKeyRateLimitCost, cmd.PlatformQuotaCost} {
			if amount != 0 && amount != actual {
				return errors.New("DeepSeek tool billing debit does not match usage")
			}
		}
		if (cmd.BalanceCost > 0 && cmd.SubscriptionCost > 0) ||
			(cmd.AccountQuotaCost != 0 && cmd.AccountQuotaCost != account) ||
			(cmd.PlatformQuotaCost > 0 && cmd.Platform != service.PlatformDeepseek) {
			return errors.New("invalid DeepSeek tool billing debit")
		}
		return nil
	}
	if detail := log.WebToolDelegation; detail != nil && log.GrokSafetyRejection == nil {
		if !strings.HasPrefix(cmd.RequestID, "web_search:delegate:") ||
			detail.Provider != service.PlatformOpenAI || detail.ParentID == "" || detail.TargetGroupID <= 0 ||
			(detail.Operation != "search" && detail.Operation != "fetch") ||
			(detail.Mode != "alpha" && detail.Mode != "hosted") ||
			(detail.Mode == "alpha" && (detail.Calls != 1 || detail.TokenCost != 0 || log.TotalTokens() != 0)) ||
			detail.Calls < 0 || (cmd.PlatformQuotaCost > 0 && cmd.Platform != service.PlatformOpenAI) {
			return errors.New("invalid delegated search evidence")
		}
		for _, amount := range []float64{detail.ToolCost, detail.TokenCost, detail.UnitPrice, log.ActualCost, log.TotalCost} {
			if amount < 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
				return errors.New("invalid delegated search price")
			}
		}
		actual := service.QuantizeUsageBillingAmount(log.ActualCost)
		if actual != service.QuantizeUsageBillingAmount(detail.TokenCost+detail.ToolCost) ||
			cmd.BalanceCost > 0 && cmd.SubscriptionCost > 0 {
			return errors.New("delegated search totals do not match usage")
		}
		for _, amount := range []float64{cmd.BalanceCost, cmd.SubscriptionCost, cmd.APIKeyQuotaCost, cmd.APIKeyRateLimitCost, cmd.PlatformQuotaCost} {
			if amount != 0 && amount != actual {
				return errors.New("delegated search debit does not match usage")
			}
		}
		return nil
	}
	evidence := log.GrokSafetyRejection
	if evidence == nil || evidence.Code != service.GrokSafetyRejectionCode || strings.TrimSpace(evidence.CallID) == "" ||
		cmd.RequestID != "grok-safety:"+evidence.CallID || evidence.Fee < 0 || math.IsNaN(evidence.Fee) || math.IsInf(evidence.Fee, 0) {
		return errors.New("invalid safety billing evidence")
	}
	return nil
}
