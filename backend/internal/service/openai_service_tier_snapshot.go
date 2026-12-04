package service

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"strings"
	"time"
)

const (
	openAIServiceTierWarmConcurrency = 4
	openAIServiceTierWarmBackoff     = 30 * time.Second
)

type openAIServiceTierSnapshotKey struct {
	accountID int64
	os        string
	identity  [32]byte
}

type openAIServiceTierSnapshot struct {
	cacheKey                string
	authorizationGeneration string
	updatedAt               time.Time
	warmAfter               time.Time
}

// This key describes the catalog source using the scheduler's immutable account
// snapshot. It deliberately excludes UpdatedAt, quotas and model mappings.
func openAIServiceTierSnapshotIdentity(account *Account, os string) (openAIServiceTierSnapshotKey, bool) {
	if account == nil || account.ID <= 0 || account.Platform != PlatformOpenAI || account.IsShadow() {
		return openAIServiceTierSnapshotKey{}, false
	}
	if !account.IsOpenAIOAuth() && !account.IsOpenAIApiKey() {
		return openAIServiceTierSnapshotKey{}, false
	}
	userAgent := account.GetOpenAIUserAgent()
	endpoint := account.GetOpenAIBaseURL()
	var authorization OpenAIOAuthOSAuthorizationSummary
	if account.IsOpenAIOAuth() {
		endpoint = chatgptCodexModelsURL
		os = NormalizeOpenAIOSFamily(os)
		if os == "" {
			os = account.OpenAIOAuthCredentialOS
		}
		if os == "" && account.OpenAIOAuthOSProfiles != nil {
			os = account.OpenAIOAuthOSProfiles.DefaultOS
		}
		if os == "" {
			os = OpenAIOSWindows
		}
		if account.OpenAIOAuthOSProfiles != nil {
			profile, exists := account.OpenAIOAuthOSProfiles.Profiles[os]
			if !exists {
				return openAIServiceTierSnapshotKey{}, false
			}
			userAgent = profile.UserAgent
			authorization = profile.Authorization
			if account.OpenAIOAuthOSProfiles.Authorization != nil {
				authorization = *account.OpenAIOAuthOSProfiles.Authorization
			}
		}
	}
	if account.IsOpenAIApiKey() {
		os = ""
	}
	proxyURL := ""
	proxyID := int64(0)
	proxyGeneration := int64(0)
	if account.ProxyID != nil {
		if account.Proxy == nil || account.Proxy.ID != *account.ProxyID {
			return openAIServiceTierSnapshotKey{}, false
		}
		proxyID = *account.ProxyID
		proxyGeneration = account.Proxy.RouteGeneration
		proxyURL = account.Proxy.URL()
	}
	var headers json.RawMessage
	if account.IsHeaderOverrideEnabled() {
		encoded, err := json.Marshal(account.Credentials[credKeyHeaderOverrides])
		if err != nil {
			return openAIServiceTierSnapshotKey{}, false
		}
		headers = encoded
	}
	// Length prefixes keep adjacent credential fields unambiguous. The ordinary
	// credential path fits on the stack; only unusually large credentials grow it.
	var storage [2048]byte
	identity := storage[:0]
	for _, value := range [...]string{
		account.Type, endpoint, userAgent, authorization.Status,
		account.GetOpenAIAccessToken(), account.GetOpenAIRefreshToken(), account.GetOpenAIApiKey(),
		account.GetCredential("chatgpt_account_id"), account.GetCredential("chatgpt_user_id"),
		account.GetCredential("auth_mode"), account.GetCredential("task_id"), account.GetCredential("task_token"),
		proxyURL,
	} {
		identity = binary.AppendUvarint(identity, uint64(len(value)))
		identity = append(identity, value...)
	}
	identity = binary.AppendVarint(identity, proxyID)
	identity = binary.AppendVarint(identity, proxyGeneration)
	identity = binary.AppendUvarint(identity, uint64(len(headers)))
	identity = append(identity, headers...)
	identity = append(identity, 0)
	if authorization.AuthorizedAt != nil {
		identity[len(identity)-1] = 1
		identity = binary.AppendVarint(identity, authorization.AuthorizedAt.Unix())
		identity = binary.AppendUvarint(identity, uint64(authorization.AuthorizedAt.Nanosecond()))
	}
	return openAIServiceTierSnapshotKey{accountID: account.ID, os: os, identity: sha256.Sum256(identity)}, true
}

func (c *openAIModelsCache) storeServiceTierSnapshotLocked(key openAIServiceTierSnapshotKey, value openAIServiceTierSnapshot) {
	if c.serviceTierSnapshots == nil {
		c.serviceTierSnapshots = make(map[openAIServiceTierSnapshotKey]openAIServiceTierSnapshot)
	}
	if _, exists := c.serviceTierSnapshots[key]; !exists && len(c.serviceTierSnapshots) >= openAIModelsCacheMaxEntries {
		var oldest openAIServiceTierSnapshotKey
		var oldestTime time.Time
		for candidate, snapshot := range c.serviceTierSnapshots {
			if oldestTime.IsZero() || snapshot.updatedAt.Before(oldestTime) {
				oldest, oldestTime = candidate, snapshot.updatedAt
			}
		}
		delete(c.serviceTierSnapshots, oldest)
	}
	c.serviceTierSnapshots[key] = value
}

func (c *openAIModelsCache) rememberServiceTierSnapshot(request openAIModelsRequest, cacheKey string, now time.Time) {
	if request.serviceTierSnapshotKey == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, exists := c.entries[cacheKey]
	if !exists || !now.Before(entry.staleUntil) {
		return
	}
	key := *request.serviceTierSnapshotKey
	previous := c.serviceTierSnapshots[key]
	generation := ""
	if request.credentialAccount != nil {
		generation = request.credentialAccount.OpenAIOAuthAuthorizationGeneration
	}
	c.storeServiceTierSnapshotLocked(key, openAIServiceTierSnapshot{
		cacheKey: cacheKey, authorizationGeneration: generation, updatedAt: now, warmAfter: previous.warmAfter,
	})
}

// cachedOpenAIUltrafastCapability never resolves credentials, refreshes a catalog,
// or retains response bodies. Final forwarding still validates current policy.
func (s *OpenAIGatewayService) cachedOpenAIUltrafastCapability(ctx context.Context, account *Account, model string) string {
	if s == nil || strings.TrimSpace(model) == "" {
		return "unavailable"
	}
	key, ok := openAIServiceTierSnapshotIdentity(account, OpenAIRequestOSFromContext(ctx).Family)
	if !ok {
		return "unavailable"
	}
	cache := &s.openAIModelsCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	snapshot, exists := cache.serviceTierSnapshots[key]
	if !exists || account.OpenAIOAuthAuthorizationGeneration != "" && account.OpenAIOAuthAuthorizationGeneration != snapshot.authorizationGeneration {
		return "unavailable"
	}
	entry, exists := cache.entries[snapshot.cacheKey]
	if !exists || !time.Now().Before(entry.staleUntil) {
		return "unavailable"
	}
	manifest := entry.manifest
	if manifest == nil || manifest.catalogDegraded || manifest.observedAt.IsZero() || manifest.serviceTierCatalog == nil {
		return "unavailable"
	}
	if manifest.serviceTierCatalog.ultrafast[strings.TrimSpace(model)] {
		return "supported"
	}
	return "unsupported"
}

// Cold discovery is detached from the inference request and bounded globally per
// gateway. A failed catalog never blocks normal account selection or health.
func (s *OpenAIGatewayService) warmOpenAIServiceTierSnapshot(ctx context.Context, account *Account) {
	os := OpenAIRequestOSFromContext(ctx).Family
	key, ok := openAIServiceTierSnapshotIdentity(account, os)
	if !ok {
		return
	}
	now := time.Now()
	cache := &s.openAIModelsCache
	cache.mu.Lock()
	snapshot := cache.serviceTierSnapshots[key]
	if now.Before(snapshot.warmAfter) || cache.serviceTierWarmActive >= openAIServiceTierWarmConcurrency {
		cache.mu.Unlock()
		return
	}
	snapshot.updatedAt, snapshot.warmAfter = now, now.Add(openAIServiceTierWarmBackoff)
	cache.storeServiceTierSnapshotLocked(key, snapshot)
	cache.serviceTierWarmActive++
	cache.mu.Unlock()
	go func() {
		defer func() {
			cache.mu.Lock()
			cache.serviceTierWarmActive--
			cache.mu.Unlock()
		}()
		warmCtx, cancel := context.WithTimeout(context.Background(), openAIServiceTierCatalogWait)
		defer cancel()
		// The catalog resolver uses the account's frozen OS when one is present.
		copy := *account
		if copy.IsOpenAIOAuth() {
			copy.OpenAIOAuthCredentialOS = key.os
			warmCtx = ContextWithOpenAIRequestOS(warmCtx, OpenAIRequestOS{Family: key.os, Captured: true})
		}
		_, _ = s.fetchCodexModelsManifestForPurpose(warmCtx, &copy, "", "", true, true)
	}()
}
