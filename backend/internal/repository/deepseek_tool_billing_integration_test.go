//go:build integration

package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDeepSeekToolBillingTransaction(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := NewUsageBillingRepository(client, integrationDB).(service.AtomicUsageBillingRepository)
	user := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com", PasswordHash: "hash", Balance: 0.001, GiftBalance: 1})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-" + uuid.NewString(), Name: "tool", Quota: 100})
	account := mustCreateAccount(t, client, &service.Account{Name: "deepseek-" + uuid.NewString(), Platform: service.PlatformDeepseek, Type: service.AccountTypeAPIKey})
	_, err := integrationDB.ExecContext(ctx, "UPDATE accounts SET extra=jsonb_build_object('quota_limit',100) WHERE id=$1", account.ID)
	require.NoError(t, err)
	quotaRepo := NewUserPlatformQuotaRepository(client)
	mustSeedQuotaRow(t, ctx, quotaRepo, user.ID, service.PlatformDeepseek)
	makeBill := func() (*service.UsageBillingCommand, *service.UsageLog) {
		cmd, row := deepSeekAtomicEvidence()
		cmd.UserID, cmd.APIKeyID, cmd.AccountID = user.ID, key.ID, account.ID
		cmd.APIKeyQuotaCost = cmd.BalanceCost
		cmd.Platform, cmd.PlatformQuotaCost = service.PlatformDeepseek, cmd.BalanceCost
		row.UserID, row.APIKeyID, row.AccountID = user.ID, key.ID, account.ID
		return cmd, row
	}
	cmd, row := makeBill()
	results := make(chan bool, 4)
	errs := make(chan error, 4)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			localCmd, localRow := *cmd, *row
			got, err := repo.ApplyWithUsageLog(ctx, &localCmd, &localRow)
			if err != nil {
				errs <- err
				return
			}
			results <- got.Applied
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	applied := 0
	for value := range results {
		if value {
			applied++
		}
	}
	require.Equal(t, 1, applied)
	var balance, gift, quota float64
	var count int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT balance,gift_balance FROM users WHERE id=$1", user.ID).Scan(&balance, &gift))
	require.Zero(t, balance)
	require.InDelta(t, 0.9985, gift, 1e-10)
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT quota_used FROM api_keys WHERE id=$1", key.ID).Scan(&quota))
	require.Equal(t, 0.0025, quota)
	var accountQuota float64
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT (extra->>'quota_used')::numeric FROM accounts WHERE id=$1", account.ID).Scan(&accountQuota))
	require.Equal(t, 0.015, accountQuota)
	platform, err := quotaRepo.GetByUserPlatform(ctx, user.ID, service.PlatformDeepseek)
	require.NoError(t, err)
	require.Equal(t, 0.0025, platform.DailyUsageUSD)
	var id int64
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT id FROM usage_logs WHERE request_id=$1", cmd.RequestID).Scan(&id))
	stored, err := NewUsageLogRepository(client, integrationDB).GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, row.DeepSeekToolUsage, stored.DeepSeekToolUsage)
	stats, err := NewUsageLogRepository(client, integrationDB).GetAccountWindowStats(ctx, account.ID, time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.InDelta(t, 0.015, stats.Cost, 1e-10)
	badCmd, badRow := makeBill()
	badCmd.AccountID, badRow.AccountID = -999999999, -999999999
	_, err = repo.ApplyWithUsageLog(ctx, badCmd, badRow)
	require.Error(t, err)
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM usage_billing_dedup WHERE request_id=$1", badCmd.RequestID).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT balance,gift_balance FROM users WHERE id=$1", user.ID).Scan(&balance, &gift))
	require.Zero(t, balance)
	require.InDelta(t, 0.9985, gift, 1e-10)
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT quota_used FROM api_keys WHERE id=$1", key.ID).Scan(&quota))
	require.Equal(t, 0.0025, quota)
}

func TestDeepSeekToolBillingSubscriptions(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	repo := NewUsageBillingRepository(client, integrationDB).(service.AtomicUsageBillingRepository)
	for _, kind := range []string{"periodic", "finite-total", "permanent-total"} {
		t.Run(kind, func(t *testing.T) {
			user := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com", PasswordHash: "hash", Balance: 10})
			groupType := service.SubscriptionTypeSubscription
			if kind != "periodic" {
				groupType = service.SubscriptionTypeTotalQuota
			}
			group := mustCreateGroup(t, client, &service.Group{Name: "deepseek-sub-" + uuid.NewString(), Platform: service.PlatformDeepseek, SubscriptionType: groupType, TotalQuotaNoExpiry: kind == "permanent-total"})
			key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, GroupID: &group.ID, Key: "sk-" + uuid.NewString(), Name: "sub"})
			account := mustCreateAccount(t, client, &service.Account{Name: "sub-" + uuid.NewString(), Platform: service.PlatformDeepseek, Type: service.AccountTypeAPIKey})
			sub := mustCreateSubscription(t, client, &service.UserSubscription{UserID: user.ID, GroupID: group.ID})
			if kind == "permanent-total" {
				_, err := integrationDB.ExecContext(ctx, "UPDATE user_subscriptions SET expires_at=NULL WHERE id=$1", sub.ID)
				require.NoError(t, err)
			}
			if kind != "periodic" {
				create := client.UserSubscriptionQuotaEvent.Create().SetUserSubscriptionID(sub.ID).SetQuotaTotalUsd(10).SetQuotaUsedUsd(0).SetStartsAt(time.Now().Add(-time.Hour)).SetSourceKind(service.SubscriptionQuotaSourceAdminAssign)
				if kind == "finite-total" {
					create.SetExpiresAt(time.Now().Add(time.Hour))
				}
				_, err := create.Save(ctx)
				require.NoError(t, err)
			}
			cmd, row := deepSeekAtomicEvidence()
			cmd.UserID, cmd.APIKeyID, cmd.AccountID = user.ID, key.ID, account.ID
			cmd.SubscriptionID, cmd.SubscriptionCost, cmd.BalanceCost, cmd.AccountQuotaCost = &sub.ID, cmd.BalanceCost, 0, 0
			row.UserID, row.APIKeyID, row.AccountID = user.ID, key.ID, account.ID
			row.GroupID, row.SubscriptionID, row.BillingType = &group.ID, &sub.ID, service.BillingTypeSubscription
			got, err := repo.ApplyWithUsageLog(ctx, cmd, row)
			require.NoError(t, err)
			require.True(t, got.Applied)
			got, err = repo.ApplyWithUsageLog(ctx, cmd, row)
			require.NoError(t, err)
			require.False(t, got.Applied)
			var balance, usage float64
			require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT balance FROM users WHERE id=$1", user.ID).Scan(&balance))
			require.Equal(t, 10.0, balance)
			query := "SELECT daily_usage_usd FROM user_subscriptions WHERE id=$1"
			if kind != "periodic" {
				query = "SELECT SUM(quota_used_usd) FROM user_subscription_quota_events WHERE user_subscription_id=$1"
			}
			require.NoError(t, integrationDB.QueryRowContext(ctx, query, sub.ID).Scan(&usage))
			require.Equal(t, 0.0025, usage)
		})
	}
}
