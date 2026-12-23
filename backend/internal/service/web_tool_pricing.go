package service

import (
	"context"
	"errors"
	"math"
	"time"
)

// WebToolPricing is resolved only after a real tool call. Target group settings
// are used for routing and pricing, never for the user's access or wallet.
type WebToolPricing struct {
	Group      *Group
	Multiplier float64
	At         time.Time
}

func (s *OpenAIGatewayService) ResolveWebToolPricing(ctx context.Context, key *APIKey, target int64) (*WebToolPricing, error) {
	if key == nil || key.Group == nil || key.User == nil || s.channelService == nil || s.channelService.groupRepo == nil {
		return nil, errors.New("web tool group is unavailable")
	}
	if target == 0 {
		target = key.Group.ID
	}
	group, err := s.channelService.groupRepo.GetByIDLite(ctx, target)
	if err != nil || group == nil || group.ID != target || !group.IsActive() {
		return nil, errors.New("web tool group is unavailable")
	}
	rate := s.ResolveUserGroupRateMultiplier(ctx, key.UserID, group.ID, group.RateMultiplier)
	if rate < 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
		return nil, errors.New("invalid web tool rate")
	}
	return &WebToolPricing{Group: group, Multiplier: rate, At: inflightPricingAt(ctx)}, nil
}

func (p *WebToolPricing) AppliedMultiplier() float64 {
	return p.Group.BillingRatesAt(p.Multiplier, p.At).Base
}

func (p *WebToolPricing) UnitPrice(provider, operation string) float64 {
	if provider == PlatformDeepseek {
		if operation == "fetch" {
			return p.Group.GetDeepSeekFetchPricePer1K() / 1000
		}
		return p.Group.GetDeepSeekSearchPricePer1K() / 1000
	}
	if p.Group.WebSearchPricePerCall != nil {
		return *p.Group.WebSearchPricePerCall
	}
	return defaultWebSearchPricePerCall
}

// PartialHostedWebToolUsage recovers only costs confirmed by the target's
// response when Forward discards an interrupted stream's normal result.
func (s *OpenAIGatewayService) PartialHostedWebToolUsage(data []byte, calls int, model string, account *Account) *OpenAIForwardResult {
	usage, ok := extractOpenAIUsageFromJSONBytes(data)
	if !ok {
		usage = *s.parseSSEUsageFromBody(string(data))
	}
	if calls == 0 && !openAIUsageHasTokens(&usage) {
		return nil
	}
	return &OpenAIForwardResult{Model: model, UpstreamModel: account.GetMappedModel(model), Usage: usage, Stream: true}
}

// RecordWebToolUsage settles synchronously while the child reservation is
// held. Never re-dispatch a completed tool on a settlement error.
func (s *OpenAIGatewayService) RecordWebToolUsage(ctx context.Context, input OpenAIRecordUsageInput, pricing *WebToolPricing) error {
	result := input.Result
	if result == nil || result.WebToolDelegation == nil || pricing == nil || input.Account == nil ||
		input.Account.IsCodexEngine() || input.APIKey == nil || input.APIKey.Group == nil {
		return errors.New("invalid delegated web tool usage")
	}
	detail := result.WebToolDelegation
	detail.TargetGroupID = pricing.Group.ID
	detail.TargetGroup = pricing.Group.Name
	detail.Provider = input.Account.Platform
	detail.UnitPrice = pricing.UnitPrice(detail.Provider, detail.Operation)
	input.PricingAt = pricing.At
	input.QuotaPlatform = input.Account.Platform
	if detail.Provider == PlatformDeepseek {
		if result.DeepSeekToolUsage == nil {
			return errors.New("missing DeepSeek tool cost")
		}
		detail.ToolCost = detail.UnitPrice * pricing.AppliedMultiplier()
		return s.recordDeepSeekToolUsage(ctx, &input)
	}
	if detail.Provider != PlatformOpenAI {
		return errors.New("unsupported delegated search provider")
	}
	input.webToolPricing = pricing
	if detail.Mode == "alpha" {
		result.WebSearchCalls = 1
	}
	if detail.Mode == "hosted" {
		// Token billing must run even if this turn also used the search tool.
		result.WebSearchCalls = 0
	}
	return s.RecordUsage(ctx, &input)
}
