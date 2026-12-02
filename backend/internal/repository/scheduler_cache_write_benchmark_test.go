//go:build unit

package repository

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// The same fixture runs on both merge revisions. Redis hooks count serialized
// account payload writes; miniredis is included in the measured process cost.
func BenchmarkSchedulerCacheWriteChanges(b *testing.B) {
	const accountCount = 2000
	for _, changedPercent := range []int{0, 1, 100} {
		b.Run(fmt.Sprintf("accounts_%d_changed_%d_percent", accountCount, changedPercent), func(b *testing.B) {
			server, err := miniredis.Run()
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(server.Close)
			rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
			b.Cleanup(func() { _ = rdb.Close() })
			counter := &schedulerWriteBenchmarkCounter{}
			rdb.AddHook(counter)
			cache := newSchedulerCacheWithChunkSizes(rdb, 128, 256).(*schedulerCache)
			accounts := schedulerCacheBenchmarkAccounts(accountCount)
			ctx := context.Background()
			if _, err := cache.writeAccountIDs(ctx, accounts); err != nil {
				b.Fatal(err)
			}
			counter.accountSets.Store(0)
			counter.payloadBytes.Store(0)
			counter.reads.Store(0)
			changed := accountCount * changedPercent / 100
			iteration := 0
			b.ReportAllocs()
			for b.Loop() {
				for i := 0; i < changed; i++ {
					accounts[i].Priority = 1 + iteration%2
				}
				if _, err := cache.writeAccountIDs(ctx, accounts); err != nil {
					b.Fatal(err)
				}
				iteration++
			}
			b.ReportMetric(float64(counter.accountSets.Load())/float64(b.N), "account-SET/op")
			b.ReportMetric(float64(counter.payloadBytes.Load())/float64(b.N), "write-payload-B/op")
			b.ReportMetric(float64(counter.reads.Load())/float64(b.N), "MGET/op")
		})
	}
}

type schedulerWriteBenchmarkCounter struct {
	accountSets  atomic.Int64
	payloadBytes atomic.Int64
	reads        atomic.Int64
}

func (h *schedulerWriteBenchmarkCounter) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (h *schedulerWriteBenchmarkCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		h.record(cmd)
		return next(ctx, cmd)
	}
}

func (h *schedulerWriteBenchmarkCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			h.record(cmd)
		}
		return next(ctx, cmds)
	}
}

func (h *schedulerWriteBenchmarkCounter) record(cmd redis.Cmder) {
	if cmd.Name() == "mget" {
		h.reads.Add(1)
		return
	}
	if cmd.Name() != "set" {
		return
	}
	key := cmd.Args()[1].(string)
	if key == schedulerAccountMetaRevisionKey || strings.HasPrefix(key, schedulerAccountMetaPlatformRevisionPrefix) {
		return
	}
	if !strings.HasPrefix(key, schedulerAccountPrefix) && !strings.HasPrefix(key, schedulerAccountMetaPrefix) {
		return
	}
	h.accountSets.Add(1)
	switch payload := cmd.Args()[2].(type) {
	case []byte:
		h.payloadBytes.Add(int64(len(payload)))
	case string:
		h.payloadBytes.Add(int64(len(payload)))
	}
}
