//go:build unit

package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

var errSchedulerCacheInjectedMGet = errors.New("injected scheduler cache mget failure")

// schedulerCacheMGetFailHook 让写前读取失败，用于覆盖 MGET 失败后的降级写入路径。
type schedulerCacheMGetFailHook struct {
	mu       sync.Mutex
	failures int
}

func (h *schedulerCacheMGetFailHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *schedulerCacheMGetFailHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if strings.EqualFold(cmd.Name(), "mget") {
			h.recordFailure()
			return errSchedulerCacheInjectedMGet
		}
		return next(ctx, cmd)
	}
}

func (h *schedulerCacheMGetFailHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if strings.EqualFold(cmd.Name(), "mget") {
				h.recordFailure()
				return errSchedulerCacheInjectedMGet
			}
		}
		return next(ctx, cmds)
	}
}

func (h *schedulerCacheMGetFailHook) recordFailure() {
	h.mu.Lock()
	h.failures++
	h.mu.Unlock()
}

func (h *schedulerCacheMGetFailHook) failureCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.failures
}

func TestSchedulerCacheWriteAccountIDsSkipsUnchangedPayloads(t *testing.T) {
	ctx := context.Background()
	cache, _, recorder := newSchedulerCacheMemoUnit(t, defaultSchedulerSnapshotWriteChunkSize)
	accounts := []service.Account{
		memoTestAccount(901, "steady"),
		memoTestAccountOn(service.PlatformGemini, 902, "steady-gemini"),
	}

	ids, err := cache.writeAccountIDs(ctx, accounts)
	require.NoError(t, err)
	require.Equal(t, []int64{901, 902}, ids)
	firstAnthropic := memoRevision(t, cache, memoAnthropicRevisionKey)
	firstGemini := memoRevision(t, cache, schedulerAccountMetaRevisionKeyForPlatform(service.PlatformGemini))
	require.NotEmpty(t, firstAnthropic)

	recorder.reset()
	ids, err = cache.writeAccountIDs(ctx, accounts)
	require.NoError(t, err)
	require.Equal(t, []int64{901, 902}, ids, "unchanged accounts are still reported to the caller")
	// 记录器只保留命令名与首个参数：先检查精简记录，再检查未变化账号的完整记录。
	require.Equal(t, []string{"mget " + schedulerAccountMetaKey("901"), "mget " + schedulerAccountKey("901")}, recorder.recorded(),
		"unchanged payloads must not be rewritten")
	require.Equal(t, firstAnthropic, memoRevision(t, cache, memoAnthropicRevisionKey),
		"a stable payload must not advance its platform revision")
	require.Equal(t, firstGemini, memoRevision(t, cache, schedulerAccountMetaRevisionKeyForPlatform(service.PlatformGemini)))
	require.Empty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey), "a stable payload must not advance the global revision")
}

func TestSchedulerCacheWriteAccountIDsRewritesChangedPayloads(t *testing.T) {
	ctx := context.Background()
	cache, _, recorder := newSchedulerCacheMemoUnit(t, defaultSchedulerSnapshotWriteChunkSize)
	accounts := []service.Account{
		memoTestAccount(911, "steady"),
		memoTestAccount(912, "before"),
	}
	_, err := cache.writeAccountIDs(ctx, accounts)
	require.NoError(t, err)
	before := memoRevision(t, cache, memoAnthropicRevisionKey)

	changed := []service.Account{accounts[0], accounts[1]}
	changed[1].Name = "after"
	changed[1].Status = service.StatusDisabled
	changed[1].GroupIDs = []int64{77}
	recorder.reset()
	ids, err := cache.writeAccountIDs(ctx, changed)
	require.NoError(t, err)
	require.Equal(t, []int64{911, 912}, ids)
	require.Equal(t, []string{
		"mget " + schedulerAccountMetaKey("911"),
		"mget " + schedulerAccountKey("911"),
		"set " + schedulerAccountKey("912"),
		"set " + schedulerAccountMetaKey("912"),
		"set " + memoAnthropicRevisionKey,
	}, recorder.recorded(), "only the changed account is rewritten; the revision shares the write batch")
	require.NotEqual(t, before, memoRevision(t, cache, memoAnthropicRevisionKey))

	cached, err := cache.GetAccount(ctx, 912)
	require.NoError(t, err)
	require.NotNil(t, cached)
	require.Equal(t, "after", cached.Name)
	require.Equal(t, service.StatusDisabled, cached.Status)
	require.Equal(t, []int64{77}, cached.GroupIDs)

	unchanged, err := cache.GetAccount(ctx, 911)
	require.NoError(t, err)
	require.NotNil(t, unchanged)
	require.Equal(t, "steady", unchanged.Name)
}

func TestSchedulerCacheWriteAccountIDsSkipsUnchangedChunks(t *testing.T) {
	ctx := context.Background()
	cache, _, recorder := newSchedulerCacheMemoUnit(t, 1)
	accounts := []service.Account{
		memoTestAccount(921, "a"),
		memoTestAccount(922, "b"),
	}
	_, err := cache.writeAccountIDs(ctx, accounts)
	require.NoError(t, err)

	changed := []service.Account{accounts[0], accounts[1]}
	changed[1].Name = "b2"
	recorder.reset()
	_, err = cache.writeAccountIDs(ctx, changed)
	require.NoError(t, err)
	require.Equal(t, []string{
		"mget " + schedulerAccountMetaKey("921"),
		"mget " + schedulerAccountKey("921"),
		"mget " + schedulerAccountMetaKey("922"),
		"set " + schedulerAccountKey("922"),
		"set " + schedulerAccountMetaKey("922"),
		"set " + memoAnthropicRevisionKey,
	}, recorder.recorded(), "unchanged chunks are read but not rewritten")
}

func TestSchedulerCacheWriteAccountIDsPlatformChangeAdvancesGlobalRevision(t *testing.T) {
	ctx := context.Background()
	cache, _, _ := newSchedulerCacheMemoUnit(t, defaultSchedulerSnapshotWriteChunkSize)
	moved := memoTestAccountOn(service.PlatformGemini, 931, "moved")
	_, err := cache.writeAccountIDs(ctx, []service.Account{moved})
	require.NoError(t, err)
	require.NotEmpty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKeyForPlatform(service.PlatformGemini)))
	require.Empty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey))

	moved.Platform = service.PlatformAnthropic
	moved.Name = "moved-again"
	_, err = cache.writeAccountIDs(ctx, []service.Account{moved})
	require.NoError(t, err)
	require.NotEmpty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey),
		"a platform change must still advance the global revision")

	cached, err := cache.GetAccount(ctx, 931)
	require.NoError(t, err)
	require.NotNil(t, cached)
	require.Equal(t, service.PlatformAnthropic, cached.Platform)
	require.Equal(t, "moved-again", cached.Name)
}

func TestSchedulerCacheWriteAccountIDsFallsBackWhenPayloadReadFails(t *testing.T) {
	ctx := context.Background()
	cache, _, recorder := newSchedulerCacheMemoUnit(t, defaultSchedulerSnapshotWriteChunkSize)
	account := memoTestAccount(941, "initial")
	_, err := cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)

	hook := &schedulerCacheMGetFailHook{}
	cache.rdb.AddHook(hook)

	recorder.reset()
	_, err = cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err, "a payload read failure must not fail the write")
	require.Positive(t, hook.failureCount())
	require.Equal(t, []string{
		"mget " + schedulerAccountMetaKey("941"),
		"set " + schedulerAccountKey("941"),
		"set " + schedulerAccountMetaKey("941"),
		"set " + memoAnthropicRevisionKey,
	}, recorder.recorded(), "the fallback reads first, then rewrites the account unconditionally")

	account.Platform = service.PlatformGemini
	account.Name = "moved"
	recorder.reset()
	_, err = cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	require.NotEmpty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey),
		"the fallback SET ... GET path still detects platform changes")

	cachedPayload, err := cache.rdb.Get(ctx, schedulerAccountKey("941")).Result()
	require.NoError(t, err)
	cached, err := decodeCachedAccount(cachedPayload)
	require.NoError(t, err)
	require.Equal(t, service.PlatformGemini, cached.Platform)
}

func TestSchedulerCacheWriteAccountIDsProcessesOneChunkAtATime(t *testing.T) {
	cache, _, recorder := newSchedulerCacheMemoUnit(t, 1)
	_, err := cache.writeAccountIDs(context.Background(), []service.Account{
		memoTestAccount(951, "first"), memoTestAccount(952, "second"),
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		"mget " + schedulerAccountMetaKey("951"),
		"set " + schedulerAccountKey("951"),
		"set " + schedulerAccountMetaKey("951"),
		"mget " + schedulerAccountMetaKey("952"),
		"set " + schedulerAccountKey("952"),
		"set " + schedulerAccountMetaKey("952"),
		"set " + memoAnthropicRevisionKey,
	}, recorder.recorded(), "finish a chunk before reading the next to bound retained payloads")
}

func TestSchedulerCacheWriteAccountIDsPublishesRevisionWithUnchangedFinalChunk(t *testing.T) {
	ctx := context.Background()
	cache, _, recorder := newSchedulerCacheMemoUnit(t, 1)
	accounts := []service.Account{memoTestAccount(961, "before"), memoTestAccount(962, "steady")}
	_, err := cache.writeAccountIDs(ctx, accounts)
	require.NoError(t, err)
	before := memoRevision(t, cache, memoAnthropicRevisionKey)
	accounts[0].Name = "after"
	recorder.reset()
	_, err = cache.writeAccountIDs(ctx, accounts)
	require.NoError(t, err)
	require.Equal(t, []string{
		"mget " + schedulerAccountMetaKey("961"),
		"set " + schedulerAccountKey("961"),
		"set " + schedulerAccountMetaKey("961"),
		"mget " + schedulerAccountMetaKey("962"),
		"mget " + schedulerAccountKey("962"),
		"set " + memoAnthropicRevisionKey,
	}, recorder.recorded())
	require.NotEqual(t, before, memoRevision(t, cache, memoAnthropicRevisionKey))
}

type schedulerCacheBeforeMetaWriteHook struct {
	key    string
	before func()
	once   sync.Once
}

func (h *schedulerCacheBeforeMetaWriteHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *schedulerCacheBeforeMetaWriteHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return next
}
func (h *schedulerCacheBeforeMetaWriteHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if cmd.Name() == "set" && len(cmd.Args()) > 1 && cmd.Args()[1] == h.key {
				h.once.Do(h.before)
			}
		}
		return next(ctx, cmds)
	}
}

func TestSchedulerCacheWriteAccountIDsChecksActualReplacedPlatform(t *testing.T) {
	ctx := context.Background()
	cache, mr, _ := newSchedulerCacheMemoUnit(t, 1)
	account := memoTestAccount(971, "before")
	_, err := cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	moved := account
	moved.Platform = service.PlatformGemini
	full, meta, err := marshalSchedulerCacheAccount(moved)
	require.NoError(t, err)
	cache.rdb.AddHook(&schedulerCacheBeforeMetaWriteHook{
		key: schedulerAccountMetaKey("971"),
		before: func() {
			// Another writer moves the account after our MGET but before our SET.
			mr.Set(schedulerAccountKey("971"), string(full))
			mr.Set(schedulerAccountMetaKey("971"), string(meta))
		},
	})
	account.Name = "after"
	_, err = cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	require.NotEmpty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey),
		"invalidate the actually replaced platform, not just the pre-read platform")
}

func TestSchedulerCacheWriteAccountIDsRepairsFullPayloadWithStableMetadata(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing=%t", missing), func(t *testing.T) {
			ctx := context.Background()
			cache, server, recorder := newSchedulerCacheMemoUnit(t, 1)
			account := memoTestAccount(981, "stable-metadata")
			_, err := cache.writeAccountIDs(ctx, []service.Account{account})
			require.NoError(t, err)
			if missing {
				server.Del(schedulerAccountKey("981"))
			}
			if !missing {
				account.Credentials["access_token"] = "rotated-token"
			}
			recorder.reset()
			_, err = cache.writeAccountIDs(ctx, []service.Account{account})
			require.NoError(t, err)
			require.Equal(t, []string{
				"mget " + schedulerAccountMetaKey("981"),
				"mget " + schedulerAccountKey("981"),
				"set " + schedulerAccountKey("981"),
				"set " + schedulerAccountMetaKey("981"),
				"set " + memoAnthropicRevisionKey,
			}, recorder.recorded())
			got, err := cache.GetAccount(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, account.Credentials, got.Credentials)
		})
	}
}

func TestSchedulerCacheWriteAccountIDsDetectsPlatformChangeBetweenPayloadReads(t *testing.T) {
	ctx := context.Background()
	cache, server, _ := newSchedulerCacheMemoUnit(t, 1)
	account := memoTestAccount(982, "stable-metadata")
	_, err := cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	moved := account
	moved.Platform = service.PlatformGemini
	full, meta, err := marshalSchedulerCacheAccount(moved)
	require.NoError(t, err)
	cache.rdb.AddHook(&schedulerCacheBeforeFullReadHook{
		key: schedulerAccountKey("982"),
		before: func() {
			server.Set(schedulerAccountKey("982"), string(full))
			server.Set(schedulerAccountMetaKey("982"), string(meta))
		},
	})
	_, err = cache.writeAccountIDs(ctx, []service.Account{account})
	require.NoError(t, err)
	gotFull, err := cache.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	rawMeta, err := server.Get(schedulerAccountMetaKey("982"))
	require.NoError(t, err)
	gotMeta, err := decodeCachedAccount(rawMeta)
	require.NoError(t, err)
	require.Equal(t, service.PlatformAnthropic, gotFull.Platform)
	require.Equal(t, gotFull.Platform, gotMeta.Platform)
	require.NotEmpty(t, memoRevision(t, cache, schedulerAccountMetaRevisionKey))
}

type schedulerCacheBeforeFullReadHook struct {
	key    string
	before func()
	once   sync.Once
}

func (h *schedulerCacheBeforeFullReadHook) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (h *schedulerCacheBeforeFullReadHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "mget" && cmd.Args()[1] == h.key {
			h.once.Do(h.before)
		}
		return next(ctx, cmd)
	}
}

func (h *schedulerCacheBeforeFullReadHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		for _, cmd := range cmds {
			if cmd.Name() == "mget" && cmd.Args()[1] == h.key {
				h.once.Do(h.before)
			}
		}
		return next(ctx, cmds)
	}
}
