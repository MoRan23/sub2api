package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	ultrafastSchedulingGroupID  int64 = 7
	ultrafastSchedulingNormalID int64 = 901
	ultrafastSchedulingUltraID  int64 = 902
	ultrafastSchedulingModel          = "gpt-6.2-sol"
)

type ultrafastSchedulingMode struct {
	name      string
	advanced  bool
	loadBatch bool
}

var ultrafastSchedulingModes = []ultrafastSchedulingMode{
	{name: "advanced", advanced: true, loadBatch: true},
	{name: "legacy_batch", loadBatch: true},
	{name: "legacy_priority"},
}

type ultrafastSchedulingScenario struct {
	name            string
	sticky          int64
	unavailable     string
	noCapability    bool
	additionalUltra bool
	wrongModel      bool
	mapped          bool
	accountFast     bool
	groupOff        bool
	excluded        bool
	wantID          int64
}

func newUltrafastSchedulingFixture(t testing.TB, mode ultrafastSchedulingMode, scenario ultrafastSchedulingScenario, accountCount int) (*OpenAIGatewayService, context.Context, *atomic.Int32) {
	t.Helper()
	accounts := make([]Account, accountCount)
	for i := range accounts {
		account := newCodexModelsAPIKeyTestAccount("https://upstream.example/v1")
		account.ID = ultrafastSchedulingNormalID + int64(i)
		account.Status = StatusActive
		account.Schedulable = true
		account.Concurrency = 1
		account.Priority = i * 100
		account.GroupIDs = []int64{ultrafastSchedulingGroupID}
		require.NoError(t, json.Unmarshal([]byte(`{"openai_apikey_responses_websockets_v2_enabled":true}`), &account.Extra))
		if scenario.mapped {
			require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"public-alias":"gpt-6.2-sol"}}`), &account.Credentials))
		}
		accounts[i] = *account
	}
	if scenario.accountFast {
		accounts[1].Extra[ForceOpenAIFastExtraKey] = true
	}
	concurrency := schedulerTestConcurrencyCache{}
	switch scenario.unavailable {
	case "full":
		concurrency.acquireResults = map[int64]bool{ultrafastSchedulingUltraID: false}
	case "all_full", "preferred_full":
		concurrency.acquireResults = make(map[int64]bool, len(accounts))
		for _, account := range accounts {
			if scenario.unavailable == "preferred_full" && account.ID == ultrafastSchedulingNormalID {
				continue
			}
			concurrency.acquireResults[account.ID] = false
		}
	case "limited":
		resetAt := time.Now().Add(time.Hour)
		accounts[1].RateLimitResetAt = &resetAt
	case "disabled":
		accounts[1].Schedulable = false
	case "inactive":
		accounts[1].Status = StatusDisabled
	}
	calls := &atomic.Int32{}
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, accountID int64, _ int) (*http.Response, error) {
		calls.Add(1)
		model, tiers := ultrafastSchedulingModel, "[]"
		if (accountID == ultrafastSchedulingUltraID || scenario.additionalUltra && accountID > ultrafastSchedulingUltraID) && !scenario.noCapability {
			tiers = `[{"id":"ultrafast"}]`
		}
		if scenario.wrongModel {
			model = "gpt-6-astra"
		}
		body := fmt.Sprintf(`{"models":[{"slug":%q,"service_tiers":%s}]}`, model, tiers)
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}})
	svc.cfg = newSchedulerTestOpenAIWSV2Config()
	svc.cfg.Gateway.Scheduling.LoadBatchEnabled = mode.loadBatch
	svc.cfg.Gateway.OpenAIWS.LBTopK = 1
	svc.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Priority = 1
	svc.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Load = 1
	svc.cfg.Gateway.OpenAIWS.SchedulerScoreWeights.Queue = 1
	svc.accountRepo = schedulerTestOpenAIAccountRepo{accounts: accounts}
	svc.cache = &schedulerTestGatewayCache{}
	svc.concurrencyService = NewConcurrencyService(concurrency)
	svc.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService(strconv.FormatBool(mode.advanced), "false")
	ctx := forceTierGroupContext(false, !scenario.groupOff)
	for i := range accounts {
		_, err := svc.fetchCodexModelsManifestForPurpose(ctx, &accounts[i], "", "", true, true)
		require.NoError(t, err)
	}
	require.EqualValues(t, accountCount, calls.Load())
	if scenario.sticky != 0 {
		groupID := ultrafastSchedulingGroupID
		require.NoError(t, svc.setStickySessionAccountID(ctx, &groupID, "uf-session", scenario.sticky, time.Hour))
	}
	return svc, ctx, calls
}

func TestUltrafastSchedulingPreference(t *testing.T) {
	for _, mode := range ultrafastSchedulingModes {
		t.Run(mode.name, func(t *testing.T) {
			for _, scenario := range []ultrafastSchedulingScenario{
				{name: "capability beats ordinary priority", wantID: ultrafastSchedulingUltraID},
				{name: "non ultrafast sticky yields", sticky: ultrafastSchedulingNormalID, wantID: ultrafastSchedulingUltraID},
				{name: "ultrafast sticky retained", sticky: ultrafastSchedulingUltraID, wantID: ultrafastSchedulingUltraID},
				{name: "full ultrafast falls back", unavailable: "full", wantID: ultrafastSchedulingNormalID},
				{name: "full sticky ultrafast falls back", unavailable: "full", sticky: ultrafastSchedulingUltraID, wantID: ultrafastSchedulingNormalID},
				{name: "rate limited ultrafast falls back", unavailable: "limited", wantID: ultrafastSchedulingNormalID},
				{name: "scheduling disabled ultrafast falls back", unavailable: "disabled", wantID: ultrafastSchedulingNormalID},
				{name: "inactive ultrafast falls back", unavailable: "inactive", wantID: ultrafastSchedulingNormalID},
				{name: "excluded ultrafast falls back", excluded: true, wantID: ultrafastSchedulingNormalID},
				{name: "no capable account uses ordinary selection", noCapability: true, wantID: ultrafastSchedulingNormalID},
				{name: "capability must match final model", wrongModel: true, wantID: ultrafastSchedulingNormalID},
				{name: "account model mapping resolves capability", mapped: true, wantID: ultrafastSchedulingUltraID},
				{name: "account forced fast overrides group ultrafast", accountFast: true, wantID: ultrafastSchedulingNormalID},
				{name: "ordinary group priority unchanged", groupOff: true, wantID: ultrafastSchedulingNormalID},
				{name: "ordinary group sticky unchanged", groupOff: true, sticky: ultrafastSchedulingUltraID, wantID: ultrafastSchedulingUltraID},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					svc, ctx, calls := newUltrafastSchedulingFixture(t, mode, scenario, 2)
					groupID, model := ultrafastSchedulingGroupID, ultrafastSchedulingModel
					if scenario.mapped {
						model = "public-alias"
					}
					excluded := map[int64]struct{}{999: {}}
					if scenario.excluded {
						excluded[ultrafastSchedulingUltraID] = struct{}{}
					}
					excludedCount := len(excluded)
					selection, decision, err := svc.SelectAccountWithSchedulerForCapability(
						ctx, &groupID, "", "uf-session", model, excluded,
						OpenAIUpstreamTransportAny, OpenAIEndpointCapabilityChatCompletions, false, false, true,
					)
					require.NoError(t, err)
					require.NotNil(t, selection)
					require.NotNil(t, selection.Account)
					require.True(t, selection.Acquired)
					require.Nil(t, selection.WaitPlan)
					selection.ReleaseFunc()
					require.Equal(t, scenario.wantID, selection.Account.ID)
					require.Equal(t, scenario.wantID, decision.SelectedAccountID)
					require.Len(t, excluded, excludedCount, "preference must not mutate caller exclusions")
					require.Contains(t, excluded, int64(999))
					if scenario.sticky == ultrafastSchedulingUltraID && scenario.unavailable == "full" {
						require.True(t, selection.PreserveStickyBinding())
						boundID, bindErr := svc.getStickySessionAccountID(ctx, &groupID, "uf-session")
						require.NoError(t, bindErr)
						require.Equal(t, ultrafastSchedulingUltraID, boundID, "temporary spillover must preserve the UF binding")
					}
					require.EqualValues(t, 2, calls.Load(), "selection must use the cached catalog")
				})
			}
		})
	}
}

func TestUltrafastSchedulingTriesAnotherCapableAccountBeforeFallback(t *testing.T) {
	for _, mode := range ultrafastSchedulingModes {
		t.Run(mode.name, func(t *testing.T) {
			scenario := ultrafastSchedulingScenario{sticky: ultrafastSchedulingUltraID, unavailable: "full", additionalUltra: true}
			svc, ctx, calls := newUltrafastSchedulingFixture(t, mode, scenario, 3)
			groupID := ultrafastSchedulingGroupID
			selection, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "uf-session", ultrafastSchedulingModel, nil, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.NotNil(t, selection)
			require.True(t, selection.Acquired)
			selection.ReleaseFunc()
			require.Equal(t, ultrafastSchedulingUltraID+1, selection.Account.ID)
			require.EqualValues(t, 3, calls.Load())
		})
	}
}

func TestUltrafastSchedulingKeepsUnmovablePreviousOwner(t *testing.T) {
	for _, mode := range ultrafastSchedulingModes {
		t.Run(mode.name, func(t *testing.T) {
			svc, ctx, calls := newUltrafastSchedulingFixture(t, mode, ultrafastSchedulingScenario{}, 2)
			groupID := ultrafastSchedulingGroupID
			require.NoError(t, svc.getOpenAIWSStateStore().BindResponseAccount(ctx, groupID, "resp-owner", ultrafastSchedulingNormalID, time.Hour))
			selection, decision, err := svc.SelectAccountWithSchedulerForCapability(
				ctx, &groupID, "resp-owner", "uf-session", ultrafastSchedulingModel, nil,
				OpenAIUpstreamTransportResponsesWebsocketV2Ingress, OpenAIEndpointCapabilityChatCompletions, false, false, true,
			)
			require.NoError(t, err)
			require.NotNil(t, selection)
			require.True(t, selection.Acquired)
			selection.ReleaseFunc()
			require.Equal(t, ultrafastSchedulingNormalID, selection.Account.ID)
			require.Equal(t, openAIAccountScheduleLayerPreviousResponse, decision.Layer)
			require.True(t, decision.StickyPreviousHit)
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

func TestUltrafastSchedulingQueuesPreferredWhenAllBusy(t *testing.T) {
	for _, mode := range ultrafastSchedulingModes {
		t.Run(mode.name, func(t *testing.T) {
			svc, ctx, calls := newUltrafastSchedulingFixture(t, mode, ultrafastSchedulingScenario{unavailable: "all_full"}, 2)
			groupID := ultrafastSchedulingGroupID
			selection, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "", ultrafastSchedulingModel, nil, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.NotNil(t, selection)
			require.False(t, selection.Acquired)
			require.NotNil(t, selection.WaitPlan)
			require.Equal(t, ultrafastSchedulingUltraID, selection.Account.ID)
			require.EqualValues(t, 2, calls.Load())
		})
	}
}

type ultrafastSchedulingLoadCounter struct {
	ConcurrencyCache
	batchSizes []int
}

func (c *ultrafastSchedulingLoadCounter) GetAccountsLoadBatch(ctx context.Context, accounts []AccountWithConcurrency) (map[int64]*AccountLoadInfo, error) {
	c.batchSizes = append(c.batchSizes, len(accounts))
	return c.ConcurrencyCache.GetAccountsLoadBatch(ctx, accounts)
}

func TestUltrafastSchedulingBusyPoolScannedOnceBeforeFallback(t *testing.T) {
	for _, mode := range ultrafastSchedulingModes[:2] {
		t.Run(mode.name, func(t *testing.T) {
			scenario := ultrafastSchedulingScenario{unavailable: "preferred_full", additionalUltra: true}
			svc, ctx, calls := newUltrafastSchedulingFixture(t, mode, scenario, 8)
			counter := &ultrafastSchedulingLoadCounter{ConcurrencyCache: svc.concurrencyService.cache}
			svc.concurrencyService = NewConcurrencyService(counter)
			groupID := ultrafastSchedulingGroupID
			selection, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "", ultrafastSchedulingModel, nil, OpenAIUpstreamTransportAny, false)
			require.NoError(t, err)
			require.NotNil(t, selection)
			require.True(t, selection.Acquired)
			selection.ReleaseFunc()
			require.Equal(t, ultrafastSchedulingNormalID, selection.Account.ID)
			require.Equal(t, []int{7, 7, 1}, counter.batchSizes, "one UF pass with its normal fresh-load retry, then one ordinary pass")
			require.EqualValues(t, 8, calls.Load())
		})
	}
}

func TestUltrafastSchedulingLegacyPriorityBoundsBusyProbes(t *testing.T) {
	accountCount := openAIAccountSelectionProbeLimit + 9
	scenario := ultrafastSchedulingScenario{unavailable: "preferred_full", additionalUltra: true}
	svc, ctx, calls := newUltrafastSchedulingFixture(t, ultrafastSchedulingModes[2], scenario, accountCount)
	acquiredIDs := make([]int64, 0, openAIAccountSelectionProbeLimit+1)
	cache := svc.concurrencyService.cache.(schedulerTestConcurrencyCache)
	cache.acquiredIDs = &acquiredIDs
	svc.concurrencyService = NewConcurrencyService(cache)
	groupID := ultrafastSchedulingGroupID
	selection, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "", ultrafastSchedulingModel, nil, OpenAIUpstreamTransportAny, false)
	require.NoError(t, err)
	require.NotNil(t, selection)
	require.True(t, selection.Acquired)
	selection.ReleaseFunc()
	require.Equal(t, ultrafastSchedulingNormalID, selection.Account.ID)
	wantAcquiredIDs := make([]int64, 0, openAIAccountSelectionProbeLimit+1)
	for i := range openAIAccountSelectionProbeLimit {
		wantAcquiredIDs = append(wantAcquiredIDs, ultrafastSchedulingUltraID+int64(i))
	}
	wantAcquiredIDs = append(wantAcquiredIDs, ultrafastSchedulingNormalID)
	require.Equal(t, wantAcquiredIDs, acquiredIDs, "stop UF probes at the existing budget, then try the available ordinary account")
	require.EqualValues(t, accountCount, calls.Load())
}

func BenchmarkUltrafastSchedulingCachedCatalog(b *testing.B) {
	for _, scenario := range []ultrafastSchedulingScenario{
		{name: "ordinary", groupOff: true},
		{name: "forced"},
		{name: "ordinary_all_busy", groupOff: true, unavailable: "all_full", additionalUltra: true},
		{name: "forced_all_busy", unavailable: "all_full", additionalUltra: true},
		{name: "forced_preferred_busy", unavailable: "preferred_full", additionalUltra: true},
	} {
		b.Run(scenario.name, func(b *testing.B) {
			svc, ctx, calls := newUltrafastSchedulingFixture(b, ultrafastSchedulingModes[0], scenario, 8)
			groupID := ultrafastSchedulingGroupID
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				selection, _, err := svc.SelectAccountWithScheduler(ctx, &groupID, "", "", ultrafastSchedulingModel, nil, OpenAIUpstreamTransportAny, false)
				if err != nil {
					b.Fatal(err)
				}
				if selection.Acquired {
					selection.ReleaseFunc()
				}
			}
			b.StopTimer()
			require.EqualValues(b, 8, calls.Load())
		})
	}
}
