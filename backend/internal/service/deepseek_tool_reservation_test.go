//go:build unit

package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestReserveFixedChargeTotalQuota(t *testing.T) {
	for _, permanent := range []bool{false, true} {
		name := "finite"
		if permanent {
			name = "permanent"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			group := &Group{ID: 2, SubscriptionType: SubscriptionTypeTotalQuota, TotalQuotaNoExpiry: permanent}
			sub := &UserSubscription{ID: 3, Status: SubscriptionStatusActive, TotalLimitUSD: 100, TotalRemainingUSD: 0.005}
			if !permanent {
				sub.ExpiresAt = new(time.Now().Add(time.Hour))
			}
			cache := &fixedChargeCacheStub{sub: &SubscriptionCacheData{Status: SubscriptionStatusActive, TotalRemaining: 100}}
			cfg := &config.Config{}
			cfg.Billing.InflightReservation.Enabled = true
			svc := NewBillingCacheService(cache, nil, &fixedChargeSubscriptionRepoStub{sub: sub}, nil, nil, nil, cfg, nil)
			t.Cleanup(svc.Stop)
			user := &User{ID: 1}

			_, err := svc.ReserveFixedCharge(ctx, user, nil, group, sub, 0.0051)
			require.ErrorIs(t, err, ErrTotalLimitExceeded, "use current quota lots, not stale cache or total limit minus used")
			first, err := svc.ReserveFixedCharge(ctx, user, nil, group, sub, 0.003)
			require.NoError(t, err)
			require.NotNil(t, first)
			var wg sync.WaitGroup
			results := make(chan error, 8)
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					reservation, reserveErr := svc.ReserveFixedCharge(ctx, user, nil, group, sub, 0.003)
					reservation.Release()
					results <- reserveErr
				}()
			}
			wg.Wait()
			close(results)
			for err := range results {
				require.ErrorIs(t, err, ErrTotalLimitExceeded)
			}
			first.Release()
			exact, err := svc.ReserveFixedCharge(ctx, user, nil, group, sub, 0.005)
			require.NoError(t, err)
			exact.Release()
			for _, reservations := range cache.reserved {
				require.Empty(t, reservations)
			}
		})
	}
}
