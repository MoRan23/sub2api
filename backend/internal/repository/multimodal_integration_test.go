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

func TestMultimodalReservation(t *testing.T) {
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
			j, err := repo.Reserve(ctx, job())
			require.NoError(t, err)
			retry := job()
			retry.ClientKey = j.ClientKey
			duplicate, err := repo.Reserve(ctx, retry)
			require.NoError(t, err)
			require.Equal(t, j.ID, duplicate.ID)
			retry.Fingerprint = "different"
			_, err = repo.Reserve(ctx, retry)
			require.ErrorIs(t, err, service.ErrMediaConflict)
			_, err = repo.Reserve(ctx, job())
			require.ErrorIs(t, err, service.ErrMediaBusy)
			require.Equal(t, 20.0, spent())
			j.Status = "cancelled"
			ok, err := repo.Settle(ctx, j)
			require.NoError(t, err)
			require.True(t, ok)
			require.Zero(t, spent())

			j, err = repo.Reserve(ctx, job())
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
			require.Equal(t, 20.0, spent())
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
				_, err = repo.Reserve(ctx, sound)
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
					image, err = repo.Reserve(ctx, image)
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
			for i := range 3 {
				other := owner
				*([]*int64{&other.UserID, &other.APIKeyID, &other.GroupID}[i]) += 1
				_, err = restarted.FindTask(ctx, other, j.ID, false)
				require.ErrorIs(t, err, service.ErrMediaNotFound)
			}
		})
	}
}
