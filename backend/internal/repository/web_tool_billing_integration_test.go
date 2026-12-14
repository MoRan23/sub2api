//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestWebToolDelegationDebitAndReadback(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := NewUsageBillingRepository(client, integrationDB).(service.AtomicUsageBillingRepository)
	usage := NewUsageLogRepository(client, integrationDB)
	target := mustCreateGroup(t, client, &service.Group{Name: "web-" + uuid.NewString(), Platform: service.PlatformOpenAI, RateMultiplier: 0.5, IsExclusive: true})
	account := mustCreateAccount(t, client, &service.Account{Name: "search-" + uuid.NewString(), Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey})
	for _, kind := range []string{service.SubscriptionTypeStandard, service.SubscriptionTypeSubscription} {
		t.Run(kind, func(t *testing.T) {
			user := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com", PasswordHash: "hash", Balance: 1})
			source := mustCreateGroup(t, client, &service.Group{Name: "source-" + uuid.NewString(), Platform: service.PlatformDeepseek, RateMultiplier: 5, SubscriptionType: kind})
			key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-" + uuid.NewString(), Name: "origin", GroupID: &source.ID, Quota: 10})
			requestID := "web_search:delegate:" + uuid.NewString()
			detail := &service.WebToolDelegation{ParentID: uuid.NewString(), Operation: "search", Round: 2, Provider: service.PlatformOpenAI, Mode: "hosted", UnitPrice: 0.1, TargetGroupID: target.ID, TargetGroup: target.Name, Calls: 2, TokenCost: 0.05, ToolCost: 0.1}
			row := &service.UsageLog{
				UserID: user.ID, AccountID: account.ID, APIKeyID: key.ID, GroupID: &source.ID, RequestID: requestID, Model: "search-model",
				ActualCost: 0.15, TotalCost: 0.3, InputTokens: 25, OutputTokens: 15, RateMultiplier: 0.5, WebToolDelegation: detail,
			}
			cmd := &service.UsageBillingCommand{UserID: user.ID, AccountID: account.ID, AccountType: account.Type, APIKeyID: key.ID, RequestID: requestID, APIKeyQuotaCost: 0.15, Model: row.Model}
			if kind == service.SubscriptionTypeStandard {
				cmd.BalanceCost = 0.15
			}
			if kind == service.SubscriptionTypeSubscription {
				sub := mustCreateSubscription(t, client, &service.UserSubscription{UserID: user.ID, GroupID: source.ID})
				cmd.SubscriptionID, cmd.SubscriptionCost = &sub.ID, 0.15
				row.SubscriptionID = &sub.ID
				row.BillingType = service.BillingTypeSubscription
				cmd.BillingType = row.BillingType
			}
			for _, want := range []bool{true, false} {
				result, err := repo.ApplyWithUsageLog(ctx, cmd, row)
				require.NoError(t, err)
				require.Equal(t, want, result.Applied)
			}
			require.NotZero(t, row.ID)
			stored, err := usage.GetByID(ctx, row.ID)
			require.NoError(t, err)
			require.Equal(t, detail, stored.WebToolDelegation)
			require.Equal(t, source.ID, *stored.GroupID)
			require.Equal(t, account.ID, stored.AccountID)
			require.InDelta(t, 0.15, stored.ActualCost, 1e-10)
			var balance, quota float64
			require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT balance FROM users WHERE id=$1", user.ID).Scan(&balance))
			require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT quota_used FROM api_keys WHERE id=$1", key.ID).Scan(&quota))
			require.InDelta(t, 0.15, quota, 1e-10)
			if kind == service.SubscriptionTypeStandard {
				require.InDelta(t, 0.85, balance, 1e-10)
				return
			}
			require.Equal(t, 1.0, balance)
			var used float64
			require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT daily_usage_usd FROM user_subscriptions WHERE id=$1", *cmd.SubscriptionID).Scan(&used))
			require.InDelta(t, 0.15, used, 1e-10)
		})
	}
}
