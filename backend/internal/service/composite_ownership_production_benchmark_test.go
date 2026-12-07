package service

import (
	"context"
	"fmt"
	"testing"
)

type ownershipProductionBenchmarkRepo struct {
	AccountRepository
	accounts []Account
	reads    int
}

func (r *ownershipProductionBenchmarkRepo) ListCatalogAccountProjections(context.Context, int64) ([]Account, error) {
	r.reads++
	return r.accounts, nil
}

func BenchmarkCompositeOwnershipProductionHotPath(b *testing.B) {
	accounts := make([]Account, 2000)
	for i := range accounts {
		mapping := make(map[string]any, 16)
		for j := range 16 {
			mapping[fmt.Sprintf("model-%d", j)] = "target"
		}
		accounts[i] = Account{ID: int64(i + 1), Platform: PlatformOpenAI, Credentials: map[string]any{"model_mapping": mapping}}
	}
	repo := &ownershipProductionBenchmarkRepo{accounts: accounts}
	svc := &GatewayService{accountRepo: repo}
	ctx := context.Background()
	if _, err := svc.resolveCompositeModelOwnership(ctx, 1, "model-0"); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ownership, err := svc.resolveCompositeModelOwnership(ctx, 1, "model-0")
		if err != nil || !ownership.Matched {
			b.Fatalf("ownership=%+v err=%v", ownership, err)
		}
	}
	b.StopTimer()
	if repo.reads != 1 {
		b.Fatalf("catalog refreshes=%d, want 1", repo.reads)
	}
}
