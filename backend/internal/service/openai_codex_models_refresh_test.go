//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAPIKeyCatalogStaleRefreshesShareFourNetworkSlots(t *testing.T) {
	s := &OpenAIGatewayService{}
	account := newCodexModelsAPIKeyTestAccount("https://provider.example")
	started := make(chan struct{}, 12)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var active, peak, completed atomic.Int32
	fetch := func(ctx context.Context, _ string) (*OpenAIModelsResponse, error) {
		current := active.Add(1)
		defer active.Add(-1)
		for previous := peak.Load(); current > previous; previous = peak.Load() {
			if peak.CompareAndSwap(previous, current) {
				break
			}
		}
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		completed.Add(1)
		return &OpenAIModelsResponse{Body: []byte(`{"models":[]}`)}, nil
	}
	for i := range 12 {
		request := openAIModelsRequest{
			url:       fmt.Sprintf("https://provider.example/v1/models?client_version=%d", i),
			accountID: account.ID, credentialAccountID: account.ID, credentialAccount: account,
			useAPIKeyUpstream: true,
		}
		key := buildOpenAIModelsCacheKey(request)
		s.openAIModelsCache.set(key, &OpenAIModelsResponse{Body: []byte(`{"models":[]}`)}, time.Now().Add(-2*time.Minute), request)
		_, err := s.fetchCachedOpenAIModels(context.Background(), request, fetch, "")
		require.NoError(t, err, "stale reads must return without waiting for the refresh gate")
	}
	for range 4 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("four source refreshes did not start")
		}
	}
	select {
	case <-started:
		t.Fatal("more than four background source refreshes started")
	case <-time.After(20 * time.Millisecond):
	}
	for range 12 {
		release <- struct{}{}
	}
	require.Eventually(t, func() bool { return completed.Load() == 12 }, time.Second, time.Millisecond)
	require.Equal(t, int32(4), peak.Load())
}

func TestAPIKeyCatalogRefreshGateHonorsDeadlineAndReleasesSlots(t *testing.T) {
	s := &OpenAIGatewayService{}
	slots := s.openAIModelsCache.apiKeyRefreshSlots()
	for range 4 {
		slots <- struct{}{}
	}
	var calls atomic.Int32
	fetch := func(context.Context, string) (*OpenAIModelsResponse, error) {
		calls.Add(1)
		return nil, errors.New("upstream failure")
	}
	request := openAIModelsRequest{useAPIKeyUpstream: true, refreshDeadline: time.Now().Add(20 * time.Millisecond)}
	result := <-s.refreshCachedOpenAIModels("queued", request, fetch)
	require.ErrorIs(t, result.Err, context.DeadlineExceeded)
	require.Zero(t, calls.Load())
	for range 4 {
		<-slots
	}
	request.refreshDeadline = time.Time{}
	result = <-s.refreshCachedOpenAIModels("failed", request, fetch)
	require.EqualError(t, result.Err, "upstream failure")
	require.Empty(t, slots, "failed upstream refresh must release its network slot")
}

func TestExpireAPIKeyCodexSourcesKeepsRawAndOtherAccountsFresh(t *testing.T) {
	cache := &openAIModelsCache{}
	now := time.Now()
	manifest := &OpenAIModelsResponse{Body: []byte(`{"models":[]}`), upstreamSourceBody: []byte(`{"models":[],"custom":null}`)}
	requests := map[string]openAIModelsRequest{
		"codex":    {accountID: 1, credentialAccountID: 1, useAPIKeyUpstream: true, headers: http.Header{"Version": {"v1"}}},
		"child":    {accountID: 2, credentialAccountID: 1, useAPIKeyUpstream: true, headers: http.Header{"Version": {"v2"}}},
		"standard": {accountID: 1, credentialAccountID: 1, useAPIKeyUpstream: true, standardModelsList: true},
		"other":    {accountID: 3, credentialAccountID: 3, useAPIKeyUpstream: true},
		"oauth":    {accountID: 1, credentialAccountID: 1},
	}
	for key, request := range requests {
		cache.set(key, manifest, now, request)
	}
	cache.expireAPIKeyCodexSources(1, now)
	for _, key := range []string{"codex", "child"} {
		got, state := cache.get(key, now)
		require.Equal(t, openAIModelsCacheStale, state)
		require.Same(t, manifest, got)
		require.Equal(t, now.Add(openAIModelsCacheStaleTTL), cache.entries[key].staleUntil)
	}
	for _, key := range []string{"standard", "other", "oauth"} {
		_, state := cache.get(key, now)
		require.Equal(t, openAIModelsCacheFresh, state, key)
	}
}

func TestRefreshAPIKeyCodexModelsSourceWaitsForVersionedResource(t *testing.T) {
	var calls atomic.Int32
	upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		if req.URL.Path != "/codex/models" || req.URL.Query().Get("client_version") == "" {
			return nil, errors.New("expected versioned Codex catalog request")
		}
		body := fmt.Sprintf(`{"models":[{"slug":"custom-model","base_instructions":"source-%d","extension":null}]}`, calls.Add(1))
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	}}
	s := newCodexModelsAPIKeyTestService(upstream)
	account := newCodexModelsAPIKeyTestAccount("https://provider.example")
	_, err := s.fetchCodexModelsManifest(context.Background(), account, "another-version", "", true)
	require.NoError(t, err)
	_, err = s.fetchCodexModelsManifest(context.Background(), account, openAICodexProbeVersion, "", true)
	require.NoError(t, err)
	before := s.catalogStore().Revision()
	require.NoError(t, s.RefreshAPIKeyCodexModelsSource(context.Background(), account))
	require.Equal(t, int32(3), calls.Load(), "sync must wait for a fresh HTTP response despite an existing fresh/stale cache")
	require.Greater(t, s.catalogStore().Revision(), before)
	for key, entry := range s.openAIModelsCache.entries {
		manifest, state := s.openAIModelsCache.get(key, time.Now())
		if entry.source.clientVersion == openAICodexProbeVersion {
			require.Equal(t, openAIModelsCacheFresh, state)
			require.Contains(t, string(manifest.upstreamSourceBody), `"base_instructions":"source-3"`)
			continue
		}
		require.Equal(t, openAIModelsCacheStale, state)
		require.Contains(t, string(manifest.upstreamSourceBody), `"base_instructions":"source-1"`)
	}
	account.ID = 0
	require.NoError(t, s.RefreshAPIKeyCodexModelsSource(context.Background(), account))
	require.Equal(t, int32(3), calls.Load(), "unsaved preview accounts must not populate the shared catalog cache")
}

func TestRefreshAPIKeyCodexModelsSourceFailureRetainsRawCache(t *testing.T) {
	var calls atomic.Int32
	upstream := &codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		if calls.Add(1) > 1 {
			return &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"unavailable"}`))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"custom","base_instructions":"keep original"}]}`))}, nil
	}}
	s := newCodexModelsAPIKeyTestService(upstream)
	account := newCodexModelsAPIKeyTestAccount("https://provider.example")
	_, err := s.fetchCodexModelsManifest(context.Background(), account, openAICodexProbeVersion, "", true)
	require.NoError(t, err)
	require.Error(t, s.RefreshAPIKeyCodexModelsSource(context.Background(), account))
	require.Len(t, s.openAIModelsCache.entries, 1)
	for key := range s.openAIModelsCache.entries {
		manifest, state := s.openAIModelsCache.get(key, time.Now())
		require.Equal(t, openAIModelsCacheStale, state)
		require.Contains(t, string(manifest.upstreamSourceBody), "keep original")
	}
}

func TestSyncUpstreamModelCatalogRefreshesFullCodexSource(t *testing.T) {
	for _, refreshFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("refresh_failure_%t", refreshFails), func(t *testing.T) {
			var standardCalls, codexCalls atomic.Int32
			upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				body := `{"models":[{"slug":"custom-model","default_reasoning_level":"high","supported_reasoning_levels":[{"effort":"high"}],"input_modalities":["text"],"context_window":1048576}]}`
				if req.URL.Query().Get("client_version") != "" {
					codexCalls.Add(1)
					if refreshFails {
						return &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":"catalog unavailable"}`))}, nil
					}
					body = `{"models":[{"slug":"custom-model","base_instructions":"complete upstream instructions","extra":{"preserved":null}}]}`
				}
				if req.URL.RawQuery == "" {
					standardCalls.Add(1)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			}}
			gateway := newCodexModelsAPIKeyTestService(upstream)
			repo := &upstreamModelMetadataRepoStub{}
			s := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig(), openAIGatewayService: gateway}
			account := newCodexModelsAPIKeyTestAccount("https://provider.example")
			catalog, err := s.SyncUpstreamModelCatalog(context.Background(), account)
			require.NoError(t, err)
			require.Equal(t, []string{"custom-model"}, catalog.Models)
			require.Equal(t, int32(1), standardCalls.Load())
			require.Equal(t, int32(1), codexCalls.Load())
			require.Contains(t, repo.updates, UpstreamModelMetadataExtraKey)
			if refreshFails {
				require.Len(t, catalog.Warnings, 1)
				require.Equal(t, UpstreamCodexCatalogRefreshFailedCode, catalog.Warnings[0].Code)
				return
			}
			require.Empty(t, catalog.Warnings)
			require.Len(t, gateway.openAIModelsCache.entries, 1)
			for _, entry := range gateway.openAIModelsCache.entries {
				require.Contains(t, string(entry.manifest.upstreamSourceBody), "complete upstream instructions")
			}
		})
	}
}

func TestAPIKeyCatalogRepeatedNotModifiedRefreshesObservation(t *testing.T) {
	var calls atomic.Int32
	var fail atomic.Bool
	upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		call := calls.Add(1)
		if fail.Load() {
			return nil, errors.New("catalog refresh failed")
		}
		header := make(http.Header)
		header.Set("ETag", `"catalog-v1"`)
		if call > 1 {
			require.Equal(t, `"catalog-v1"`, req.Header.Get("If-None-Match"))
			return &http.Response{StatusCode: http.StatusNotModified, Header: header, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: header, Body: io.NopCloser(strings.NewReader(`{"models":[{"slug":"custom","base_instructions":"unchanged"}]}`))}, nil
	}}
	s := newCodexModelsAPIKeyTestService(upstream)
	account := newCodexModelsAPIKeyTestAccount("https://provider.example")
	first, err := s.fetchCodexModelsManifest(context.Background(), account, openAICodexProbeVersion, "", true)
	require.NoError(t, err)
	require.False(t, first.observedAt.IsZero())
	key := first.sourceIdentity
	old := cloneOpenAIModelsResponse(first)
	old.observedAt = time.Now().Add(-2 * openAIModelsCacheStaleTTL)
	s.openAIModelsCache.set(key, old, time.Now().Add(-2*time.Minute))
	previous := old.observedAt
	for range 3 {
		require.NoError(t, s.RefreshAPIKeyCodexModelsSource(context.Background(), account))
		current, state := s.openAIModelsCache.get(key, time.Now())
		require.Equal(t, openAIModelsCacheFresh, state)
		require.True(t, current.observedAt.After(previous))
		require.True(t, current.observedAt.Add(openAIModelsCacheStaleTTL).After(time.Now()))
		require.Equal(t, first.upstreamSourceBody, current.upstreamSourceBody)
		require.Equal(t, first.sourceContentVersion, current.sourceContentVersion)
		require.Equal(t, first.ETag, current.ETag)
		previous = current.observedAt
	}
	require.Equal(t, int32(4), calls.Load())
	hit, err := s.fetchCodexModelsManifest(context.Background(), account, openAICodexProbeVersion, "", true)
	require.NoError(t, err)
	require.Equal(t, previous, hit.observedAt, "a cache read must not extend source validity")
	require.Equal(t, int32(4), calls.Load())
	fail.Store(true)
	require.Error(t, s.RefreshAPIKeyCodexModelsSource(context.Background(), account))
	retained, state := s.openAIModelsCache.get(key, time.Now())
	require.Equal(t, openAIModelsCacheStale, state)
	require.Equal(t, previous, retained.observedAt, "a failed refresh must retain the last successful observation")
}
