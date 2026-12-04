package service

import (
	"fmt"
	"strings"
	"testing"
)

func BenchmarkDeepSeekResponsesNonDeepSeekCompatibility(b *testing.B) {
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	model := "gpt-6-sol"
	for _, size := range []int{1024, 64 << 10, 1 << 20} {
		body := []byte(`{"model":"gpt-6-sol","store":false,"input":[{"role":"user","content":"` + strings.Repeat("a", size) + `"}]}`)
		b.Run(fmt.Sprintf("%dKiB", size>>10), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(body)))
			for b.Loop() {
				if _, _, err := normalizeOpenAIResponsesCompatibilityBodyWithOptions(body, account, openAIResponsesCompatibilityOptions{FinalModel: &model}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
