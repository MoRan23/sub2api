//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
)

func TestUltrafastSchedulingCompositePoolEligibilityAndBusyFallback(t *testing.T) {
	for _, mode := range ultrafastSchedulingModes {
		for _, scenario := range []struct {
			name   string
			busy   bool
			denied bool
			want   int64
		}{
			{name: "capability first", want: ultrafastSchedulingUltraID},
			{name: "busy fallback", busy: true, want: ultrafastSchedulingNormalID},
			{name: "denied platform", denied: true, want: ultrafastSchedulingNormalID},
		} {
			t.Run(mode.name+"/"+scenario.name, func(t *testing.T) {
				fixture := ultrafastSchedulingScenario{mapped: true}
				if scenario.busy {
					fixture.unavailable = "full"
				}
				svc, ctx, calls := newUltrafastSchedulingFixture(t, mode, fixture, 2)
				accounts := svc.accountRepo.(schedulerTestOpenAIAccountRepo).accounts
				accounts[0].Platform = PlatformDeepseek
				accounts[0].Credentials["model_mapping"] = map[string]any{"public-alias": "deepseek-chat"}
				svc.accountRepo = &compositePoolTestRepo{accounts: accounts}
				group := &Group{ID: ultrafastSchedulingGroupID, Platform: PlatformComposite, Status: StatusActive, Hydrated: true, ForceOpenAIUltrafast: true}
				ctx = context.WithValue(ctx, ctxkey.Group, group)
				ctx = WithCompositeCandidatePlatforms(ctx, []string{PlatformDeepseek, PlatformOpenAI})
				if scenario.denied {
					ctx = WithCompositePoolDeniedPlatforms(ctx, []string{PlatformOpenAI})
				}
				selection, _, err := svc.SelectAccountWithSchedulerForCapability(ctx, &group.ID, "", "", "public-alias", nil, OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, true)
				require.NoError(t, err)
				require.NotNil(t, selection)
				require.True(t, selection.Acquired)
				selection.ReleaseFunc()
				require.Equal(t, scenario.want, selection.Account.ID)
				require.EqualValues(t, 2, calls.Load())
			})
		}
	}
}

func TestCompositeOwnershipUsesSharedProjectionAcrossModels(t *testing.T) {
	repo := &ownershipProductionBenchmarkRepo{accounts: []Account{
		{ID: 1, Platform: PlatformOpenAI, Credentials: map[string]any{"model_mapping": map[string]any{"shared": "gpt-5.4", "other": "gpt-5.4"}}},
		{ID: 2, Platform: PlatformDeepseek, Credentials: map[string]any{"model_mapping": map[string]any{"shared": "deepseek-chat", "other": "deepseek-chat"}}},
	}}
	svc := &GatewayService{accountRepo: repo}
	first, err := svc.resolveCompositeModelOwnership(context.Background(), 1, "shared")
	require.NoError(t, err)
	require.Equal(t, []string{PlatformDeepseek, PlatformOpenAI}, first.CandidatePlatforms)
	first.CandidatePlatforms[0] = "mutated"
	for _, model := range []string{"shared", "other"} {
		ownership, err := svc.resolveCompositeModelOwnership(context.Background(), 1, model)
		require.NoError(t, err)
		require.Equal(t, []string{PlatformDeepseek, PlatformOpenAI}, ownership.CandidatePlatforms)
		require.Equal(t, CompositeClaimExplicit, ownership.RequiredClaimStrength)
	}
	require.Equal(t, 1, repo.reads, "all model results reuse the same immutable projection")
}

type isolatedCandidateCache struct {
	*openAISnapshotCacheStub
	masters CandidateSet
}

func (c *isolatedCandidateCache) GetCandidateSnapshot(context.Context, SchedulerBucket) (CandidateSet, bool, error) {
	return append(CandidateSet(nil), c.masters...), true, nil
}

func TestSimpleModeGroupIsolationCandidateCacheAndFallback(t *testing.T) {
	group := int64(20)
	accounts := []Account{
		{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, GroupIDs: []int64{10}},
		{ID: 2, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true, GroupIDs: []int64{group}},
		{ID: 3, Platform: PlatformOpenAI, Status: StatusActive, Schedulable: true},
	}
	cfg := &config.Config{RunMode: config.RunModeSimple, SimpleMode: config.SimpleModeConfig{GroupIsolation: true}}
	cfg.Gateway.Scheduling.DbFallbackEnabled = true
	cache := &isolatedCandidateCache{openAISnapshotCacheStub: &openAISnapshotCacheStub{}, masters: CandidatesFromAccounts(accounts)}
	snapshot := NewSchedulerSnapshotService(cache, nil, nil, nil, cfg)
	got, _, err := snapshot.ListSchedulableCandidates(context.Background(), &group, PlatformOpenAI, false)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.EqualValues(t, 2, got[0].ID)
	require.Len(t, cache.masters, 3)
	require.EqualValues(t, 1, cache.masters[0].ID)

	repo := newBatchAccountQueryRepo()
	repo.results[batchAccountQueryKey{groupID: group, platform: PlatformOpenAI}] = []batchAccountQueryResult{{accounts: accounts}}
	snapshot = NewSchedulerSnapshotService(nil, nil, repo, nil, cfg)
	got, _, err = snapshot.ListSchedulableCandidates(context.Background(), &group, PlatformOpenAI, false)
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.EqualValues(t, 2, got[0].ID)
}
