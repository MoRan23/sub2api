package service

import (
	"context"
	"encoding/json"
	"errors"
	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"time"
)

var (
	ErrMediaConflict = errors.New("media idempotency key already used for a different request")
	ErrMediaBusy     = errors.New("media account at capacity")
	ErrMediaNotFound = errors.New("media resource not found")
	ErrMediaDisabled = errors.New("model unavailable for this group")
	ErrMediaUpstream = errors.New("media service unavailable")
)

type MediaOwner struct{ UserID, APIKeyID, GroupID int64 }
type MediaAsset struct {
	MediaOwner
	ID, UpstreamID, MimeType string
	Revision                 string
	AccountID, SizeBytes     int64
}

type MediaSnapshot struct {
	VideoAssets  []string `json:",omitempty"`
	Revision     string
	Model        string
	Requested    string
	Operation    string
	Endpoint     string
	Offer        mm.Offer
	Spec         mm.Spec
	Rate         float64
	AccountRate  float64
	Covered      bool
	Reference    mm.Offer
	ChannelID    *int64
	Quota        bool
	RateLimits   bool
	AccountQuota bool
	DailyQuota   bool
	WeeklyQuota  bool
	Concurrency  int
}

type MediaConcurrency struct {
	Image int `json:"image"`
	Video int `json:"video"`
}

type MediaResult struct {
	Completed bool        `json:"completed,omitempty"`
	Files     []MediaFile `json:"files,omitempty"`
	Quote     *mm.Quote   `json:"quote,omitempty"`
	Measured  mm.Meter    `json:"measured"`
}

type MediaFile struct {
	ID         string `json:"id"`
	UpstreamID string `json:"upstream_id,omitempty"`
	Artifact   string `json:"artifact,omitempty"`
	AssetIndex *int   `json:"asset_index,omitempty"`
	Name       string `json:"name,omitempty"`
	MimeType   string `json:"mime_type,omitempty"`
}

type MediaTask struct {
	MediaOwner
	ID, UpstreamID, Status, ClientKey, Fingerprint string
	AccountID                                      int64
	SubscriptionID                                 *int64
	Reserved                                       float64
	CreatedAt                                      time.Time
	Snapshot                                       MediaSnapshot
	Payload                                        []byte
	Result                                         MediaResult
	Attempts                                       int
	Lease                                          int64
	SettledAmount                                  *float64
}

func (j *MediaTask) Terminal() bool { return j.SettledAmount != nil }

type MediaUsageDetail struct {
	Local      bool    `json:"local,omitempty"`
	TaskID     string  `json:"task_id"`
	Status     string  `json:"status"`
	Kind       string  `json:"kind"`
	Tier       string  `json:"tier"`
	Unit       string  `json:"unit"`
	Quantity   float64 `json:"quantity"`
	Resolution string  `json:"resolution,omitempty"`
	Seconds    float64 `json:"seconds,omitempty"`
	Count      int64   `json:"count,omitempty"`
	Version    string  `json:"version"`
}

func (j *MediaTask) Detail() MediaUsageDetail {
	detail := MediaUsageDetail{Local: j.Result.Measured.Local, TaskID: j.ID, Status: j.Status, Kind: j.Snapshot.Offer.Kind, Unit: j.Snapshot.Offer.Unit,
		Version: j.Snapshot.Offer.Version, Resolution: j.Result.Measured.Resolution, Seconds: j.Result.Measured.Seconds}
	if detail.Kind == mm.Image {
		detail.Count = j.Result.Measured.Count
	}
	if q := j.Result.Quote; q != nil {
		detail.Tier = q.Key
		detail.Quantity = q.Quantity
	}
	return detail
}

type MediaCatalogState struct {
	Revision  string
	Catalog   mm.Catalog
	NextSync  time.Time
	LastError string
}

type MultimodalRepository interface {
	Catalogs(context.Context, []int64) (map[int64]MediaCatalogState, error)
	SaveCatalog(context.Context, int64, MediaCatalogState) error
	Prices(context.Context, string, int64) (mm.PriceBook, error)
	SavePrices(context.Context, string, int64, mm.PriceBook) (mm.PriceBook, error)
	AccountIDs(context.Context, string, int64) ([]int64, error)
	PutAsset(context.Context, MediaAsset) error
	Asset(context.Context, MediaOwner, string) (MediaAsset, error)
	CreateTask(context.Context, *MediaTask) (*MediaTask, error)
	FindTask(context.Context, MediaOwner, string, bool) (*MediaTask, error)
	ActiveGenerations(context.Context, []int64) (map[int64]MediaConcurrency, error)
	ClaimTasks(context.Context, int) ([]*MediaTask, error)
	UpdateTask(context.Context, *MediaTask, time.Duration) error
	Settle(context.Context, *MediaTask) (bool, error)
}

// Encode only normalized, public fields in the existing usage read model.
func (j *MediaTask) BillingEvidence() (*UsageBillingCommand, *UsageLog, json.RawMessage, error) {
	q := j.Result.Quote
	if j.Status != "succeeded" || q == nil || !mm.ValidPrice(q.Amount) {
		return nil, nil, nil, mm.ErrMeter
	}
	snap := j.Snapshot
	actual := QuantizeUsageBillingAmount(q.Amount * snap.Rate)
	if !mm.ValidPrice(actual) {
		return nil, nil, nil, mm.ErrPrice
	}
	cmd := &UsageBillingCommand{APIKeyID: j.APIKeyID, UserID: j.UserID, AccountID: j.AccountID, RequestID: j.ID,
		AccountType: AccountTypeAPIKey, Model: snap.Requested, MediaType: snap.Offer.Kind, Platform: PlatformMultimodal,
		SubscriptionID: j.SubscriptionID, AccountQuotaHasDailyLimit: snap.DailyQuota, AccountQuotaHasWeeklyLimit: snap.WeeklyQuota}
	if j.SubscriptionID != nil {
		cmd.BillingType = BillingTypeSubscription
		cmd.SubscriptionCost = actual
	}
	if j.SubscriptionID == nil {
		cmd.BalanceCost = actual
	}
	if snap.Quota {
		cmd.APIKeyQuotaCost = actual
	}
	if snap.RateLimits {
		cmd.APIKeyRateLimitCost = actual
	}
	accountRate := snap.AccountRate
	var cost *float64
	if j.Result.Measured.Cost != nil {
		cost = j.Result.Measured.Cost
		accountRate = 1 // An explicit receipt already includes account discounts.
	}
	if cost == nil && snap.Covered {
		cost = new(float64)
	}
	if cost == nil {
		if reference, err := snap.Reference.Quote(j.Result.Measured); err == nil {
			cost = &reference.Amount
		}
	}
	if snap.AccountQuota && cost != nil {
		cmd.AccountQuotaCost = *cost * accountRate
	}
	cmd.Normalize()
	log := &UsageLog{UserID: j.UserID, APIKeyID: j.APIKeyID, AccountID: j.AccountID, GroupID: &j.GroupID, ChannelID: snap.ChannelID,
		RequestID: j.ID, Model: snap.Requested, RequestedModel: snap.Requested, UpstreamModel: &snap.Model, MediaType: &snap.Offer.Kind,
		InboundEndpoint: &snap.Endpoint, UpstreamEndpoint: &snap.Endpoint, SubscriptionID: j.SubscriptionID, RequestType: RequestTypeSync,
		BillingType: cmd.BillingType, RateMultiplier: snap.Rate, ActualCost: actual, TotalCost: q.Amount, BillingTier: &q.Key, BillingMode: &q.Unit,
		AccountRateMultiplier: &accountRate, AccountStatsCost: cost, CreatedAt: time.Now(), DurationMs: new(int(time.Since(j.CreatedAt).Milliseconds()))}
	if len(q.Key) > 50 {
		// The complete tier is retained in media_detail.
		log.BillingTier = nil
	}
	if snap.Offer.Kind == mm.Video {
		log.VideoCount = 1
		log.VideoResolution = &j.Result.Measured.Resolution
		log.VideoDurationSeconds = new(int(j.Result.Measured.Seconds))
	}
	if snap.Offer.Kind == mm.Image {
		log.ImageCount = int(j.Result.Measured.Count)
		if len(j.Result.Measured.Resolution) <= 10 {
			log.ImageSize = &j.Result.Measured.Resolution
		}
		cmd.ImageCount = log.ImageCount
	}
	detail, err := json.Marshal(j.Detail())
	return cmd, log, detail, err
}
