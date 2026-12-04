package repository

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestSameAttributionGroupIDs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		current []int64
		target  []int64
		want    bool
	}{
		{name: "empty", current: nil, target: []int64{}, want: true},
		{name: "unchanged", current: []int64{3, 5}, target: []int64{3, 5}, want: true},
		{name: "reordered", current: []int64{3, 5}, target: []int64{5, 3}, want: true},
		{name: "added", current: []int64{3}, target: []int64{3, 5}},
		{name: "removed", current: []int64{3, 5}, target: []int64{3}},
		{name: "replaced", current: []int64{3, 5}, target: []int64{3, 7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, sameAttributionGroupIDs(tc.current, tc.target))
		})
	}
}

func TestSameAttributionGroupIDsSizeBoundaries(t *testing.T) {
	for _, size := range []int{16, 17, 64} {
		current := make([]int64, size)
		reversed := make([]int64, size)
		for i := range current {
			current[i] = int64(i + 1)
			reversed[i] = int64(size - i)
		}
		require.True(t, sameAttributionGroupIDs(current, reversed), "size=%d", size)
		reversed[size-1] = int64(size + 1)
		require.False(t, sameAttributionGroupIDs(current, reversed), "size=%d", size)
	}
}

func TestQQAttributionChangesIgnoreGroupOrder(t *testing.T) {
	before, reordered := []int64{3, 5}, []int64{5, 3}
	job := &service.AttributionJob{Result: service.AttributionResult{GroupsBefore: &before, GroupsAfter: &reordered}}
	require.Empty(t, qqAttributionChanges(job))

	changed := []int64{3, 7}
	job.Result.GroupsAfter = &changed
	require.Equal(t, []string{"已调整所属分组"}, qqAttributionChanges(job))
}
