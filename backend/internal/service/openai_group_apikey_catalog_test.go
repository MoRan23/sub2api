package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type groupAPIKeyCatalogTestRepo struct {
	AccountRepository
	accounts map[int64]Account
	gets     atomic.Int32
}

func (r *groupAPIKeyCatalogTestRepo) GetByID(ctx context.Context, id int64) (*Account, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.gets.Add(1)
	account, ok := r.accounts[id]
	if !ok {
		return nil, ErrAccountNotFound
	}
	return &account, nil
}

func (r *groupAPIKeyCatalogTestRepo) ListCatalogAccountProjections(context.Context, int64) ([]Account, error) {
	return nil, nil
}

func groupAPIKeyCatalogTestAccounts(ids ...int64) ([]Account, *groupAPIKeyCatalogTestRepo) {
	visible := make([]Account, 0, len(ids))
	repo := &groupAPIKeyCatalogTestRepo{accounts: make(map[int64]Account, len(ids))}
	for _, id := range ids {
		account := groupCatalogAccount(id, nil)
		account.GroupIDs = []int64{1, 2}
		account.Concurrency = 8
		account.Credentials["api_key"] = fmt.Sprintf("sk-source-%d", id)
		account.Credentials["base_url"] = fmt.Sprintf("https://source-%d.example", id)
		repo.accounts[id] = account
		projection := account
		projection.Credentials = nil
		visible = append(visible, projection)
	}
	return visible, repo
}

func groupAPIKeyCatalogTestResponse(id int64) *http.Response {
	body := fmt.Sprintf(`{"models":[{"slug":"custom-%d","display_name":"Source %d","supports_search_tool":false,"unknown":{"precise":9007199254740993,"null":null},"model_messages":{"instructions_template":"  preserve whitespace  ","tools":{"future_field":[true,null]}}}],"provider_extension":{"source":%d}}`, id, id, id)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Etag": []string{fmt.Sprintf(`"source-%d"`, id)}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func groupAPIKeyCatalogResultIDs(results []pinnedOpenAIModelsResult) []int64 {
	ids := make([]int64, len(results))
	for i, result := range results {
		ids[i] = result.account.ID
	}
	return ids
}

func TestGroupAPIKeyCatalogFetchesAllSourcesWithFourWorkers(t *testing.T) {
	visible, repo := groupAPIKeyCatalogTestAccounts(7, 6, 5, 4, 3, 2, 1)
	for i := range visible {
		priority := 20
		if visible[i].ID == 5 {
			priority = 0
		}
		if visible[i].ID == 2 || visible[i].ID == 4 || visible[i].ID == 7 {
			priority = 10
		}
		visible[i].Priority = priority
		account := repo.accounts[visible[i].ID]
		account.Priority = priority
		repo.accounts[account.ID] = account
	}
	var calls, active, maximum atomic.Int32
	started := make(chan int64, len(visible))
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		calls.Add(1)
		current := active.Add(1)
		defer active.Add(-1)
		for old := maximum.Load(); current > old; old = maximum.Load() {
			if maximum.CompareAndSwap(old, current) {
				break
			}
		}
		started <- id
		select {
		case <-release:
			return groupAPIKeyCatalogTestResponse(id), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}})
	svc.accountRepo = repo
	type outcome struct {
		results []pinnedOpenAIModelsResult
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		results, err := svc.fetchGroupAPIKeyCodexModels(context.Background(), &Group{ID: 1, Platform: PlatformOpenAI}, visible, "0.144.0", "projection-1")
		done <- outcome{results: results, err: err}
	}()
	for range 4 {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("four source requests did not start")
		}
	}
	select {
	case <-started:
		t.Fatal("a fifth source started while all four workers were blocked")
	case <-time.After(20 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case result := <-done:
		require.NoError(t, result.err)
		require.Equal(t, []int64{5, 2, 4, 7, 1, 3, 6}, groupAPIKeyCatalogResultIDs(result.results))
		for _, source := range result.results {
			expected := groupAPIKeyCatalogTestResponse(source.account.ID)
			body, err := io.ReadAll(expected.Body)
			require.NoError(t, err)
			require.Equal(t, body, source.response.upstreamSourceBody)
			require.Contains(t, string(source.response.Body), fmt.Sprintf(`"id":"custom-%d"`, source.account.ID))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("remaining sources were not fetched after workers became available")
	}
	require.EqualValues(t, 7, calls.Load())
	require.EqualValues(t, 4, maximum.Load())
}

func TestGroupAPIKeyCatalogHotCacheSkipsHydrationAndSeparatesScope(t *testing.T) {
	visible, repo := groupAPIKeyCatalogTestAccounts(1)
	var calls atomic.Int32
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		calls.Add(1)
		return groupAPIKeyCatalogTestResponse(id), nil
	}})
	svc.accountRepo = repo
	fetch := func(groupID int64, version, os, projectionVersion string) {
		t.Helper()
		ctx := ContextWithOpenAIRequestOS(context.Background(), OpenAIRequestOS{Family: os, Captured: true})
		results, err := svc.fetchGroupAPIKeyCodexModels(ctx, &Group{ID: groupID, Platform: PlatformOpenAI}, visible, version, projectionVersion)
		require.NoError(t, err)
		require.Equal(t, []int64{1}, groupAPIKeyCatalogResultIDs(results))
	}
	fetch(1, "0.144.0", "windows", "projection-1")
	require.EqualValues(t, 1, repo.gets.Load())
	fetch(1, "0.144.0", "windows", "projection-1")
	require.EqualValues(t, 1, repo.gets.Load(), "hot aggregate must not hydrate again")
	fetch(2, "0.144.0", "windows", "projection-1")
	require.EqualValues(t, 2, repo.gets.Load(), "group membership has a separate aggregate")
	fetch(1, "0.145.0", "windows", "projection-1")
	require.EqualValues(t, 3, repo.gets.Load(), "client versions have separate aggregates")
	fetch(1, "0.144.0", "linux", "projection-1")
	require.EqualValues(t, 4, repo.gets.Load(), "captured OS has a separate aggregate")
	fetch(1, "0.144.0", "windows", "projection-2")
	require.EqualValues(t, 5, repo.gets.Load(), "projection changes invalidate the aggregate identity")
	require.EqualValues(t, 2, calls.Load(), "source cache is reused across group, OS and projection scopes")
}

func TestGroupAPIKeyCatalogPartialFailureKeepsSuccessfulSourcesInOrder(t *testing.T) {
	visible, repo := groupAPIKeyCatalogTestAccounts(3, 2, 1)
	var calls atomic.Int32
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		calls.Add(1)
		if id == 2 {
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"temporarily unavailable"}`))}, nil
		}
		return groupAPIKeyCatalogTestResponse(id), nil
	}})
	svc.accountRepo = repo
	results, err := svc.fetchGroupAPIKeyCodexModels(context.Background(), &Group{ID: 1, Platform: PlatformOpenAI}, visible, "0.144.0", "projection-1")
	require.NoError(t, err)
	require.Equal(t, []int64{1, 3}, groupAPIKeyCatalogResultIDs(results))
	require.EqualValues(t, 4, calls.Load(), "one failing source must try both endpoints without stopping discovery of the others")
}

func TestGroupAPIKeyCatalogCanceledCallerKeepsCompletedSourceCache(t *testing.T) {
	visible, repo := groupAPIKeyCatalogTestAccounts(1, 2, 3)
	var firstSourceCalls atomic.Int32
	blocked := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		if id == 1 {
			firstSourceCalls.Add(1)
			return groupAPIKeyCatalogTestResponse(id), nil
		}
		select {
		case blocked <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return groupAPIKeyCatalogTestResponse(id), nil
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}})
	svc.accountRepo = repo
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		_, err := svc.fetchGroupAPIKeyCodexModels(ctx, &Group{ID: 1, Platform: PlatformOpenAI}, visible, "0.144.0", "projection-1")
		done <- err
	}()
	for range 2 {
		select {
		case <-blocked:
		case <-time.After(2 * time.Second):
			t.Fatal("pending sources did not start")
		}
	}
	require.Eventually(t, func() bool {
		svc.openAIModelsCache.mu.Lock()
		defer svc.openAIModelsCache.mu.Unlock()
		return len(svc.openAIModelsCache.entries) == 1
	}, time.Second, time.Millisecond, "first source must be cached before cancellation")
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("canceled caller did not return promptly")
	}
	releaseOnce.Do(func() { close(release) })
	results, err := svc.fetchGroupAPIKeyCodexModels(context.Background(), &Group{ID: 1, Platform: PlatformOpenAI}, visible, "0.144.0", "projection-1")
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2, 3}, groupAPIKeyCatalogResultIDs(results))
	require.EqualValues(t, 1, firstSourceCalls.Load(), "canceling an aggregate caller must not clear a completed source")
}

func TestGroupAPIKeyCatalogContinuesPastTimedOutFirstWave(t *testing.T) {
	candidates, _ := groupAPIKeyCatalogTestAccounts(1, 2, 3, 4, 5, 6, 7)
	var cache openAIGroupAPIKeyCatalog
	var calls atomic.Int32
	fetch := func(ctx context.Context, account *Account) (*OpenAIModelsResponse, error) {
		calls.Add(1)
		if account.ID <= 4 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return &OpenAIModelsResponse{Body: []byte(fmt.Sprintf(`{"models":[{"slug":"custom-%d"}]}`, account.ID))}, nil
	}
	results, err := cache.load(context.Background(), "continuation", candidates, 40*time.Millisecond, fetch)
	require.NoError(t, err)
	require.Empty(t, results)
	require.EqualValues(t, 4, calls.Load())
	cache.mu.Lock()
	entry := cache.entries["continuation"]
	next := entry.next
	entry.expiresAt = time.Time{}
	cache.mu.Unlock()
	require.Equal(t, 4, next, "the next phase must resume after the timed-out first wave")

	results, err = cache.load(context.Background(), "continuation", candidates, 40*time.Millisecond, fetch)
	require.NoError(t, err)
	require.Equal(t, []int64{5, 6, 7}, groupAPIKeyCatalogResultIDs(results), "later sources must be reached even while the first four remain unavailable")
}

func TestGroupAPIKeyCatalogRefreshKeepsFailureAndRemovesRevokedSource(t *testing.T) {
	candidates, _ := groupAPIKeyCatalogTestAccounts(1, 2, 3)
	var cache openAIGroupAPIKeyCatalog
	initial := func(_ context.Context, account *Account) (*OpenAIModelsResponse, error) {
		return &OpenAIModelsResponse{Body: []byte(fmt.Sprintf(`{"models":[{"slug":"custom-%d","generation":"old"}]}`, account.ID))}, nil
	}
	results, err := cache.load(context.Background(), "retention", candidates, time.Second, initial)
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2, 3}, groupAPIKeyCatalogResultIDs(results))
	previous := string(results[0].response.Body)
	cache.mu.Lock()
	cache.entries["retention"].expiresAt = time.Time{}
	cache.mu.Unlock()

	results, err = cache.load(context.Background(), "retention", candidates, time.Second, func(_ context.Context, account *Account) (*OpenAIModelsResponse, error) {
		if account.ID == 1 {
			return nil, fmt.Errorf("source temporarily unavailable")
		}
		if account.ID == 2 {
			return nil, nil
		}
		return &OpenAIModelsResponse{Body: []byte(`{"models":[{"slug":"custom-3","generation":"new"}]}`)}, nil
	})
	require.NoError(t, err)
	require.Equal(t, []int64{1, 3}, groupAPIKeyCatalogResultIDs(results))
	require.Equal(t, previous, string(results[0].response.Body), "a fetch failure keeps an unexpired successful source")
	require.Contains(t, string(results[1].response.Body), `"generation":"new"`)
}

func TestGroupAPIKeyCatalogProgressSurvivesAggregateVersionChange(t *testing.T) {
	t.Run("continues after a projection or revision change", func(t *testing.T) {
		candidates, _ := groupAPIKeyCatalogTestAccounts(1, 2, 3, 4, 5, 6, 7)
		var cache openAIGroupAPIKeyCatalog
		fetch := func(ctx context.Context, account *Account) (*OpenAIModelsResponse, error) {
			if account.ID <= 4 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &OpenAIModelsResponse{Body: []byte(fmt.Sprintf(`{"models":[{"slug":"custom-%d"}]}`, account.ID))}, nil
		}
		results, err := cache.loadWithProgress(context.Background(), "aggregate-v1", "stable-candidates", candidates, 40*time.Millisecond, fetch)
		require.NoError(t, err)
		require.Empty(t, results)
		cache.mu.Lock()
		next := cache.progress["stable-candidates"].next
		cache.mu.Unlock()
		require.Equal(t, 4, next)

		results, err = cache.loadWithProgress(context.Background(), "aggregate-v2", "stable-candidates", candidates, 40*time.Millisecond, fetch)
		require.NoError(t, err)
		require.Equal(t, []int64{5, 6, 7}, groupAPIKeyCatalogResultIDs(results), "the new aggregate identity must retain progress past the blocked first wave")
	})

	t.Run("shares progress without sharing old response bytes", func(t *testing.T) {
		candidates, _ := groupAPIKeyCatalogTestAccounts(1, 2)
		var cache openAIGroupAPIKeyCatalog
		results, err := cache.loadWithProgress(context.Background(), "aggregate-v1", "stable-candidates", candidates, time.Second, func(_ context.Context, account *Account) (*OpenAIModelsResponse, error) {
			body := []byte(fmt.Sprintf(`{"models":[{"slug":"custom-%d","generation":"old"}]}`, account.ID))
			return &OpenAIModelsResponse{Body: body, upstreamSourceBody: body}, nil
		})
		require.NoError(t, err)
		require.Len(t, results, 2)

		results, err = cache.loadWithProgress(context.Background(), "aggregate-v2", "stable-candidates", candidates, time.Second, func(context.Context, *Account) (*OpenAIModelsResponse, error) {
			return nil, fmt.Errorf("new source revision unavailable")
		})
		require.NoError(t, err)
		require.Empty(t, results, "a new aggregate identity must not inherit old descriptors through its progress key")
	})
}

func TestGroupAPIKeyCatalogHydratedAccountsArePrepared(t *testing.T) {
	visible, repo := groupAPIKeyCatalogTestAccounts(1)
	account := repo.accounts[1]
	account.Credentials["model_mapping"] = map[string]any{"custom-1": "custom-1", "other": "other"}
	repo.accounts[1] = account
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		return groupAPIKeyCatalogTestResponse(id), nil
	}})
	svc.accountRepo = repo
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"custom-1"}}}
	results, err := svc.fetchGroupAPIKeyCodexModels(context.Background(), group, visible, "0.144.0", "prepared")
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.True(t, results[0].account.SharedSnapshotCurrent(), "full accounts must have immutable prepared mappings before catalog projection and publication")
	require.Equal(t, map[string]string{"custom-1": "custom-1", "other": "other"}, results[0].account.GetModelMapping())
	original := repo.accounts[1]
	require.False(t, original.SharedSnapshotCurrent(), "preparation belongs to the worker's account copy")
}

func TestGroupAPIKeyCatalogStaleScanRotatesNetworkRefreshFirstWave(t *testing.T) {
	_, repo := groupAPIKeyCatalogTestAccounts(1, 2, 3, 4, 5, 6, 7, 8)
	accounts := make([]Account, 0, 8)
	for id := int64(1); id <= 8; id++ {
		accounts = append(accounts, repo.accounts[id])
	}
	var phase, slowStarted, healthyStarted atomic.Int32
	slowWave := make(chan struct{})
	healthyWave := make(chan struct{})
	releaseSlow := make(chan struct{})
	var releaseSlowOnce sync.Once
	t.Cleanup(func() { releaseSlowOnce.Do(func() { close(releaseSlow) }) })
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		currentPhase := phase.Load()
		if currentPhase > 0 && id <= 4 {
			if currentPhase == 1 && slowStarted.Add(1) == 4 {
				close(slowWave)
			}
			<-req.Context().Done()
			if currentPhase == 1 {
				<-releaseSlow
			}
			return nil, req.Context().Err()
		}
		generation := "old"
		if currentPhase > 0 {
			generation = "new"
			if healthyStarted.Add(1) == 4 {
				close(healthyWave)
			}
		}
		body := fmt.Sprintf(`{"models":[{"slug":"custom-%d","raw_generation":"%s"}]}`, id, generation)
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}})
	keys := make([]string, len(accounts))
	for i := range accounts {
		response, err := svc.fetchCodexModelsManifest(context.Background(), &accounts[i], "0.144.0", "", true)
		require.NoError(t, err)
		keys[i] = response.sourceIdentity
	}
	svc.openAIModelsCache.mu.Lock()
	for key, entry := range svc.openAIModelsCache.entries {
		entry.expiresAt = time.Now().Add(-time.Second)
		svc.openAIModelsCache.entries[key] = entry
	}
	svc.openAIModelsCache.mu.Unlock()

	fetch := func(ctx context.Context, account *Account) (*OpenAIModelsResponse, error) {
		response, err := svc.fetchCodexModelsManifest(ctx, account, "0.144.0", "", true)
		var started <-chan struct{}
		if phase.Load() == 1 && account.ID <= 4 {
			started = slowWave
		}
		if phase.Load() == 2 && account.ID > 4 {
			started = healthyWave
		}
		if started != nil {
			select {
			case <-started:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return response, err
	}
	waitForRefreshes := func(sourceKeys []string) {
		t.Helper()
		for _, key := range sourceKeys {
			// Joining completed keys is a no-op; in-flight keys retain the real
			// deadline and let the test wait for every detached gate waiter.
			done := svc.openAIModelsCache.refresh.DoChan(key, func() (any, error) { return nil, nil })
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("detached source refresh did not finish within its phase budget")
			}
		}
	}
	phase.Store(1)
	results, err := svc.apiKeyCatalog.load(context.Background(), "stale-rotation", accounts, 250*time.Millisecond, fetch)
	require.NoError(t, err)
	require.Len(t, results, 8, "every stale source returns immediately even while its refresh is queued")
	waitForRefreshes(keys[4:])
	releaseSlowOnce.Do(func() { close(releaseSlow) })
	waitForRefreshes(keys)
	require.EqualValues(t, 4, slowStarted.Load())
	require.Zero(t, healthyStarted.Load(), "the slow first wave consumed the initial network budget")

	svc.apiKeyCatalog.mu.Lock()
	next := svc.apiKeyCatalog.entries["stale-rotation"].next
	svc.apiKeyCatalog.entries["stale-rotation"].expiresAt = time.Time{}
	svc.apiKeyCatalog.mu.Unlock()
	require.Equal(t, 4, next, "a complete stale scan must rotate rather than reset to its original start")
	phase.Store(2)
	results, err = svc.apiKeyCatalog.load(context.Background(), "stale-rotation", accounts, 250*time.Millisecond, fetch)
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2, 3, 4, 5, 6, 7, 8}, groupAPIKeyCatalogResultIDs(results), "refresh order must not change descriptor precedence")
	waitForRefreshes(keys)
	require.EqualValues(t, 4, healthyStarted.Load(), "the healthy tail must receive network slots on the next phase")
	for _, key := range keys[4:] {
		response, state := svc.openAIModelsCache.get(key, time.Now())
		require.Equal(t, openAIModelsCacheFresh, state)
		require.Contains(t, string(response.upstreamSourceBody), `"raw_generation":"new"`)
	}
}

func TestGroupAPIKeyCatalogRevalidatedSourceUpdatesCachedProjectionObservation(t *testing.T) {
	now := time.Now()
	originalObservation := now.Add(-10 * time.Minute)
	account := newCodexModelsAPIKeyTestAccount("https://provider.example")
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	request := openAIModelsRequest{
		url: "https://provider.example/v1/models?client_version=0.144.0", accountID: account.ID,
		credentialAccountID: account.ID, credentialAccount: account, useAPIKeyUpstream: true,
	}
	key := buildOpenAIModelsCacheKey(request)
	const body = `{"models":[{"slug":"custom-model","unknown":{"exact":9007199254740993},"base_instructions":"  retain raw  "}]}`
	source := &OpenAIModelsResponse{
		Body: []byte(body), upstreamSourceBody: []byte(body), ETag: `"unchanged"`, upstreamETag: `"unchanged"`,
		observedAt: originalObservation, sourceIdentity: key, sourceContentVersion: codexModelsManifestBodyETag([]byte(body)),
	}
	svc := &OpenAIGatewayService{}
	svc.openAIModelsCache.set(key, source, now.Add(-2*time.Minute), request)
	originalProjection, err := svc.cachedPinnedOpenAIGroupSource(context.Background(), group, account, source)
	require.NoError(t, err)
	require.Equal(t, originalObservation, originalProjection.observedAt)
	require.NotEmpty(t, originalProjection.Body)

	refreshStarted := time.Now()
	refreshed := <-svc.refreshCachedOpenAIModels(key, request, func(_ context.Context, etag string) (*OpenAIModelsResponse, error) {
		if etag != `"unchanged"` {
			return nil, fmt.Errorf("conditional request lost its source ETag: %q", etag)
		}
		return &OpenAIModelsResponse{NotModified: true}, nil
	})
	require.NoError(t, refreshed.Err)
	manifest, ok := refreshed.Val.(*OpenAIModelsResponse)
	require.True(t, ok)
	require.False(t, manifest.observedAt.Before(refreshStarted))
	require.Equal(t, body, string(manifest.upstreamSourceBody))

	results, err := svc.apiKeyCatalog.load(context.Background(), "revalidated-source", []Account{*account}, time.Second, func(ctx context.Context, candidate *Account) (*OpenAIModelsResponse, error) {
		current, fetchErr := svc.fetchCachedOpenAIModels(ctx, request, func(context.Context, string) (*OpenAIModelsResponse, error) {
			return nil, fmt.Errorf("a revalidated fresh source must not be fetched again")
		}, "")
		if fetchErr != nil {
			return nil, fetchErr
		}
		return svc.cachedPinnedOpenAIGroupSource(ctx, group, candidate, current)
	})
	require.NoError(t, err)
	require.Len(t, results, 1, "a cached projection must carry the new observation after the original five-minute window has expired")
	require.Equal(t, manifest.observedAt, results[0].response.observedAt)
	require.Equal(t, body, string(results[0].response.upstreamSourceBody))
	require.Same(t, &originalProjection.Body[0], &results[0].response.Body[0], "unchanged content must reuse the existing projection body")
	require.Equal(t, originalObservation, originalProjection.observedAt, "updating the returned observation must not mutate an earlier view")
	svc.apiKeyCatalog.mu.Lock()
	retainedUntil := svc.apiKeyCatalog.entries["revalidated-source"].sources[account.ID].validUntil
	svc.apiKeyCatalog.mu.Unlock()
	require.Equal(t, manifest.observedAt.Add(openAIModelsCacheStaleTTL), retainedUntil)
}

func TestGroupAPIKeyCatalogReadsAndFailuresDoNotExtendSourceValidity(t *testing.T) {
	observedAt := time.Now().Add(-30 * time.Second)
	validUntil := observedAt.Add(openAIModelsCacheStaleTTL)
	account := newCodexModelsAPIKeyTestAccount("https://provider.example")
	request := openAIModelsRequest{
		url: "https://provider.example/v1/models?client_version=0.144.0", accountID: account.ID,
		credentialAccountID: account.ID, credentialAccount: account, useAPIKeyUpstream: true,
	}
	key := buildOpenAIModelsCacheKey(request)
	const body = `{"models":[{"slug":"custom-model","generation":"retained"}]}`
	source := &OpenAIModelsResponse{Body: []byte(body), upstreamSourceBody: []byte(body), observedAt: observedAt}
	svc := &OpenAIGatewayService{}
	svc.openAIModelsCache.set(key, source, observedAt, request)
	var upstreamCalls atomic.Int32
	fail := func(context.Context, string) (*OpenAIModelsResponse, error) {
		upstreamCalls.Add(1)
		return nil, fmt.Errorf("source unavailable")
	}
	read := func(ctx context.Context, _ *Account) (*OpenAIModelsResponse, error) {
		return svc.fetchCachedOpenAIModels(ctx, request, fail, "")
	}
	for range 2 {
		manifest, err := read(context.Background(), account)
		require.NoError(t, err)
		require.Equal(t, observedAt, manifest.observedAt)
	}
	require.Zero(t, upstreamCalls.Load(), "ordinary fresh reads do not revalidate the source")
	results, err := svc.apiKeyCatalog.load(context.Background(), "fixed-validity", []Account{*account}, time.Second, read)
	require.NoError(t, err)
	require.Len(t, results, 1)

	svc.openAIModelsCache.mu.Lock()
	sourceEntry := svc.openAIModelsCache.entries[key]
	sourceEntry.expiresAt = time.Now().Add(-time.Second)
	svc.openAIModelsCache.entries[key] = sourceEntry
	svc.openAIModelsCache.mu.Unlock()
	svc.apiKeyCatalog.mu.Lock()
	svc.apiKeyCatalog.entries["fixed-validity"].expiresAt = time.Time{}
	svc.apiKeyCatalog.mu.Unlock()
	refreshFailure := func(context.Context, *Account) (*OpenAIModelsResponse, error) {
		result := <-svc.refreshCachedOpenAIModels(key, request, fail)
		return nil, result.Err
	}
	results, err = svc.apiKeyCatalog.load(context.Background(), "fixed-validity", []Account{*account}, time.Second, refreshFailure)
	require.NoError(t, err)
	require.Len(t, results, 1, "failed refresh retains a source only until its existing observation deadline")
	require.Equal(t, observedAt, results[0].response.observedAt)
	svc.apiKeyCatalog.mu.Lock()
	entry := svc.apiKeyCatalog.entries["fixed-validity"]
	retained := entry.sources[account.ID]
	retainedUntil := retained.validUntil
	retained.validUntil = time.Now().Add(-time.Second)
	entry.sources[account.ID] = retained
	entry.expiresAt = time.Time{}
	svc.apiKeyCatalog.mu.Unlock()
	require.Equal(t, validUntil, retainedUntil, "retention must use the fixed observation deadline rather than the read or failure time")
	svc.openAIModelsCache.mu.Lock()
	cachedObservation := svc.openAIModelsCache.entries[key].manifest.observedAt
	svc.openAIModelsCache.mu.Unlock()
	require.Equal(t, observedAt, cachedObservation)

	results, err = svc.apiKeyCatalog.load(context.Background(), "fixed-validity", []Account{*account}, time.Second, refreshFailure)
	require.NoError(t, err)
	require.Empty(t, results, "a further failure must discard the source after its fixed validity expires")
	require.EqualValues(t, 2, upstreamCalls.Load())
}
