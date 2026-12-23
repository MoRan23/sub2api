package service

import (
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
)

// Public schedules contain only resolved prices. Never serialize an admin
// period (which includes disabled offers and minimum prices) to a user.
type GroupRateSchedule struct {
	ObservedAt            time.Time         `json:"observed_at"`
	Timezone              string            `json:"timezone"`
	RegularRateMultiplier float64           `json:"regular_rate_multiplier"`
	ImageRateMultiplier   *float64          `json:"image_rate_multiplier,omitempty"`
	VideoRateMultiplier   *float64          `json:"video_rate_multiplier,omitempty"`
	Periods               []GroupRatePeriod `json:"periods"`
}

type GroupRatePeriod struct {
	StartsAt            time.Time `json:"starts_at"`
	EndsAt              time.Time `json:"ends_at"`
	RateMultiplier      float64   `json:"rate_multiplier"`
	GroupRateMultiplier float64   `json:"group_rate_multiplier"`
	ImageRateMultiplier *float64  `json:"image_rate_multiplier,omitempty"`
	VideoRateMultiplier *float64  `json:"video_rate_multiplier,omitempty"`
}

func (g *Group) RateSchedule(userRates map[int64]float64, at time.Time) *GroupRateSchedule {
	if g == nil || len(g.TemporaryRates) == 0 {
		return nil
	}
	regular, ok := userRates[g.ID]
	if !ok {
		regular = g.RateMultiplier
	}
	schedule := &GroupRateSchedule{ObservedAt: at.UTC(), Timezone: timezone.Name(), RegularRateMultiplier: regular}
	if g.ImageRateIndependent {
		schedule.ImageRateMultiplier = cloneUsageBillingScalar(&g.ImageRateMultiplier)
	}
	if g.VideoRateIndependent {
		schedule.VideoRateMultiplier = cloneUsageBillingScalar(&g.VideoRateMultiplier)
	}
	for i := range g.TemporaryRates {
		r := &g.TemporaryRates[i]
		if !r.Enabled || !at.Before(r.EndsAt) {
			continue
		}
		rates := g.billingRates(regular, r)
		period := GroupRatePeriod{
			StartsAt: r.StartsAt.In(timezone.Location()), EndsAt: r.EndsAt.In(timezone.Location()),
			RateMultiplier: rates.Base, GroupRateMultiplier: withRateFloor(r.RateMultiplier, r.MinRateMultiplier),
		}
		if g.ImageRateIndependent && r.ImageRateMultiplier != nil {
			period.ImageRateMultiplier = &rates.Image
		}
		if g.VideoRateIndependent && r.VideoRateMultiplier != nil {
			period.VideoRateMultiplier = &rates.Video
		}
		schedule.Periods = append(schedule.Periods, period)
	}
	if len(schedule.Periods) == 0 {
		return nil
	}
	return schedule
}
