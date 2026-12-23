package domain

import "time"

// GroupTemporaryRate is a one-off interval [StartsAt, EndsAt). Nil media
// overrides keep the regular independent price, including a free price.
type GroupTemporaryRate struct {
	Enabled                bool      `json:"enabled"`
	StartsAt               time.Time `json:"starts_at"`
	EndsAt                 time.Time `json:"ends_at"`
	RateMultiplier         float64   `json:"rate_multiplier"`
	MinRateMultiplier      *float64  `json:"min_rate_multiplier,omitempty"`
	ImageRateMultiplier    *float64  `json:"image_rate_multiplier,omitempty"`
	MinImageRateMultiplier *float64  `json:"min_image_rate_multiplier,omitempty"`
	VideoRateMultiplier    *float64  `json:"video_rate_multiplier,omitempty"`
	MinVideoRateMultiplier *float64  `json:"min_video_rate_multiplier,omitempty"`
}
