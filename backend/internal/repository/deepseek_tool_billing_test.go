package repository

import (
	"math"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func deepSeekAtomicEvidence() (*service.UsageBillingCommand, *service.UsageLog) {
	evidence := &service.DeepSeekToolUsage{CallID: uuid.NewString(), Operation: "search", Count: 1, PricePer1K: 5, RateMultiplier: 0.5}
	base, rate, mode := 0.005, 3.0, "per_request"
	return &service.UsageBillingCommand{RequestID: evidence.RequestID(), AccountType: service.AccountTypeAPIKey, BalanceCost: 0.0025, AccountQuotaCost: 0.015},
		&service.UsageLog{RequestID: evidence.RequestID(), Model: "deepseek-search", DeepSeekToolUsage: evidence, TotalCost: base, ActualCost: 0.0025,
			RateMultiplier: 0.5, AccountRateMultiplier: &rate, AccountStatsCost: &base, BillingMode: &mode}
}

func TestDeepSeekAtomicEvidence(t *testing.T) {
	cmd, row := deepSeekAtomicEvidence()
	require.NoError(t, validateAtomicUsageEvidence(cmd, row))
	for _, scenario := range []string{"id", "count", "price", "amount", "debit", "account_debit", "double_wallet", "mixed", "tokens"} {
		t.Run(scenario, func(t *testing.T) {
			cmd, row := deepSeekAtomicEvidence()
			switch scenario {
			case "id":
				cmd.RequestID = "client-id"
			case "count":
				row.DeepSeekToolUsage.Count = 2
			case "price":
				row.DeepSeekToolUsage.PricePer1K = math.NaN()
			case "amount":
				row.ActualCost = 1
			case "debit":
				cmd.BalanceCost = 1
			case "account_debit":
				cmd.AccountQuotaCost = 1
			case "double_wallet":
				cmd.SubscriptionCost = cmd.BalanceCost
			case "mixed":
				row.GrokSafetyRejection = &service.GrokSafetyRejection{}
			case "tokens":
				row.InputTokens = 1
			}
			require.Error(t, validateAtomicUsageEvidence(cmd, row))
		})
	}
}

func TestDeepSeekToolUsageInsertMetadata(t *testing.T) {
	_, row := deepSeekAtomicEvidence()
	prepared := prepareUsageLogInsert(row)
	require.Len(t, prepared.args, len(usageLogInsertArgTypes))
	require.Equal(t, "jsonb", usageLogInsertArgTypes[len(usageLogInsertArgTypes)-1])
}
