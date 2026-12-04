package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

const snapshotTestCatalog = `{"models":[{"slug":"ultra-model","service_tiers":[{"id":"ultrafast"}]},{"slug":"regular-model"}]}`

func TestServiceTierSnapshotUsesActualCachedCatalog(t *testing.T) {
	svc, calls := tierCatalogService(snapshotTestCatalog, make(http.Header))
	account := newCodexModelsAPIKeyTestAccount("https://upstream.example/v1")
	ctx := context.Background()
	require.Equal(t, "unavailable", svc.cachedOpenAIUltrafastCapability(ctx, account, "ultra-model"))
	_, err := svc.fetchCodexModelsManifestForPurpose(ctx, account, "", "", true, true)
	require.NoError(t, err)
	for i := 0; i < 10; i++ {
		require.Equal(t, "supported", svc.cachedOpenAIUltrafastCapability(ctx, account, "ultra-model"))
		require.Equal(t, "unsupported", svc.cachedOpenAIUltrafastCapability(ctx, account, "regular-model"))
		require.Equal(t, "unsupported", svc.cachedOpenAIUltrafastCapability(ctx, account, "missing-model"))
	}
	account.UpdatedAt = time.Now().Add(time.Hour)
	account.Priority = 900
	account.Credentials["model_mapping"] = map[string]string{"alias": "ultra-model"}
	require.Equal(t, "supported", svc.cachedOpenAIUltrafastCapability(ctx, account, "ultra-model"))
	require.EqualValues(t, 1, calls.Load())
}

func TestServiceTierSnapshotOAuthCatalogRegistersForSchedulerAccount(t *testing.T) {
	account, repo := oauthOSCredentialFixture(t)
	requests := make(chan http.Header, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests <- req.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, snapshotTestCatalog)
	}))
	t.Cleanup(server.Close)
	originalURL := chatgptCodexModelsURL
	chatgptCodexModelsURL = server.URL
	t.Cleanup(func() { chatgptCodexModelsURL = originalURL })
	gateway := &OpenAIGatewayService{accountRepo: repo}
	ctx := context.Background()
	_, err := gateway.fetchCodexModelsManifestForPurpose(ctx, account, "", "", true, true)
	require.NoError(t, err)
	firstHeaders := <-requests
	require.Equal(t, "Bearer shared-token", firstHeaders.Get("Authorization"))
	require.Equal(t, OpenAIOSWindows, openai.DetectOSFamilyFromUserAgent(firstHeaders.Get("User-Agent")))
	require.Empty(t, account.OpenAIOAuthAuthorizationGeneration, "scheduler account remains unscoped")
	require.Equal(t, "supported", gateway.cachedOpenAIUltrafastCapability(ctx, account, "ultra-model"))
	linuxCtx := ContextWithOpenAIRequestOS(ctx, OpenAIRequestOS{Family: OpenAIOSLinux, Captured: true})
	require.Equal(t, "unavailable", gateway.cachedOpenAIUltrafastCapability(linuxCtx, account, "ultra-model"))
	scoped, err := ResolveOpenAIOAuthCredentialAccount(linuxCtx, repo, account, OpenAIOSLinux)
	require.NoError(t, err)
	_, err = gateway.fetchCodexModelsManifestForPurpose(linuxCtx, scoped, "", "", true, true)
	require.NoError(t, err)
	secondHeaders := <-requests
	require.Equal(t, "Bearer shared-token", secondHeaders.Get("Authorization"))
	require.Equal(t, OpenAIOSLinux, openai.DetectOSFamilyFromUserAgent(secondHeaders.Get("User-Agent")))
	require.Equal(t, "supported", gateway.cachedOpenAIUltrafastCapability(linuxCtx, account, "ultra-model"))
	require.Equal(t, "supported", gateway.cachedOpenAIUltrafastCapability(ctx, account, "ultra-model"))
	macCtx := ContextWithOpenAIRequestOS(ctx, OpenAIRequestOS{Family: OpenAIOSMacOS, Captured: true})
	require.Equal(t, "unavailable", gateway.cachedOpenAIUltrafastCapability(macCtx, account, "ultra-model"))
}

func TestServiceTierSnapshotSourceIsolation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Account)
	}{
		{"account", func(a *Account) { a.ID++ }},
		{"api key", func(a *Account) { a.Credentials["api_key"] = "new-key" }},
		{"endpoint", func(a *Account) { a.Credentials["base_url"] = "https://different.example/v1" }},
		{"proxy", func(a *Account) { a.Proxy.RouteGeneration++ }},
		{"proxy credentials", func(a *Account) { a.Proxy.Password = "new-password" }},
		{"header", func(a *Account) { a.Credentials[credKeyHeaderOverrides] = map[string]string{"X-Workspace": "other"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, calls := tierCatalogService(snapshotTestCatalog, make(http.Header))
			account := newCodexModelsAPIKeyTestAccount("https://upstream.example/v1")
			proxyID := int64(3)
			account.ProxyID = &proxyID
			account.Proxy = &Proxy{ID: proxyID, Status: StatusActive, Protocol: "http", Host: "proxy.example", Port: 8080, Username: "proxy-user", RouteGeneration: 1}
			account.Credentials[credKeyHeaderOverrideEnabled] = true
			account.Credentials[credKeyHeaderOverrides] = map[string]string{"X-Workspace": "original"}
			_, err := svc.fetchCodexModelsManifestForPurpose(context.Background(), account, "", "", true, true)
			require.NoError(t, err)
			require.Equal(t, "supported", svc.cachedOpenAIUltrafastCapability(context.Background(), account, "ultra-model"))
			tc.change(account)
			require.Equal(t, "unavailable", svc.cachedOpenAIUltrafastCapability(context.Background(), account, "ultra-model"))
			require.EqualValues(t, 1, calls.Load())
		})
	}
}

func TestServiceTierSnapshotFollowsCatalogLifetimeAndRefresh(t *testing.T) {
	var calls atomic.Int32
	upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		if calls.Add(1) > 1 {
			return &http.Response{StatusCode: http.StatusNotModified, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": {`"catalog-v1"`}}, Body: io.NopCloser(strings.NewReader(snapshotTestCatalog))}, nil
	}}
	svc := newCodexModelsAPIKeyTestService(upstream)
	account := newCodexModelsAPIKeyTestAccount("https://upstream.example/v1")
	_, err := svc.fetchCodexModelsManifestForPurpose(context.Background(), account, "", "", true, true)
	require.NoError(t, err)
	key, ok := openAIServiceTierSnapshotIdentity(account, "")
	require.True(t, ok)
	cache := &svc.openAIModelsCache
	cache.mu.Lock()
	cacheKey := cache.serviceTierSnapshots[key].cacheKey
	entry := cache.entries[cacheKey]
	oldObservedAt := entry.manifest.observedAt
	entry.expiresAt = time.Now().Add(-time.Minute)
	entry.staleUntil = time.Now().Add(time.Minute)
	cache.entries[cacheKey] = entry
	cache.mu.Unlock()
	require.Equal(t, "supported", svc.cachedOpenAIUltrafastCapability(context.Background(), account, "ultra-model"))
	_, err = svc.fetchCodexModelsManifestForPurpose(context.Background(), account, "", "", true, true)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		return cache.entries[cacheKey].manifest.observedAt.After(oldObservedAt)
	}, time.Second, time.Millisecond)
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, "supported", svc.cachedOpenAIUltrafastCapability(context.Background(), account, "ultra-model"))
	cache.mu.Lock()
	entry = cache.entries[cacheKey]
	entry.staleUntil = time.Now().Add(-time.Second)
	cache.entries[cacheKey] = entry
	cache.mu.Unlock()
	require.Equal(t, "unavailable", svc.cachedOpenAIUltrafastCapability(context.Background(), account, "ultra-model"))
}

func TestServiceTierSnapshotOAuthIdentityAndGeneration(t *testing.T) {
	account := newCodexModelsTestAccount()
	grantedAt := time.Now().Add(-time.Hour)
	account.OpenAIOAuthOSProfiles = &OpenAIOAuthOSProfiles{
		DefaultOS: OpenAIOSWindows,
		Profiles: map[string]OpenAIOAuthOSProfile{
			OpenAIOSWindows: {OSFamily: OpenAIOSWindows, UserAgent: "windows-ua"},
			OpenAIOSLinux:   {OSFamily: OpenAIOSLinux, UserAgent: "linux-ua"},
		},
		Authorization: &OpenAIOAuthOSAuthorizationSummary{Status: "authorized", AuthorizedAt: &grantedAt},
	}
	key, ok := openAIServiceTierSnapshotIdentity(account, OpenAIOSWindows)
	require.True(t, ok)
	frozen := *account
	frozen.Credentials = maps.Clone(account.Credentials)
	frozen.Credentials["user_agent"] = "windows-ua"
	frozen.OpenAIOAuthCredentialOS = OpenAIOSWindows
	frozen.OpenAIOAuthAuthorizationGeneration = "grant-1"
	frozenKey, ok := openAIServiceTierSnapshotIdentity(&frozen, "")
	require.True(t, ok)
	require.Equal(t, key, frozenKey)
	svc := &OpenAIGatewayService{}
	svc.openAIModelsCache.set("source", &OpenAIModelsResponse{observedAt: time.Now(), serviceTierCatalog: parseOpenAIServiceTierCatalog([]byte(snapshotTestCatalog))}, time.Now())
	svc.openAIModelsCache.rememberServiceTierSnapshot(openAIModelsRequest{credentialAccount: &frozen, serviceTierSnapshotKey: &key}, "source", time.Now())
	require.Equal(t, "supported", svc.cachedOpenAIUltrafastCapability(context.Background(), account, "ultra-model"))
	linuxCtx := ContextWithOpenAIRequestOS(context.Background(), OpenAIRequestOS{Family: OpenAIOSLinux, Captured: true})
	require.Equal(t, "unavailable", svc.cachedOpenAIUltrafastCapability(linuxCtx, account, "ultra-model"))
	frozen.OpenAIOAuthAuthorizationGeneration = "grant-2"
	require.Equal(t, "unavailable", svc.cachedOpenAIUltrafastCapability(context.Background(), &frozen, "ultra-model"))
	newGrant := time.Now()
	account.OpenAIOAuthOSProfiles.Authorization.AuthorizedAt = &newGrant
	require.Equal(t, "unavailable", svc.cachedOpenAIUltrafastCapability(context.Background(), account, "ultra-model"))
}

func TestServiceTierSnapshotIdentitySeparatesCredentialFields(t *testing.T) {
	account := newCodexModelsTestAccount()
	account.Credentials["access_token"] = "ab"
	account.Credentials["refresh_token"] = "c"
	first, ok := openAIServiceTierSnapshotIdentity(account, "")
	require.True(t, ok)
	account.Credentials["access_token"] = "a"
	account.Credentials["refresh_token"] = "bc"
	second, ok := openAIServiceTierSnapshotIdentity(account, "")
	require.True(t, ok)
	require.NotEqual(t, first, second)
	account.Credentials["access_token"] = strings.Repeat("token", 1000)
	large, ok := openAIServiceTierSnapshotIdentity(account, "")
	require.True(t, ok)
	require.NotEqual(t, second, large)
}

func TestServiceTierSnapshotIndexBounded(t *testing.T) {
	cache := &openAIModelsCache{}
	for i := 0; i < openAIModelsCacheMaxEntries+10; i++ {
		cache.storeServiceTierSnapshotLocked(openAIServiceTierSnapshotKey{accountID: int64(i)}, openAIServiceTierSnapshot{updatedAt: time.Unix(int64(i), 0)})
	}
	require.Len(t, cache.serviceTierSnapshots, openAIModelsCacheMaxEntries)
	_, exists := cache.serviceTierSnapshots[openAIServiceTierSnapshotKey{accountID: 0}]
	require.False(t, exists)
}

func TestServiceTierSnapshotWarmDetachedAndBackoff(t *testing.T) {
	t.Run("detached success", func(t *testing.T) {
		svc, calls := tierCatalogService(snapshotTestCatalog, make(http.Header))
		account := newCodexModelsAPIKeyTestAccount("https://upstream.example/v1")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		svc.warmOpenAIServiceTierSnapshot(ctx, account)
		require.Eventually(t, func() bool {
			return svc.cachedOpenAIUltrafastCapability(context.Background(), account, "ultra-model") == "supported"
		}, time.Second, time.Millisecond)
		require.EqualValues(t, 1, calls.Load())
	})
	t.Run("bounded failure", func(t *testing.T) {
		var calls atomic.Int32
		var maxDeadline atomic.Int64
		release := make(chan struct{})
		upstream := &codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
			calls.Add(1)
			deadline, ok := req.Context().Deadline()
			if ok {
				maxDeadline.Store(int64(time.Until(deadline)))
			}
			select {
			case <-release:
			case <-req.Context().Done():
			}
			return nil, errors.New("offline")
		}}
		svc := newCodexModelsAPIKeyTestService(upstream)
		accounts := make([]*Account, 10)
		for i := range accounts {
			accounts[i] = newCodexModelsAPIKeyTestAccount("https://upstream.example/v1")
			accounts[i].ID = int64(i + 1)
			svc.warmOpenAIServiceTierSnapshot(context.Background(), accounts[i])
		}
		require.Eventually(t, func() bool { return calls.Load() == openAIServiceTierWarmConcurrency }, time.Second, time.Millisecond)
		require.Positive(t, maxDeadline.Load())
		require.LessOrEqual(t, time.Duration(maxDeadline.Load()), openAIServiceTierCatalogWait)
		close(release)
		require.Eventually(t, func() bool {
			svc.openAIModelsCache.mu.Lock()
			defer svc.openAIModelsCache.mu.Unlock()
			return svc.openAIModelsCache.serviceTierWarmActive == 0
		}, time.Second, time.Millisecond)
		for i := 0; i < openAIServiceTierWarmConcurrency; i++ {
			svc.warmOpenAIServiceTierSnapshot(context.Background(), accounts[i])
		}
		require.EqualValues(t, openAIServiceTierWarmConcurrency, calls.Load())
	})
}

func BenchmarkCachedOpenAIUltrafastCapability(b *testing.B) {
	for _, count := range []int{1, 100} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			svc := &OpenAIGatewayService{}
			accounts := make([]*Account, count)
			manifest := &OpenAIModelsResponse{observedAt: time.Now(), serviceTierCatalog: parseOpenAIServiceTierCatalog([]byte(snapshotTestCatalog))}
			for i := range accounts {
				account := newCodexModelsAPIKeyTestAccount("https://upstream.example/v1")
				account.ID = int64(i + 1)
				accounts[i] = account
				key, _ := openAIServiceTierSnapshotIdentity(account, "")
				cacheKey := fmt.Sprint(i)
				svc.openAIModelsCache.set(cacheKey, manifest, time.Now())
				svc.openAIModelsCache.rememberServiceTierSnapshot(openAIModelsRequest{serviceTierSnapshotKey: &key}, cacheKey, time.Now())
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if svc.cachedOpenAIUltrafastCapability(context.Background(), accounts[i%count], "ultra-model") != "supported" {
					b.Fatal("capability missing")
				}
			}
		})
	}
}
