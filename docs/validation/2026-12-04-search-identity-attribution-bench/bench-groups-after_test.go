package repository

import "testing"

var attributionGroupMembershipBenchmarkResult bool

func BenchmarkAttributionGroupMembership(b *testing.B) {
	for _, fixture := range []struct {
		name string
		size int
	}{
		{name: "groups_2_reverse", size: 2},
		{name: "groups_16_reverse", size: 16},
	} {
		b.Run(fixture.name, func(b *testing.B) {
			current := make([]int64, fixture.size)
			target := make([]int64, fixture.size)
			for i := range current {
				current[i] = int64(i + 1)
				target[i] = int64(fixture.size - i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				attributionGroupMembershipBenchmarkResult = sameAttributionGroupIDs(current, target)
			}
		})
	}
}
