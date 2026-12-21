//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type mmAccounts struct {
	AccountRepository
	entries []*Account
}

func (a mmAccounts) GetByID(_ context.Context, id int64) (*Account, error) {
	for _, e := range a.entries {
		if e.ID == id {
			return e, nil
		}
	}
	return nil, ErrMediaNotFound
}
func (a mmAccounts) GetByIDs(_ context.Context, _ []int64) ([]*Account, error) { return a.entries, nil }

type mmState struct {
	MultimodalRepository
	states  map[int64]MediaCatalogState
	book    mm.PriceBook
	job     *MediaTask
	updates int
	delay   time.Duration
	assets  map[string]MediaAsset
}

func (r *mmState) Asset(_ context.Context, owner MediaOwner, id string) (MediaAsset, error) {
	a, ok := r.assets[id]
	if !ok || owner != a.MediaOwner {
		return MediaAsset{}, ErrMediaNotFound
	}
	return a, nil
}

func TestMultimodalMediaFiles(t *testing.T) {
	body := []byte(`{"status":"succeeded","assets":[{"asset_id":"a1","width":2100,"height":1200},{"url":"https://storage.example/signed?token=secret"}],"result":{"output_format":"png"}}`)
	files := mediaFiles(mm.Image, mm.TaskEnvelope(body))
	require.Len(t, files, 2)
	require.Equal(t, "a1", files[0].UpstreamID)
	require.Equal(t, new(1), files[1].AssetIndex)
	encoded, err := json.Marshal(files)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "storage.example")
	require.NotContains(t, string(encoded), "secret")
	used := mm.Metered(mm.PerImage, mm.Spec{Count: 4}, body)
	require.Equal(t, int64(2), used.Count)
	require.Equal(t, int64(2520000), used.Pixels)
	artifacts := mediaFiles(mm.World, gjson.Parse(`{"result":{"artifacts":[{"name":"preview.png"},{"name":"world.glb"}]}}`))
	require.Len(t, artifacts, 3)
	require.Equal(t, "world.glb", artifacts[2].Name)
	require.Equal(t, "world.glb", artifacts[2].Artifact)
	audio := mediaFiles(mm.Audio, gjson.Parse(`{"assets":[{"asset_id":"track"}],"result":{"subtitles":{"subtitles.srt":"abc","source":{"jsonl":"xyz"},"srt":"abc","other.txt":"no"}}}`))
	require.Len(t, audio, 3)
	require.Equal(t, "subtitles.srt", audio[1].Name)
	require.Equal(t, "subtitles_source.jsonl", audio[2].Name)
}

func TestMultimodalAssetBinding(t *testing.T) {
	owner := MediaOwner{10, 20, 30}
	a := mmAccount(9, mm.Plan{})
	accounts := []mediaAccount{{account: a}}
	store := &mmState{assets: map[string]MediaAsset{
		"ma_x": {MediaOwner: owner, AccountID: a.ID, Revision: mediaRevision(a), UpstreamID: "remote_x"},
		"ma_y": {MediaOwner: owner, AccountID: 8, UpstreamID: "remote_y"},
	}}
	svc := NewMultimodalService(&OpenAIGatewayService{}, store)
	defer svc.Stop()
	body := []byte(`{"images":["ma_x"],"parameters":{"image_asset_id":"ma_x"}}`)
	b, bound, err := svc.references(t.Context(), owner, body, accounts)
	require.NoError(t, err)
	require.Equal(t, a.ID, bound)
	require.JSONEq(t, `{"images":["remote_x"],"parameters":{"image_asset_id":"remote_x"}}`, string(b))
	world := []byte(`{"parameters":{"contextFrames":[{"imageAsset":{"assetId":"ma_x"},"depth":{"depthAsset":{"assetId":"ma_x"}}}]}}`)
	b, bound, err = svc.references(t.Context(), owner, world, accounts)
	require.NoError(t, err)
	require.Equal(t, a.ID, bound)
	require.Equal(t, "remote_x", gjson.GetBytes(b, "parameters.contextFrames.0.depth.depthAsset.assetId").String())
	for _, other := range []MediaOwner{{11, 20, 30}, {10, 21, 30}, {10, 20, 31}} {
		_, _, err = svc.references(t.Context(), other, world, accounts)
		require.ErrorIs(t, err, ErrMediaNotFound)
		_, _, err = svc.references(t.Context(), other, body, accounts)
		require.ErrorIs(t, err, ErrMediaNotFound)
	}
	_, _, err = svc.references(t.Context(), owner, []byte(`{"images":["ma_x","ma_y"]}`), accounts)
	require.ErrorIs(t, err, mm.ErrSpec)
	a.Credentials["api_key"] = "changed"
	_, _, err = svc.references(t.Context(), owner, body, accounts)
	require.ErrorIs(t, err, ErrMediaNotFound)
}
func (r *mmState) AccountIDs(context.Context, string, int64) ([]int64, error) {
	return []int64{1, 2}, nil
}
func (r *mmState) Catalogs(context.Context, []int64) (map[int64]MediaCatalogState, error) {
	return r.states, nil
}
func (r *mmState) SaveCatalog(_ context.Context, id int64, v MediaCatalogState) error {
	r.states[id] = v
	return nil
}
func (r *mmState) Prices(context.Context, string, int64) (mm.PriceBook, error) { return r.book, nil }
func (r *mmState) FindTask(_ context.Context, owner MediaOwner, id string, client bool) (*MediaTask, error) {
	if r.job != nil && r.job.MediaOwner == owner && (client && id == r.job.ClientKey || !client && id == r.job.ID) {
		return r.job, nil
	}
	return nil, ErrMediaNotFound
}
func (r *mmState) CreateTask(_ context.Context, j *MediaTask) (*MediaTask, error) {
	r.job = j
	return j, nil
}
func (r *mmState) Settle(_ context.Context, j *MediaTask) (bool, error) {
	amount := 0.0
	if j.Status == "succeeded" {
		_, log, _, err := j.BillingEvidence()
		if err != nil {
			return false, err
		}
		amount = log.ActualCost
	}
	j.SettledAmount = &amount
	return true, nil
}
func (r *mmState) UpdateTask(_ context.Context, _ *MediaTask, delay time.Duration) error {
	r.updates++
	r.delay = delay
	return nil
}

type mmTransport struct {
	HTTPUpstream
	send func(*http.Request, int64) (int, string)
}

func (d mmTransport) Do(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
	status, b := d.send(req, id)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(b))}, nil
}
func mmAccount(id int64, p mm.Plan) *Account {
	return &Account{ID: id, Platform: PlatformMultimodal, Type: AccountTypeAPIKey, Concurrency: 5, Status: StatusActive, Schedulable: true,
		Credentials: map[string]interface{}{"api_key": "test-key", "base_url": "https://relay.example/v1"}, Extra: map[string]interface{}{"multimodal_plan": p}}
}

func TestMultimodalChannelCatalogAndBilling(t *testing.T) {
	ctx := t.Context()
	a := mmAccount(1, mm.Plan{AllowPaid: true})
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"alias":"alpha","happywan":"happywan"}}`), &a.Credentials))
	catalog, err := os.ReadFile("../pkg/multimodal/testdata/media_catalog.json")
	require.NoError(t, err)
	offline := false
	channel := Channel{ID: 4, Status: StatusActive, GroupIDs: []int64{118}, ModelPricing: []ChannelModelPricing{
		{ID: 5, Platform: PlatformMultimodal, Models: []string{"alias"}, BillingMode: BillingModeToken,
			InputPrice: new(3e-6), FastMultiplier: new(1.4), TimePricing: &ChannelTimePricing{Timezone: "Asia/Shanghai", Periods: []ChannelTimePricingPeriod{
				{StartTime: "09:00", EndTime: "12:00", Multiplier: 2},
				{StartTime: "01:00", EndTime: "03:00", Multiplier: .25},
			}}},
		{ID: 6, Platform: PlatformMultimodal, Models: []string{"happywan"}, BillingMode: BillingModeVideo,
			Intervals: []PricingInterval{{TierLabel: "720p", PerRequestPrice: new(0.0)}}},
	}}
	repo := &mockChannelRepository{
		getByIDFn: func(context.Context, int64) (*Channel, error) { return &channel, nil },
		listAllFn: func(context.Context) ([]Channel, error) { return []Channel{channel}, nil },
		getGroupPlatformsFn: func(context.Context, []int64) (map[int64]string, error) {
			return map[int64]string{118: PlatformMultimodal}, nil
		},
	}
	require.NoError(t, validatePricingEntries(channel.ModelPricing))
	gateway := &OpenAIGatewayService{accountRepo: mmAccounts{entries: []*Account{a}}, channelService: NewChannelService(repo, nil, nil, nil, nil)}
	gateway.httpUpstream = mmTransport{send: func(req *http.Request, _ int64) (int, string) {
		if req.Method != http.MethodGet {
			t.Errorf("unexpected catalog request: %s %s", req.Method, req.URL.Path)
			return http.StatusMethodNotAllowed, ""
		}
		switch req.URL.String() {
		case textPublicPrices:
			if offline {
				return 503, ""
			}
			return 200, `{"data":[{"model":"alpha","pricing":{"currency":"USD","unit":"1m_tokens","input":2,"output":10,"cacheRead":0.2}},{"model":"blocked","pricing":{"currency":"USD","unit":"1m_tokens","input":1,"output":1}}]}`
		case mediaPublicPrices:
			return 200, string(catalog)
		}
		switch req.URL.Path {
		case "/v1/models":
			return 200, `{"data":[{"id":"alpha"},{"id":"blocked"},{"id":"alias","pricing":{"unit":"1m_tokens","input":22,"output":55}}]}`
		case mediaPrefix + "models":
			return 200, `{"data":[{"id":"happywan"},{"id":"magi-2"}]}`
		}
		return 404, ""
	}}
	store := &mmState{states: map[int64]MediaCatalogState{}}
	svc := NewMultimodalService(gateway, store)
	defer svc.Stop()
	state, err := svc.Sync(ctx, a.ID)
	require.NoError(t, err)
	require.Empty(t, state.LastError)
	require.Len(t, store.states[1].Catalog.Models, 5)
	require.Len(t, state.Catalog.Models, 2)
	require.Contains(t, state.Catalog.Models, "alpha")
	gateway.Multimodal = svc
	probe := &AccountTestService{accountRepo: gateway.accountRepo, openAIGatewayService: gateway}
	t.Run("connection test reports catalog and allowed targets", func(t *testing.T) {
		c, recorder := newTestContext()
		require.NoError(t, probe.TestAccountConnection(c, a.ID, "", "", AccountTestModeDefault))
		body := recorder.Body.String()
		require.NotContains(t, body, `"model":"multimodal"`)
		require.Contains(t, body, `"catalog_total":5`)
		require.Contains(t, body, `"account_allowed":2`)
		require.Contains(t, body, `"type":"test_complete"`)
		summary, message := parseTestSSEOutput(body)
		require.Empty(t, message)
		require.Equal(t, "Catalog: 5 models, 2 allowed by account", summary)
	})
	for scope, id := range map[string]int64{"group": 118, "channel": 4} {
		view, err := svc.Pricing(ctx, scope, id)
		require.NoError(t, err)
		require.Len(t, view.Models, 2)
		require.Equal(t, "alias", view.Models[0].ID)
		require.LessOrEqual(t, len(view.Models[0].Version), 50)
		require.Equal(t, "alpha", view.Models[0].RuleID)
		require.Equal(t, "happywan", view.Models[1].ID)
		quote, err := view.Models[1].Quote(mm.Meter{Spec: mm.Spec{Resolution: "720p", Seconds: 7}})
		require.NoError(t, err)
		require.Zero(t, quote.Amount)
	}
	for _, name := range []string{"alpha", "blocked"} {
		routes, err := svc.textRoutes(ctx, 118, name)
		require.NoError(t, err)
		require.Empty(t, routes)
	}
	routes, err := svc.textRoutes(ctx, 118, "alias")
	require.NoError(t, err)
	route := routes[a.ID]
	require.NotNil(t, route)
	tokens := UsageTokens{InputTokens: 1_000_000, OutputTokens: 100_000}
	for hour, want := range map[int]float64{1: .5, 9: 4, 12: 2} {
		at := time.Date(2026, 12, 18, hour, 0, 0, 0, time.FixedZone("CST", 8*3600))
		cost, err := route.cost(CostInput{Tokens: tokens, RateMultiplier: .5, PricingAt: at}, false)
		require.NoError(t, err)
		require.InDelta(t, want, cost.ActualCost, 1e-10, hour)
		require.InDelta(t, 3, *route.accountCost(tokens, false), 1e-10)
	}
	at := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	for tier, want := range map[string]float64{"priority": 5.6, "flex": 4, OpenAIFastTierUltrafast: 4} {
		cost, err := route.cost(CostInput{Tokens: tokens, RateMultiplier: 1, ServiceTier: tier, PricingAt: at}, false)
		require.NoError(t, err)
		require.InDelta(t, want, cost.ActualCost, 1e-10, tier)
	}
	plaza := newPlazaService([]Channel{channel}, []Group{{ID: 118, Name: "sample", Platform: PlatformMultimodal, Status: StatusActive, RateMultiplier: .5}}, nil)
	plaza.media = svc
	groups, err := plaza.ListGroups(ctx)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	rows := plazaModelsByName(groups[0].Models)
	require.Len(t, rows, 2)
	require.Contains(t, rows, "happywan")
	row := rows["alias"]
	require.NotNil(t, row.TimePricing)
	require.InDelta(t, 3e-6, *row.Pricing.InputPrice, 1e-12)
	require.InDelta(t, 2e-6, *row.OfficialPricing.InputPrice, 1e-12)

	g, err := svc.group(ctx, "group", 118, true)
	require.NoError(t, err)
	g.group.Rules = map[string]mm.Rule{"alpha": {Prices: map[string]float64{"input": 6}}}
	g.channel.Rules = map[string]mm.Rule{"alpha": {Prices: map[string]float64{"input": 5, "output": 9}}}
	g.cards = append([]ChannelModelPricing(nil), channel.ModelPricing...)
	g.cards[0].Intervals = []PricingInterval{{MinTokens: 100, InputPrice: new(12e-6), OutputPrice: new(18e-6)}}
	override := mediaTextRoute{offer: g.offer("alias"), card: g.textCard("alias")}
	require.InDelta(t, 6e-6, override.pricing(100, false).InputPricePerToken, 1e-12)
	require.InDelta(t, 9e-6, override.pricing(100, false).OutputPricePerToken, 1e-12)
	require.InDelta(t, 6e-6, override.pricing(101, false).InputPricePerToken, 1e-12)
	require.InDelta(t, 18e-6, override.pricing(101, false).OutputPricePerToken, 1e-12)
	require.Equal(t, 5.0, g.channel.Rules["alpha"].Prices["input"])
	peakCost, err := override.cost(CostInput{
		Tokens: UsageTokens{InputTokens: 101, OutputTokens: 100}, RateMultiplier: .5,
		PricingAt: time.Date(2026, 12, 18, 1, 0, 0, 0, time.UTC), // 09:00 Asia/Shanghai
	}, false)
	require.NoError(t, err)
	require.InDelta(t, (101*6e-6+100*18e-6)*2*.5, peakCost.ActualCost, 1e-12)
	g.cards[1].PerRequestPrice = new(.1)
	for resolution, want := range map[string]float64{"720p": 0, "1080p": .7} {
		q, err := g.offer("happywan").Quote(mm.Meter{Spec: mm.Spec{Resolution: resolution, Seconds: 7}})
		require.NoError(t, err)
		require.InDelta(t, want, q.Amount, 1e-10)
	}

	offline = true
	state, err = svc.Sync(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, "text_pricing", state.LastError)
	t.Run("failed sync does not report stale counts as a success", func(t *testing.T) {
		c, recorder := newTestContext()
		require.Error(t, probe.TestAccountConnection(c, a.ID, "", "", AccountTestModeDefault))
		summary, message := parseTestSSEOutput(recorder.Body.String())
		require.Empty(t, summary)
		require.Contains(t, message, "text_pricing")
		require.NotContains(t, recorder.Body.String(), `"catalog_total"`)
	})
	view, err := svc.Pricing(ctx, "group", 118)
	require.NoError(t, err)
	require.Equal(t, []MediaSyncIssue{{AccountID: 1, Codes: []string{"text_pricing"}}}, view.Issues)
	require.Equal(t, "stale", view.Models[0].TextRatesForContext(1, false)[1].Source)
}

func TestMultimodalAliasPriceDoesNotFollowScheduling(t *testing.T) {
	a, b := mmAccount(1, mm.Plan{AllowPaid: true}), mmAccount(2, mm.Plan{AllowPaid: true})
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"shared":"first"}}`), &a.Credentials))
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"shared":"second"}}`), &b.Credentials))
	models, err := mm.MergeText([]byte(`{"data":[{"id":"first","pricing":{"unit":"1m_tokens","input":5,"output":10}},{"id":"second","pricing":{"unit":"1m_tokens","input":9,"output":15}}]}`), nil, mm.Catalog{}, time.Now())
	require.NoError(t, err)
	state := MediaCatalogState{Revision: mediaRevision(a), Catalog: mm.Catalog{Models: models}}
	svc := NewMultimodalService(&OpenAIGatewayService{accountRepo: mmAccounts{entries: []*Account{b, a}}}, &mmState{states: map[int64]MediaCatalogState{1: state, 2: state}})
	defer svc.Stop()
	for _, active := range []bool{true, false} {
		a.Schedulable = active
		routes, e := svc.textRoutes(t.Context(), 4, "shared")
		require.NoError(t, e)
		require.Contains(t, routes, b.ID)
		require.Equal(t, active, routes[a.ID] != nil)
		tokens := UsageTokens{InputTokens: 1_000_000}
		sale, e := routes[b.ID].cost(CostInput{Tokens: tokens, RateMultiplier: 1}, false)
		base := routes[b.ID].accountCost(tokens, false)
		require.NoError(t, e)
		require.Equal(t, 5.0, sale.ActualCost)
		require.Equal(t, 9.0, *base)
	}
}

func TestMultimodalTextSelectionAndCost(t *testing.T) {
	ctx := t.Context()
	const id = "claude-test"
	paid := mmAccount(1, mm.Plan{AllowPaid: true})
	covered := mmAccount(2, mm.Plan{Models: map[string]mm.Entitlement{id: {}}, Concurrency: 1})
	states := map[int64]MediaCatalogState{}
	for _, a := range []*Account{paid, covered} {
		models, err := mm.MergeText([]byte(`{"data":[{"id":"claude-test","supported_endpoints":["/v1/messages"],"pricing":{"unit":"1m_tokens","input":5,"output":10,"cache_read":1,"peak":{"input":8}}}]}`), nil, mm.Catalog{}, time.Now())
		require.NoError(t, err)
		states[a.ID] = MediaCatalogState{Revision: mediaRevision(a), Catalog: mm.Catalog{Models: models, Version: "test"}}
	}
	repository := &mmState{states: states, book: mm.PriceBook{Rules: map[string]mm.Rule{id: {Prices: map[string]float64{"output": 3}}}}}
	gateway := &OpenAIGatewayService{accountRepo: mmAccounts{entries: []*Account{paid, covered}}}
	svc := NewMultimodalService(gateway, repository)
	defer svc.Stop()
	var calls int
	busy := false
	selectFn := func(ctx context.Context, skip map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		calls++
		require.Len(t, mediaRoutes(ctx), 2)
		if _, denied := skip[paid.ID]; !denied {
			return &AccountSelectionResult{Account: paid, Acquired: true}, OpenAIAccountScheduleDecision{}, nil
		}
		return &AccountSelectionResult{Account: covered, Acquired: !busy, WaitPlan: &AccountWaitPlan{MaxConcurrency: 5}}, OpenAIAccountScheduleDecision{}, nil
	}
	group := &Group{ID: 18, SubscriptionType: SubscriptionTypeSubscription, PeakRateEnabled: true, PeakStart: "00:00", PeakEnd: "23:59", PeakRateMultiplier: 1}
	chosen, _, err := svc.selectText(ctx, &group.ID, id, "", nil, selectFn)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, covered.ID, chosen.Account.ID)
	require.Equal(t, 1, chosen.Account.Concurrency)
	require.Equal(t, 1, chosen.WaitPlan.MaxConcurrency)
	require.Equal(t, 5, covered.Concurrency)
	require.Nil(t, covered.mediaText)
	require.Equal(t, APIProtocolResponses, gateway.resolveUpstreamProtocolFor(ctx, chosen.Account, APIProtocolResponses, id))

	peakAt := time.Date(2026, 12, 10, 12, 0, 0, 0, timezone.Location())
	require.True(t, group.inPeakPeriod(peakAt))
	tokens := UsageTokens{InputTokens: 100, OutputTokens: 100, CacheReadTokens: 50}
	input := CostInput{Tokens: tokens, RateMultiplier: 1.5, PricingAt: peakAt}
	cost, err := chosen.Account.mediaText.cost(input, true)
	base := chosen.Account.mediaText.accountCost(tokens, true)
	require.NoError(t, err)
	require.Zero(t, *base)
	require.InDelta(t, 0.00115*1.5, cost.ActualCost, 1e-10)
	busy = true
	calls = 0
	fallback, _, err := svc.selectText(ctx, &group.ID, id, "", nil, selectFn)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Equal(t, paid.ID, fallback.Account.ID)
	other, err := fallback.Account.mediaText.cost(input, true)
	base = fallback.Account.mediaText.accountCost(tokens, true)
	require.NoError(t, err)
	require.InDelta(t, 0.00185, *base, 1e-10)
	require.Equal(t, cost, other)
	calls = 0
	continued, _, err := svc.selectText(ctx, &group.ID, id, "resp_prev", nil, selectFn)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
	require.Equal(t, paid.ID, continued.Account.ID)
	_, _, err = svc.selectText(ctx, &group.ID, "unlisted", "", nil, selectFn)
	require.ErrorIs(t, err, ErrNoAvailableAccounts)

	now := time.Now()
	setAccountModelRateLimitSnapshot(covered, id, now.Add(time.Minute), multimodalModelRateLimitReason, now)
	routes, err := svc.textRoutes(ctx, group.ID, id)
	require.NoError(t, err)
	require.NotContains(t, routes, covered.ID)
	require.Contains(t, routes, paid.ID)
	setAccountModelRateLimitSnapshot(covered, id, now.Add(-time.Second), multimodalModelRateLimitReason, now.Add(-time.Minute))
	routes, err = svc.textRoutes(ctx, group.ID, id)
	require.NoError(t, err)
	require.Contains(t, routes, covered.ID)
}

func TestMultimodalMedia429ReleasesSlotAndPreservesUncertainSubmissions(t *testing.T) {
	ctx := t.Context()
	raw, err := os.ReadFile("../pkg/multimodal/testdata/media_catalog.json")
	require.NoError(t, err)
	rates, err := mm.RateCatalog(raw)
	require.NoError(t, err)
	models, err := mm.MergeMedia([]byte(`{"data":[{"id":"happywan"},{"id":"magi-2"}]}`), rates, mm.Catalog{}, time.Now())
	require.NoError(t, err)
	a := mmAccount(1, mm.Plan{AllowPaid: true})
	store := &mmState{states: map[int64]MediaCatalogState{a.ID: {
		Revision: mediaRevision(a), Catalog: mm.Catalog{Models: models},
	}}}
	limits := &errorPolicyRepoStub{}
	gateway := &OpenAIGatewayService{accountRepo: mmAccounts{AccountRepository: limits, entries: []*Account{a}}}
	var calls []string
	gateway.httpUpstream = mmTransport{send: func(req *http.Request, _ int64) (int, string) {
		calls = append(calls, req.Method)
		if req.Method == http.MethodGet {
			return http.StatusOK, `{"task_id":"remote","status":"running"}`
		}
		require.Equal(t, store.job.ID, req.Header.Get("Idempotency-Key"))
		return http.StatusTooManyRequests, `{"error":{"headers":{"retry-after":"90"}}}`
	}}
	svc := NewMultimodalService(gateway, store)
	t.Cleanup(svc.Stop)
	group := &Group{ID: 18, Platform: PlatformMultimodal, RateMultiplier: 1}
	req := MediaSubmitRequest{Key: &APIKey{ID: 1, UserID: 3, GroupID: &group.ID, Group: group}, Operation: "videos/tasks",
		Body: []byte(`{"model":"happywan","prompt":"test","resolution":"720p","seconds":"5"}`)}
	job, err := svc.Submit(ctx, req)
	require.NoError(t, err)
	require.Len(t, limits.modelRateLimitCalls, 1)
	require.Equal(t, "happywan", limits.modelRateLimitCalls[0].scope)
	require.True(t, job.Result.RateLimited)
	require.Equal(t, "failed", job.Status)
	require.True(t, job.Terminal())
	require.Zero(t, *job.SettledAmount)
	_, err = svc.candidates(ctx, req)
	require.ErrorIs(t, err, ErrMediaBusy)
	retry := &MediaTask{ID: job.ID, Snapshot: job.Snapshot, Payload: req.Body, Status: "submitting", Attempts: 1}
	req.Body = []byte(`{"model":"magi-2","prompt":"test","resolution":"1080p","seconds":"5"}`)
	choices, err := svc.candidates(ctx, req)
	require.NoError(t, err)
	require.Len(t, choices, 1)
	svc.advance(ctx, a, retry)
	require.Positive(t, store.delay)
	require.Equal(t, []string{http.MethodPost}, calls)
	clearAccountModelRateLimitSnapshot(a, "happywan")
	svc.advance(ctx, a, retry)
	require.Equal(t, 90*time.Second, store.delay)
	require.False(t, retry.Terminal())
	require.NotEmpty(t, retry.Payload)
	retry.UpstreamID = "remote"
	svc.advance(ctx, a, retry)
	require.Equal(t, []string{http.MethodPost, http.MethodPost, http.MethodGet}, calls)
	require.Equal(t, "running", retry.Status)
}

func TestMultimodalCatalogSubmissionAndRecovery(t *testing.T) {
	ctx := t.Context()
	catalog, err := os.ReadFile("../pkg/multimodal/testdata/media_catalog.json")
	require.NoError(t, err)
	paid := mmAccount(1, mm.Plan{AllowPaid: true})
	covered := mmAccount(2, mm.Plan{Concurrency: 1, Models: map[string]mm.Entitlement{"happywan": {Resolution: "1080p", Seconds: 20}}})
	store := &mmState{states: map[int64]MediaCatalogState{}}
	offline := false
	creates := 0
	gateway := &OpenAIGatewayService{accountRepo: mmAccounts{entries: []*Account{paid, covered}}}
	gateway.httpUpstream = mmTransport{send: func(req *http.Request, account int64) (int, string) {
		if req.URL.String() == textPublicPrices {
			if req.Header.Get("Authorization") != "" {
				t.Error("unexpected credentials on public text pricing request")
			}
			return 200, `{"data":[{"model":"not-entitled","pricing":{"unit":"1m_tokens","currency":"USD","input":2,"output":10}}]}`
		}
		if req.URL.String() == mediaPublicPrices {
			if req.Header.Get("Authorization") != "" {
				t.Error("unexpected credentials on public media pricing request")
			}
			if offline {
				return 503, ""
			}
			return 200, string(catalog)
		}
		require.Equal(t, "relay.example", req.URL.Hostname())
		require.Equal(t, "Bearer test-key", req.Header.Get("Authorization"))
		switch req.URL.Path {
		case "/v1/models":
			return 200, `{"data":[{"id":"unpriced"}]}`
		case mediaPrefix + "models":
			return 200, `{"data":[{"id":"happywan"},{"id":"magi-2","available":false}]}`
		case mediaPrefix + "videos/tasks":
			require.NoError(t, req.Context().Err())
			require.Equal(t, int64(2), account)
			require.Equal(t, store.job.ID, req.Header.Get("Idempotency-Key"))
			b, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, int64(20), gjson.GetBytes(b, "duration").Int())
			creates++
			if creates == 1 {
				return http.StatusGatewayTimeout, ""
			}
			return 202, `{"task_id":"remote","status":"queued"}`
		case mediaPrefix + "videos/tasks/remote":
			require.Equal(t, http.MethodGet, req.Method)
			return 200, `{"data":{"task_id":"remote","status":"succeeded","result":{"duration":18,"resolution":"720p"}}}`
		case mediaPrefix + "videos/tasks/remote/content":
			require.Equal(t, "bytes=3-6", req.Header.Get("Range"))
			return 206, "abcd"
		}
		t.Fatalf("unexpected operation %s", req.URL.Path)
		return 500, ""
	}}
	svc := NewMultimodalService(gateway, store)
	defer svc.Stop()
	for _, id := range []int64{1, 2} {
		state, err := svc.Sync(ctx, id)
		require.NoError(t, err)
		require.Empty(t, state.LastError)
		require.Len(t, state.Catalog.Models, 2)
	}
	group := &Group{ID: 18, Platform: PlatformMultimodal, RateMultiplier: 2}
	models, err := svc.PublicModels(ctx, group)
	require.NoError(t, err)
	require.Len(t, models, 1)
	require.Equal(t, "happywan", models[0].ID)
	require.Contains(t, models[0].Endpoints, "/v1/videos")
	require.Empty(t, models[0].Limits)
	plan := paid.Extra["multimodal_plan"]
	paid.Extra["multimodal_plan"] = mm.Plan{Models: map[string]mm.Entitlement{"happywan": {Resolution: "720p", Seconds: 45}}}
	models, err = svc.PublicModels(ctx, group)
	require.NoError(t, err)
	require.ElementsMatch(t, []mm.Entitlement{{Resolution: "720p", Seconds: 45}, {Resolution: "1080p", Seconds: 20}}, models[0].Limits)
	require.Contains(t, models[0].Prices, "1080p")
	covered.Schedulable = false
	models, err = svc.PublicModels(ctx, group)
	require.NoError(t, err)
	require.Contains(t, models[0].Prices, "720p")
	require.NotContains(t, models[0].Prices, "1080p")
	covered.Schedulable = true
	paid.Extra["multimodal_plan"] = plan

	offline = true
	for _, id := range []int64{1, 2} {
		state, err := svc.Sync(ctx, id)
		require.NoError(t, err)
		require.Contains(t, state.LastError, "pricing")
	}
	channel := &Channel{ID: 4, Status: StatusActive, ApplyPricingToAccountStats: true,
		AccountStatsPricingRules: []AccountStatsPricingRule{{
			AccountIDs: []int64{covered.ID}, Pricing: []ChannelModelPricing{{
				Platform: PlatformMultimodal, Models: []string{"happy*"}, BillingMode: BillingModeVideo,
				Intervals: []PricingInterval{{TierLabel: "720P", PerRequestPrice: new(.25)}},
			}},
		}},
	}
	gateway.channelService = newTestChannelServiceForStats(t, channel, group.ID, group.Platform)
	req := MediaSubmitRequest{Key: &APIKey{ID: 1, GroupID: &group.ID, UserID: 3, Group: group}, ClientKey: "request1", Operation: "videos/tasks", Body: []byte(`{"model":"happywan","prompt":"test","resolution":"720p","seconds":"21"}`)}
	candidates, err := svc.candidates(ctx, req)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.Equal(t, paid.ID, candidates[0].account.ID)
	require.Nil(t, candidates[0].snap.StatsCustom)
	require.True(t, candidates[0].snap.StatsUseSale)
	require.Equal(t, "stale", candidates[0].snap.Offer.Price("720p").Source)
	req.Body = []byte(`{"model":"happywan","prompt":"test","resolution":"720p","seconds":"20"}`)
	uploads := 0
	req.FileDigest = []byte("reference-A")
	req.AttachFiles = func(body []byte) ([]byte, error) {
		uploads++
		// The old worker starts draining while an admitted request attaches its files.
		svc.StopPolling()
		return body, nil
	}
	job, err := svc.Submit(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, job.Snapshot.Concurrency)
	require.Empty(t, job.UpstreamID)
	require.Nil(t, job.SettledAmount)
	require.Zero(t, job.Reserved)
	again, err := svc.Submit(ctx, req)
	require.NoError(t, err)
	require.Equal(t, job.ID, again.ID)
	req.FileDigest = []byte("reference-B")
	_, err = svc.Submit(ctx, req)
	require.ErrorIs(t, err, ErrMediaConflict)
	require.Equal(t, 1, uploads)
	require.Equal(t, 1, creates)
	svc.Stop()
	store.book = mm.PriceBook{Rules: map[string]mm.Rule{"happywan": {Prices: map[string]float64{"720p": 0}}}}
	gateway.deferredService = &DeferredService{}
	restart := NewMultimodalService(gateway, store)
	defer restart.Stop()
	restart.advance(ctx, covered, job)
	require.Equal(t, 2, creates)
	require.Equal(t, "queued", job.Status)
	require.Equal(t, "remote", job.UpstreamID)
	require.Nil(t, job.Payload)
	_, used := gateway.deferredService.lastUsedUpdates.Load(covered.ID)
	require.False(t, used)
	restart.advance(ctx, covered, job)
	require.Equal(t, "succeeded", job.Status)
	_, used = gateway.deferredService.lastUsedUpdates.Load(covered.ID)
	require.True(t, used)
	require.NotNil(t, job.SettledAmount)
	require.InDelta(t, 18*.082513*2, *job.SettledAmount, 1e-9)
	cmd, log, _, err := job.BillingEvidence()
	require.NoError(t, err)
	require.Equal(t, 18*.25, *log.AccountStatsCost)
	require.Zero(t, cmd.AccountQuotaCost)
	require.Equal(t, *job.SettledAmount, cmd.BalanceCost)
	resp, err := restart.Download(ctx, job, job.Result.Files[0].ID, "bytes=3-6")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, 206, resp.StatusCode)
}

func TestMultimodalImageAccountStats(t *testing.T) {
	job := MediaTask{
		Status: "succeeded",
		Snapshot: MediaSnapshot{
			Rate: .3, AccountRate: .5, Covered: true, AccountQuota: true,
			Offer: mm.Offer{Kind: mm.Image, Unit: mm.PerImage},
			Reference: mm.Offer{Kind: mm.Image, Unit: mm.PerImage, Status: "ready", Prices: []mm.Price{
				{Key: "up to 100", Rate: new(.1)}, {Key: "above", Rate: new(.2)},
			}},
		},
		Result: MediaResult{
			Quote:    &mm.Quote{Amount: 10, Unit: mm.PerImage, Quantity: 2},
			Measured: mm.Meter{Spec: mm.Spec{Count: 2}, ImagePixels: []int64{90, 110}},
		},
	}
	check := func(stats, quota float64) {
		t.Helper()
		cmd, row, _, err := job.BillingEvidence()
		require.NoError(t, err)
		require.InDelta(t, stats, *row.AccountStatsCost, 1e-12)
		require.Equal(t, .5, *row.AccountRateMultiplier)
		require.Equal(t, quota, cmd.AccountQuotaCost)
		require.Equal(t, 3.0, cmd.BalanceCost)
	}
	check(.3, 0)
	job.Snapshot.Covered = false
	check(.3, .15)
	job.Result.Measured.Cost = new(.19)
	job.Snapshot.StatsUseSale = true
	check(10, .19)
	job.Snapshot.StatsCustom = &ChannelModelPricing{
		BillingMode: BillingModeImage, PerRequestPrice: new(.75),
		Intervals: []PricingInterval{{TierLabel: "above", PerRequestPrice: new(.5)}},
	}
	check(1.25, .19)
	job.Snapshot.StatsCustom = nil
	job.Snapshot.StatsUseSale = false
	check(.3, .19)
}

func TestMultimodalTextAccountStats(t *testing.T) {
	const model = "deepseek-v4.1-flash-1214"
	const sale = (79*20.4 + 137728*.408 + 160*81.6) / 1e6
	pricingAt := time.Date(2026, 12, 21, 1, 20, 0, 0, time.FixedZone("UTC+8", 8*3600))
	models, err := mm.MergeText([]byte(`{"data":[{"id":"deepseek-v4.1-flash-1214","pricing":{"unit":"1m_tokens","input":0.3,"output":1.2,"cache_read":0.006}}]}`), nil, mm.Catalog{}, time.Now())
	require.NoError(t, err)
	group := &Group{ID: 118, Platform: PlatformMultimodal, Status: StatusActive, Hydrated: true, RateMultiplier: .1}
	channel := &Channel{ID: 4, Status: StatusActive, ModelPricing: []ChannelModelPricing{{
		Platform: PlatformMultimodal, Models: []string{model}, BillingMode: BillingModeToken,
		InputPrice: new(20.4e-6), OutputPrice: new(81.6e-6), CacheReadPrice: new(.408e-6),
	}}}
	a := mmAccount(2024, mm.Plan{Models: map[string]mm.Entitlement{model: {}}})
	a.RateMultiplier = new(.5)
	a.Extra["quota_limit"] = 100.0
	bills := &grokSafetyAtomicRepoStub{}
	gateway := newOpenAIRecordUsageServiceWithBillingRepoForTest(&openAIRecordUsageLogRepoStub{}, bills, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	gateway.accountRepo = mmAccounts{entries: []*Account{a}}
	gateway.channelService = newTestChannelServiceForStats(t, channel, group.ID, group.Platform)
	store := &mmState{states: map[int64]MediaCatalogState{}}
	svc := NewMultimodalService(gateway, store)
	defer svc.Stop()
	record := func(id string, expectedStats, expectedQuota float64) {
		t.Helper()
		store.states[a.ID] = MediaCatalogState{Revision: mediaRevision(a), Catalog: mm.Catalog{Models: models}}
		routes, err := svc.textRoutes(t.Context(), group.ID, model)
		require.NoError(t, err)
		a.mediaText = routes[a.ID]
		require.NotNil(t, a.mediaText)
		require.NoError(t, gateway.RecordUsage(t.Context(), &OpenAIRecordUsageInput{
			Result: &OpenAIForwardResult{RequestID: id, Model: model, Usage: OpenAIUsage{
				InputTokens: 137807, CacheReadInputTokens: 137728, OutputTokens: 160}},
			PricingAt: pricingAt, Account: a, User: &User{ID: 2}, APIKey: &APIKey{ID: 1, GroupID: &group.ID, Group: group},
		}))
		row := bills.logs[len(bills.logs)-1]
		cmd := bills.commands[len(bills.commands)-1]
		require.NotNil(t, row.AccountStatsCost)
		require.InDelta(t, expectedStats, *row.AccountStatsCost, 1e-12)
		require.Equal(t, .5, *row.AccountRateMultiplier)
		require.InDelta(t, sale, row.TotalCost, 1e-12)
		require.Equal(t, QuantizeUsageBillingAmount(sale*.1), cmd.BalanceCost)
		require.Equal(t, QuantizeUsageBillingAmount(expectedQuota), cmd.AccountQuotaCost)
		require.InDelta(t, expectedQuota, *cmd.MultimodalQuotaBase*.5, 1e-12)
	}
	usage := UsageTokens{InputTokens: 79, CacheReadTokens: 137728, OutputTokens: 160}
	standard := tryModelFilePricing(gateway.billingService, model, usage, "", pricingAt, true)
	require.NotNil(t, standard)
	require.Positive(t, *standard)
	record("standard", *standard, 0)
	channel.ApplyPricingToAccountStats = true
	record("channel", sale, 0)
	channel.AccountStatsPricingRules = []AccountStatsPricingRule{{
		AccountIDs: []int64{a.ID}, Pricing: []ChannelModelPricing{{
			Platform: PlatformMultimodal, Models: []string{"deepseek-*"}, BillingMode: BillingModeToken,
			InputPrice: new(1e-6), OutputPrice: new(2e-6), CacheReadPrice: new(.1e-6),
		}},
	}}
	const custom = (79 + 160*2 + 137728*.1) / 1e6
	record("custom", custom, 0)
	a.Extra["multimodal_plan"] = mm.Plan{AllowPaid: true}
	record("paid", custom, sale/68*.5)
}

func TestMultimodalTextUsageAfterFailover(t *testing.T) {
	const id = "muse-wonder"
	models, err := mm.MergeText([]byte(`{"data":[{"id":"muse-wonder","supported_endpoints":["/v1/chat/completions"],"pricing":{"unit":"1m_tokens","input":4,"output":20,"cache_read":0.2}}]}`), nil, mm.Catalog{}, time.Now())
	require.NoError(t, err)
	first := mmAccount(1, mm.Plan{Models: map[string]mm.Entitlement{id: {}}})
	backup := mmAccount(2, mm.Plan{AllowPaid: true})
	other := mmAccount(3, mm.Plan{AllowPaid: true})
	other.Credentials["model_mapping"] = map[string]interface{}{"unrelated": "unrelated"}
	accounts := []*Account{first, backup, other}
	repo := &mmState{states: map[int64]MediaCatalogState{}}
	for _, a := range accounts {
		repo.states[a.ID] = MediaCatalogState{Revision: mediaRevision(a), Catalog: mm.Catalog{Models: models}}
	}
	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	bills := &grokSafetyAtomicRepoStub{}
	gateway := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, bills, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
	gateway.accountRepo = mmAccounts{entries: accounts}
	svc := NewMultimodalService(gateway, repo)
	defer svc.Stop()
	group := &Group{ID: 118, Platform: PlatformMultimodal, Status: StatusActive, Hydrated: true, RateMultiplier: .5}
	require.True(t, gateway.shouldFailoverOpenAIUpstreamResponse(first, 502, "The origin web server returned an invalid or incomplete response", nil))
	next, _, err := svc.selectText(t.Context(), &group.ID, id, "", map[int64]struct{}{first.ID: {}}, func(ctx context.Context, skip map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
		require.Contains(t, skip, first.ID)
		require.NotContains(t, mediaRoutes(ctx), other.ID)
		require.NotContains(t, skip, backup.ID)
		return &AccountSelectionResult{Account: backup, Acquired: true}, OpenAIAccountScheduleDecision{}, nil
	})
	require.NoError(t, err)
	require.Equal(t, backup.ID, next.Account.ID)
	snapshot := SnapshotOpenAIRecordUsageInput(&OpenAIRecordUsageInput{
		Result: &OpenAIForwardResult{RequestID: "mm-retry", Model: id, Duration: time.Second,
			Usage: OpenAIUsage{InputTokens: 1000, CacheReadInputTokens: 200, CacheCreationInputTokens: 300, OutputTokens: 100}},
		Account: next.Account, User: &User{ID: 123}, APIKey: &APIKey{ID: 456, GroupID: &group.ID, Group: group},
	})
	next.Account.mediaText = nil
	require.NoError(t, gateway.RecordUsage(t.Context(), snapshot))
	require.Len(t, bills.logs, 1)
	require.Equal(t, backup.ID, bills.logs[0].AccountID)
	// Of 1000 input tokens, 200 are cache hits. The 300 writes pay input once.
	const expected = (800*4 + 200*.2 + 100*20) * .5 / 1e6
	require.InDelta(t, expected, bills.logs[0].ActualCost, 1e-12)
	require.Len(t, bills.commands, 1)
	require.InDelta(t, expected, bills.commands[0].BalanceCost, 1e-12)
	require.Equal(t, PlatformMultimodal, bills.commands[0].Platform)
	require.Equal(t, mm.Text, bills.commands[0].MediaType)
	_, used := gateway.deferredService.lastUsedUpdates.Load(backup.ID)
	require.True(t, used)
}

func TestMultimodalCompletedMetering(t *testing.T) {
	ctx := t.Context()
	catalog, err := os.ReadFile("../pkg/multimodal/testdata/media_catalog.json")
	require.NoError(t, err)
	prices, err := mm.RateCatalog(catalog)
	require.NoError(t, err)
	models, err := mm.MergeMedia(catalog, prices, mm.Catalog{}, time.Now())
	require.NoError(t, err)
	a := mmAccount(1, mm.Plan{AllowPaid: true})
	store := &mmState{states: map[int64]MediaCatalogState{
		a.ID: {Revision: mediaRevision(a), Catalog: mm.Catalog{Models: models, Version: "v"}},
	}}
	gateway := &OpenAIGatewayService{accountRepo: mmAccounts{entries: []*Account{a}}}
	var imageFile bytes.Buffer
	require.NoError(t, png.Encode(&imageFile, image.NewGray(image.Rect(0, 0, 1024, 1024))))
	videoFile := ""
	creates, reads := 0, 0
	gateway.httpUpstream = mmTransport{send: func(req *http.Request, account int64) (int, string) {
		require.Equal(t, a.ID, account)
		switch req.URL.Path {
		case mediaPrefix + "videos/tasks":
			creates++
			return 202, `{"task_id":"remote","status":"queued"}`
		case mediaPrefix + "videos/tasks/remote":
			return 200, `{"task_id":"remote","status":"succeeded"}`
		case mediaPrefix + "videos/tasks/remote/content", mediaPrefix + "assets/reference/content":
			reads++
			require.Equal(t, "bytes=0-65535", req.Header.Get("Range"))
			return 200, videoFile
		case mediaPrefix + "assets/img/content":
			require.Equal(t, "bytes=0-262143", req.Header.Get("Range"))
			return 200, imageFile.String()
		}
		t.Fatalf("unexpected request: %s", req.URL.Path)
		return 500, ""
	}}
	svc := NewMultimodalService(gateway, store)
	defer svc.Stop()
	group := &Group{ID: 18, Platform: PlatformMultimodal, RateMultiplier: .5}
	key := &APIKey{ID: 1, GroupID: &group.ID, UserID: 3, Group: group}
	job, err := svc.Submit(ctx, MediaSubmitRequest{Key: key, Operation: "videos/tasks", Body: []byte(`{"model":"doubao-seedance-2-5-260628","prompt":"test","resolution":"720p","duration":8}`)})
	require.NoError(t, err)
	require.Zero(t, job.Reserved)
	require.Equal(t, 1, creates)
	svc.advance(ctx, a, job)
	require.True(t, job.Result.Completed)
	require.Equal(t, "reconciling", job.Status)
	require.Nil(t, job.SettledAmount)
	videoFile = testMediaMP4()
	svc.advance(ctx, a, job)
	require.Equal(t, 1, creates)
	require.True(t, job.Result.Measured.Local)
	require.Equal(t, "1080p", job.Result.Measured.Resolution)
	require.Equal(t, int64(202500), job.Result.Measured.Tokens)
	require.InDelta(t, .2025*11.7*.5, *job.SettledAmount, 1e-9)

	refJob := &MediaTask{Snapshot: job.Snapshot}
	refJob.Snapshot.Spec.Reference = true
	refJob.Snapshot.VideoAssets = []string{"reference"}
	svc.accept(ctx, a, refJob, []byte(`{"task_id":"remote","status":"succeeded"}`))
	require.InDelta(t, .405*7*.5, *refJob.SettledAmount, 1e-9)
	reported := &MediaTask{Snapshot: job.Snapshot}
	svc.accept(ctx, a, reported, []byte(`{"task_id":"remote","status":"succeeded","usage":{"video_tokens":50000}}`))
	require.InDelta(t, .05*10.7*.5, *reported.SettledAmount, 1e-9)
	require.False(t, reported.Result.Measured.Local)
	require.Equal(t, 4, reads)

	img := &MediaTask{Snapshot: MediaSnapshot{Offer: models["seedream-5.5"].Offer(mm.PriceBook{}, mm.PriceBook{}, "v"), Spec: mm.Spec{Count: 3, Pixels: 5000000}, Rate: .5}}
	svc.accept(ctx, a, img, []byte(`{"task_id":"image","status":"succeeded","result":{"asset_ids":["img"]}}`))
	require.True(t, img.Result.Measured.Local)
	require.Equal(t, int64(1024*1024), img.Result.Measured.Pixels)
	require.InDelta(t, .02*.5, *img.SettledAmount, 1e-9)
}

func testMediaMP4() string {
	box := func(name string, parts ...[]byte) []byte {
		data := append(make([]byte, 4), name...)
		for _, part := range parts {
			data = append(data, part...)
		}
		binary.BigEndian.PutUint32(data, uint32(len(data)))
		return data
	}
	header := make([]byte, 84)
	binary.BigEndian.PutUint16(header[76:], 1920)
	binary.BigEndian.PutUint16(header[80:], 1080)
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:], 25)
	binary.BigEndian.PutUint32(mdhd[16:], 100)
	samples := make([]byte, 12)
	binary.BigEndian.PutUint32(samples[4:], 128)
	binary.BigEndian.PutUint32(samples[8:], 100)
	return string(box("moov", box("trak", box("tkhd", header), box("mdia",
		box("hdlr", make([]byte, 8), []byte("vide")), box("mdhd", mdhd),
		box("minf", box("stbl", box("stsz", samples)))))))
}
