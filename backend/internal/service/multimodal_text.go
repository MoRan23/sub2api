package service

import (
	"context"
	"maps"
	"time"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
)

type mediaTextRoute struct {
	offer       mm.Offer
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
	offer := g.offer(g.saleModel(name))
	if offer.Status != "ready" || offer.Kind != mm.Text {
		return routes, nil
	}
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
		route := &mediaTextRoute{offer: offer, target: model, protocols: m.Protocols, covered: covered, concurrency: candidate.plan.Concurrency, revision: mediaRevision(a)}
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
			if route == nil || route.revision != mediaRevision(a) || a.Platform != PlatformMultimodal || a.GetMappedModel(model) != route.target {
				if result.ReleaseFunc != nil {
					result.ReleaseFunc()
				}
				if _, seen := skip[a.ID]; seen || previous != "" {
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

func (r *mediaTextRoute) cost(tokens UsageTokens, peak bool, multiplier float64) (*CostBreakdown, *float64, error) {
	u := mm.TokensUsed{Input: tokens.InputTokens, Output: tokens.OutputTokens, Read: tokens.CacheReadTokens, Write: tokens.CacheCreationTokens}
	price, err := r.offer.TextCost(u, peak)
	if err != nil {
		return nil, nil, err
	}
	var base *float64
	if r.covered {
		base = new(float64)
	}
	if !r.covered {
		if cost, e := r.reference.TextCost(u, peak); e == nil {
			base = cost.Reference
		}
	}
	return &CostBreakdown{InputCost: price.Input, OutputCost: price.Output, CacheReadCost: price.Read,
		CacheCreationCost: price.Write, TotalCost: price.Total(), ActualCost: price.Total() * multiplier, BillingMode: string(BillingModeToken),
		LongContextBillingApplied: r.offer.LongContext > 0 && int64(u.Input+u.Read+u.Write) > r.offer.LongContext}, base, nil
}
