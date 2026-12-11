package service

import (
	"fmt"
	"strings"
	"testing"
)

func BenchmarkCodexResponsesRoutingOrder(b *testing.B) {
	for _, size := range []int{64 << 10, 1 << 20, 8 << 20} {
		input := `"input":[{"type":"message","role":"user","content":"` + strings.Repeat("x", size) + `"}]`
		for _, tc := range []struct{ name, body string }{
			{"ordered", `{"model":"gpt-6.2-sol","stream":true,"service_tier":"ultrafast",` + input + `}`},
			{"ordered_no_service_tier", `{"model":"gpt-6.2-sol","stream":true,` + input + `}`},
			{"reordered", `{` + input + `,"service_tier":"ultrafast","stream":true,"model":"gpt-6.2-sol"}`},
		} {
			b.Run(fmt.Sprintf("%dKiB/%s", size>>10, tc.name), func(b *testing.B) {
				body := []byte(tc.body)
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				for b.Loop() {
					_ = orderCodexResponsesRoutingFields(body)
				}
			})
		}
	}
}
