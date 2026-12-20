package repository

import (
	"math"
	"testing"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func multimodalTextBill(userID, keyID, accountID, groupID int64) (*service.UsageBillingCommand, *service.UsageLog) {
	const total = (79*20.4 + 137728*0.408 + 160*81.6) / 1e6
	row := &service.UsageLog{
		UserID: userID, APIKeyID: keyID, AccountID: accountID, GroupID: &groupID,
		RequestID: uuid.NewString(), Model: "deepseek-v4.1-flash-1214", CreatedAt: time.Now(),
		BillingMode: new(string(service.BillingModeToken)), RateMultiplier: 0.1,
		AccountRateMultiplier: new(0.5), AccountStatsCost: new(total / 68.0),
		InputTokens: 79, CacheReadTokens: 137728, OutputTokens: 160,
		TotalCost: total, ActualCost: total * 0.1,
	}
	cmd := &service.UsageBillingCommand{
		UserID: userID, APIKeyID: keyID, AccountID: accountID,
		RequestID: row.RequestID, Model: row.Model, Platform: service.PlatformMultimodal,
		AccountType: service.AccountTypeAPIKey, MediaType: mm.Text,
		MultimodalQuotaBase: new(float64),
		InputTokens:         row.InputTokens, CacheReadTokens: row.CacheReadTokens, OutputTokens: row.OutputTokens,
		BalanceCost: row.ActualCost, PlatformQuotaCost: row.ActualCost, APIKeyQuotaCost: row.ActualCost,
	}
	return cmd, row
}

func TestMultimodalTextQuotaIndependentOfStats(t *testing.T) {
	cmd, row := multimodalTextBill(1, 2, 3, 4)
	cmd.MultimodalQuotaBase = new(0.25)
	cmd.AccountQuotaCost = 0.125
	cmd.Normalize()
	require.NoError(t, validateAtomicUsageEvidence(cmd, row))
	cmd.AccountQuotaCost = service.QuantizeUsageBillingAmount(*row.AccountStatsCost * *row.AccountRateMultiplier)
	require.Error(t, validateAtomicUsageEvidence(cmd, row))
	cmd.AccountQuotaCost = 0
	row.AccountStatsCost = new(math.NaN())
	require.Error(t, validateAtomicUsageEvidence(cmd, row))
	row.AccountStatsCost = nil
	cmd.MultimodalQuotaBase = new(-1.0)
	require.Error(t, validateAtomicUsageEvidence(cmd, row))
}

func TestMultimodalTextAtomicEvidence(t *testing.T) {
	cmd, row := multimodalTextBill(1, 2, 3, 4)
	cmd.Normalize()
	require.NoError(t, validateAtomicUsageEvidence(cmd, row))

	row.WebToolDelegation = &service.WebToolDelegation{ParentID: "parent", Operation: "main", Round: 2}
	cmd.RequestID, row.RequestID = "web_turn:parent:2", "web_turn:parent:2"
	require.NoError(t, validateAtomicUsageEvidence(cmd, row))
	row.WebToolDelegation.Round++
	require.Error(t, validateAtomicUsageEvidence(cmd, row))
	row.WebToolDelegation.Round--
	row.WebToolDelegation.ToolCost = 0.1
	require.Error(t, validateAtomicUsageEvidence(cmd, row))

	for _, scenario := range []string{"unmarked", "platform", "tool", "safety", "media", "search", "tokens", "price", "account", "debit", "double_wallet"} {
		t.Run(scenario, func(t *testing.T) {
			cmd, row := multimodalTextBill(1, 2, 3, 4)
			cmd.Normalize()
			switch scenario {
			case "unmarked":
				cmd.MediaType = ""
			case "platform":
				cmd.Platform = service.PlatformOpenAI
			case "tool":
				row.DeepSeekToolUsage = &service.DeepSeekToolUsage{}
			case "safety":
				row.GrokSafetyRejection = &service.GrokSafetyRejection{}
			case "media":
				row.VideoCount = 1
			case "search":
				row.WebToolDelegation = &service.WebToolDelegation{Operation: "search"}
			case "tokens":
				row.CacheReadTokens++
			case "price":
				row.TotalCost = math.NaN()
			case "account":
				cmd.AccountQuotaCost = 1
			case "debit":
				cmd.APIKeyQuotaCost = 1
			case "double_wallet":
				cmd.SubscriptionCost = cmd.BalanceCost
			}
			require.Error(t, validateAtomicUsageEvidence(cmd, row))
		})
	}
}
