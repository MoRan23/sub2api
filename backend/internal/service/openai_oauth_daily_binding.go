package service

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/gin-gonic/gin"
)

const OpenAIOAuthDailyBindingTTL = 7 * 24 * time.Hour

// Only the pool selection expires after seven idle days. Thread mappings keep
// their existing namespace so active conversations retain their IDs on upgrade.
type OpenAIOAuthDailyBinding struct {
	SessionID    string `json:"session_id"`
	BusinessDate string `json:"business_date"`
	SlotIndex    int    `json:"slot_index"`
}

type OpenAIOAuthDailyBindingStore interface {
	GetOrCreateOAuthDailyBinding(context.Context, []string, OpenAIOAuthDailyBinding) (OpenAIOAuthDailyBinding, error)
}

func (s *OpenAIGatewayService) openAIOAuthDailyTurnKind(ctx context.Context, c *gin.Context, account *Account) string {
	if s == nil || s.oauthDailySessionRepo == nil || account == nil || !account.IsOpenAIOAuth() || c == nil || !s.oauthDailySessionRotationEnabled(ctx) {
		return ""
	}
	if openAIClientRequestedStream(c, nil, openAIOAuthDailyStreamRequested(c)) {
		return "stream"
	}
	if _, present := c.Get(openAIClientRequestedStreamKey); present {
		return "sync"
	}
	return ""
}

func (s *OpenAIGatewayService) openAIOAuthDailyCandidate(ctx context.Context, account *Account, apiKeyID int64, capture OpenAIOAuthIdentityCapture, kind string) (OpenAIOAuthDailyBinding, error) {
	selection, selected := openAIOAuthOSSelectionFromContext(ctx)
	if selected && selection.DailyEnabled {
		root := selection.DailyStreamRoot
		if kind == "sync" {
			root = selection.DailySyncRoot
		}
		return OpenAIOAuthDailyBinding{SessionID: root, BusinessDate: selection.DailyBusinessDate, SlotIndex: -1}, nil
	}
	owner := account.ID
	if account.IsShadow() {
		owner = *account.ParentAccountID
	}
	at := capture.ReceivedAt
	if at.IsZero() {
		at = time.Now().UTC()
	}
	if kind == "sync" {
		pool, err := s.oauthDailySessionRepo.GetOrCreateOAuthDailySessionPool(ctx, owner, at)
		return OpenAIOAuthDailyBinding{SessionID: pool.SyncSessionID, BusinessDate: pool.BusinessDate, SlotIndex: -1}, err
	}
	seed := capture.Logical.SessionKey
	if !capture.Logical.Explicit {
		seed = "oauth-daily-anonymous"
	}
	affinity, err := s.oauthDailySessionRepo.GetOrCreateOAuthDailySessionAffinity(ctx, owner, apiKeyID, seed, at)
	return OpenAIOAuthDailyBinding{SessionID: affinity.StreamSessionID, BusinessDate: affinity.BusinessDate, SlotIndex: affinity.SlotIndex}, err
}

func (s *openAICodexIdentityLocalStore) pendingDailyBinding(keys []string, candidate OpenAIOAuthDailyBinding) OpenAIOAuthDailyBinding {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	for _, key := range keys {
		if e := s.entries["daily:"+key]; e != nil && e.pendingPromotion {
			return *e.dailyBinding
		}
	}
	return candidate
}

func (s *openAICodexIdentityLocalStore) dailyBinding(keys []string, candidate OpenAIOAuthDailyBinding, authoritative bool) OpenAIOAuthDailyBinding {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(time.Now())
	if !authoritative {
		for _, key := range keys {
			if e := s.entries["daily:"+key]; e != nil {
				candidate = *e.dailyBinding
				break
			}
		}
	}
	for _, key := range keys {
		entry := s.entries["daily:"+key]
		if entry != nil {
			s.touchLocked(entry, OpenAIOAuthDailyBindingTTL)
		}
		if entry == nil {
			entry = s.putLocked("daily:"+key, OpenAICodexTurnIdentity{}, OpenAIOAuthDailyBindingTTL)
		}
		entry.pendingPromotion = !authoritative
		entry.dailyBinding = &candidate
	}
	return candidate
}

func (s *OpenAIGatewayService) resolveOpenAIOAuthDailyRoot(ctx context.Context, account *Account, apiKeyID int64, capture OpenAIOAuthIdentityCapture, namespace, secret, kind string) (OpenAIDailyRootObservation, error) {
	binding, err := s.openAIOAuthDailyCandidate(ctx, account, apiKeyID, capture, kind)
	if err != nil {
		return OpenAIDailyRootObservation{}, err
	}
	if _, err := canonicalUUIDv7(binding.SessionID); err != nil {
		return OpenAIDailyRootObservation{}, fmt.Errorf("invalid OAuth daily %s root session: %w", kind, err)
	}
	if capture.Logical.Explicit {
		keys, shared := openAIOAuthDailyBindingKeys(namespace+"/oauth-daily-binding/"+kind, secret, apiKeyID, capture)
		binding = s.bindOpenAIOAuthDailyConversation(ctx, keys, shared, binding)
	}
	selection, _ := openAIOAuthOSSelectionFromContext(ctx)
	return OpenAIDailyRootObservation{Enabled: true, Kind: kind, OSFamily: selection.Profile.OSFamily, BusinessDate: binding.BusinessDate, SlotIndex: binding.SlotIndex, SessionID: binding.SessionID}, nil
}

func (s *OpenAIGatewayService) bindOpenAIOAuthDailyConversation(ctx context.Context, keys []string, shared bool, candidate OpenAIOAuthDailyBinding) OpenAIOAuthDailyBinding {
	local := processOpenAICodexTurnIdentityStore
	store, ok := s.cache.(OpenAIOAuthDailyBindingStore)
	if !ok || !shared {
		return local.dailyBinding(keys, candidate, false)
	}
	// Only promote bindings that saw activity during an outage. A normal
	// local mirror must never revive an expired primary binding.
	winner, err := store.GetOrCreateOAuthDailyBinding(ctx, keys, local.pendingDailyBinding(keys, candidate))
	if err == nil {
		return local.dailyBinding(keys, winner, true)
	}
	openAIOutboundSessionIdentityMetrics.primaryStoreFailureTotal.Add(1)
	slog.WarnContext(ctx, "openai_codex_turn_identity_fallback", "mapping", "daily_binding", "mapping_digest", openAICodexMappingLogDigest(keys[0]))
	return local.dailyBinding(keys, candidate, false)
}

func openAIOAuthDailyBindingKeys(namespace, secret string, apiKeyID int64, capture OpenAIOAuthIdentityCapture) ([]string, bool) {
	keys := make([]string, 0, 1+len(capture.Aliases))
	shared := true
	add := func(session string) {
		key, err := OpenAICodexSessionMappingKey(secret, namespace, apiKeyID, session)
		if err != nil {
			shared = false
			key = openAICodexFallbackMappingKey(openAICodexSessionIdentityDomain, namespace, apiKeyID, session)
		}
		keys = append(keys, key)
	}
	add(capture.Logical.SessionKey)
	for _, alias := range capture.Aliases {
		if alias.Source == OpenAIOutboundSessionLogicalKeySourceCallerSeed && sanitizeSessionID(alias.SessionKey) != "" && sanitizeSessionID(alias.ThreadKey) != "" {
			add(sanitizeSessionID(alias.SessionKey))
		}
	}
	return uniqueNonEmptyStrings(keys), shared
}
