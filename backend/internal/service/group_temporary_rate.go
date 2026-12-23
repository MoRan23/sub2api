package service

import (
	"math"
	"slices"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

func cloneTemporaryRates(rates []GroupTemporaryRate) []GroupTemporaryRate {
	result := slices.Clone(rates)
	for i := range result {
		r := &result[i]
		r.MinRateMultiplier = cloneUsageBillingScalar(r.MinRateMultiplier)
		r.ImageRateMultiplier = cloneUsageBillingScalar(r.ImageRateMultiplier)
		r.MinImageRateMultiplier = cloneUsageBillingScalar(r.MinImageRateMultiplier)
		r.VideoRateMultiplier = cloneUsageBillingScalar(r.VideoRateMultiplier)
		r.MinVideoRateMultiplier = cloneUsageBillingScalar(r.MinVideoRateMultiplier)
	}
	return result
}

func normalizeTemporaryRates(input []GroupTemporaryRate) ([]GroupTemporaryRate, error) {
	invalid := func(message string) error {
		return infraerrors.BadRequest("INVALID_TEMPORARY_RATES", message)
	}
	if len(input) > 64 {
		return nil, invalid("temporary_rates supports at most 64 periods")
	}
	rates := cloneTemporaryRates(input)
	slices.SortStableFunc(rates, func(a, b GroupTemporaryRate) int { return a.StartsAt.Compare(b.StartsAt) })
	var lastEnd time.Time
	for i := range rates {
		r := &rates[i]
		r.StartsAt, r.EndsAt = r.StartsAt.UTC(), r.EndsAt.UTC()
		if r.StartsAt.IsZero() || !r.StartsAt.Before(r.EndsAt) ||
			!r.StartsAt.Equal(r.StartsAt.Truncate(time.Minute)) || !r.EndsAt.Equal(r.EndsAt.Truncate(time.Minute)) {
			return nil, invalid("temporary_rates requires whole minutes with starts_at before ends_at")
		}
		if r.Enabled {
			if r.StartsAt.Before(lastEnd) {
				return nil, invalid("enabled temporary_rates cannot overlap")
			}
			lastEnd = r.EndsAt
		}
		if !(r.RateMultiplier > 0) || math.IsInf(r.RateMultiplier, 0) {
			return nil, invalid("temporary rate_multiplier must be positive")
		}
		for _, value := range []*float64{r.MinRateMultiplier, r.ImageRateMultiplier, r.MinImageRateMultiplier, r.VideoRateMultiplier, r.MinVideoRateMultiplier} {
			if value != nil && (*value < 0 || math.IsNaN(*value) || math.IsInf(*value, 0)) {
				return nil, invalid("temporary media rates and minimum rates must be nonnegative")
			}
		}
		if (r.MinImageRateMultiplier != nil && r.ImageRateMultiplier == nil) || (r.MinVideoRateMultiplier != nil && r.VideoRateMultiplier == nil) {
			return nil, invalid("temporary media minimum requires its media rate")
		}
	}
	return rates, nil
}

// GroupBillingRates separates time-limited group pricing from the subscription
// peak factor. Only text and non-independent image tokens use Text.
type GroupBillingRates struct {
	Base, Text, Image, Video float64
}

func withRateFloor(rate float64, floor *float64) float64 {
	if floor != nil {
		return math.Max(rate, *floor)
	}
	return rate
}

func (g *Group) billingRates(regular float64, period *GroupTemporaryRate) GroupBillingRates {
	base := regular
	if period != nil {
		base = period.RateMultiplier
		if regular != g.RateMultiplier && g.RateMultiplier > 0 {
			base *= regular / g.RateMultiplier
		}
		base = withRateFloor(base, period.MinRateMultiplier)
	}
	key := &APIKey{Group: g}
	rates := GroupBillingRates{Base: base, Image: resolveImageRateMultiplier(key, base), Video: resolveVideoRateMultiplier(key, base)}
	if period != nil && g.ImageRateIndependent && period.ImageRateMultiplier != nil {
		rates.Image = withRateFloor(*period.ImageRateMultiplier, period.MinImageRateMultiplier)
	}
	if period != nil && g.VideoRateIndependent && period.VideoRateMultiplier != nil {
		rates.Video = withRateFloor(*period.VideoRateMultiplier, period.MinVideoRateMultiplier)
	}
	return rates
}

// BillingRatesAt takes the regular user override (or group default), never a
// previously adjusted rate. Keep the same pricing instant through retries.
func (g *Group) BillingRatesAt(regular float64, at time.Time) GroupBillingRates {
	rates := g.billingRates(regular, g.ActiveTemporaryRate(at))
	rates.Text = rates.Base * g.PeakMultiplierAt(at)
	return rates
}

func (g *Group) ActiveTemporaryRate(at time.Time) *GroupTemporaryRate {
	if g == nil {
		return nil
	}
	for i := range g.TemporaryRates {
		r := &g.TemporaryRates[i]
		if r.Enabled && !at.Before(r.StartsAt) && at.Before(r.EndsAt) {
			return r
		}
	}
	return nil
}
