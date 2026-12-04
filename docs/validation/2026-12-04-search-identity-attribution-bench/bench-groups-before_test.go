package repository

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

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
			current := make([]service.AccountGroup, fixture.size)
			target := make([]int64, fixture.size)
			for i := range current {
				current[i] = service.AccountGroup{GroupID: int64(i + 1), Priority: i + 1}
				target[i] = int64(fixture.size - i)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				attributionGroupMembershipBenchmarkResult = sameAttributionGroupBindings(current, target)
			}
		})
	}
}
