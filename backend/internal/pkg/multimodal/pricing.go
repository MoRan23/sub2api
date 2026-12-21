package multimodal

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// PriceBook belongs to a group or channel; deactivating a model does not
// discard its prices. Missing map entries follow the next pricing source.
type PriceBook struct {
	Version   int64           `json:"version"`
	UpdatedAt time.Time       `json:"updated_at"`
	Rules     map[string]Rule `json:"rules"`
}

type Rule struct {
	Disabled       bool               `json:"disabled,omitempty"`
	Prices         map[string]float64 `json:"prices"`
	MinimumSeconds *float64           `json:"minimum_seconds,omitempty"`
	LongContext    *int64             `json:"long_context,omitempty"`
}

func (b PriceBook) Validate() error {
	for id, r := range b.Rules {
		if !ValidID(id) || r.LongContext != nil && *r.LongContext < 0 || r.MinimumSeconds != nil && (!ValidPrice(*r.MinimumSeconds) || *r.MinimumSeconds > 86400) {
			return ErrSpec
		}
		for k, v := range r.Prices {
			if !ValidPrice(v) || len(k) > 90 || k == "" || strings.TrimSpace(k) != k {
				return ErrPrice
			}
		}
	}
	return nil
}

type Price struct {
	Key       string    `json:"key"`
	Rate      *float64  `json:"rate"`
	Reference *float64  `json:"reference,omitempty"`
	Source    string    `json:"source"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Offer struct {
	ID             string   `json:"id"`
	RuleID         string   `json:"rule_id,omitempty"`
	Kind           string   `json:"kind"`
	Unit           string   `json:"unit"`
	Protocols      []string `json:"protocols"`
	Prices         []Price  `json:"prices"`
	MinimumSeconds float64  `json:"minimum_seconds,omitempty"`
	LongContext    int64    `json:"long_context,omitempty"`
	Version        string   `json:"version"`
	Status         string   `json:"status"`
}

func (m Model) Offer(group, channel PriceBook, version string) Offer {
	g, c := group.Rules[m.ID], channel.Rules[m.ID]
	o := Offer{ID: m.ID, Kind: m.Kind, Unit: m.Unit, Protocols: m.SupportedProtocols(), MinimumSeconds: m.MinimumSeconds,
		LongContext: m.LongContext, Version: fmt.Sprintf("%s:%d:%d", version, channel.Version, group.Version), Status: "unpriced"}
	for _, rule := range []Rule{c, g} {
		if rule.MinimumSeconds != nil {
			o.MinimumSeconds = *rule.MinimumSeconds
		}
		if rule.LongContext != nil {
			o.LongContext = *rule.LongContext
		}
	}
	tiers := m.Tiers
	if m.Kind == Text {
		tiers = slices.Clone(tiers)
		for _, prefix := range []string{"long_context.", "peak.", "off_peak.", "peak.long_context.", "off_peak.long_context."} {
			for _, key := range TokenFields {
				if !m.hasTier(prefix + key) {
					tiers = append(tiers, Tier{Key: prefix + key})
				}
			}
		}
	}
	for _, t := range tiers {
		p := Price{Key: t.Key, Rate: t.Price, Reference: t.Price, UpdatedAt: t.UpdatedAt, Source: "missing"}
		if t.Price != nil {
			p.Source = "catalog"
		}
		if t.Price != nil && t.Stale {
			p.Source = "stale"
		}
		if v, ok := c.Prices[t.Key]; ok {
			p.Rate = &v
			p.Source = "channel"
			p.UpdatedAt = channel.UpdatedAt
		}
		if v, ok := g.Prices[t.Key]; ok {
			p.Rate = &v
			p.Source = "group"
			p.UpdatedAt = group.UpdatedAt
		}
		// A fixed sale rate takes precedence over a period-specific catalog
		// discount. Keep the reference for upstream cost accounting.
		if m.Kind == Text && (p.Source == "catalog" || p.Source == "stale") {
			prefix, field, _ := strings.Cut(t.Key, ".")
			if prefix == "peak" || prefix == "off_peak" {
				field = strings.TrimPrefix(field, "long_context.")
				_, channelFixed := c.Prices[field]
				_, groupFixed := g.Prices[field]
				if channelFixed || groupFixed {
					p.Rate = nil
					p.Source = "missing"
				}
			}
		}
		o.Prices = append(o.Prices, p)
		if p.Rate != nil {
			o.Status = "ready"
		}
	}
	if m.Kind == Text && (!o.HasRate("input") || !o.HasRate("output")) {
		o.Status = "unpriced"
	}
	if m.Pending {
		o.Status = "unsupported"
	}
	if c.Disabled || g.Disabled {
		o.Status = "disabled"
	}
	return o
}

func (o Offer) Price(key string) Price {
	for _, p := range o.Prices {
		if p.Key == key {
			return p
		}
	}
	return Price{Key: key, Source: "missing"}
}

func (o Offer) HasRate(key string) bool { return o.Price(key).Rate != nil }

type TokensUsed struct {
	Input, Output, Read, Write int
}

type TextCost struct {
	Input, Output, Read, Write float64
	Reference                  *float64
}

func (c TextCost) Total() float64 { return c.Input + c.Output + c.Read + c.Write }

// TextRatesForContext resolves the same four prices for the plaza and billing,
// including the ordinary input tariff for models without a separate cache rate.
func (o Offer) TextRatesForContext(contextTokens int, peak bool) [4]Price {
	period := "off_peak."
	if peak {
		period = "peak."
	}
	prefixes := []string{period, ""}
	if o.LongContext > 0 && int64(contextTokens) > o.LongContext {
		prefixes = []string{period + "long_context.", "long_context.", period, ""}
	}
	var rates [4]Price
	for i, field := range TokenFields {
		for _, prefix := range prefixes {
			p := o.Price(prefix + field)
			if rates[i].Rate == nil && p.Rate != nil {
				rates[i].Rate, rates[i].Source = p.Rate, p.Source
			}
			if rates[i].Reference == nil {
				rates[i].Reference = p.Reference
			}
		}
		if i >= 2 {
			if rates[i].Rate == nil {
				rates[i].Rate = rates[0].Rate
			}
			if rates[i].Reference == nil {
				rates[i].Reference = rates[0].Reference
			}
		}
	}
	return rates
}

func (o Offer) TextCost(u TokensUsed, peak bool) (TextCost, error) {
	if o.Kind != Text || o.Status != "ready" {
		return TextCost{}, ErrPrice
	}
	rates := o.TextRatesForContext(u.Input+u.Read+u.Write, peak)
	var cost TextCost
	reference := 0.0
	cost.Reference = &reference
	for i, n := range []int{u.Input, u.Output, u.Read, u.Write} {
		if n <= 0 {
			continue
		}
		rate, base := rates[i].Rate, rates[i].Reference
		if rate == nil {
			return TextCost{}, ErrPrice
		}
		component := []*float64{&cost.Input, &cost.Output, &cost.Read, &cost.Write}[i]
		*component = *rate * float64(n) / 1e6
		if base == nil {
			cost.Reference = nil
			continue
		}
		reference += *base * float64(n) / 1e6
	}
	return cost, nil
}

// Plan is a cost and scheduling constraint, not the price charged to a user.
type Plan struct {
	ExpiresAt        *time.Time             `json:"expires_at,omitempty"`
	Models           map[string]Entitlement `json:"models"`
	Concurrency      int                    `json:"concurrency"`
	ImageConcurrency int                    `json:"image_concurrency,omitempty"`
	VideoConcurrency int                    `json:"video_concurrency,omitempty"`
	AllowPaid        bool                   `json:"allow_paid"`
}
type Entitlement struct {
	Resolution string  `json:"resolution,omitempty"`
	Seconds    float64 `json:"seconds,omitempty"`
}

func (p Plan) Validate() error {
	for _, limit := range []int{p.Concurrency, p.ImageConcurrency, p.VideoConcurrency} {
		if limit < 0 || limit > 100000 {
			return ErrSpec
		}
	}
	for id, e := range p.Models {
		if !ValidID(id) || !ValidPrice(e.Seconds) || e.Resolution != "" && resolutionRank(e.Resolution) == 0 {
			return ErrSpec
		}
	}
	return nil
}

func (p Plan) GenerationLimit(kind string, account int) int {
	switch kind {
	case Image:
		if p.ImageConcurrency == 0 {
			return 3
		}
		return p.ImageConcurrency
	case Video:
		if p.VideoConcurrency == 0 {
			return 1
		}
		return p.VideoConcurrency
	}
	if p.Concurrency > 0 && (account <= 0 || p.Concurrency < account) {
		return p.Concurrency
	}
	return account
}

func (p Plan) Includes(id string, now time.Time) bool {
	_, listed := p.Models[id]
	return listed && (p.ExpiresAt == nil || p.ExpiresAt.After(now))
}

func (p Plan) Covers(id string, s Spec, now time.Time) bool {
	e, ok := p.Models[id]
	if !ok || p.ExpiresAt != nil && !p.ExpiresAt.After(now) {
		return false
	}
	if e.Seconds > 0 && (s.Seconds <= 0 || s.Seconds > e.Seconds) {
		return false
	}
	if e.Resolution != "" {
		actual := resolutionRank(s.Resolution)
		if actual == 0 || actual > resolutionRank(e.Resolution) {
			return false
		}
	}
	return true
}

// AllowsTier filters resolution tariffs, leaving pixel and quality prices for
// the final check against the concrete requested size.
func (e Entitlement) AllowsTier(key string) bool {
	label, _, _ := strings.Cut(key, " / ")
	rank := resolutionRank(label)
	return e.Resolution == "" || rank == 0 || rank <= resolutionRank(e.Resolution)
}

type Spec struct {
	Resolution string  `json:"resolution,omitempty"`
	Quality    string  `json:"quality,omitempty"`
	Pixels     int64   `json:"pixels,omitempty"`
	Seconds    float64 `json:"seconds,omitempty"`
	Count      int64   `json:"count,omitempty"`
	Characters int64   `json:"characters,omitempty"`
	Reference  bool    `json:"reference,omitempty"`
	Mode       string  `json:"mode,omitempty"`
}
type Meter struct {
	Spec
	ImagePixels []int64  `json:"image_pixels,omitempty"`
	Local       bool     `json:"local,omitempty"`
	Tokens      int64    `json:"tokens,omitempty"`
	Credits     float64  `json:"credits,omitempty"`
	Cost        *float64 `json:"cost,omitempty"`
}

type Quote struct {
	Price
	Version  string  `json:"version"`
	Unit     string  `json:"unit"`
	Quantity float64 `json:"quantity"`
	Amount   float64 `json:"amount"`
}

func (o Offer) rateFor(s Spec) Price {
	if len(o.Prices) == 1 && o.Prices[0].Key == "default" {
		return o.Prices[0]
	}
	switch o.Unit {
	case Tokens:
		return o.caseRate(fmt.Sprintf("%s / %t", s.Resolution, s.Reference))
	case PerImage:
		if s.Pixels > 0 {
			bound := int64(math.MaxInt64)
			chosen := "above"
			hasBuckets := false
			for _, tier := range o.Prices {
				var ceiling int64
				if n, _ := fmt.Sscanf(tier.Key, "up to %d", &ceiling); n == 1 {
					hasBuckets = true
					if s.Pixels <= ceiling && ceiling < bound {
						bound = ceiling
						chosen = tier.Key
					}
				}
			}
			if hasBuckets {
				return o.Price(chosen)
			}
		}
		if s.Quality != "" {
			if p := o.caseRate(s.Quality); p.Source != "" {
				return p
			}
		}
		return o.caseRate(s.Resolution)
	case Second:
		return o.caseRate(s.Resolution)
	default:
		return o.Price(s.Mode)
	}
}
func (o Offer) caseRate(key string) Price {
	for _, p := range o.Prices {
		if strings.EqualFold(key, p.Key) {
			return p
		}
	}
	return Price{}
}

func (o Offer) UsesPixelPrices() bool {
	return o.Unit == PerImage && slices.ContainsFunc(o.Prices, func(p Price) bool {
		return strings.HasPrefix(p.Key, "up to ")
	})
}

// CheckPrice validates the tariff without predicting the final quantity.
func (o Offer) CheckPrice(s Spec) error {
	if o.Status != "ready" {
		return ErrPrice
	}
	if o.UsesPixelPrices() && s.Pixels == 0 {
		// The exact bracket is only known after the image has been rendered.
		for _, p := range o.Prices {
			if p.Rate == nil {
				return ErrPrice
			}
		}
		return nil
	}
	if o.rateFor(s).Rate == nil {
		return ErrPrice
	}
	return nil
}

// Quote applies the price snapshot to completed work only.
func (o Offer) Quote(m Meter) (Quote, error) {
	if len(m.ImagePixels) > 0 && o.UsesPixelPrices() {
		if int64(len(m.ImagePixels)) != m.Count {
			return Quote{}, ErrMeter
		}
		combined := Quote{Version: o.Version, Unit: o.Unit, Quantity: float64(m.Count)}
		for i, pixels := range m.ImagePixels {
			if pixels <= 0 {
				return Quote{}, ErrMeter
			}
			p := o.rateFor(Spec{Pixels: pixels})
			if o.Status != "ready" || p.Rate == nil {
				return Quote{}, ErrPrice
			}
			if i == 0 {
				combined.Price = p
			}
			if combined.Key != p.Key {
				combined.Price = Price{Key: "mixed"}
			}
			combined.Amount += *p.Rate
		}
		if !ValidPrice(combined.Amount) {
			return Quote{}, ErrPrice
		}
		return combined, nil
	}
	if m.Pixels <= 0 && o.UsesPixelPrices() {
		return Quote{}, ErrMeter
	}
	p := o.rateFor(m.Spec)
	if o.Status != "ready" || p.Rate == nil {
		return Quote{}, ErrPrice
	}
	var qty float64
	switch o.Unit {
	case Tokens:
		qty = float64(m.Tokens) / 1e6
	case PerImage:
		qty = float64(m.Count)
	case TaskUnit:
		qty = 1
	case Characters:
		qty = float64(m.Characters) / 1000
	case Second:
		if m.Seconds > 0 {
			qty = math.Max(m.Seconds, o.MinimumSeconds)
		}
	case Minute:
		qty = m.Seconds / 60
	case Credit:
		qty = m.Credits
	default:
		return Quote{}, ErrPrice
	}
	if qty <= 0 || math.IsNaN(qty) || math.IsInf(qty, 0) {
		return Quote{}, ErrMeter
	}
	amount := qty * *p.Rate
	if !ValidPrice(amount) {
		return Quote{}, errors.New("amount outside billing range")
	}
	return Quote{Price: p, Version: o.Version, Unit: o.Unit, Quantity: qty, Amount: amount}, nil
}
