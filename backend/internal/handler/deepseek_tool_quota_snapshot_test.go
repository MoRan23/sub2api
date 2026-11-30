package handler

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestDeepSeekToolQueueRetainsAdmittedQuotaLots(t *testing.T) {
	pool, unblock := blockedGrokSafetyQueue(t, false)
	h, input, repo := newGrokSafetyQueueFixture(t, pool)
	input.Account.Platform = service.PlatformDeepseek
	input.APIKey.Group.Platform = service.PlatformDeepseek
	input.APIKey.Group.SubscriptionType = service.SubscriptionTypeTotalQuota
	input.Subscription = &service.UserSubscription{ID: 7}
	input.Result.GrokSafetyRejection = nil
	input.Result.DeepSeekToolUsage = &service.DeepSeekToolUsage{
		CallID: uuid.NewString(), Operation: "search", Count: 1, PricePer1K: 5, RateMultiplier: 1,
	}
	admitted := &service.TotalQuotaSpendSnapshot{SubscriptionID: 7, EventIDs: []int64{11, 12}, OverflowEventID: 12, TakenAt: time.Now()}
	parent, cancel := context.WithCancel(service.WithTotalQuotaSpendSnapshot(context.Background(), admitted))
	h.submitFrozenOpenAIUsageRecord(parent, input, usageRecordTaskOptions{})
	cancel()
	admitted.SubscriptionID = 99
	admitted.EventIDs[0] = 999
	admitted.OverflowEventID = 999
	unblock()
	pool.Stop()
	observed, ordinary := repo.observations()
	require.Zero(t, ordinary)
	require.Len(t, observed, 1)
	require.NoError(t, observed[0].contextErr)
	require.Equal(t, int64(7), observed[0].quotaSnapshot.SubscriptionID)
	require.Equal(t, []int64{11, 12}, observed[0].quotaSnapshot.EventIDs)
	require.Equal(t, int64(12), observed[0].quotaSnapshot.OverflowEventID)
	require.Nil(t, input.TotalQuotaSpendSnapshot, "capture must not mutate the caller's input")
}
