//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCompositeUsagePricingUsesAccountPlatformAndActualUltrafastTier(t *testing.T) {
	for _, free := range []bool{false, true} {
		t.Run(map[bool]string{false: "paid", true: "free"}[free], func(t *testing.T) {
			usageRepo := &openAIRecordUsageLogRepoStub{inserted: true}
			svc := newOpenAIRecordUsageServiceForTest(usageRepo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			groupID := int64(77)
			inputPrice, outputPrice, wrongPrice, tierMultiplier := 0.001, 0.002, 9.0, 3.0
			pricings := []ChannelModelPricing{
				{Platform: PlatformDeepseek, Models: []string{ultrafastSchedulingModel}, BillingMode: BillingModeToken, InputPrice: &wrongPrice, OutputPrice: &wrongPrice},
				{Platform: PlatformOpenAI, Models: []string{ultrafastSchedulingModel}, BillingMode: BillingModeToken, InputPrice: &inputPrice, OutputPrice: &outputPrice, UltrafastMultiplier: &tierMultiplier},
			}
			channel := &ChannelService{}
			channel.cache.Store(populateChannelCache([]Channel{{ID: 1, Status: StatusActive, ModelPricing: pricings, GroupIDs: []int64{groupID}}}, map[int64]string{groupID: PlatformComposite}))
			svc.channelService = channel
			svc.resolver = NewModelPricingResolver(channel, svc.billingService)
			tier := "ultrafast"
			group := &Group{ID: groupID, Platform: PlatformComposite, Status: StatusActive, Hydrated: true, RateMultiplier: 0.5, FreeOpenAIUltrafast: free}
			err := svc.RecordUsage(context.Background(), &OpenAIRecordUsageInput{
				Result: &OpenAIForwardResult{RequestID: "composite-uf", Model: ultrafastSchedulingModel, ServiceTier: &tier, UpstreamResponseServiceTier: "default", Usage: OpenAIUsage{InputTokens: 100, OutputTokens: 50}},
				APIKey: &APIKey{ID: 1, GroupID: &groupID, Group: group}, User: &User{ID: 2},
				Account: &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth},
			})
			require.NoError(t, err)
			require.NotNil(t, usageRepo.lastLog)
			require.Equal(t, "ultrafast", *usageRepo.lastLog.ServiceTier)
			require.InDelta(t, 0.6, usageRepo.lastLog.TotalCost, 1e-10)
			actual := 0.3
			if free {
				actual = 0.1
			}
			require.InDelta(t, actual, usageRepo.lastLog.ActualCost, 1e-10)
		})
	}
}

func TestCompositePlatformQuotaPrecheckDoesNotCountRPM(t *testing.T) {
	limit := 5.0
	cache := &fakeFullCache{entry: &UserPlatformQuotaCacheEntry{
		DailyUsageUSD: 5, DailyLimitUSD: &limit, DailyWindowStart: currentDayStart(), SchemaVersion: UserPlatformQuotaCacheSchemaV1,
	}}
	svc := newServiceForPreflight(t, &fakeQuotaRepo{rec: &UserPlatformQuotaRecord{UserID: 1, Platform: PlatformOpenAI, DailyLimitUSD: &limit}}, cache)
	rpm := &userRPMCacheStub{}
	svc.userRPMCache = rpm
	for range 2 {
		err := svc.CheckUserPlatformQuotaEligibilityForRequest(context.Background(), &User{ID: 1, RPMLimit: 10}, &Group{ID: 2, Platform: PlatformComposite}, nil, PlatformOpenAI)
		require.Error(t, err)
	}
	require.Zero(t, rpm.userCalls)
	require.Zero(t, rpm.userGroupCalls)
}
