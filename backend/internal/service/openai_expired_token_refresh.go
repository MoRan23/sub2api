package service

import (
	"context"
	"log/slog"
	"time"
)

type openAIExpiredToken struct {
	OpenAIOAuthAccountStateSnapshot
	os string
}

type expiredOpenAIExecutor struct {
	OAuthRefreshExecutor
	attempt OpenAIOAuthAccountStateSnapshot
}

// The upstream 401 supersedes expires_at only for the rejected revision.
// RefreshIfNeeded calls this after acquiring both locks and rereading the grant.
func (e expiredOpenAIExecutor) NeedsRefresh(account *Account, _ time.Duration) bool {
	current, scoped := openAIOAuthAccountStateSnapshot(account)
	return scoped && current == e.attempt && IsOpenAIOAuthOSProfileOwner(account) && account.GetOpenAIRefreshToken() != ""
}

// Request-triggered refreshes share the background worker limits and shutdown
// lifecycle, but do not depend on the periodic expiry scan being enabled.
func (s *TokenRefreshService) startOpenAIExpiryRefresh(provider *OpenAITokenProvider) chan<- openAIExpiredToken {
	queue := make(chan openAIExpiredToken, s.candidatePageSize())
	for range s.providerConcurrency() {
		s.wg.Go(func() {
			for {
				select {
				case <-s.runCtx.Done():
					return
				case token := <-queue:
					s.refreshExpiredOpenAIToken(provider, token)
				}
			}
		})
	}
	return queue
}

func (s *TokenRefreshService) refreshExpiredOpenAIToken(provider *OpenAITokenProvider, token openAIExpiredToken) {
	ctx, cancel := context.WithTimeout(s.runCtx, s.attemptTimeout())
	defer cancel()
	release, err := s.providerConcurrencyGate(PlatformOpenAI).acquire(ctx)
	if err != nil {
		return
	}
	defer release()
	account := &Account{
		ID: token.OwnerAccountID, Platform: PlatformOpenAI, Type: AccountTypeOAuth,
		OpenAIOAuthCredentialOwnerID: token.OwnerAccountID, OpenAIOAuthCredentialOS: token.os,
		OpenAIOAuthAuthorizationGeneration: token.AuthorizationGeneration,
		OpenAIOAuthCredentialRevision:      token.CredentialRevision,
	}
	executor := &rateLimitedOAuthRefreshExecutor{
		OAuthRefreshExecutor: expiredOpenAIExecutor{provider.executor, token.OpenAIOAuthAccountStateSnapshot},
		acquireRate:          s.providerRateGate(PlatformOpenAI).acquire,
	}
	result, err := s.refreshAPI.RefreshIfNeeded(ctx, account, executor, 0)
	if err != nil {
		rejected := provider.rejectInvalidRefreshGrant(result, err)
		slog.Warn("openai_expired_token_refresh_failed", "account_id", account.ID, "reauth_required", rejected)
		if !rejected {
			return
		}
	}
	if err == nil {
		if !result.Refreshed {
			return
		}
		slog.Info("openai_expired_token_refreshed", "account_id", account.ID)
	}
	// A status read during refresh may have cached the pending pause.
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), defaultTokenRefreshCleanupTimeout)
	defer stop()
	if s.tempUnschedCache != nil {
		if err := s.tempUnschedCache.DeleteTempUnsched(cleanup, account.ID); err != nil {
			slog.Warn("token_refresh.clear_temp_unsched_cache_failed", "account_id", account.ID, "error", err)
		}
	}
	s.postRefreshStateSync(cleanup, result.Account)
}
