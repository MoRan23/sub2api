package service

import (
	"context"
	"maps"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
)

type mediaTextRoute struct {
	offer       mm.Offer
	card        *ChannelModelPricing
	reference   mm.Offer
	target      string
	protocols   []string
	covered     bool
	concurrency int
	revision    string
}

type mediaRoutesKey struct{}

func (s *MultimodalService) textRoutes(ctx context.Context, groupID int64, name string) (map[int64]*mediaTextRoute, error) {
	g, err := s.group(ctx, "group", groupID, true)
	if err != nil {
		return nil, err
	}
	routes := map[int64]*mediaTextRoute{}
	offer := g.offer(name)
	if offer.Status != "ready" || offer.Kind != mm.Text {
		return routes, nil
	}
	card := g.textCard(name)
	now := time.Now()
	for _, candidate := range g.accounts {
		a := candidate.account
		if !a.IsModelSupported(name) {
			continue
		}
		model := a.GetMappedModel(name)
		m, ok := candidate.catalog.Models[model]
		if !ok || m.Kind != mm.Text || m.Pending || !g.enabled(model) {
			continue
		}
		covered := candidate.plan.Covers(model, mm.Spec{}, now)
		if !covered && !candidate.plan.AllowPaid {
			continue
		}
		route := &mediaTextRoute{offer: offer, card: card, target: model, protocols: m.Protocols, covered: covered, concurrency: candidate.plan.Concurrency, revision: mediaRevision(a)}
		if !covered {
			route.reference = m.Offer(mm.PriceBook{}, mm.PriceBook{}, candidate.catalog.Version)
		}
		routes[a.ID] = route
	}
	return routes, nil
}

type mediaSelectFunc func(context.Context, map[int64]struct{}) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error)

func (s *MultimodalService) selectText(ctx context.Context, gid *int64, model, previous string, excluded map[int64]struct{}, selectFn mediaSelectFunc) (*AccountSelectionResult, OpenAIAccountScheduleDecision, error) {
	var decision OpenAIAccountScheduleDecision
	if gid == nil || s == nil {
		return nil, decision, ErrNoAvailableAccounts
	}
	routes, err := s.textRoutes(ctx, *gid, model)
	if err != nil {
		return nil, decision, err
	}
	if len(routes) == 0 {
		return nil, decision, ErrNoAvailableAccounts
	}
	ctx = context.WithValue(ctx, mediaRoutesKey{}, routes)
	// A continuation may belong to a paid account. Let the scheduler resolve
	// ownership before putting entitlement preference ahead of load balancing.
	passes := []bool{true, false}
	if previous != "" {
		passes = []bool{false}
	}
	var waiting *AccountSelectionResult
	var waitDecision OpenAIAccountScheduleDecision
	for _, coveredOnly := range passes {
		skip := make(map[int64]struct{}, len(excluded))
		maps.Copy(skip, excluded)
		possible := 0
		for id, route := range routes {
			if _, failed := excluded[id]; failed {
				continue
			}
			if coveredOnly && !route.covered {
				skip[id] = struct{}{}
				continue
			}
			if previous != "" || route.covered == coveredOnly {
				possible++
			}
		}
		if possible == 0 {
			continue
		}

		for {
			result, d, e := selectFn(ctx, skip)
			decision, err = d, e
			if e != nil || result == nil || result.Account == nil {
				break
			}
			a := result.Account
			route := routes[a.ID]
			_, disallowed := skip[a.ID]
			if disallowed || route == nil || route.revision != mediaRevision(a) || a.Platform != PlatformMultimodal || a.GetMappedModel(model) != route.target {
				if result.ReleaseFunc != nil {
					result.ReleaseFunc()
				}
				if disallowed || previous != "" {
					return nil, d, ErrNoAvailableAccounts
				}
				skip[a.ID] = struct{}{}
				continue
			}
			selected := *a
			selected.mediaText = route
			if limit := route.concurrency; limit > 0 && (selected.Concurrency <= 0 || limit < selected.Concurrency) {
				selected.Concurrency = limit
				if result.WaitPlan != nil {
					result.WaitPlan.MaxConcurrency = limit
				}
			}
			result.Account = &selected
			if result.Acquired || !coveredOnly && waiting == nil {
				return result, d, nil
			}
			if waiting == nil {
				waiting = result
				waitDecision = d
			}
			break
		}
	}
	if waiting != nil {
		return waiting, waitDecision, nil
	}
	if err == nil {
		err = ErrNoAvailableAccounts
	}
	return nil, decision, err
}

func mediaRoutes(ctx context.Context) map[int64]*mediaTextRoute {
	routes, _ := ctx.Value(mediaRoutesKey{}).(map[int64]*mediaTextRoute)
	return routes
}

type mediaBillingKey struct{}

func (r *mediaTextRoute) accountCost(tokens UsageTokens, peak bool) *float64 {
	if r.covered {
		return new(float64)
	}
	u := mm.TokensUsed{Input: tokens.InputTokens, Output: tokens.OutputTokens, Read: tokens.CacheReadTokens, Write: tokens.CacheCreationTokens}
	cost, err := r.reference.TextCost(u, peak)
	if err != nil {
		return nil
	}
	return cost.Reference
}

func (r *mediaTextRoute) cost(input CostInput, peak bool) (*CostBreakdown, error) {
	contextTokens := input.Tokens.InputTokens + input.Tokens.CacheReadTokens + input.Tokens.CacheCreationTokens
	pricing := r.pricing(contextTokens, peak)
	if pricing == nil {
		return nil, mm.ErrPrice
	}
	// Catalog prices have no built-in Fast/Flex surcharge or discount.
	// Only apply service tiers for which the channel specifies a multiplier.
	tier := normalizeBillingServiceTier(input.ServiceTier)
	switch {
	case (tier == "priority" || tier == "fast") && pricing.FastMultiplier == nil,
		tier == "flex" && pricing.FlexMultiplier == nil,
		tier == OpenAIFastTierUltrafast && pricing.UltrafastMultiplierOverride == nil:
		tier = ""
	}
	var billing BillingService
	cost := billing.computeTokenBreakdown(pricing, input.Tokens, input.RateMultiplier, tier, false)
	cost.BillingMode = string(BillingModeToken)
	cost.LongContextBillingApplied = r.offer.LongContext > 0 && int64(contextTokens) > r.offer.LongContext
	if r.card != nil {
		applyCostBreakdownMultiplier(cost, r.card.TimePricing.MultiplierAt(input.PricingAt))
		applyCostBreakdownMultiplier(cost, reasoningEffortBillingMultiplier(input.ReasoningEffort, pricing.ReasoningEffortMultipliers))
	}
	return cost, nil
}
