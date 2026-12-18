package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
	"github.com/google/uuid"
	"golang.org/x/sync/singleflight"
)

const mediaPrefix = "/api/v1/media/"
const mediaPublicPrices = "https://amr-api.open-design.ai/api/v1/public/media/catalog"

type MultimodalService struct {
	gateway *OpenAIGatewayService
	repo    MultimodalRepository
	ctx     context.Context
	cancel  context.CancelFunc
	workers sync.WaitGroup
	flights singleflight.Group
	cache   sync.Map
}

type cachedMediaState struct {
	state   MediaCatalogState
	expires time.Time
}

func NewMultimodalService(g *OpenAIGatewayService, repo MultimodalRepository) *MultimodalService {
	ctx, cancel := context.WithCancel(context.Background())
	return &MultimodalService{gateway: g, repo: repo, ctx: ctx, cancel: cancel}
}

func (s *MultimodalService) Start() {
	s.workers.Go(func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			s.refreshAccounts()
			select {
			case <-s.ctx.Done():
				return
			case <-tick.C:
			}
		}
	})
	s.workers.Go(s.pollMedia)
}

func (s *MultimodalService) Stop() {
	s.cancel()
	s.workers.Wait()
}

func (s *MultimodalService) request(ctx context.Context, a *Account, method, path string, body io.Reader, extra http.Header) (*http.Response, error) {
	base, err := s.gateway.validateUpstreamBaseURL(a.GetAnthropicProtocolBaseURL())
	if err != nil {
		return nil, err
	}
	target := strings.TrimRight(base, "/") + path
	proxy, err := ResolveAccountProxyURL(ctx, nil, a)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(WithHTTPUpstreamRedirectsDisabled(ctx), method, target, body)
	if err != nil {
		return nil, err
	}
	req.Header = modelProtocolCatalogHeaders(a, target)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extra {
		req.Header[k] = v
	}
	return s.gateway.httpUpstream.Do(req, proxy, a.ID, max(1, a.Concurrency))
}

type mediaHTTPError int

func (e mediaHTTPError) Error() string { return fmt.Sprintf("media service returned HTTP %d", e) }

func mediaJSON(resp *http.Response, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, mediaHTTPError(resp.StatusCode)
	}
	const limit = 16 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(body) > limit || !json.Valid(body) {
		return nil, ErrMediaUpstream
	}
	return body, nil
}

func (s *MultimodalService) json(ctx context.Context, a *Account, method, path string, body []byte, key string) ([]byte, error) {
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	h := http.Header{}
	if key != "" {
		h.Set("Idempotency-Key", key)
	}
	return mediaJSON(s.request(ctx, a, method, path, reader, h))
}

func mediaRevision(a *Account) string {
	sum := sha256.Sum256([]byte(a.GetOpenAIBaseURL() + "\x00" + a.GetOpenAIProtocolAPIKey()))
	return hex.EncodeToString(sum[:])
}

func (a *Account) MultimodalPlan() (mm.Plan, error) {
	var p mm.Plan
	raw, ok := a.Extra["multimodal_plan"]
	if !ok {
		return p, nil
	}
	data, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(data, &p) != nil {
		return mm.Plan{}, mm.ErrSpec
	}
	return p, p.Validate()
}

func (s *MultimodalService) load(ctx context.Context, ids []int64) (map[int64]MediaCatalogState, error) {
	out := make(map[int64]MediaCatalogState, len(ids))
	now := time.Now()
	var missing []int64
	for _, id := range ids {
		if v, ok := s.cache.Load(id); ok && v.(cachedMediaState).expires.After(now) {
			out[id] = v.(cachedMediaState).state
			continue
		}
		missing = append(missing, id)
	}
	if len(missing) == 0 {
		return out, nil
	}
	fresh, err := s.repo.Catalogs(ctx, missing)
	if err != nil {
		return nil, err
	}
	for id, value := range fresh {
		s.cache.Store(id, cachedMediaState{value, now.Add(30 * time.Second)})
	}
	maps.Copy(out, fresh)
	return out, nil
}

func (s *MultimodalService) refreshAccounts() {
	accounts, err := s.gateway.accountRepo.ListByPlatform(s.ctx, PlatformMultimodal)
	if err != nil {
		return
	}
	ids := make([]int64, 0, len(accounts))
	for i := range accounts {
		ids = append(ids, accounts[i].ID)
	}
	states, err := s.load(s.ctx, ids)
	if err != nil {
		return
	}
	for i := range accounts {
		a := &accounts[i]
		if s.ctx.Err() != nil {
			return
		}
		if a.Type != AccountTypeAPIKey || a.Status != StatusActive {
			continue
		}
		state := states[a.ID]
		if state.NextSync.After(time.Now()) && state.Revision == mediaRevision(a) {
			continue
		}
		_, _ = s.syncAccount(s.ctx, a)
	}
}

func (s *MultimodalService) Sync(ctx context.Context, id int64) (MediaCatalogState, error) {
	a, err := s.gateway.accountRepo.GetByID(ctx, id)
	if err != nil {
		return MediaCatalogState{}, err
	}
	if a.Platform != PlatformMultimodal || a.Type != AccountTypeAPIKey {
		return MediaCatalogState{}, ErrMediaDisabled
	}
	return s.syncAccount(ctx, a)
}

func (s *MultimodalService) syncAccount(ctx context.Context, a *Account) (MediaCatalogState, error) {
	rev := mediaRevision(a)
	value, err, _ := s.flights.Do(fmt.Sprintf("account:%d:%s", a.ID, rev), func() (interface{}, error) {
		return s.refreshCatalog(ctx, a, rev)
	})
	if err != nil {
		return MediaCatalogState{}, err
	}
	return value.(MediaCatalogState), nil
}

func (s *MultimodalService) publicPrices(ctx context.Context) (map[string]mm.RemoteModel, error) {
	req, err := http.NewRequestWithContext(WithHTTPUpstreamRedirectsDisabled(ctx), http.MethodGet, mediaPublicPrices, nil)
	if err != nil {
		return nil, err
	}
	data, err := mediaJSON(s.gateway.httpUpstream.Do(req, "", 0, 1))
	if err != nil {
		return nil, err
	}
	return mm.RateCatalog(data)
}

func staleModels(old mm.Catalog, text bool) map[string]mm.Model {
	out := map[string]mm.Model{}
	for id, m := range old.Models {
		if (m.Kind == mm.Text) != text {
			continue
		}
		m.Tiers = slices.Clone(m.Tiers)
		for i := range m.Tiers {
			m.Tiers[i].Stale = true
		}
		out[id] = m
	}
	return out
}

func (s *MultimodalService) refreshCatalog(ctx context.Context, a *Account, revision string) (MediaCatalogState, error) {
	old, err := s.repo.Catalogs(ctx, []int64{a.ID})
	if err != nil {
		return MediaCatalogState{}, err
	}
	previous := old[a.ID]
	if previous.Revision != revision {
		previous = MediaCatalogState{}
	}
	now := time.Now().UTC()
	var failures []string
	fetch := func(path string) []byte {
		part, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		body, err := s.json(part, a, http.MethodGet, path, nil, "")
		var status mediaHTTPError
		if errors.As(err, &status) && (status == 401 || status == 403) {
			failures = append(failures, "authorization")
			return []byte(`{"data":[]}`)
		}
		return body
	}
	text, err := mm.MergeText(fetch("/v1/models"), previous.Catalog, now)
	if err != nil {
		text = staleModels(previous.Catalog, true)
		failures = append(failures, "text")
	}
	auth := fetch(mediaPrefix + "models?include_all=true&include_audio=true&expand=schema")
	timed, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	prices, err := s.publicPrices(timed)
	if err != nil {
		failures = append(failures, "pricing")
	}
	media, err := mm.MergeMedia(auth, prices, previous.Catalog, now)
	if err != nil {
		media = staleModels(previous.Catalog, false)
		failures = append(failures, "media")
	}
	for id := range prices {
		delete(text, id)
	}
	maps.Copy(text, media)
	state := MediaCatalogState{Revision: revision, Catalog: mm.Catalog{Version: uuid.NewString(), SyncedAt: now, Models: text}, NextSync: now.Add(30 * time.Minute), LastError: strings.Join(failures, ",")}
	if len(failures) > 0 {
		state.NextSync = now.Add(5 * time.Minute)
	}
	if err = s.repo.SaveCatalog(ctx, a.ID, state); err != nil {
		return MediaCatalogState{}, err
	}
	s.cache.Delete(a.ID)
	return state, nil
}

type MediaPricingView struct {
	Book    mm.PriceBook `json:"book"`
	Models  []mm.Offer   `json:"models"`
	Updated time.Time    `json:"synced_at"`
	Errors  int          `json:"sync_errors"`
}

type mediaGroup struct {
	accounts       []mediaAccount
	sources        []mediaAccount
	models         map[string]mm.Model
	versions       map[string]string
	group, channel mm.PriceBook
	channelID      *int64
	updated        time.Time
	failures       int
}

type mediaAccount struct {
	account *Account
	plan    mm.Plan
	catalog mm.Catalog
}

func (g *mediaGroup) offer(id string) mm.Offer {
	return g.models[id].Offer(g.group, g.channel, g.versions[id])
}

// Choose a tariff independently of load, current plan coverage and account
// availability. A public model's own tariff wins over any aliases to it.
func (g *mediaGroup) saleModel(name string) string {
	if _, ok := g.models[name]; ok {
		return name
	}
	var sourceID int64
	var id string
	for _, src := range g.sources {
		if sourceID != 0 && src.account.ID >= sourceID {
			continue
		}
		target, mapped := src.account.ResolveMappedModel(name)
		if m, ok := src.catalog.Models[target]; mapped && ok && !m.Pending {
			sourceID, id = src.account.ID, target
		}
	}
	return id
}

func (g *mediaGroup) enabled(id string) bool {
	return !g.group.Rules[id].Disabled && !g.channel.Rules[id].Disabled
}

func (s *MultimodalService) group(ctx context.Context, scope string, id int64, live bool) (*mediaGroup, error) {
	g := &mediaGroup{models: map[string]mm.Model{}, versions: map[string]string{}}
	// A busy or temporarily paused account must not change the group's sale price.
	ids, err := s.repo.AccountIDs(ctx, scope, id)
	if err != nil {
		return nil, err
	}
	accounts, err := s.gateway.accountRepo.GetByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	if scope == "channel" {
		g.channelID = &id
	}
	if scope == "group" {
		g.group, err = s.repo.Prices(ctx, "group", id)
		if err != nil {
			return nil, err
		}
		if s.gateway.channelService != nil {
			channel, e := s.gateway.channelService.GetChannelForGroupStrict(ctx, id)
			if e != nil {
				return nil, e
			}
			if channel != nil {
				g.channelID = &channel.ID
			}
		}
	}
	if g.channelID != nil {
		g.channel, err = s.repo.Prices(ctx, "channel", *g.channelID)
		if err != nil {
			return nil, err
		}
	}
	states, err := s.load(ctx, ids)
	if err != nil {
		return nil, err
	}
	sort.Slice(accounts, func(i, j int) bool {
		x, y := states[accounts[i].ID].Catalog.SyncedAt, states[accounts[j].ID].Catalog.SyncedAt
		if x.Equal(y) {
			return accounts[i].ID < accounts[j].ID
		}
		return x.After(y)
	})

	for _, a := range accounts {
		if a.Platform != PlatformMultimodal || a.Type != AccountTypeAPIKey {
			continue
		}
		state := states[a.ID]
		if state.Revision != mediaRevision(a) {
			g.failures++
			continue
		}
		if state.LastError != "" {
			g.failures++
		}
		if state.Catalog.SyncedAt.After(g.updated) {
			g.updated = state.Catalog.SyncedAt
		}
		plan, e := a.MultimodalPlan()
		if e != nil {
			g.failures++
			continue
		}
		source := mediaAccount{a, plan, state.Catalog}
		g.sources = append(g.sources, source)
		if !live || a.IsSchedulable() {
			g.accounts = append(g.accounts, source)
		}
		for key, m := range state.Catalog.Models {
			existing, ok := g.models[key]
			if !ok {
				g.models[key] = m
				g.versions[key] = state.Catalog.Version
				continue
			}
			if existing.Unit != m.Unit || existing.Kind != m.Kind {
				continue
			}
			copied := false
			for i, prior := range existing.Tiers {
				if prior.Price != nil && !prior.Stale {
					continue
				}
				for _, tier := range m.Tiers {
					if tier.Key != prior.Key || tier.Price == nil || prior.Price != nil && tier.Stale && !tier.UpdatedAt.After(prior.UpdatedAt) {
						continue
					}
					if !copied {
						existing.Tiers = slices.Clone(existing.Tiers)
						copied = true
					}
					existing.Tiers[i] = tier
				}
			}
			if copied {
				g.models[key] = existing
			}
		}
	}
	return g, nil
}

func (s *MultimodalService) Pricing(ctx context.Context, scope string, id int64) (MediaPricingView, error) {
	g, err := s.group(ctx, scope, id, false)
	if err != nil {
		return MediaPricingView{}, err
	}
	view := MediaPricingView{Book: g.group, Models: []mm.Offer{}, Updated: g.updated, Errors: g.failures}
	if scope == "channel" {
		view.Book = g.channel
	}
	for _, key := range slices.Sorted(maps.Keys(g.models)) {
		view.Models = append(view.Models, g.offer(key))
	}
	return view, nil
}

func (s *MultimodalService) SavePrices(ctx context.Context, scope string, id int64, b mm.PriceBook) (mm.PriceBook, error) {
	return s.repo.SavePrices(ctx, scope, id, b)
}
