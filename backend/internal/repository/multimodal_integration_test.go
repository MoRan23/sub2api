//go:build integration

package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMultimodalTextBilling(t *testing.T) {
	ctx := t.Context()
	client := testEntClient(t)
	repo := NewUsageBillingRepository(client, integrationDB).(service.AtomicUsageBillingRepository)
	u := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com", PasswordHash: "hash", Balance: 1})
	g := mustCreateGroup(t, client, &service.Group{Name: uuid.NewString(), Platform: service.PlatformMultimodal, SubscriptionType: service.SubscriptionTypeStandard})
	a := mustCreateAccount(t, client, &service.Account{Name: uuid.NewString(), Platform: service.PlatformMultimodal, Type: service.AccountTypeAPIKey})
	k := mustCreateApiKey(t, client, &service.APIKey{UserID: u.ID, GroupID: &g.ID, Key: "sk-" + uuid.NewString(), Name: "text", Quota: 40})
	quotas := NewUserPlatformQuotaRepository(client)
	mustSeedQuotaRow(t, ctx, quotas, u.ID, service.PlatformMultimodal)
	cmd, row := multimodalTextBill(u.ID, k.ID, a.ID, g.ID)
	for _, first := range []bool{true, false} {
		attempt, usage := *cmd, *row
		result, err := repo.ApplyWithUsageLog(ctx, &attempt, &usage)
		require.NoError(t, err)
		require.Equal(t, first, result.Applied)
	}
	logs := newUsageLogRepositoryWithSQL(client, integrationDB)
	start := time.Now().Add(-time.Hour)
	stats, err := logs.GetAccountWindowStats(ctx, a.ID, start)
	require.NoError(t, err)
	require.EqualValues(t, 1, stats.Requests)
	require.EqualValues(t, 137967, stats.Tokens)
	require.InDelta(t, row.TotalCost/68*0.5, stats.Cost, 1e-8)
	require.InDelta(t, row.ActualCost, stats.UserCost, 1e-8)
	report, err := logs.GetAccountUsageStats(ctx, a.ID, start, time.Now().Add(time.Minute))
	require.NoError(t, err)
	require.InDelta(t, stats.Cost, report.Summary.TotalCost, 1e-8)
	require.InDelta(t, stats.UserCost, report.Summary.TotalUserCost, 1e-8)
	require.InDelta(t, row.TotalCost, report.Summary.TotalStandardCost, 1e-8)

	// Fail the usage insert after the debit; retry must still be able to claim the receipt.
	broken, badRow := multimodalTextBill(u.ID, k.ID, -999999999, g.ID)
	_, err = repo.ApplyWithUsageLog(ctx, broken, badRow)
	require.Error(t, err)
	var receipts int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM usage_billing_dedup WHERE request_id=$1", broken.RequestID).Scan(&receipts))
	require.Zero(t, receipts)

	free, freeRow := multimodalTextBill(u.ID, k.ID, a.ID, g.ID)
	free.BalanceCost, free.PlatformQuotaCost, free.APIKeyQuotaCost = 0, 0, 0
	freeRow.RateMultiplier, freeRow.ActualCost = 0, 0
	result, err := repo.ApplyWithUsageLog(ctx, free, freeRow)
	require.NoError(t, err)
	require.True(t, result.Applied)
	require.NotZero(t, freeRow.ID)

	sg := mustCreateGroup(t, client, &service.Group{Name: uuid.NewString(), Platform: service.PlatformMultimodal, SubscriptionType: service.SubscriptionTypeSubscription})
	sub := mustCreateSubscription(t, client, &service.UserSubscription{UserID: u.ID, GroupID: sg.ID})
	sk := mustCreateApiKey(t, client, &service.APIKey{UserID: u.ID, GroupID: &sg.ID, Key: "sk-" + uuid.NewString(), Name: "sub"})
	sc, sr := multimodalTextBill(u.ID, sk.ID, a.ID, sg.ID)
	sc.SubscriptionID, sr.SubscriptionID = &sub.ID, &sub.ID
	sc.BillingType, sr.BillingType = service.BillingTypeSubscription, service.BillingTypeSubscription
	sc.SubscriptionCost, sc.BalanceCost, sc.PlatformQuotaCost, sc.APIKeyQuotaCost = sr.ActualCost, 0, 0, 0
	sr.WebToolDelegation = &service.WebToolDelegation{Operation: "main", ParentID: uuid.NewString(), Round: 1}
	sc.RequestID = "web_turn:" + sr.WebToolDelegation.ParentID + ":1"
	sr.RequestID = sc.RequestID
	result, err = repo.ApplyWithUsageLog(ctx, sc, sr)
	require.NoError(t, err)
	require.True(t, result.Applied)
	const debit = 0.00708606
	var subUsage float64
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT daily_usage_usd FROM user_subscriptions WHERE id=$1", sub.ID).Scan(&subUsage))
	require.Equal(t, debit, subUsage)
	var balance, used float64
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT balance FROM users WHERE id=$1", u.ID).Scan(&balance))
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT quota_used FROM api_keys WHERE id=$1", k.ID).Scan(&used))
	require.InDelta(t, 1-debit, balance, 1e-10)
	require.Equal(t, debit, used)
	platform, err := quotas.GetByUserPlatform(ctx, u.ID, service.PlatformMultimodal)
	require.NoError(t, err)
	require.Equal(t, debit, platform.DailyUsageUSD)
}

func TestMultimodalPostpaid(t *testing.T) {
	for _, kind := range []string{service.SubscriptionTypeStandard, service.SubscriptionTypeSubscription, service.SubscriptionTypeTotalQuota} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			client := testEntClient(t)
			repo := NewMultimodalRepository(integrationDB)
			u := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com", PasswordHash: "hash", Balance: 100})
			g := mustCreateGroup(t, client, &service.Group{Name: uuid.NewString(), Platform: service.PlatformMultimodal, SubscriptionType: kind})
			a := mustCreateAccount(t, client, &service.Account{Name: uuid.NewString(), Platform: service.PlatformMultimodal, Type: service.AccountTypeAPIKey})
			k := mustCreateApiKey(t, client, &service.APIKey{UserID: u.ID, GroupID: &g.ID, Key: "sk-" + uuid.NewString(), Name: "media", Quota: 40})
			owner := service.MediaOwner{UserID: u.ID, APIKeyID: k.ID, GroupID: g.ID}
			asset := service.MediaAsset{MediaOwner: owner, ID: "ma_" + uuid.NewString(), AccountID: a.ID, Revision: "saved", UpstreamID: "example", MimeType: "image/png", SizeBytes: 512}
			require.NoError(t, repo.PutAsset(ctx, asset))
			found, assetErr := repo.Asset(ctx, owner, asset.ID)
			require.NoError(t, assetErr)
			require.Equal(t, asset, found)
			otherOwner := owner
			otherOwner.APIKeyID++
			_, assetErr = repo.Asset(ctx, otherOwner, asset.ID)
			require.ErrorIs(t, assetErr, service.ErrMediaNotFound)
			book := mm.PriceBook{Rules: map[string]mm.Rule{"demo": {Prices: map[string]float64{"2K": 0}}}}
			firstBook, bookErr := repo.SavePrices(ctx, "group", g.ID, book)
			require.NoError(t, bookErr)
			require.EqualValues(t, 1, firstBook.Version)
			_, bookErr = repo.SavePrices(ctx, "group", g.ID, book)
			require.ErrorIs(t, bookErr, service.ErrMediaConflict)
			secondBook, bookErr := repo.SavePrices(ctx, "group", g.ID, firstBook)
			require.NoError(t, bookErr)
			_, bookErr = repo.SavePrices(ctx, "group", g.ID, firstBook)
			require.ErrorIs(t, bookErr, service.ErrMediaConflict)
			actualBook, bookErr := repo.Prices(ctx, "group", g.ID)
			require.NoError(t, bookErr)
			require.Equal(t, secondBook, actualBook)
			var subID *int64
			if kind != service.SubscriptionTypeStandard {
				sub := mustCreateSubscription(t, client, &service.UserSubscription{UserID: u.ID, GroupID: g.ID})
				subID = &sub.ID
				if kind == service.SubscriptionTypeTotalQuota {
					for i := 1; i <= 2; i++ {
						_, err := client.UserSubscriptionQuotaEvent.Create().SetUserSubscriptionID(sub.ID).SetQuotaTotalUsd(15).SetQuotaUsedUsd(0).SetStartsAt(time.Now().Add(-time.Minute)).SetExpiresAt(time.Now().Add(time.Duration(i) * time.Hour)).SetSourceKind(service.SubscriptionQuotaSourceAdminAssign).Save(ctx)
						require.NoError(t, err)
					}
				}
			}
			spent := func() float64 {
				var value float64
				switch kind {
				case service.SubscriptionTypeStandard:
					require.NoError(t, integrationDB.QueryRow("SELECT 100-balance FROM users WHERE id=$1", u.ID).Scan(&value))
				case service.SubscriptionTypeTotalQuota:
					require.NoError(t, integrationDB.QueryRow("SELECT sum(quota_used_usd) FROM user_subscription_quota_events WHERE user_subscription_id=$1", *subID).Scan(&value))
				default:
					require.NoError(t, integrationDB.QueryRow("SELECT daily_usage_usd FROM user_subscriptions WHERE id=$1", *subID).Scan(&value))
				}
				return value
			}
			job := func() *service.MediaTask {
				return &service.MediaTask{MediaOwner: owner, ID: "mt_" + uuid.NewString(), AccountID: a.ID, SubscriptionID: subID, ClientKey: uuid.NewString(), Fingerprint: "fingerprint",
					Snapshot: service.MediaSnapshot{Rate: 2, AccountRate: 1, Requested: "video-test", Model: "video-test", Offer: mm.Offer{Kind: mm.Video, Unit: mm.Second}, Concurrency: 1, Quota: true, Endpoint: "/v1/videos"},
					Payload:  []byte("{}"), Reserved: 20}
			}
			j, err := repo.CreateTask(ctx, job())
			require.NoError(t, err)
			retry := job()
			retry.ClientKey = j.ClientKey
			duplicate, err := repo.CreateTask(ctx, retry)
			require.NoError(t, err)
			require.Equal(t, j.ID, duplicate.ID)
			retry.Fingerprint = "different"
			_, err = repo.CreateTask(ctx, retry)
			require.ErrorIs(t, err, service.ErrMediaConflict)
			_, err = repo.CreateTask(ctx, job())
			require.ErrorIs(t, err, service.ErrMediaBusy)
			require.Zero(t, spent())
			require.Zero(t, duplicate.Reserved)
			if kind == service.SubscriptionTypeStandard {
				var workers sync.WaitGroup
				admitted := make(chan *service.MediaTask, 9)
				for range cap(admitted) {
					workers.Go(func() {
						image := job()
						image.Snapshot.Offer = mm.Offer{Kind: mm.Image, Unit: mm.PerImage}
						image.Snapshot.Concurrency = mm.Plan{}.GenerationLimit(mm.Image, 1)
						task, e := repo.CreateTask(ctx, image)
						if e == service.ErrMediaBusy {
							return
						}
						if e != nil {
							t.Error(e)
							return
						}
						admitted <- task
					})
				}
				workers.Wait()
				close(admitted)
				require.Len(t, admitted, 3)
				counts, e := repo.ActiveGenerations(ctx, []int64{a.ID})
				require.NoError(t, e)
				require.Equal(t, service.MediaConcurrency{Image: 3, Video: 1}, counts[a.ID])
				for task := range admitted {
					task.Status = "cancelled"
					_, e = repo.Settle(ctx, task)
					require.NoError(t, e)
				}
				j.Status = "reconciling"
				j.Result.Completed = true
				require.NoError(t, repo.UpdateTask(ctx, j, time.Hour))
				counts, e = repo.ActiveGenerations(ctx, []int64{a.ID})
				require.NoError(t, e)
				require.Zero(t, counts[a.ID])
			}
			j.Status = "cancelled"
			ok, err := repo.Settle(ctx, j)
			require.NoError(t, err)
			require.True(t, ok)
			require.Zero(t, spent())

			video := job()
			video.Snapshot.Covered = true
			video.Snapshot.AccountRate = .5
			video.Snapshot.StatsUseSale = true
			video.Snapshot.StatsCustom = &service.ChannelModelPricing{
				BillingMode: service.BillingModeVideo,
				Intervals:   []service.PricingInterval{{TierLabel: "1080p", PerRequestPrice: new(.25)}},
			}
			video.Snapshot.Reference = mm.Offer{Kind: mm.Video, Unit: mm.Second, Status: "ready", Prices: []mm.Price{{Key: "1080p", Rate: new(.01)}}}
			j, err = repo.CreateTask(ctx, video)
			require.NoError(t, err)
			j.UpstreamID = "remote"
			j.Status = "queued"
			require.NoError(t, repo.UpdateTask(ctx, j, 0))
			restarted := NewMultimodalRepository(integrationDB)
			claimed, err := restarted.ClaimTasks(ctx, 100)
			require.NoError(t, err)
			var recovered *service.MediaTask
			for _, task := range claimed {
				if task.ID == j.ID {
					recovered = task
				}
			}
			require.NotNil(t, recovered)
			require.Empty(t, recovered.Payload)
			j.Status = "failed"
			_, err = repo.Settle(ctx, j)
			require.ErrorIs(t, err, service.ErrMediaConflict)
			recovered.Status = "succeeded"
			_, err = restarted.Settle(ctx, recovered)
			require.ErrorIs(t, err, mm.ErrMeter)
			require.Zero(t, spent())
			recovered.Result = service.MediaResult{Quote: &mm.Quote{Amount: 4, Unit: mm.Second, Price: mm.Price{Key: "1080p"}, Quantity: 8}, Measured: mm.Meter{Spec: mm.Spec{Seconds: 8, Resolution: "1080p"}}}
			var wg sync.WaitGroup
			results := make(chan bool, 8)
			for range 8 {
				wg.Go(func() {
					copy := *recovered
					applied, e := restarted.Settle(ctx, &copy)
					if e != nil {
						t.Error(e)
					}
					results <- applied
				})
			}
			wg.Wait()
			close(results)
			n := 0
			for applied := range results {
				if applied {
					n++
				}
			}
			require.Equal(t, 1, n)
			require.Equal(t, 8.0, spent())
			stats, err := NewUsageLogRepository(client, integrationDB).GetAccountWindowStats(ctx, a.ID, time.Now().Add(-time.Hour))
			require.NoError(t, err)
			require.Equal(t, 8*.25*.5, stats.Cost)
			require.Equal(t, 8.0, stats.UserCost)
			var quota float64
			var tier string
			require.NoError(t, integrationDB.QueryRow(`SELECT k.quota_used,l.media_detail->>'tier' FROM usage_logs l JOIN api_keys k ON k.id=l.api_key_id WHERE request_id=$1`, j.ID).Scan(&quota, &tier))
			require.Equal(t, 8.0, quota)
			require.Equal(t, "1080p", tier)
			if kind == service.SubscriptionTypeStandard {
				sound := job()
				sound.Snapshot.Offer = mm.Offer{Kind: mm.Effects, Unit: mm.Credit}
				sound.Snapshot.Model = "sound"
				sound.Snapshot.Requested = "sound"
				_, err = repo.CreateTask(ctx, sound)
				require.NoError(t, err)
				sound.Status = "succeeded"
				sound.Result = service.MediaResult{Quote: &mm.Quote{Amount: 1, Unit: mm.Credit, Price: mm.Price{Key: "default"}, Quantity: 100}, Measured: mm.Meter{Credits: 100}}
				_, err = repo.Settle(ctx, sound)
				require.NoError(t, err)
				var logID int64
				require.NoError(t, integrationDB.QueryRow("SELECT id FROM usage_logs WHERE request_id=$1", sound.ID).Scan(&logID))
				log, err := NewUsageLogRepository(client, integrationDB).GetByID(ctx, logID)
				require.NoError(t, err)
				require.NotNil(t, log.MediaDetail)
				require.Equal(t, sound.Detail(), *log.MediaDetail)
				require.Equal(t, 10.0, spent())
				for i, size := range []string{"1.5K", "3K", "8K"} {
					image := job()
					image.Snapshot.Offer = mm.Offer{Kind: mm.Image, Unit: mm.PerImage}
					image.Snapshot.Model = "image"
					image.Snapshot.Requested = "image"
					image, err = repo.CreateTask(ctx, image)
					require.NoError(t, err)
					image.Status = "succeeded"
					image.Result = service.MediaResult{Quote: &mm.Quote{Amount: 1, Unit: mm.PerImage, Price: mm.Price{Key: size}, Quantity: 1}, Measured: mm.Meter{Spec: mm.Spec{Resolution: size, Count: 1}}}
					_, err = repo.Settle(ctx, image)
					require.NoError(t, err)
					require.NoError(t, integrationDB.QueryRow("SELECT id FROM usage_logs WHERE request_id=$1", image.ID).Scan(&logID))
					log, err = NewUsageLogRepository(client, integrationDB).GetByID(ctx, logID)
					require.NoError(t, err)
					require.Equal(t, &size, log.ImageSize)
					require.Equal(t, image.Detail(), *log.MediaDetail)
					require.Equal(t, 12+float64(2*i), spent())
				}
			}
			if kind == service.SubscriptionTypeStandard {
				// A legacy row may still own a balance hold when a new worker resumes it.
				legacy, e := repo.CreateTask(ctx, job())
				require.NoError(t, e)
				legacy.Reserved = 20
				_, e = (&usageBillingRepository{db: integrationDB}).ReserveBatchImageBalance(ctx, mediaHold(legacy))
				require.NoError(t, e)
				_, e = integrationDB.Exec("UPDATE multimodal_tasks SET reserved=20 WHERE id=$1", legacy.ID)
				require.NoError(t, e)
				require.Equal(t, 36.0, spent())
				legacy.Reserved = 0
				legacy.Result = recovered.Result
				legacy.Status = "succeeded"
				ok, e = restarted.Settle(ctx, legacy)
				require.NoError(t, e)
				require.True(t, ok)
				ok, e = restarted.Settle(ctx, legacy)
				require.NoError(t, e)
				require.False(t, ok)
				require.Equal(t, 24.0, spent())

				_, e = integrationDB.Exec("UPDATE users SET balance=1 WHERE id=$1", u.ID)
				require.NoError(t, e)
				last, e := repo.CreateTask(ctx, job())
				require.NoError(t, e)
				require.Equal(t, 99.0, spent())
				last.Status = "succeeded"
				last.Result = recovered.Result
				_, e = repo.Settle(ctx, last)
				require.NoError(t, e)
				require.Equal(t, 107.0, spent())
				_, e = repo.CreateTask(ctx, job())
				require.ErrorIs(t, e, service.ErrBatchImageInsufficientBalance)
			}
			for i := range 3 {
				other := owner
				*([]*int64{&other.UserID, &other.APIKeyID, &other.GroupID}[i]) += 1
				_, err = restarted.FindTask(ctx, other, j.ID, false)
				require.ErrorIs(t, err, service.ErrMediaNotFound)
			}
		})
	}
}
