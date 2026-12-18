//go:build unit

package service

import (
	"context"
	"encoding/json"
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
	used := mm.Metered(mm.PerImage, mm.Spec{Count: 4}, body, false)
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
func (r *mmState) Reserve(_ context.Context, j *MediaTask) (*MediaTask, error) {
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
func (r *mmState) UpdateTask(_ context.Context, _ *MediaTask, _ time.Duration) error {
	r.updates++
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

func TestMultimodalAliasPriceDoesNotFollowScheduling(t *testing.T) {
	a, b := mmAccount(1, mm.Plan{AllowPaid: true}), mmAccount(2, mm.Plan{AllowPaid: true})
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"shared":"first"}}`), &a.Credentials))
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"shared":"second"}}`), &b.Credentials))
	models, err := mm.MergeText([]byte(`{"data":[{"id":"first","pricing":{"unit":"1m_tokens","input":5,"output":10}},{"id":"second","pricing":{"unit":"1m_tokens","input":9,"output":15}}]}`), mm.Catalog{}, time.Now())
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
		sale, base, e := routes[b.ID].cost(UsageTokens{InputTokens: 1_000_000}, false, 1)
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
		models, err := mm.MergeText([]byte(`{"data":[{"id":"claude-test","supported_endpoints":["/v1/messages"],"pricing":{"unit":"1m_tokens","input":5,"output":10,"cache_read":1,"peak":{"input":8}}}]}`), mm.Catalog{}, time.Now())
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
	require.Equal(t, APIProtocolAnthropic, gateway.resolveUpstreamProtocolFor(ctx, chosen.Account, APIProtocolResponses, id))

	peakAt := time.Date(2026, 12, 10, 12, 0, 0, 0, timezone.Location())
	require.True(t, group.inPeakPeriod(peakAt))
	tokens := UsageTokens{InputTokens: 100, OutputTokens: 100, CacheReadTokens: 50}
	cost, base, err := chosen.Account.mediaText.cost(tokens, true, 1.5)
	require.NoError(t, err)
	require.Zero(t, *base)
	require.InDelta(t, 0.00115*1.5, cost.ActualCost, 1e-10)
	busy = true
	calls = 0
	fallback, _, err := svc.selectText(ctx, &group.ID, id, "", nil, selectFn)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Equal(t, paid.ID, fallback.Account.ID)
	other, base, err := fallback.Account.mediaText.cost(tokens, true, 1.5)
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
		if req.URL.String() == mediaPublicPrices {
			require.Empty(t, req.Header.Get("Authorization"))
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
	req := MediaSubmitRequest{Key: &APIKey{ID: 1, GroupID: &group.ID, UserID: 3, Group: group}, ClientKey: "request1", Operation: "videos/tasks", Body: []byte(`{"model":"happywan","prompt":"test","resolution":"720p","seconds":"21"}`)}
	candidates, err := svc.candidates(ctx, req)
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.Equal(t, paid.ID, candidates[0].account.ID)
	require.Equal(t, "stale", candidates[0].snap.Offer.Price("720p").Source)
	req.Body = []byte(`{"model":"happywan","prompt":"test","resolution":"720p","seconds":"20"}`)
	uploads := 0
	req.FileDigest = []byte("reference-A")
	req.AttachFiles = func(body []byte) ([]byte, error) {
		uploads++
		return body, nil
	}
	job, err := svc.Submit(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, job.Snapshot.Concurrency)
	require.Empty(t, job.UpstreamID)
	require.Nil(t, job.SettledAmount)
	require.InDelta(t, 20*.082513*2, job.Reserved, 1e-9)
	again, err := svc.Submit(ctx, req)
	require.NoError(t, err)
	require.Equal(t, job.ID, again.ID)
	req.FileDigest = []byte("reference-B")
	_, err = svc.Submit(ctx, req)
	require.ErrorIs(t, err, ErrMediaConflict)
	require.Equal(t, 1, uploads)
	require.Equal(t, 1, creates)
	store.book = mm.PriceBook{Rules: map[string]mm.Rule{"happywan": {Prices: map[string]float64{"720p": 0}}}}
	restart := NewMultimodalService(gateway, store)
	defer restart.Stop()
	restart.advance(ctx, covered, job)
	require.Equal(t, 2, creates)
	require.Equal(t, "queued", job.Status)
	require.Equal(t, "remote", job.UpstreamID)
	require.Nil(t, job.Payload)
	restart.advance(ctx, covered, job)
	require.Equal(t, "succeeded", job.Status)
	require.NotNil(t, job.SettledAmount)
	require.InDelta(t, 18*.082513*2, *job.SettledAmount, 1e-9)
	resp, err := restart.Download(ctx, job, job.Result.Files[0].ID, "bytes=3-6")
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, 206, resp.StatusCode)
}
