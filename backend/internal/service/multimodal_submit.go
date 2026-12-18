package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
)

func MediaOwnerOf(k *APIKey) MediaOwner {
	return MediaOwner{UserID: k.UserID, APIKeyID: k.ID, GroupID: *k.GroupID}
}

// A request may reference multiple assets, but the provider only resolves
// them inside the account that received the upload.
func (s *MultimodalService) references(ctx context.Context, owner MediaOwner, raw []byte, accounts []mediaAccount) ([]byte, int64, error) {
	var body map[string]interface{}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if !gjson.ValidBytes(raw) || dec.Decode(&body) != nil || body == nil {
		return nil, 0, mm.ErrSpec
	}
	var accountID int64
	var boundRevision string
	refs := map[string]string{}
	var walk func(string, interface{}) (interface{}, error)
	walk = func(key string, value interface{}) (interface{}, error) {
		switch item := value.(type) {
		case map[string]interface{}:
			for k, v := range item {
				next, err := walk(k, v)
				if err != nil {
					return nil, err
				}
				item[k] = next
			}
		case []interface{}:
			for i, v := range item {
				next, err := walk(key, v)
				if err != nil {
					return nil, err
				}
				item[i] = next
			}
		case string:
			if !strings.HasSuffix(key, "asset_id") && !strings.HasSuffix(key, "asset_ids") && !slices.Contains([]string{"images", "videos", "audios", "assetId", "assetIds", "original_model_task_id"}, key) {
				return item, nil
			}
			refKey := "asset:" + item
			if key == "original_model_task_id" {
				refKey = "task:" + item
			}
			if ref := refs[refKey]; ref != "" {
				return ref, nil
			}
			if len(refs) >= 64 {
				return nil, mm.ErrSpec
			}
			var remote, revision string
			var id int64
			if key == "original_model_task_id" {
				task, err := s.repo.FindTask(ctx, owner, item, false)
				if err != nil {
					return nil, err
				}
				if task.Status != "succeeded" || task.Snapshot.Offer.Kind != mm.ThreeD {
					return nil, mm.ErrSpec
				}
				id, remote = task.AccountID, task.UpstreamID
				revision = task.Snapshot.Revision
			}
			if key != "original_model_task_id" {
				a, err := s.repo.Asset(ctx, owner, item)
				if err != nil {
					return nil, err
				}
				id, remote = a.AccountID, a.UpstreamID
				revision = a.Revision
			}
			if accountID != 0 && id != accountID {
				return nil, mm.ErrSpec
			}
			if accountID == 0 && !slices.ContainsFunc(accounts, func(c mediaAccount) bool { return c.account.ID == id && mediaRevision(c.account) == revision }) {
				return nil, ErrMediaNotFound
			}
			if accountID != 0 && revision != boundRevision {
				return nil, ErrMediaNotFound
			}
			accountID, boundRevision = id, revision
			refs[refKey] = remote
			return remote, nil
		}
		return value, nil
	}
	if _, err := walk("", body); err != nil {
		return nil, 0, err
	}
	b, err := json.Marshal(body)
	return b, accountID, err
}

type MediaSubmitRequest struct {
	Key                            *APIKey
	Subscription                   *UserSubscription
	Operation, Endpoint, ClientKey string
	Body                           []byte
	FileDigest                     []byte
	AttachFiles                    func([]byte) ([]byte, error)
}

type mediaCandidate struct {
	mediaAccount
	snap    MediaSnapshot
	payload []byte
}

func (s *MultimodalService) candidates(ctx context.Context, req MediaSubmitRequest) ([]mediaCandidate, error) {
	gid := *req.Key.GroupID
	g, err := s.group(ctx, "group", gid, true)
	if err != nil {
		return nil, err
	}
	body, bound, err := s.references(ctx, MediaOwnerOf(req.Key), req.Body, g.accounts)
	if err != nil {
		return nil, err
	}
	requested := gjson.GetBytes(body, "model").String()
	if !mm.ValidID(requested) {
		return nil, mm.ErrSpec
	}
	name := requested
	if s.gateway.checkChannelPricingRestriction(ctx, &gid, requested) {
		return nil, ErrMediaDisabled
	}
	restrictTarget := s.gateway.needsUpstreamChannelRestrictionCheck(ctx, &gid)
	if s.gateway.channelService != nil {
		name = s.gateway.channelService.ResolveChannelMapping(ctx, gid, name).MappedModel
	}
	rate := s.gateway.ResolveUserGroupRateMultiplier(ctx, req.Key.UserID, gid, req.Key.Group.RateMultiplier)
	switch mm.Kind(req.Operation) {
	case "image":
		rate = resolveImageRateMultiplier(req.Key, rate)
	case "video":
		rate = resolveVideoRateMultiplier(req.Key, rate)
	}
	now := time.Now()
	offer := g.offer(g.saleModel(name))
	var choices []mediaCandidate
	reject := ErrMediaDisabled
	for _, c := range g.accounts {
		a := c.account
		if bound != 0 && a.ID != bound || !a.IsModelSupported(name) {
			continue
		}
		id := a.GetMappedModel(name)
		if restrictTarget && s.gateway.IsModelRestricted(ctx, gid, id) {
			continue
		}
		m, ok := c.catalog.Models[id]
		if !ok || m.Pending || m.Kind != mm.Kind(req.Operation) {
			continue
		}
		payload, spec, e := m.Prepare(req.Operation, body)
		if e != nil {
			reject = e
			continue
		}
		covered := c.plan.Covers(id, spec, now)
		if !covered && !c.plan.AllowPaid {
			continue
		}
		if offer.Status == "disabled" || !g.enabled(id) {
			continue
		}
		if offer.Status != "ready" || offer.Kind != m.Kind || offer.Unit != m.Unit {
			reject = mm.ErrPrice
			continue
		}

		concurrency := a.Concurrency
		if n := c.plan.Concurrency; n > 0 && (concurrency <= 0 || n < concurrency) {
			concurrency = n
		}
		snap := MediaSnapshot{Model: id, Requested: requested, Operation: req.Operation, Endpoint: req.Endpoint, Spec: spec, Offer: offer,
			Reference: m.Offer(mm.PriceBook{}, mm.PriceBook{}, c.catalog.Version), Rate: rate, AccountRate: a.BillingRateMultiplier(),
			Covered: covered, ChannelID: g.channelID, Quota: req.Key.Quota > 0, RateLimits: req.Key.HasRateLimits(),
			AccountQuota: a.HasAnyQuotaLimit(), DailyQuota: a.GetQuotaDailyLimit() > 0, WeeklyQuota: a.GetQuotaWeeklyLimit() > 0, Concurrency: concurrency}
		snap.Revision = mediaRevision(a)
		choices = append(choices, mediaCandidate{c, snap, payload})
	}
	if len(choices) == 0 {
		return nil, reject
	}
	sort.SliceStable(choices, func(i, j int) bool {
		if choices[i].snap.Covered != choices[j].snap.Covered {
			return choices[i].snap.Covered
		}
		return choices[i].account.Priority < choices[j].account.Priority
	})
	return choices, nil
}

func (s *MultimodalService) estimate(ctx context.Context, c mediaCandidate) (mm.Quote, error) {
	o := c.snap.Offer
	schema := c.catalog.Models[c.snap.Model].Schemas[c.snap.Operation]
	q, err := o.ReserveQuote(c.snap.Spec, schema)
	if !errors.Is(err, mm.ErrMeter) {
		return q, err
	}
	body, e := s.json(ctx, c.account, http.MethodPost, mediaPrefix+"pricing/estimate", c.payload, "")
	if e != nil {
		return q, mm.ErrMeter
	}
	estimate := mm.Metered(o.Unit, c.snap.Spec, body, true)
	return o.Quote(estimate)
}

func (s *MultimodalService) Submit(ctx context.Context, req MediaSubmitRequest) (*MediaTask, error) {
	owner := MediaOwnerOf(req.Key)
	clientKey := strings.TrimSpace(req.ClientKey)
	if len(clientKey) > 200 {
		return nil, mm.ErrSpec
	}
	hash := sha256.New()
	hash.Write([]byte(req.Operation + "\x00"))
	hash.Write(req.Body)
	if len(req.FileDigest) > 0 {
		hash.Write([]byte("\x00multipart:"))
		hash.Write(req.FileDigest)
	}
	fingerprint := hex.EncodeToString(hash.Sum(nil))
	if clientKey != "" {
		prev, err := s.repo.FindTask(ctx, owner, clientKey, true)
		if err == nil {
			if prev.Fingerprint != fingerprint {
				return nil, ErrMediaConflict
			}
			return prev, nil
		}
		if !errors.Is(err, ErrMediaNotFound) {
			return nil, err
		}
	}
	if clientKey == "" {
		clientKey = uuid.NewString()
	}
	// Generated asset IDs differ per upload. Resolve retries before issuing
	// uploads, and keep the fingerprint based on the original form and files.
	if req.AttachFiles != nil {
		body, err := req.AttachFiles(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = body
	}
	candidates, err := s.candidates(ctx, req)
	if err != nil {
		return nil, err
	}
	var subID *int64
	if req.Subscription != nil && req.Key.Group.IsSubscriptionType() {
		subID = &req.Subscription.ID
	}
	for _, c := range candidates {
		estimate, e := s.estimate(ctx, c)
		if e != nil {
			return nil, e
		}
		j := &MediaTask{MediaOwner: owner, ID: "mt_" + uuid.NewString(), ClientKey: clientKey, Fingerprint: fingerprint, AccountID: c.account.ID,
			Payload: c.payload, Snapshot: c.snap, SubscriptionID: subID, Reserved: estimate.Amount * c.snap.Rate}
		saved, e := s.repo.Reserve(ctx, j)
		if errors.Is(e, ErrMediaBusy) {
			continue
		}
		if e != nil {
			return nil, e
		}
		if saved.ID != j.ID {
			return saved, nil
		}
		s.invalidate(ctx, j)
		// The worker can resume the leased submission even if this connection dies.
		s.advance(s.ctx, c.account, j)
		return j, nil
	}
	return nil, ErrMediaBusy
}

func (s *MultimodalService) invalidate(ctx context.Context, j *MediaTask) {
	c := s.gateway.billingCacheService
	if c == nil {
		return
	}
	if j.SubscriptionID != nil {
		_ = c.InvalidateSubscription(ctx, j.UserID, j.GroupID)
	}
	if j.SubscriptionID == nil {
		_ = c.InvalidateUserBalance(ctx, j.UserID)
	}
	if j.Snapshot.RateLimits {
		_ = c.InvalidateAPIKeyRateLimit(ctx, j.APIKeyID)
	}
}

func (s *MultimodalService) Task(ctx context.Context, owner MediaOwner, id string) (*MediaTask, error) {
	return s.repo.FindTask(ctx, owner, id, false)
}
