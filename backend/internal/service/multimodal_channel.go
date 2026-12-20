package service

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	mm "github.com/Wei-Shaw/sub2api/internal/pkg/multimodal"
)

func (g *mediaGroup) card(name string) *ChannelModelPricing {
	return findPricingForModel(g.cards, PlatformMultimodal, strings.ToLower(name))
}

func (r *mediaTextRoute) fillPlaza(row *PlazaModel) {
	bounds := []int{int(r.offer.LongContext)}
	if r.card != nil {
		for _, interval := range r.card.Intervals {
			bounds = append(bounds, interval.MinTokens)
			if interval.MaxTokens != nil {
				bounds = append(bounds, *interval.MaxTokens)
			}
		}
	}
	slices.Sort(bounds)
	var sale, official []ContextPricingTier
	for _, segment := range buildContextSegments(bounds) {
		size := segment.min + 1
		p := r.pricing(size, false)
		tier := ContextPricingTier{MinTokens: segment.min, MaxTokens: segment.max, Input: &p.InputPricePerToken,
			Output: &p.OutputPricePerToken, CacheWrite: &p.CacheCreationPricePerToken, CacheRead: &p.CacheReadPricePerToken,
			CacheWrite12h: p.CacheCreation12hPricePerToken}
		if p.SupportsCacheBreakdown {
			tier.CacheWrite1h = &p.CacheCreation1hPrice
		}
		sale = append(sale, tier)
		rates := r.offer.TextRatesForContext(size, false)
		official = append(official, ContextPricingTier{MinTokens: segment.min, MaxTokens: segment.max,
			Input: perTokenReference(rates[0]), Output: perTokenReference(rates[1]),
			CacheRead: perTokenReference(rates[2]), CacheWrite: perTokenReference(rates[3])})
	}
	sale = mergeEqualContextTiers(sale)
	official = mergeEqualContextTiers(official)
	applyContextTierLabels(sale, contextBreakpointPlan{})
	applyContextTierLabels(official, contextBreakpointPlan{})
	row.Pricing = plazaPricingFromSchedule(r.card, &ContextPricingSchedule{Tiers: sale})
	row.TimePricing = resolvedTimePricingSchedule(&ResolvedPricing{Source: PricingSourceChannel, channelPricing: r.card})
	if len(sale) > 1 {
		row.LongContextBasis = ContextPricingBasisWholeRequest
	}
	ref := official[0]
	row.OfficialPricing = &PlazaOfficialPricing{InputPrice: ref.Input, OutputPrice: ref.Output, CacheReadPrice: ref.CacheRead, CacheWritePrice: ref.CacheWrite}
	if len(official) > 1 {
		row.OfficialPricing.Intervals = plazaIntervalsFromTiers(official)
	}
}

func perTokenReference(p mm.Price) *float64 {
	if p.Reference == nil {
		return nil
	}
	rate := *p.Reference / 1e6
	return &rate
}

func (g *mediaGroup) textCard(name string) *ChannelModelPricing {
	card := g.card(name)
	if card == nil || card.BillingMode != "" && card.BillingMode != BillingModeToken {
		return nil
	}
	return card
}

func (r *mediaTextRoute) pricing(contextTokens int, peak bool) *ModelPricing {
	if r.offer.Status != "ready" || r.offer.Kind != mm.Text {
		return nil
	}
	rates := r.offer.TextRatesForContext(contextTokens, peak)
	if rates[0].Rate == nil || rates[1].Rate == nil {
		return nil
	}
	base := &ModelPricing{
		InputPricePerToken: *rates[0].Rate / 1e6, OutputPricePerToken: *rates[1].Rate / 1e6,
		CacheReadPricePerToken: *rates[2].Rate / 1e6, CacheCreationPricePerToken: *rates[3].Rate / 1e6,
		CacheCreation5mPrice: *rates[3].Rate / 1e6, CacheCreation1hPrice: *rates[3].Rate / 1e6,
		CacheCreationPriceExplicit: true,
	}
	if r.card == nil {
		return base
	}
	// Base fields already include group and catalog tiers. Apply the remaining
	// channel features without looking up prices from unrelated platforms.
	card := *r.card
	card.InputPrice, card.OutputPrice, card.CacheReadPrice, card.CacheWritePrice = nil, nil, nil, nil
	var resolver ModelPricingResolver
	resolved := &ResolvedPricing{BasePricing: base, channelPricing: &card}
	resolver.applyTokenOverrides(&card, resolved)
	pricing := resolver.GetIntervalPricing(resolved, contextTokens)
	if rates[0].Source == "group" {
		pricing.InputPricePerToken = base.InputPricePerToken
	}
	if rates[1].Source == "group" {
		pricing.OutputPricePerToken = base.OutputPricePerToken
	}
	if rates[2].Source == "group" {
		pricing.CacheReadPricePerToken = base.CacheReadPricePerToken
	}
	if rates[3].Source == "group" {
		pricing.CacheCreationPricePerToken = base.CacheCreationPricePerToken
		pricing.CacheCreation5mPrice = base.CacheCreation5mPrice
	}
	return pricing
}

func (card *ChannelModelPricing) mediaRate(key string) *float64 {
	if iv := card.GetTierByLabel(key); iv != nil && iv.PerRequestPrice != nil {
		return iv.PerRequestPrice
	}
	return card.PerRequestPrice
}

// A channel card overrides only explicitly filled fields. Keep the catalog
// rates on the model for account cost and the group overrides above the card.
func (g *mediaGroup) offer(name string) mm.Offer {
	id := g.saleModel(name)
	m, ok := g.models[id]
	if !ok {
		return mm.Offer{}
	}
	version := g.versions[id]
	channel := g.channel
	if card := g.card(name); card != nil {
		rule := channel.Rules[id]
		prices := make(map[string]float64, len(rule.Prices)+len(m.Tiers))
		maps.Copy(prices, rule.Prices)
		if m.Kind == mm.Text && (card.BillingMode == BillingModeToken || card.BillingMode == "") {
			for i, rate := range []*float64{card.InputPrice, card.OutputPrice, card.CacheReadPrice, card.CacheWritePrice} {
				if rate != nil {
					prices[mm.TokenFields[i]] = *rate * 1e6
				}
			}
		}
		if m.Kind != mm.Text && (card.BillingMode == BillingModePerRequest ||
			m.Kind == mm.Image && card.BillingMode == BillingModeImage ||
			m.Kind == mm.Video && card.BillingMode == BillingModeVideo) {
			for _, tier := range m.Tiers {
				if rate := card.mediaRate(tier.Key); rate != nil {
					prices[tier.Key] = *rate
				}
			}
		}
		rule.Prices = prices
		channel.Rules = map[string]mm.Rule{id: rule}
		channel.UpdatedAt = card.UpdatedAt
		version += fmt.Sprintf(":%d:%d", card.ID, card.UpdatedAt.UnixNano())
	}
	offer := m.Offer(g.group, channel, version)
	if len(offer.Version) > 50 {
		offer.Version = "mm:" + shortHash([]byte(offer.Version))
	}
	return offer
}
