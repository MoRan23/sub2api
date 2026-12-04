package service

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/sharedflight"
)

const (
	openAIGroupAPIKeyCatalogWorkers    = 4
	openAIGroupAPIKeyCatalogMaxEntries = 128
	openAIGroupAPIKeyCatalogMaxBytes   = 64 << 20
)

type openAIGroupAPIKeyCatalogSource struct {
	result     pinnedOpenAIModelsResult
	validUntil time.Time
}

type openAIGroupAPIKeyCatalogEntry struct {
	sources    map[int64]openAIGroupAPIKeyCatalogSource
	results    []pinnedOpenAIModelsResult
	next       int
	generation uint64
	expiresAt  time.Time
	usedAt     time.Time
	bytes      int64
}

type openAIGroupAPIKeyCatalogProgress struct {
	next       int
	generation uint64
	usedAt     time.Time
}

// The cursor outlives the short aggregate freshness window. A slow early source
// must not make later accounts wait behind the same attempts on every request.
// Source bodies and account snapshots are immutable after publication.
type openAIGroupAPIKeyCatalog struct {
	mu       sync.Mutex
	entries  map[string]*openAIGroupAPIKeyCatalogEntry
	progress map[string]*openAIGroupAPIKeyCatalogProgress
	bytes    int64
	loads    sharedflight.Group[string, []pinnedOpenAIModelsResult]
}

// fetchGroupAPIKeyCodexModels discovers every potentially routable API-key source.
// The returned standard-list Body controls source membership; upstreamSourceBody
// remains the unmodified descriptor source for the group builder.
func (s *OpenAIGatewayService) fetchGroupAPIKeyCodexModels(ctx context.Context, group *Group, visible []Account, clientVersion, projectionVersion string) ([]pinnedOpenAIModelsResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	candidates := make([]Account, 0, len(visible))
	for i := range visible {
		if openAIGroupAPIKeyCatalogCandidate(group, &visible[i]) {
			candidates = append(candidates, visible[i])
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Priority != candidates[j].Priority {
			return candidates[i].Priority < candidates[j].Priority
		}
		return candidates[i].ID < candidates[j].ID
	})
	if projectionVersion == "" {
		body, err := json.Marshal(candidates)
		if err != nil {
			return nil, err
		}
		projectionVersion = codexModelsManifestBodyETag(body)
	}
	ids := make([]int64, len(candidates))
	for i := range candidates {
		ids[i] = candidates[i].ID
	}
	body, err := json.Marshal(struct {
		GroupID        int64
		Platform       string
		Allowlist      GroupModelAllowlist
		RoutingEnabled bool
		Routing        map[string][]int64
		ManifestConfig GroupCodexModelsManifestConfig
		CyberOverride  bool
		AccountIDs     []int64
		ClientVersion  string
		OS             string
	}{
		GroupID: group.ID, Platform: group.Platform, Allowlist: group.ModelAllowlist,
		RoutingEnabled: group.ModelRoutingEnabled, Routing: group.ModelRouting,
		ManifestConfig: group.CodexModelsManifestConfig, CyberOverride: group.DeepSeekCyberCatalogOverride,
		AccountIDs: ids, ClientVersion: strings.TrimSpace(clientVersion), OS: OpenAIRequestOSFromContext(ctx).Family,
	})
	if err != nil {
		return nil, err
	}
	progressKey := codexModelsManifestBodyETag(body)
	body, err = json.Marshal(struct {
		ProgressKey       string
		ProjectionVersion string
		Revision          uint64
	}{progressKey, projectionVersion, s.catalogStore().Revision()})
	if err != nil {
		return nil, err
	}
	key := codexModelsManifestBodyETag(body)
	return s.apiKeyCatalog.loadWithProgress(ctx, key, progressKey, candidates, codexModelsManifestRequestTimeout, func(fetchCtx context.Context, account *Account) (*OpenAIModelsResponse, error) {
		if _, projected := s.accountRepo.(CatalogAccountProjectionReader); projected {
			full, loadErr := s.accountRepo.GetByID(fetchCtx, account.ID)
			if loadErr != nil {
				return nil, loadErr
			}
			if full == nil || !containsInt64(full.GroupIDs, group.ID) {
				return nil, nil
			}
			*account = *full
		}
		account.PrepareSharedSnapshot()
		if !openAIGroupAPIKeyCatalogCandidate(group, account) {
			return nil, nil
		}
		fetchCtx = context.WithValue(fetchCtx, catalogSourceReadOnlyContextKey{}, true)
		response, fetchErr := s.fetchCodexModelsManifest(fetchCtx, account, clientVersion, "", true)
		if fetchErr != nil {
			return nil, fetchErr
		}
		return s.cachedPinnedOpenAIGroupSource(fetchCtx, group, account, response)
	})
}

func openAIGroupAPIKeyCatalogCandidate(group *Group, account *Account) bool {
	if group == nil || group.Platform != PlatformOpenAI || account == nil || !account.IsOpenAIApiKey() || !account.IsSchedulable() {
		return false
	}
	if !group.ModelAllowlistEnabled() {
		return true
	}
	for _, modelID := range group.ModelAllowlist.Models {
		// A wildcard can include models only discoverable from this source.
		if strings.Contains(modelID, "*") {
			return true
		}
		if !account.IsModelSupported(modelID) {
			continue
		}
		routed := group.GetRoutingAccountIDs(modelID)
		if len(routed) == 0 || containsInt64(routed, account.ID) {
			return true
		}
	}
	return false
}

func (c *openAIGroupAPIKeyCatalog) cached(key string, now time.Time) ([]pinnedOpenAIModelsResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if entry == nil || !now.Before(entry.expiresAt) {
		return nil, false
	}
	entry.usedAt = now
	return append([]pinnedOpenAIModelsResult(nil), entry.results...), true
}

func (c *openAIGroupAPIKeyCatalog) load(ctx context.Context, key string, candidates []Account, budget time.Duration, fetch func(context.Context, *Account) (*OpenAIModelsResponse, error)) ([]pinnedOpenAIModelsResult, error) {
	return c.loadWithProgress(ctx, key, key, candidates, budget, fetch)
}

func (c *openAIGroupAPIKeyCatalog) loadWithProgress(ctx context.Context, key, progressKey string, candidates []Account, budget time.Duration, fetch func(context.Context, *Account) (*OpenAIModelsResponse, error)) ([]pinnedOpenAIModelsResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	if cached, ok := c.cached(key, time.Now()); ok {
		return cached, nil
	}
	results, err := c.loads.Do(ctx, key, func(loadCtx context.Context) ([]pinnedOpenAIModelsResult, error) {
		if cached, ok := c.cached(key, time.Now()); ok {
			return cached, nil
		}
		c.mu.Lock()
		if c.entries == nil {
			c.entries = make(map[string]*openAIGroupAPIKeyCatalogEntry)
		}
		entry := c.entries[key]
		if entry == nil {
			entry = &openAIGroupAPIKeyCatalogEntry{}
			c.entries[key] = entry
		}
		entry.generation++
		generation := entry.generation
		if c.progress == nil {
			c.progress = make(map[string]*openAIGroupAPIKeyCatalogProgress)
		}
		progress := c.progress[progressKey]
		if progress == nil {
			progress = &openAIGroupAPIKeyCatalogProgress{}
			c.progress[progressKey] = progress
		}
		progress.generation++
		progressGeneration := progress.generation
		start := progress.next % len(candidates)
		sources := make(map[int64]openAIGroupAPIKeyCatalogSource, len(entry.sources))
		now := time.Now()
		progress.usedAt = now
		c.trimProgress(progressKey)
		for id, source := range entry.sources {
			if now.Before(source.validUntil) {
				sources[id] = source
			}
		}
		entry.usedAt = now
		c.mu.Unlock()

		phaseCtx, cancel := context.WithTimeout(loadCtx, budget)
		defer cancel()
		deadline, _ := phaseCtx.Deadline()
		phaseCtx = context.WithValue(phaseCtx, officialCatalogDeadlineContextKey{}, deadline)
		type outcome struct {
			attempted bool
			account   Account
			response  *OpenAIModelsResponse
			err       error
		}
		outcomes := make([]outcome, len(candidates))
		var workMu sync.Mutex
		claimed := 0
		var workers sync.WaitGroup
		for range min(openAIGroupAPIKeyCatalogWorkers, len(candidates)) {
			workers.Go(func() {
				for {
					workMu.Lock()
					if claimed == len(candidates) || phaseCtx.Err() != nil {
						workMu.Unlock()
						return
					}
					index := (start + claimed) % len(candidates)
					claimed++
					workMu.Unlock()
					account := candidates[index]
					response, fetchErr := fetch(phaseCtx, &account)
					outcomes[index] = outcome{attempted: true, account: account, response: response, err: fetchErr}
				}
			})
		}
		workers.Wait()

		now = time.Now()
		for i := range outcomes {
			result := &outcomes[i]
			if !result.attempted || result.err != nil {
				continue
			}
			if result.response == nil {
				delete(sources, candidates[i].ID)
				continue
			}
			observedAt := result.response.observedAt
			if observedAt.IsZero() {
				observedAt = now
			}
			sources[candidates[i].ID] = openAIGroupAPIKeyCatalogSource{
				result: pinnedOpenAIModelsResult{account: &result.account, response: result.response}, validUntil: observedAt.Add(openAIModelsCacheStaleTTL),
			}
		}
		results := make([]pinnedOpenAIModelsResult, 0, len(sources))
		expiresAt := now.Add(modelCatalogDefaultTTL)
		var size int64 = int64(len(key)) + 256
		for i := range candidates {
			source, ok := sources[candidates[i].ID]
			if !ok {
				continue
			}
			if !now.Before(source.validUntil) {
				delete(sources, candidates[i].ID)
				continue
			}
			results = append(results, source.result)
			if source.validUntil.Before(expiresAt) {
				expiresAt = source.validUntil
			}
			// Count both byte views conservatively even when their storage is shared.
			size += int64(len(source.result.response.Body)+len(source.result.response.upstreamSourceBody)) + 256
			size += catalogProjectionEstimatedBytes([]Account{*source.result.account})
		}
		advance := claimed
		if claimed == len(candidates) {
			// Stale reads can finish before their queued refreshes acquire a
			// network slot. Rotate the first wave even after a complete scan.
			advance = min(openAIGroupAPIKeyCatalogWorkers, len(candidates))
		}
		next := (start + advance) % len(candidates)
		c.mu.Lock()
		if c.progress[progressKey] == progress && progress.generation == progressGeneration {
			progress.next = next
			progress.usedAt = now
		}
		if c.entries[key] == entry && entry.generation == generation {
			c.bytes -= entry.bytes
			entry.sources = sources
			entry.results = results
			entry.next = next
			entry.bytes = size
			entry.usedAt = now
			if loadCtx.Err() == nil {
				entry.expiresAt = expiresAt
			}
			c.bytes += size
			c.trim(key)
		}
		c.mu.Unlock()
		if err := loadCtx.Err(); err != nil {
			return nil, err
		}
		return results, nil
	})
	return append([]pinnedOpenAIModelsResult(nil), results...), err
}

// trim runs under mu; an oversized aggregate keeps only its small continuation
// state. Its successfully fetched sources remain available in the raw cache.
func (c *openAIGroupAPIKeyCatalog) trim(current string) {
	for len(c.entries) > openAIGroupAPIKeyCatalogMaxEntries || c.bytes > openAIGroupAPIKeyCatalogMaxBytes {
		oldest := ""
		for key, entry := range c.entries {
			if key == current {
				continue
			}
			if oldest == "" || entry.usedAt.Before(c.entries[oldest].usedAt) {
				oldest = key
			}
		}
		if oldest == "" {
			entry := c.entries[current]
			c.bytes -= entry.bytes
			entry.sources, entry.results = nil, nil
			entry.expiresAt = time.Time{}
			entry.bytes = int64(len(current)) + 256
			c.bytes += entry.bytes
			return
		}
		c.bytes -= c.entries[oldest].bytes
		delete(c.entries, oldest)
	}
}

// Progress excludes source revisions: a metadata sync or LastUsedAt update may
// invalidate the raw result without sending discovery back to the first account.
func (c *openAIGroupAPIKeyCatalog) trimProgress(current string) {
	for len(c.progress) > openAIGroupAPIKeyCatalogMaxEntries {
		oldest := ""
		for key, progress := range c.progress {
			if key == current {
				continue
			}
			if oldest == "" || progress.usedAt.Before(c.progress[oldest].usedAt) {
				oldest = key
			}
		}
		delete(c.progress, oldest)
	}
}
