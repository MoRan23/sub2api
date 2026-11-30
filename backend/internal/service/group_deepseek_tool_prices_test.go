//go:build unit

package service

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeepSeekToolPriceDefaultsAndNormalization(t *testing.T) {
	var group *Group
	require.Equal(t, 5.0, group.GetDeepSeekSearchPricePer1K())
	require.Equal(t, 5.0, group.GetDeepSeekFetchPricePer1K())
	for _, platform := range []string{PlatformDeepseek, PlatformComposite} {
		zero, negative, rounded := 0.0, -1.0, 1.234567891
		search, fetch, err := ResolveGroupDeepSeekToolPrices(platform, &zero, &rounded, nil)
		require.NoError(t, err)
		require.Equal(t, 0.0, *search)
		require.Equal(t, 1.23456789, *fetch)
		search, fetch, err = ResolveGroupDeepSeekToolPrices(platform, search, fetch, &GroupDeepSeekToolPricesUpdate{Search: &negative})
		require.NoError(t, err)
		require.Nil(t, search)
		require.Equal(t, 1.23456789, *fetch)
	}
	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 1e12} {
		_, _, err := ResolveGroupDeepSeekToolPrices(PlatformDeepseek, &value, nil, nil)
		require.Error(t, err)
	}
}

func TestAdminDeepSeekToolPricesCreateUpdateAndClone(t *testing.T) {
	ctx := context.Background()
	search, fetch := 3.12345678, 0.0
	repo := &groupRepoStubForAdmin{}
	invalidator := &authCacheInvalidatorStub{}
	svc := &adminServiceImpl{groupRepo: repo, authCacheInvalidator: invalidator}
	got, err := svc.CreateGroup(ctx, &CreateGroupInput{Name: "deepseek-tools", Platform: PlatformDeepseek, RateMultiplier: 1, DeepSeekSearchPricePer1K: &search, DeepSeekFetchPricePer1K: &fetch})
	require.NoError(t, err)
	got.ID = 1
	repo.getByID = got
	got, err = svc.UpdateGroup(ctx, 1, &UpdateGroupInput{Name: "renamed"})
	require.NoError(t, err)
	require.Equal(t, search, got.GetDeepSeekSearchPricePer1K())
	require.Equal(t, fetch, got.GetDeepSeekFetchPricePer1K())
	require.Equal(t, []int64{1}, invalidator.groupIDs)
	cloned := cloneGroupForDuplicate(got, "")
	require.Equal(t, got.DeepSeekSearchPricePer1K, cloned.DeepSeekSearchPricePer1K)
	require.NotSame(t, got.DeepSeekSearchPricePer1K, cloned.DeepSeekSearchPricePer1K)
	require.Nil(t, cloned.DeepSeekToolPricesUpdate)
	negative := -1.0
	got, err = svc.UpdateGroup(ctx, 1, &UpdateGroupInput{DeepSeekSearchPricePer1K: &negative})
	require.NoError(t, err)
	require.Nil(t, got.DeepSeekSearchPricePer1K)
	require.Equal(t, 5.0, got.GetDeepSeekSearchPricePer1K())
	require.Equal(t, 0.0, got.GetDeepSeekFetchPricePer1K())
}
