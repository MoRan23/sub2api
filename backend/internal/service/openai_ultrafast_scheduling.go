package service

import (
	"context"
	"errors"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
)

type openAIUltrafastCandidatesContextKey struct{}

type openAIUltrafastCandidates struct {
	groupID  int64
	accounts CandidateSet
}

type openAIUltrafastFallbackContextKey struct{}

type openAIUltrafastPreferredPassContextKey struct{}

// Both passes reuse the scheduler's normal authorization, health, concurrency,
// and queue checks. Only their candidate pools differ.
func (s *OpenAIGatewayService) selectOpenAIUltrafastPreferred(
	ctx context.Context,
	req OpenAIAccountScheduleRequest,
	selectPass func(context.Context, map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error),
) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	group, _ := ctx.Value(ctxkey.Group).(*Group)
	if !IsGroupContextValid(group) || !group.ForceOpenAIUltrafast || !groupSupportsOpenAIFast(group.Platform) ||
		NormalizeOpenAICompatiblePlatform(req.Platform) != PlatformOpenAI || req.RequiredImageCapability != "" ||
		strings.TrimSpace(req.RequestedModel) == "" {
		return selectPass(ctx, req.ExcludedIDs)
	}
	if strings.TrimSpace(req.PreviousResponseID) != "" && !req.PreviousResponseCanMove {
		return selectPass(ctx, req.ExcludedIDs)
	}
	if kind, _ := ctx.Value(openAIGuardianPolicyContextKey{}).(string); kind != "" {
		return selectPass(ctx, req.ExcludedIDs)
	}
	if _, guardian := openAIGuardianParentAffinityFromContext(ctx); guardian {
		return selectPass(ctx, req.ExcludedIDs)
	}

	accounts, err := s.listSchedulableAccounts(ctx, req.GroupID, PlatformOpenAI)
	if err != nil {
		return nil, OpenAIAccountScheduleDecision{}, err
	}
	ctx = context.WithValue(ctx, openAIUltrafastCandidatesContextKey{}, openAIUltrafastCandidates{
		groupID: derefGroupID(req.GroupID), accounts: accounts,
	})
	preferredExcluded := make(map[int64]struct{}, len(accounts)+len(req.ExcludedIDs))
	fallbackExcluded := make(map[int64]struct{}, len(req.ExcludedIDs))
	for id := range req.ExcludedIDs {
		preferredExcluded[id] = struct{}{}
		fallbackExcluded[id] = struct{}{}
	}
	preferredCount := 0
	fallbackCount := 0
	for i := range accounts {
		account := accounts[i].Ref()
		if _, excluded := req.ExcludedIDs[account.ID]; excluded {
			continue
		}
		preferred := false
		// An explicit account Fast policy still overrides the group's UF policy.
		if account.Platform == PlatformOpenAI && account.IsSchedulable() &&
			(!account.IsForceOpenAIFastEnabled() || account.IsForceOpenAIUltrafastEnabled()) &&
			openAIGuardianPolicyKind(ctx, account) == "" {
			model := resolveOpenAIAccountUpstreamModelForRequest(account, req.RequestedModel, req.RequireCompact)
			capability := s.cachedOpenAIUltrafastCapability(ctx, account, model)
			preferred = capability == "supported"
			if capability == "unavailable" {
				s.warmOpenAIServiceTierSnapshot(ctx, account)
			}
		}
		if preferred {
			preferredCount++
			fallbackExcluded[account.ID] = struct{}{}
			continue
		}
		fallbackCount++
		preferredExcluded[account.ID] = struct{}{}
	}
	if preferredCount == 0 || fallbackCount == 0 {
		return selectPass(ctx, req.ExcludedIDs)
	}

	preferredCtx := context.WithValue(ctx, openAIUltrafastPreferredPassContextKey{}, true)
	var preferred *AccountSelectionResult
	var preferredDecision OpenAIAccountScheduleDecision
	for range min(preferredCount, openAIAccountSelectionProbeLimit) {
		selection, decision, selectErr := selectPass(preferredCtx, preferredExcluded)
		if selectErr != nil && !errors.Is(selectErr, ErrNoAvailableAccounts) && !errors.Is(selectErr, ErrNoAvailableCompactAccounts) {
			return nil, decision, selectErr
		}
		if selection != nil && selection.Acquired {
			return selection, decision, nil
		}
		if selection == nil || selection.WaitPlan == nil {
			break
		}
		if preferred == nil {
			preferred, preferredDecision = selection, decision
		}
		// Sticky shortcuts and the legacy priority selector may stop before
		// considering other UF accounts. A full load-balance pass already tried
		// the pool, so do not repeat its load queries for every busy account.
		if decision.Layer != openAIAccountScheduleLayerSessionSticky && decision.Layer != openAIAccountScheduleLayerPreviousResponse &&
			(s.getOpenAIAccountScheduler(ctx) != nil || s.schedulingConfig().LoadBatchEnabled) {
			break
		}
		if _, excluded := preferredExcluded[selection.Account.ID]; excluded {
			break
		}
		preferredExcluded[selection.Account.ID] = struct{}{}
	}
	// Capacity spillover must not replace an existing UF session binding. When
	// UF capacity returns, the next request should reuse the same warm account.
	fallbackCtx := ctx
	if preferred != nil && preferred.WaitPlan != nil {
		fallbackCtx = context.WithValue(ctx, openAIUltrafastFallbackContextKey{}, true)
	}
	fallback, fallbackDecision, fallbackErr := selectPass(fallbackCtx, fallbackExcluded)
	if fallbackErr != nil && !errors.Is(fallbackErr, ErrNoAvailableAccounts) && !errors.Is(fallbackErr, ErrNoAvailableCompactAccounts) {
		return nil, fallbackDecision, fallbackErr
	}
	if fallback != nil && fallback.Acquired {
		if preferred != nil {
			fallback.PreserveStickyBinding = true
		}
		return fallback, fallbackDecision, nil
	}
	if preferred != nil && preferred.WaitPlan != nil {
		return preferred, preferredDecision, nil
	}
	return fallback, fallbackDecision, fallbackErr
}
