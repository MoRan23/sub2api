//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func (r *openAIOSRuntimeRepo) MutateOpenAIOAuthAccountStateIfUnchanged(_ context.Context, accountID int64, snapshot OpenAIOAuthAccountStateSnapshot, change OpenAIOAuthAccountStateChange) (*OpenAIOAuthAccountStateResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := &OpenAIOAuthAccountStateResult{}
	grant := r.slots[OpenAIOSWindows]
	if accountID != r.account.ID || snapshot.OwnerAccountID != r.account.ID || snapshot.AuthorizationGeneration != grant.AuthorizationGeneration || snapshot.CredentialRevision != grant.Revision {
		return result, nil
	}
	result.Applied = true
	switch change.Kind {
	case OpenAIOAuthAccountStateRefreshPending:
		if !r.account.IsActive() || r.account.TempUnschedulableUntil != nil && r.account.TempUnschedulableUntil.After(time.Now()) {
			result.Applied = false
			return result, nil
		}
		r.account.TempUnschedulableUntil = &change.Until
	case OpenAIOAuthAccountStateError:
		r.account.Status, r.account.ErrorMessage, r.account.Schedulable = StatusError, change.ErrorMessage, false
	case OpenAIOAuthAccountStateCooldown:
		if r.account.TempUnschedulableUntil != nil && !change.Until.After(*r.account.TempUnschedulableUntil) {
			result.Applied = false
			return result, nil
		}
		r.account.TempUnschedulableUntil, r.account.TempUnschedulableReason = &change.Until, change.Reason
	case OpenAIOAuthAccountStateModelCooldown:
		setAccountModelRateLimitSnapshot(r.account, change.ModelKey, change.Until, change.Reason, time.Now())
	case OpenAIOAuthAccountStateRecover:
		result.ClearedError = r.account.Status == StatusError
		result.ClearedRateLimit = hasRecoverableRuntimeState(r.account)
		if result.ClearedError {
			r.account.Status, r.account.ErrorMessage = StatusActive, ""
		}
		if result.ClearedRateLimit {
			r.account.RateLimitedAt, r.account.RateLimitResetAt, r.account.OverloadUntil = nil, nil, nil
			r.account.TempUnschedulableUntil, r.account.TempUnschedulableReason = nil, ""
			delete(r.account.Extra, "model_rate_limits")
			delete(r.account.Extra, "antigravity_quota_scopes")
		}
		result.Applied = result.ClearedError || result.ClearedRateLimit
	case OpenAIOAuthAccountStateClearTemp:
		r.account.TempUnschedulableUntil, r.account.TempUnschedulableReason = nil, ""
		delete(r.account.Extra, "model_rate_limits")
	}
	return result, nil
}

func (r *rateLimitOAuthOwnerReader) MutateOpenAIOAuthAccountStateIfUnchanged(ctx context.Context, accountID int64, snapshot OpenAIOAuthAccountStateSnapshot, change OpenAIOAuthAccountStateChange) (*OpenAIOAuthAccountStateResult, error) {
	result := &OpenAIOAuthAccountStateResult{}
	grant, err := r.GetOpenAIOAuthOSCredential(ctx, snapshot.OwnerAccountID, OpenAIOSWindows)
	if err != nil || grant.AuthorizationGeneration != snapshot.AuthorizationGeneration || grant.Revision != snapshot.CredentialRevision {
		return result, err
	}
	switch change.Kind {
	case OpenAIOAuthAccountStateError:
		err = r.SetError(ctx, accountID, change.ErrorMessage)
	case OpenAIOAuthAccountStateCooldown:
		err = r.SetTempUnschedulable(ctx, accountID, change.Until, change.Reason)
	}
	result.Applied = err == nil
	return result, err
}

func TestOpenAIOAuthRuntime401UsesAccountCooldownWithoutChangingCredentials(t *testing.T) {
	r := newOpenAIOSRuntimeRepo()
	snapshot, err := ResolveOpenAIOAuthCredentialAccount(context.Background(), r, r.account, OpenAIOSLinux)
	require.NoError(t, err)
	expiry := snapshot.GetCredential("expires_at")
	cfg := &config.Config{}
	cfg.RateLimit.OAuth401CooldownMinutes = 3
	s := NewRateLimitService(r, nil, cfg, nil, nil)
	invalidator := &tokenCacheInvalidatorRecorder{}
	blocker := &runtimeBlockRecorder{}
	s.SetTokenCacheInvalidator(invalidator)
	s.SetAccountRuntimeBlocker(blocker)
	const expired = "Your authentication token has expired. Please try refreshing it."
	require.True(t, s.HandleUpstreamError(context.Background(), snapshot, 401, nil, []byte(`{"error":{"code":"token_expired","message":"`+expired+`"}}`)))
	require.Equal(t, StatusActive, r.account.Status)
	require.WithinDuration(t, time.Now().Add(3*time.Minute), *r.account.TempUnschedulableUntil, time.Second)
	require.Equal(t, "OAuth 401: "+expired, r.account.TempUnschedulableReason)
	require.Equal(t, expiry, r.account.GetCredential("expires_at"))
	require.Equal(t, snapshot.OpenAIOAuthCredentialRevision, r.slots[OpenAIOSWindows].Revision)
	require.Nil(t, r.slots[OpenAIOSWindows].RefreshRetryAfter)
	require.Len(t, invalidator.accounts, 1)
	require.Equal(t, []string{"oauth_401"}, blocker.reasons)
}

func TestOpenAIOAuthRuntimeExpired401RefreshesOnceAcrossIdentities(t *testing.T) {
	r := newOpenAIOSRuntimeRepo()
	ctx, cancel := context.WithCancel(t.Context())
	linux, err := ResolveOpenAIOAuthCredentialAccount(ctx, r, r.account, OpenAIOSLinux)
	require.NoError(t, err)
	windows, err := ResolveOpenAIOAuthCredentialAccount(ctx, r, r.account, OpenAIOSWindows)
	require.NoError(t, err)
	require.False(t, (&OpenAITokenRefresher{}).NeedsRefresh(linux, 30*time.Minute))
	cache := newOpenAITokenCacheStub()
	cache.tokens[OpenAITokenCacheKey(linux)] = "shared-access"
	provider := NewOpenAITokenProvider(r, cache, nil)
	executor := &openAIOSBlockingExecutor{started: make(chan string, 2), release: make(chan struct{})}
	api := NewOAuthRefreshAPI(r, cache)
	provider.SetRefreshAPI(api, executor)
	pauseCache := &tempUnschedCacheStub{}
	worker := NewTokenRefreshService(r, nil, nil, nil, nil, nil, nil, nil, pauseCache)
	worker.SetRefreshAPI(api)
	limits := NewRateLimitService(r, nil, nil, nil, nil)
	limits.expiredOpenAITokens = worker.startOpenAIExpiryRefresh(provider)
	t.Cleanup(worker.Stop)
	defer cancel()
	gateway := &OpenAIGatewayService{rateLimitService: limits, accountRepo: r}
	body := []byte(`{"error":{"message":"Your authentication token has expired. Please try refreshing it."}}`)
	require.True(t, gateway.handleOpenAIAccountUpstreamError(ctx, linux, 401, nil, body))
	cancel()
	select {
	case os := <-executor.started:
		require.Equal(t, OpenAIOSLinux, os)
	case <-time.After(3 * time.Second):
		t.Fatal("no immediate refresh for explicitly expired access token")
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() { limits.HandleUpstreamError(t.Context(), windows, 401, nil, body) })
	}
	wg.Wait()
	close(executor.release)
	require.Eventually(t, func() bool {
		grant, err := r.GetOpenAIOAuthOSCredential(t.Context(), linux.ID, OpenAIOSWindows)
		return err == nil && grant.Revision == 2
	}, 3*time.Second, 10*time.Millisecond)
	worker.Stop()
	require.Equal(t, 1, pauseCache.deleteCalls)
	require.Equal(t, int32(1), cache.lockCalled)
	require.NotContains(t, cache.tokens, OpenAITokenCacheKey(linux))
	require.Equal(t, "linux-rotated", r.account.GetOpenAIAccessToken())
	require.Equal(t, StatusActive, r.account.Status)
}

func TestOpenAIOAuthRuntimeExpired401RefreshOutcomes(t *testing.T) {
	for _, tt := range []struct {
		name      string
		failure   string
		wantCalls int
		wantError bool
	}{
		{"rejected", "invalid_grant", 1, true},
		{"reused", "refresh_token_reused", 1, true},
		{"timeout", "upstream timeout", 1, false},
		{"client", "invalid_client", 1, false},
		{"new revision", "invalid_grant", 0, false},
		{"reauthorized during refresh", "refresh_token_invalidated", 1, false},
		{"lock held", "invalid_grant", 0, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newOpenAIOSRuntimeRepo()
			account, err := ResolveOpenAIOAuthCredentialAccount(t.Context(), r, r.account, OpenAIOSLinux)
			require.NoError(t, err)
			queue := make(chan openAIExpiredToken, 1)
			limits := NewRateLimitService(r, nil, nil, nil, nil)
			limits.expiredOpenAITokens = queue
			require.True(t, limits.HandleUpstreamError(t.Context(), account, 401, nil, []byte(`{"error":{"code":"token_expired"}}`)))
			require.Len(t, queue, 1)
			require.WithinDuration(t, time.Now().Add(10*time.Minute), *r.account.TempUnschedulableUntil, time.Second)
			cache := newOpenAITokenCacheStub()
			cache.lockAcquired = tt.name != "lock held"
			executor := &refreshAPIExecutorStub{err: errors.New(tt.failure)}
			switch tt.name {
			case "new revision":
				r.slots[OpenAIOSLinux].Revision++
			case "reauthorized during refresh":
				executor.onRefresh = func() { r.slots[OpenAIOSLinux].AuthorizationGeneration = "replacement" }
			}
			provider := NewOpenAITokenProvider(r, cache, nil)
			api := NewOAuthRefreshAPI(r, cache)
			provider.SetRefreshAPI(api, executor)
			pauseCache := &tempUnschedCacheStub{}
			worker := NewTokenRefreshService(r, nil, nil, nil, nil, nil, nil, nil, pauseCache)
			worker.SetRefreshAPI(api)
			t.Cleanup(worker.Stop)
			worker.refreshExpiredOpenAIToken(provider, <-queue)
			require.Equal(t, tt.wantCalls, executor.refreshCalls)
			require.Equal(t, tt.wantError, pauseCache.deleteCalls == 1)
			require.Equal(t, tt.wantError, r.account.Status == StatusError)
			require.Equal(t, !tt.wantError, r.account.Schedulable)
			require.Zero(t, r.globalErrors)
		})
	}
}

func TestOpenAIOAuthRuntime403PreservesEscalationAndHTMLExemption(t *testing.T) {
	r := newOpenAIOSRuntimeRepo()
	snapshot, err := ResolveOpenAIOAuthCredentialAccount(context.Background(), r, r.account, OpenAIOSLinux)
	require.NoError(t, err)
	s := NewRateLimitService(r, nil, nil, nil, nil)
	counter := &openAI403CounterCacheStub{counts: []int64{1, 2, 3}}
	s.SetOpenAI403CounterCache(counter)
	require.False(t, s.HandleUpstreamError(context.Background(), snapshot, 403, nil, []byte("<!doctype html><html>blocked</html>")))
	require.Len(t, counter.counts, 3)
	for i := 1; i <= 3; i++ {
		require.True(t, s.HandleUpstreamError(context.Background(), snapshot, 403, nil, []byte(`{"error":{"message":"workspace forbidden"}}`)))
		if i < 3 {
			require.Equal(t, StatusActive, r.account.Status)
			require.WithinDuration(t, time.Now().Add(10*time.Minute), *r.account.TempUnschedulableUntil, time.Second)
		}
	}
	require.Equal(t, StatusError, r.account.Status)
	require.False(t, r.account.Schedulable)
	require.Contains(t, r.account.ErrorMessage, "consecutive_403=3/3")
	require.Equal(t, OpenAIOAuthAuthorizationAuthorized, r.slots[OpenAIOSWindows].Status)
}

func TestOpenAIOAuthRuntimePoliciesRemainEffective(t *testing.T) {
	for _, model := range []string{"", "gpt-test"} {
		r := newOpenAIOSRuntimeRepo()
		r.account.Credentials["temp_unschedulable_enabled"] = true
		r.account.Credentials["temp_unschedulable_rules"] = []any{map[string]any{"error_code": http.StatusForbidden, "keywords": []any{"forbidden"}, "duration_minutes": 7}}
		snapshot, err := ResolveOpenAIOAuthCredentialAccount(context.Background(), r, r.account, OpenAIOSLinux)
		require.NoError(t, err)
		s := NewRateLimitService(r, nil, nil, nil, nil)
		require.Equal(t, ErrorPolicyTempUnscheduled, s.CheckErrorPolicy(context.Background(), snapshot, 403, []byte(`{"error":{"message":"forbidden"}}`), model))
		require.Equal(t, StatusActive, r.account.Status)
		if model == "" {
			require.WithinDuration(t, time.Now().Add(7*time.Minute), *r.account.TempUnschedulableUntil, time.Second)
		} else {
			require.Nil(t, r.account.TempUnschedulableUntil)
			require.True(t, hasNonEmptyMapValue(r.account.Extra, "model_rate_limits"))
		}
	}
}

func TestOpenAIOAuthRuntimeTempUnschedScopePreservesAuthorizationFence(t *testing.T) {
	for _, scope := range []string{TempUnschedScopeAccount, TempUnschedScopeModel} {
		for _, stale := range []bool{false, true} {
			t.Run(scope+map[bool]string{false: "/current", true: "/stale"}[stale], func(t *testing.T) {
				r := &openAIOAuthRuntimeChangeRecorder{openAIOSRuntimeRepo: newOpenAIOSRuntimeRepo()}
				r.account.Credentials["temp_unschedulable_enabled"] = true
				r.account.Credentials["temp_unschedulable_rules"] = []any{map[string]any{
					"error_code": 503, "keywords": []any{"unavailable"}, "duration_minutes": 7, "scope": scope,
				}}
				snapshot, err := ResolveOpenAIOAuthCredentialAccount(context.Background(), r, r.account, OpenAIOSLinux)
				require.NoError(t, err)
				if stale {
					r.slots[OpenAIOSWindows].Revision++
				}
				s := NewRateLimitService(r, nil, nil, nil, nil)
				require.Equal(t, ErrorPolicyTempUnscheduled, s.CheckErrorPolicy(context.Background(), snapshot, 503, []byte(`{"error":{"message":"unavailable"}}`), "gpt-test"))
				if scope == TempUnschedScopeModel {
					require.Equal(t, OpenAIOAuthAccountStateModelCooldown, r.change.Kind)
					require.Equal(t, "gpt-test", r.change.ModelKey)
					require.Nil(t, r.account.TempUnschedulableUntil)
					require.Equal(t, !stale, hasNonEmptyMapValue(r.account.Extra, "model_rate_limits"))
				} else {
					require.Equal(t, OpenAIOAuthAccountStateCooldown, r.change.Kind)
					require.False(t, hasNonEmptyMapValue(r.account.Extra, "model_rate_limits"))
					if stale {
						require.Nil(t, r.account.TempUnschedulableUntil)
					} else {
						require.WithinDuration(t, time.Now().Add(7*time.Minute), *r.account.TempUnschedulableUntil, time.Second)
					}
				}
				require.Equal(t, StatusActive, r.account.Status)
			})
		}
	}
}

func TestOpenAIOAuthRuntimeSuccessfulTestRestoresAccountAndRejectsLateResults(t *testing.T) {
	for _, stale := range []bool{false, true} {
		r := newOpenAIOSRuntimeRepo()
		snapshot, err := ResolveOpenAIOAuthCredentialAccount(context.Background(), r, r.account, OpenAIOSLinux)
		require.NoError(t, err)
		until := time.Now().Add(time.Hour)
		r.account.Status, r.account.ErrorMessage, r.account.Schedulable = StatusError, "old error", false
		r.account.RateLimitedAt, r.account.RateLimitResetAt, r.account.OverloadUntil, r.account.TempUnschedulableUntil = &until, &until, &until, &until
		r.account.Extra = map[string]any{"model_rate_limits": map[string]any{"model": "limited"}, "antigravity_quota_scopes": map[string]any{"scope": "limited"}}
		// Legacy metadata must not impose a second authorization gate on recovery.
		r.slots[OpenAIOSWindows].Status = OpenAIOAuthAuthorizationReauthRequired
		if stale {
			r.slots[OpenAIOSWindows].Revision++
		}
		s := NewRateLimitService(r, nil, nil, nil, nil)
		counter, blocker := &openAI403CounterCacheStub{}, &runtimeBlockRecorder{}
		s.SetOpenAI403CounterCache(counter)
		s.SetAccountRuntimeBlocker(blocker)
		result, err := s.RecoverOpenAIOAuthOSAfterSuccessfulTest(context.Background(), snapshot)
		require.NoError(t, err)
		require.Equal(t, !stale, result.ClearedError)
		require.Equal(t, !stale, result.ClearedRateLimit)
		if stale {
			require.Equal(t, StatusError, r.account.Status)
			require.NotNil(t, r.account.TempUnschedulableUntil)
			require.Empty(t, blocker.clearedIDs)
			require.Empty(t, counter.resetCalls)
		} else {
			require.Equal(t, StatusActive, r.account.Status)
			require.False(t, r.account.Schedulable, "baseline recovery does not change the scheduling toggle")
			require.False(t, hasRecoverableRuntimeState(r.account))
			require.Equal(t, []int64{r.account.ID}, blocker.clearedIDs)
			require.Equal(t, []int64{r.account.ID}, counter.resetCalls)
		}
	}
}

type openAIOAuthRuntimeChangeRecorder struct {
	*openAIOSRuntimeRepo
	change OpenAIOAuthAccountStateChange
}

func (r *openAIOAuthRuntimeChangeRecorder) MutateOpenAIOAuthAccountStateIfUnchanged(ctx context.Context, id int64, snapshot OpenAIOAuthAccountStateSnapshot, change OpenAIOAuthAccountStateChange) (*OpenAIOAuthAccountStateResult, error) {
	r.change = change
	return r.openAIOSRuntimeRepo.MutateOpenAIOAuthAccountStateIfUnchanged(ctx, id, snapshot, change)
}

func TestOpenAIOAuthRuntimeReauthorizationOwnsOnlyAuthenticationErrors(t *testing.T) {
	for _, tc := range []struct {
		status      int
		body        string
		authFailure bool
	}{
		{401, `{"error":{"code":"token_revoked"}}`, true},
		{403, `{"error":{"message":"forbidden"}}`, true},
		{402, `{"error":{"message":"billing problem"}}`, false},
	} {
		r := &openAIOAuthRuntimeChangeRecorder{openAIOSRuntimeRepo: newOpenAIOSRuntimeRepo()}
		account, err := ResolveOpenAIOAuthCredentialAccount(context.Background(), r, r.account, OpenAIOSLinux)
		require.NoError(t, err)
		s := NewRateLimitService(r, nil, nil, nil, nil)
		require.True(t, s.HandleUpstreamError(context.Background(), account, tc.status, nil, []byte(tc.body)))
		require.Equal(t, tc.authFailure, r.change.AuthFailure)
	}
}
