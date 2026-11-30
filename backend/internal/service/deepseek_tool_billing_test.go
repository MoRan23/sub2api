package service

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func deepSeekBillingFixture(t *testing.T) (*OpenAIGatewayService, *OpenAIRecordUsageInput, *grokSafetyAtomicRepoStub, *openAIRecordUsageLogRepoStub) {
	t.Helper()
	svc, input, repo, ordinary := grokSafetyBillingFixture(t)
	input.Account.Platform = PlatformDeepseek
	input.APIKey.Group.Platform = PlatformDeepseek
	input.APIKey.Group.RateMultiplier = 99
	input.APIKey.Group.ModelPricing = nil
	input.QuotaPlatform = PlatformDeepseek
	input.Result = &OpenAIForwardResult{Model: "unpriced-deepseek-model", DeepSeekToolUsage: &DeepSeekToolUsage{
		CallID: uuid.NewString(), Operation: "search", Count: 1, PricePer1K: 5, RateMultiplier: 0.5,
	}}
	// Independent tools must never look up token or channel prices.
	svc.billingService, svc.resolver, svc.channelService = nil, nil, nil
	return svc, input, repo, ordinary
}

func TestDeepSeekToolBillingAtomicFrozenPrice(t *testing.T) {
	svc, input, repo, ordinary := deepSeekBillingFixture(t)
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxkey.ClientRequestID, "same-client-id"))
	cancel()
	input.Result.ClientDisconnect = true
	require.NoError(t, svc.RecordUsage(ctx, input))
	require.Len(t, repo.logs, 1)
	row, cmd := repo.logs[0], repo.commands[0]
	require.Equal(t, input.Result.DeepSeekToolUsage.RequestID(), row.RequestID)
	require.Equal(t, 0.005, row.TotalCost)
	require.Equal(t, 0.0025, row.ActualCost)
	require.Equal(t, 0.5, row.RateMultiplier)
	require.Equal(t, 0.005, *row.AccountStatsCost)
	require.Equal(t, 3.0, *row.AccountRateMultiplier)
	require.Equal(t, 0.015, cmd.AccountQuotaCost)
	require.Equal(t, 0.0025, cmd.BalanceCost)
	require.Equal(t, 0.0025, cmd.APIKeyQuotaCost)
	require.Equal(t, 0.0025, cmd.APIKeyRateLimitCost)
	require.Equal(t, 0.0025, cmd.PlatformQuotaCost)
	require.Zero(t, ordinary.calls)
	require.Zero(t, row.TotalTokens())
	require.NoError(t, svc.RecordUsage(ctx, input))
	require.Len(t, repo.logs, 1)
	input.Result.DeepSeekToolUsage.CallID = uuid.NewString()
	input.Result.DeepSeekToolUsage.Operation = "fetch"
	require.NoError(t, svc.RecordUsage(ctx, input))
	require.Len(t, repo.logs, 2, "physical operations with identical client IDs are separate")
}

func TestDeepSeekToolBillingFreeSubscriptionAndSimpleMode(t *testing.T) {
	for _, scenario := range []string{"zero_rate", "zero_price", "subscription", "simple", "simple_key_limits"} {
		t.Run(scenario, func(t *testing.T) {
			svc, input, repo, _ := deepSeekBillingFixture(t)
			switch scenario {
			case "zero_rate":
				input.Result.DeepSeekToolUsage.RateMultiplier = 0
			case "zero_price":
				input.Result.DeepSeekToolUsage.PricePer1K = 0
			case "subscription":
				input.APIKey.Group.SubscriptionType = SubscriptionTypeSubscription
				input.Subscription = &UserSubscription{ID: 77}
			case "simple", "simple_key_limits":
				svc.cfg.RunMode = config.RunModeSimple
				svc.cfg.SimpleModeKeyRateLimitEnabled = scenario == "simple_key_limits"
			}
			require.NoError(t, svc.RecordUsage(context.Background(), input))
			require.Len(t, repo.logs, 1)
			cmd := repo.commands[0]
			require.Zero(t, cmd.BalanceCost)
			if scenario == "subscription" {
				require.Equal(t, 0.0025, cmd.SubscriptionCost)
				require.Equal(t, int64(77), *cmd.SubscriptionID)
				return
			}
			require.Zero(t, cmd.SubscriptionCost)
			if scenario == "simple_key_limits" {
				require.Equal(t, 0.0025, cmd.APIKeyRateLimitCost)
			}
			if scenario == "simple" || scenario == "simple_key_limits" {
				require.Zero(t, cmd.AccountQuotaCost)
				require.Zero(t, cmd.APIKeyQuotaCost)
				require.Zero(t, cmd.PlatformQuotaCost)
			}
		})
	}
}

func TestDeepSeekToolBillingRejectsInvalidEvidenceAndStorage(t *testing.T) {
	for _, scenario := range []string{"count", "id", "operation", "price", "rate", "nan", "infinite", "platform", "mixed", "atomic_failure", "missing_storage"} {
		t.Run(scenario, func(t *testing.T) {
			svc, input, repo, ordinary := deepSeekBillingFixture(t)
			u := input.Result.DeepSeekToolUsage
			switch scenario {
			case "count":
				u.Count = 2
			case "id":
				u.CallID = "client-id"
			case "operation":
				u.Operation = "image"
			case "price":
				u.PricePer1K = -1
			case "rate":
				u.RateMultiplier = -1
			case "nan":
				u.PricePer1K = math.NaN()
			case "infinite":
				u.RateMultiplier = math.Inf(1)
			case "platform":
				input.Account.Platform = PlatformGrok
			case "mixed":
				input.Result.GrokSafetyRejection = &GrokSafetyRejection{}
			case "atomic_failure":
				repo.err = errors.New("write failed")
			case "missing_storage":
				svc.usageBillingRepo = nil
			}
			require.Error(t, svc.RecordUsage(context.Background(), input))
			require.Empty(t, repo.logs)
			require.Zero(t, ordinary.calls)
		})
	}
}

func TestDeepSeekToolBillingSnapshot(t *testing.T) {
	_, input, _, _ := deepSeekBillingFixture(t)
	input.TotalQuotaSpendSnapshot = &TotalQuotaSpendSnapshot{SubscriptionID: 7, EventIDs: []int64{11, 12}, OverflowEventID: 12}
	frozen := SnapshotOpenAIRecordUsageInput(input)
	require.Equal(t, input.Result.DeepSeekToolUsage, frozen.Result.DeepSeekToolUsage)
	require.NotSame(t, input.Result.DeepSeekToolUsage, frozen.Result.DeepSeekToolUsage)
	input.Result.DeepSeekToolUsage.PricePer1K = 99
	input.Result.DeepSeekToolUsage.RateMultiplier = 12
	require.Equal(t, 5.0, frozen.Result.DeepSeekToolUsage.PricePer1K)
	require.Equal(t, 0.5, frozen.Result.DeepSeekToolUsage.RateMultiplier)
	require.True(t, isForcedUsageBillingRequestID(frozen.Result.DeepSeekToolUsage.RequestID()))
	input.TotalQuotaSpendSnapshot.EventIDs[0] = 99
	require.Equal(t, []int64{11, 12}, frozen.TotalQuotaSpendSnapshot.EventIDs)
	require.Equal(t, int64(12), frozen.TotalQuotaSpendSnapshot.OverflowEventID)
}
