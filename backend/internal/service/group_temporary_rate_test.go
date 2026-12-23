package service

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTemporaryRatesValidation(t *testing.T) {
	first := GroupTemporaryRate{Enabled: true, StartsAt: at(23, 30), EndsAt: at(23, 30).Add(time.Hour), RateMultiplier: 0.7}
	next := first
	next.StartsAt, next.EndsAt = first.EndsAt, first.EndsAt.Add(time.Hour)
	disabled := first
	disabled.Enabled = false
	rates, err := normalizeTemporaryRates([]GroupTemporaryRate{next, first, disabled})
	require.NoError(t, err)
	require.Equal(t, []GroupTemporaryRate{first, disabled, next}, rates)
	require.Same(t, &rates[2], (&Group{TemporaryRates: rates}).ActiveTemporaryRate(first.EndsAt))
	_, err = normalizeTemporaryRates([]GroupTemporaryRate{first, first})
	require.Error(t, err)
	_, err = normalizeTemporaryRates(make([]GroupTemporaryRate, 65))
	require.Error(t, err)
	for name, mutate := range map[string]func(*GroupTemporaryRate){
		"zero length":    func(r *GroupTemporaryRate) { r.EndsAt = r.StartsAt },
		"partial minute": func(r *GroupTemporaryRate) { r.StartsAt = r.StartsAt.Add(time.Second) },
		"nonpositive":    func(r *GroupTemporaryRate) { r.RateMultiplier = 0 },
		"invalid number": func(r *GroupTemporaryRate) { r.RateMultiplier = math.NaN() },
		"invalid floor":  func(r *GroupTemporaryRate) { r.MinRateMultiplier = new(-1.0) },
		"orphan floor":   func(r *GroupTemporaryRate) { r.MinVideoRateMultiplier = new(0.5) },
	} {
		t.Run(name, func(t *testing.T) {
			bad := first
			mutate(&bad)
			_, err := normalizeTemporaryRates([]GroupTemporaryRate{bad})
			require.Error(t, err)
		})
	}
}

func TestTemporaryRateBillingAndPublicSchedule(t *testing.T) {
	g := newPeakGroup(true, "14:00", "18:00", 2)
	g.ID, g.RateMultiplier = 7, 1.5
	g.ImageRateIndependent, g.ImageRateMultiplier = true, 0.3
	g.VideoRateIndependent, g.VideoRateMultiplier = true, 0.4
	g.TemporaryRates = []GroupTemporaryRate{
		{Enabled: true, StartsAt: at(10, 0), EndsAt: at(12, 0), RateMultiplier: 0.3},
		{Enabled: false, StartsAt: at(12, 0), EndsAt: at(15, 0), RateMultiplier: 0.55},
		{Enabled: true, StartsAt: at(14, 0), EndsAt: at(16, 0), RateMultiplier: 1.2, MinRateMultiplier: new(1.1), ImageRateMultiplier: new(0.1), MinImageRateMultiplier: new(0.2)},
		{Enabled: true, StartsAt: at(18, 0), EndsAt: at(19, 0), RateMultiplier: 1, VideoRateMultiplier: new(0.0)},
	}
	require.Equal(t, 1.4, g.BillingRatesAt(1.4, at(14, 0).Add(-time.Nanosecond)).Text)
	rates := g.BillingRatesAt(1.4, at(14, 0))
	require.InDelta(t, 1.12, rates.Base, 1e-12)
	require.InDelta(t, 2.24, rates.Text, 1e-12)
	require.Equal(t, 0.2, rates.Image)
	require.Equal(t, 0.4, rates.Video)
	require.Equal(t, 2.2, g.BillingRatesAt(0.75, at(15, 0)).Text)
	require.Equal(t, 2.8, g.BillingRatesAt(1.4, at(16, 0)).Text)
	require.Zero(t, g.BillingRatesAt(1.4, at(18, 0)).Video)
	require.Equal(t, 1.4, g.BillingRatesAt(1.4, at(19, 0)).Text)

	schedule := g.RateSchedule(map[int64]float64{7: 1.4}, at(15, 0))
	require.Len(t, schedule.Periods, 2)
	require.Equal(t, 1.4, schedule.RegularRateMultiplier)
	require.Equal(t, rates.Base, schedule.Periods[0].RateMultiplier)
	require.Equal(t, 0.2, *schedule.Periods[0].ImageRateMultiplier)
	require.Nil(t, schedule.Periods[0].VideoRateMultiplier)
	require.Zero(t, *schedule.Periods[1].VideoRateMultiplier)
	require.Equal(t, 1.2, g.RateSchedule(nil, at(15, 0)).Periods[0].RateMultiplier)
	require.Nil(t, g.RateSchedule(nil, at(19, 0)))
	data, err := json.Marshal(schedule)
	require.NoError(t, err)
	require.NotContains(t, string(data), "min_")
	require.NotContains(t, string(data), "0.55")
	g.ImageRateIndependent, g.VideoRateIndependent = false, false
	text, image := computePeakAwareMultipliers(&APIKey{Group: g}, 0.75, at(15, 0))
	require.Equal(t, 2.2, text)
	require.Equal(t, 1.1, image)
	require.Equal(t, 1.1, g.BillingRatesAt(0.75, at(15, 0)).Video)
}

func TestTemporaryRateAuthAndDeferredSnapshot(t *testing.T) {
	svc := &APIKeyService{}
	key := &APIKey{User: &User{ID: 1, Status: StatusActive, Role: RoleUser}, Group: &Group{
		ID: 7, RateMultiplier: 1.5, TemporaryRates: []GroupTemporaryRate{
			{Enabled: true, StartsAt: at(14, 0), EndsAt: at(15, 0), RateMultiplier: 0.9, MinRateMultiplier: new(0.8)},
		},
	}}
	snapshot := svc.snapshotFromAPIKey(t.Context(), key)
	data, err := json.Marshal(snapshot)
	require.NoError(t, err)
	var restored APIKeyAuthSnapshot
	require.NoError(t, json.Unmarshal(data, &restored))
	prepareAPIKeyAuthBillingSnapshot(&restored)
	request := svc.snapshotToAPIKey("test", &restored)
	frozen := frozenUsageBillingGroup(request.Group)
	require.NotNil(t, frozen)
	*request.Group.TemporaryRates[0].MinRateMultiplier = 2
	*restored.Group.TemporaryRates[0].MinRateMultiplier = 3
	require.Equal(t, 0.8, frozen.BillingRatesAt(0.6, at(14, 59)).Text)
	require.Equal(t, 0.6, frozen.BillingRatesAt(0.6, at(15, 0)).Text)
}

func TestTemporaryRateVideoSettlementUsesSubmittedPrice(t *testing.T) {
	group := &Group{
		ID: 7, Platform: PlatformGrok, RateMultiplier: 1.5,
		VideoRateIndependent: true, VideoRateMultiplier: 0.4, VideoPrice480P: new(0.08),
		TemporaryRates: []GroupTemporaryRate{{
			Enabled: true, StartsAt: at(14, 0), EndsAt: at(15, 0), RateMultiplier: 1.2, VideoRateMultiplier: new(0.25),
		}},
	}
	submitted := at(14, 59)
	pricing := &VideoPricingSnapshot{At: submitted, Rates: group.BillingRatesAt(1.4, submitted)}
	group.TemporaryRates = nil
	input := SnapshotOpenAIRecordUsageInput(&OpenAIRecordUsageInput{
		PricingAt: at(15, 1),
		APIKey:    &APIKey{ID: 101, UserID: 201, GroupID: &group.ID, Group: group},
		User:      &User{ID: 201}, Account: &Account{ID: 301, Platform: PlatformGrok},
		Result: &OpenAIForwardResult{
			RequestID: "window-video", Model: "grok-imagine-video-1.5", VideoPricing: pricing,
			VideoResolution: VideoBillingResolution480P, VideoDurationSeconds: 5, VideoCount: 1,
		},
	})
	pricing.Rates.Video = 1
	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	svc := newOpenAIRecordUsageServiceForTest(logs, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	require.NoError(t, svc.RecordUsage(t.Context(), input))
	require.NotNil(t, logs.lastLog)
	require.Equal(t, 0.25, logs.lastLog.RateMultiplier)
	require.InDelta(t, 0.40, logs.lastLog.TotalCost, 1e-12)
	require.InDelta(t, 0.10, logs.lastLog.ActualCost, 1e-12)
}

func TestTemporaryRateProbeRevertsWithoutPermanentWriteback(t *testing.T) {
	data, err := parseUpstreamBillingProbeResponse([]byte(`{
 "object":"sub2api.key_billing","schema_version":1,"billing_scope":"token",
 "observed_at":"2026-06-29T14:45:00Z","peak_rate_enabled":false,
 "temporary_rate_starts_at":"2026-06-29T14:00:00Z","temporary_rate_ends_at":"2026-06-29T15:00:00Z",
 "group_rate_multiplier":1.2,"user_rate_multiplier":1.12,"resolved_rate_multiplier":1.12,
 "regular_rate_multiplier":1.4,"effective_rate_multiplier":1.12
 }`))
	require.NoError(t, err)
	for hour, want := range map[int]float64{13: 1.4, 14: 1.12, 15: 1.4} {
		got, ok := upstreamBillingRateAt(data, at(hour, 0))
		require.True(t, ok)
		require.Equal(t, want, got)
	}
	sync, ok := upstreamBillingProbeSyncRate(data)
	require.True(t, ok)
	require.Equal(t, 1.4, sync)
}
