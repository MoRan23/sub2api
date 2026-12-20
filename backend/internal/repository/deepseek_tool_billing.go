package repository

import (
	"errors"
	"fmt"
	"math"
	"strings"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

func validateMultimodalTextBilling(cmd *service.UsageBillingCommand, log *service.UsageLog) error {
	if cmd.Platform != service.PlatformMultimodal || cmd.AccountType != service.AccountTypeAPIKey ||
		log.GroupID == nil || *log.GroupID <= 0 || log.BillingMode == nil || *log.BillingMode != string(service.BillingModeToken) ||
		log.DeepSeekToolUsage != nil || log.GrokSafetyRejection != nil || log.MediaDetail != nil ||
		log.ImageCount != 0 || log.VideoCount != 0 || cmd.ImageCount != 0 ||
		log.Model == "" || log.Model != cmd.Model || log.BillingType != cmd.BillingType {
		return errors.New("invalid multimodal text billing evidence")
	}
	if log.InputTokens < 0 || log.OutputTokens < 0 || log.CacheReadTokens < 0 || log.CacheCreationTokens < 0 ||
		log.InputTokens != cmd.InputTokens || log.OutputTokens != cmd.OutputTokens ||
		log.CacheReadTokens != cmd.CacheReadTokens || log.CacheCreationTokens != cmd.CacheCreationTokens {
		return errors.New("invalid multimodal text token counts")
	}
	// A delegated turn pays for its own tokens; search and fetch have separate receipts.
	if d := log.WebToolDelegation; d != nil {
		if d.Operation != "main" || d.ParentID == "" || d.Round <= 0 ||
			cmd.RequestID != fmt.Sprintf("web_turn:%s:%d", d.ParentID, d.Round) ||
			d.Provider != "" || d.Mode != "" || d.TargetGroupID != 0 ||
			d.Calls != 0 || d.UnitPrice != 0 || d.ToolCost != 0 || d.TokenCost != 0 {
			return errors.New("invalid multimodal main turn")
		}
	}
	accountBase := log.TotalCost
	if cmd.MultimodalQuotaBase != nil {
		accountBase = *cmd.MultimodalQuotaBase
	}
	if !mm.ValidPrice(log.TotalCost) || !mm.ValidPrice(log.ActualCost) || !mm.ValidPrice(log.RateMultiplier) ||
		(log.AccountStatsCost != nil && !mm.ValidPrice(*log.AccountStatsCost)) ||
		!mm.ValidPrice(accountBase) || log.AccountRateMultiplier == nil || !mm.ValidPrice(*log.AccountRateMultiplier) {
		return errors.New("invalid multimodal text price")
	}
	actual := service.QuantizeUsageBillingAmount(log.ActualCost)
	for _, amount := range []float64{cmd.BalanceCost, cmd.SubscriptionCost, cmd.APIKeyQuotaCost, cmd.APIKeyRateLimitCost, cmd.PlatformQuotaCost} {
		if amount != 0 && amount != actual {
			return errors.New("multimodal text debit does not match usage")
		}
	}
	if (cmd.BalanceCost > 0 || cmd.PlatformQuotaCost > 0) && log.BillingType != service.BillingTypeBalance {
		return errors.New("invalid multimodal balance debit")
	}
	if cmd.SubscriptionCost > 0 && (log.BillingType != service.BillingTypeSubscription || cmd.SubscriptionID == nil ||
		log.SubscriptionID == nil || *cmd.SubscriptionID != *log.SubscriptionID) {
		return errors.New("invalid multimodal subscription debit")
	}
	accountCost := accountBase * *log.AccountRateMultiplier
	if cmd.AccountQuotaCost != 0 && cmd.AccountQuotaCost != service.QuantizeUsageBillingAmount(accountCost) {
		return errors.New("invalid multimodal account debit")
	}
	return nil
}

func validateAtomicUsageEvidence(cmd *service.UsageBillingCommand, log *service.UsageLog) error {
	if cmd.MediaType == mm.Text {
		return validateMultimodalTextBilling(cmd, log)
	}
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
