//go:build integration

package repository

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestMergeV027StickyCASCompetitionAndTTL(t *testing.T) {
	ctx := context.Background()
	rdb := testRedis(t)
	cache := NewGatewayCache(rdb)
	comparable := cache.(service.GatewayStickySessionCompareCache)
	const groupID int64 = 27
	const session = "competing-requests"
	require.NoError(t, cache.SetSessionAccountID(ctx, groupID, session, 100, 30*time.Second))
	type bindResult struct {
		accountID int64
		bound     bool
		err       error
	}
	start := make(chan struct{})
	results := make(chan bindResult, 2)
	for _, accountID := range []int64{201, 202} {
		go func() {
			<-start
			bound, err := comparable.CompareAndBindSessionAccountID(ctx, groupID, session, accountID, []int64{100}, 2*time.Minute)
			results <- bindResult{accountID: accountID, bound: bound, err: err}
		}()
	}
	close(start)
	var winner, loser int64
	for range 2 {
		result := <-results
		require.NoError(t, result.err)
		if result.bound {
			require.Zero(t, winner, "only one request may replace the account both originally observed")
			winner = result.accountID
			continue
		}
		loser = result.accountID
	}
	require.NotZero(t, winner)
	require.NotZero(t, loser)
	bound, err := comparable.CompareAndBindSessionAccountID(ctx, groupID, session, loser, []int64{100}, 10*time.Minute)
	require.NoError(t, err)
	require.False(t, bound, "the late request must not overwrite or extend the newer binding")
	actual, err := cache.GetSessionAccountID(ctx, groupID, session)
	require.NoError(t, err)
	require.Equal(t, winner, actual)
	ttl, err := rdb.PTTL(ctx, buildSessionKey(groupID, session)).Result()
	require.NoError(t, err)
	assertTTLWithin(t, ttl, 110*time.Second, 2*time.Minute)

	bound, err = comparable.CompareAndBindSessionAccountID(ctx, groupID, session, winner, nil, 3*time.Minute)
	require.NoError(t, err)
	require.True(t, bound)
	ttl, err = rdb.PTTL(ctx, buildSessionKey(groupID, session)).Result()
	require.NoError(t, err)
	assertTTLWithin(t, ttl, 170*time.Second, 3*time.Minute)
}

func TestMergeV027SchedulerCacheUnchangedPayloads(t *testing.T) {
	ctx := context.Background()
	rdb := testRedis(t)
	cache := NewSchedulerCache(rdb).(*schedulerCache)
	account := service.Account{ID: 2701, Name: "unchanged", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true}
	ids, err := cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	require.Equal(t, []int64{account.ID}, ids)
	revisionKey := schedulerAccountMetaRevisionKeyForPlatform(account.Platform)
	revision, err := rdb.Get(ctx, revisionKey).Result()
	require.NoError(t, err)
	keys := []string{schedulerAccountKey("2701"), schedulerAccountMetaKey("2701")}
	for _, key := range keys {
		require.NoError(t, rdb.PExpire(ctx, key, 2*time.Minute).Err())
	}
	ids, err = cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	require.Equal(t, []int64{account.ID}, ids)
	for _, key := range keys {
		ttl, err := rdb.PTTL(ctx, key).Result()
		require.NoError(t, err)
		assertTTLWithin(t, ttl, 110*time.Second, 2*time.Minute)
	}
	unchangedRevision, err := rdb.Get(ctx, revisionKey).Result()
	require.NoError(t, err)
	require.Equal(t, revision, unchangedRevision)
	globalRevisionExists, err := rdb.Exists(ctx, schedulerAccountMetaRevisionKey).Result()
	require.NoError(t, err)
	require.Zero(t, globalRevisionExists)
}

type mergeV027BeforeCommandHook struct {
	command string
	key     string
	before  func(context.Context, string) error
	fired   atomic.Bool
}

func (h *mergeV027BeforeCommandHook) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (h *mergeV027BeforeCommandHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return next
}

func (h *mergeV027BeforeCommandHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, commands []redis.Cmder) error {
		for _, command := range commands {
			if command.Name() != h.command {
				continue
			}
			key := command.Args()[1].(string)
			if strings.HasSuffix(key, h.key) && h.fired.CompareAndSwap(false, true) {
				if err := h.before(ctx, key); err != nil {
					return err
				}
			}
		}
		return next(ctx, commands)
	}
}

func TestMergeV027SchedulerCacheConcurrentPlatformReplacement(t *testing.T) {
	ctx := context.Background()
	rdb := testRedis(t)
	cache := NewSchedulerCache(rdb).(*schedulerCache)
	account := service.Account{ID: 2702, Name: "before", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth}
	_, err := cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	moved := account
	moved.Platform = service.PlatformGemini
	full, meta, err := marshalSchedulerCacheAccount(moved)
	require.NoError(t, err)
	hook := &mergeV027BeforeCommandHook{
		command: "set",
		key:     schedulerAccountMetaKey("2702"),
		before: func(ctx context.Context, namespacedMetaKey string) error {
			// Interleave another writer after the pre-read and before SET GET.
			prefix := strings.TrimSuffix(namespacedMetaKey, schedulerAccountMetaKey("2702"))
			_, err := integrationRedis.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Set(ctx, prefix+schedulerAccountKey("2702"), full, 0)
				pipe.Set(ctx, namespacedMetaKey, meta, 0)
				return nil
			})
			return err
		},
	}
	rdb.AddHook(hook)
	account.Name = "after"
	_, err = cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	require.True(t, hook.fired.Load())
	revision, err := rdb.Get(ctx, schedulerAccountMetaRevisionKey).Result()
	require.NoError(t, err)
	require.NotEmpty(t, revision, "the actually replaced platform must invalidate other platform snapshots")
	cached, err := cache.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	require.NotNil(t, cached)
	require.Equal(t, account.Platform, cached.Platform)
	require.Equal(t, account.Name, cached.Name)
}

func TestMergeV027SchedulerCachePlatformChangeBetweenPayloadReads(t *testing.T) {
	ctx := context.Background()
	rdb := testRedis(t)
	cache := NewSchedulerCache(rdb).(*schedulerCache)
	account := service.Account{ID: 2703, Name: "original", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth}
	_, err := cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	moved := account
	moved.Platform = service.PlatformGemini
	moved.Name = "concurrent-writer"
	movedFull, movedMeta, err := marshalSchedulerCacheAccount(moved)
	require.NoError(t, err)
	hook := &mergeV027BeforeCommandHook{
		command: "mget",
		key:     schedulerAccountKey("2703"),
		before: func(ctx context.Context, namespacedFullKey string) error {
			// Metadata already matched A; make the following full-payload read observe B.
			prefix := strings.TrimSuffix(namespacedFullKey, schedulerAccountKey("2703"))
			_, err := integrationRedis.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				pipe.Set(ctx, namespacedFullKey, movedFull, 0)
				pipe.Set(ctx, prefix+schedulerAccountMetaKey("2703"), movedMeta, 0)
				return nil
			})
			return err
		},
	}
	rdb.AddHook(hook)
	_, err = cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	require.True(t, hook.fired.Load())
	wantFull, wantMeta, err := marshalSchedulerCacheAccount(account)
	require.NoError(t, err)
	actualFull, err := rdb.Get(ctx, schedulerAccountKey("2703")).Result()
	require.NoError(t, err)
	require.Equal(t, string(wantFull), actualFull)
	actualMeta, err := rdb.Get(ctx, schedulerAccountMetaKey("2703")).Result()
	require.NoError(t, err)
	require.Equal(t, string(wantMeta), actualMeta, "metadata must match the overwritten full account")
	revision, err := rdb.Get(ctx, schedulerAccountMetaRevisionKey).Result()
	require.NoError(t, err)
	require.NotEmpty(t, revision, "SET GET must observe and invalidate the concurrently replaced platform")
}
