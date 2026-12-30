package repository

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/sharedflight"
	"github.com/Wei-Shaw/sub2api/internal/pkg/xai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/tidwall/gjson"
)

const (
	schedulerBucketSetKey          = "sched:buckets"
	schedulerOutboxWatermarkKey    = "sched:outbox:watermark"
	schedulerAccountPrefix         = "sched:acc:"
	schedulerAccountMetaPrefix     = "sched:meta:"
	schedulerAccountLastUsedPrefix = "sched:acc:last_used:"
	schedulerActivePrefix          = "sched:active:"
	schedulerReadyPrefix           = "sched:ready:"
	schedulerVersionPrefix         = "sched:ver:"
	schedulerEpochPrefix           = "sched:epoch:"
	schedulerRetiredPrefix         = "sched:retired:"
	schedulerSnapshotPrefix        = "sched:"
	schedulerLockPrefix            = "sched:lock:"
	// 账号精简记录（sched:meta:<id>）的修订号：全局修订号与按平台划分的修订号（前缀后接平台名）。
	// 改写精简记录后写入所涉平台的修订号；删除记录、改写平台为空或平台发生变化的记录、写入出错时写入全局修订号。
	// 取值都是新的随机串，读侧只比较是否相等，键丢失后重建也不会与旧取值相同；
	// Redis 回滚恢复出缓存记录过的旧取值时，由最长复用时长兜底。
	schedulerAccountMetaRevisionKey            = "sched:meta:rev"
	schedulerAccountMetaPlatformRevisionPrefix = "sched:meta:rev:"

	defaultSchedulerSnapshotMGetChunkSize  = 128
	defaultSchedulerSnapshotWriteChunkSize = 256
	schedulerLastUsedUpdateChunkSize       = 256

	// snapshotGraceTTLSeconds 旧快照过期的宽限期（秒）。
	// 替代立即 DEL，让正在读取旧版本的 reader 有足够时间完成 ZRANGE。
	snapshotGraceTTLSeconds = 60

	// schedulerSnapshotCacheMaxAge 是进程内快照缓存条目的最长复用时长，
	// 限定了未推进修订号的精简记录改写在本进程的最长可见延迟，与 outbox_lag_rebuild_seconds 默认 10 秒的陈旧容忍度相同。
	schedulerSnapshotCacheMaxAge = 10 * time.Second
	// schedulerSnapshotCacheEvictAge：写入条目时，加载时间早于该时长的其它条目一并清除，
	// 已退休分组的条目不会长期驻留。
	schedulerSnapshotCacheEvictAge = 10 * schedulerSnapshotCacheMaxAge

	schedulerAccountMetaRevisionBytes        = 16
	schedulerAccountMetaRevisionWriteTimeout = 3 * time.Second
)

const (
	schedulerGroupLifecycleLockPrefix      = "sched:group:lifecycle-lock:"
	schedulerGroupLifecycleOwnerTokenBytes = 16
)

var updateSchedulerLastUsedScript = redis.NewScript(`
local updated = 0
for index = 1, #ARGV do
    local key_index = (index - 1) * 2 + 1
    local candidate = tonumber(ARGV[index])
    if candidate == nil then
        return redis.error_reply('invalid last_used value')
    end
    if redis.call('EXISTS', KEYS[key_index]) == 1 then
        local current = tonumber(redis.call('GET', KEYS[key_index + 1]))
        if current == nil or candidate > current then
            redis.call('SET', KEYS[key_index + 1], ARGV[index])
            updated = updated + 1
        end
    end
end
return updated
`)

var (
	// epoch 标识 bucket writer 的代际，retired key 是持久退休标记。
	// Capture、allocate、activate 都在 Lua 内同时校验两者：-1 表示已退休，-2 表示 epoch 无效或与 token 代际不匹配；
	// allocate 与 activate 的双重校验可拦截快照写入期间发生的 Retire。
	// Retire 仅在首次退休时推进 epoch，Reopen 只清除标记并沿用该代际，因此重复调用保持幂等。
	captureBucketWriteTokenScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[2]) == 1 then
    return -1
end

local currentEpoch = redis.call('GET', KEYS[1])
if currentEpoch == false then
    redis.call('SET', KEYS[1], '1')
    return 1
end

local parsedEpoch = tonumber(currentEpoch)
if parsedEpoch == nil or parsedEpoch < 1 then
    return -2
end
return parsedEpoch
`)

	allocateSnapshotVersionScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[2]) == 1 then
    return -1
end

local currentEpoch = tonumber(redis.call('GET', KEYS[1]))
local expectedEpoch = tonumber(ARGV[1])
if currentEpoch == nil or expectedEpoch == nil or currentEpoch ~= expectedEpoch then
    return -2
end

return redis.call('INCR', KEYS[3])
`)

	retireBucketScript = redis.NewScript(`
local retired = redis.call('GET', KEYS[2])
local currentEpoch = tonumber(redis.call('GET', KEYS[1])) or 0

if retired == false then
    currentEpoch = currentEpoch + 1
    if currentEpoch < 1 then
        currentEpoch = 1
    end
    redis.call('SET', KEYS[1], tostring(currentEpoch))
    redis.call('SET', KEYS[2], tostring(currentEpoch))
elseif currentEpoch < 1 then
    currentEpoch = tonumber(retired) or 1
    redis.call('SET', KEYS[1], tostring(currentEpoch))
end

redis.call('SREM', KEYS[3], ARGV[1])
local currentActive = redis.call('GET', KEYS[5])
if currentActive ~= false then
    redis.call('EXPIRE', ARGV[2] .. currentActive, tonumber(ARGV[3]))
end
redis.call('DEL', KEYS[4], KEYS[5])
return currentEpoch
`)

	reopenBucketScript = redis.NewScript(`
local currentEpochRaw = redis.call('GET', KEYS[1])
local currentEpoch = tonumber(currentEpochRaw)
local retiredEpochRaw = redis.call('GET', KEYS[2])

if retiredEpochRaw == false then
    if currentEpochRaw == false then
        redis.call('SET', KEYS[1], '1')
        return 1
    end
    if currentEpoch == nil or currentEpoch < 1 then
        return -2
    end
    return currentEpoch
end

local retiredEpoch = tonumber(retiredEpochRaw)
if retiredEpoch == nil or retiredEpoch < 1 then
    return -2
end
if currentEpoch == nil or currentEpoch < retiredEpoch then
    currentEpoch = retiredEpoch
end

redis.call('SET', KEYS[1], tostring(currentEpoch))
redis.call('DEL', KEYS[2])
redis.call('SREM', KEYS[3], ARGV[1])
local currentActive = redis.call('GET', KEYS[5])
if currentActive ~= false then
    redis.call('EXPIRE', ARGV[2] .. currentActive, tonumber(ARGV[3]))
end
redis.call('DEL', KEYS[4], KEYS[5])
return currentEpoch
`)

	// 释放租约必须先比较所有者令牌再删除，过期持有者的延迟释放不能误删继任租约。
	releaseGroupLifecycleLeaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
    return redis.call('DEL', KEYS[1])
end
return 0
`)

	// activateSnapshotScript 原子 CAS 切换快照版本。
	// 仅当新版本号 >= 当前激活版本时才切换，防止并发写入导致版本回滚。
	// 旧快照使用 EXPIRE 设置宽限期而非立即 DEL，避免与 reader 竞态。
	//
	// KEYS[1] = activeKey     (sched:active:{bucket})
	// KEYS[2] = readyKey      (sched:ready:{bucket})
	// KEYS[3] = bucketSetKey  (sched:buckets)
	// KEYS[4] = snapshotKey   (新写入的快照 key)
	// KEYS[5] = epochKey
	// KEYS[6] = retiredKey
	// ARGV[1] = 新版本号字符串
	// ARGV[2] = bucket 字符串 (用于 SADD)
	// ARGV[3] = 快照 key 前缀 (用于构造旧快照 key)
	// ARGV[4] = 宽限期 TTL 秒数
	// ARGV[5] = writer epoch
	//
	// 返回 1 = 已激活, 0 = 版本过旧未激活
	activateSnapshotScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[6]) == 1 then
    redis.call('DEL', KEYS[4])
    return -1
end

local currentEpoch = tonumber(redis.call('GET', KEYS[5]))
local expectedEpoch = tonumber(ARGV[5])
if currentEpoch == nil or expectedEpoch == nil or currentEpoch ~= expectedEpoch then
    redis.call('DEL', KEYS[4])
    return -2
end

local currentActive = redis.call('GET', KEYS[1])
local newVersion = tonumber(ARGV[1])

if currentActive ~= false then
	local curVersion = tonumber(currentActive)
	if curVersion and newVersion < curVersion then
		redis.call('DEL', KEYS[4])
		return 0
	end
end

redis.call('SET', KEYS[1], ARGV[1])
redis.call('SET', KEYS[2], '1')
redis.call('SADD', KEYS[3], ARGV[2])

if currentActive ~= false and currentActive ~= ARGV[1] then
	redis.call('EXPIRE', ARGV[3] .. currentActive, tonumber(ARGV[4]))
end

return 1
`)
)

type schedulerCache struct {
	metadataLoads  sharedflight.Group[string, schedulerMetadataLoad]
	rdb            *redis.Client
	mgetChunkSize  int
	writeChunkSize int

	// now 是进程内快照缓存判定条目年龄的时钟。
	now func() time.Time

	snapshotMu         sync.RWMutex
	snapshotEntries    map[string]*schedulerSnapshotEntry
	accountEntries     map[schedulerAccountPoolKey]*schedulerAccountPoolEntry
	accountFlights     schedulerAccountFlights
	cacheMaxBytes      int64
	lastUsedGeneration atomic.Uint64
	accountBytes       int64
	lastCleanup        time.Time
	bucketBytes        int64
	poolHits           atomic.Uint64
	poolMisses         atomic.Uint64
	poolEvictions      atomic.Uint64
	bucketHits         atomic.Uint64
	bucketMisses       atomic.Uint64
	bucketEvictions    atomic.Uint64
	cleanupStart       sync.Once
	cleanupStop        sync.Once
	cleanupDone        chan struct{}
	cleanupCancel      chan struct{}

	// globalRevisionPending 与 globalRevisionWriting 合并写入出错后的后台全局修订号写入，见 scheduleGlobalAccountMetaRevision。
	globalRevisionPending atomic.Bool
	globalRevisionWriting atomic.Bool
}

// schedulerSnapshotEntry 是一个 bucket 的已解码快照。
// revisions 依次是全局修订号与该 bucket 成员可能涉及的各平台修订号（见 schedulerSnapshotTagKeys）。
// accountKeys retain order and content identity without keeping evicted masters
// alive. Request readers resolve immutable masters and keep LastUsed in sidecars.
type schedulerSnapshotEntry struct {
	active         string
	revisions      []string
	loadedAt       time.Time
	accountKeys    []schedulerAccountPoolKey
	lastUsedKeys   []string
	runtimeVersion uint64
	lastAccess     time.Time
	estimatedBytes int64
	lastUsed       atomic.Pointer[schedulerLastUsedValues]
	lastUsedLoads  sharedflight.Group[uint64, *schedulerLastUsedValues]
}

type schedulerMetadataLoad struct {
	accounts service.CandidateSet
	entry    *schedulerSnapshotEntry
}

func NewSchedulerCache(rdb *redis.Client) service.SchedulerCache {
	return newSchedulerCacheWithChunkSizes(rdb, defaultSchedulerSnapshotMGetChunkSize, defaultSchedulerSnapshotWriteChunkSize)
}

func newSchedulerCacheWithChunkSizes(rdb *redis.Client, mgetChunkSize, writeChunkSize int) service.SchedulerCache {
	if mgetChunkSize <= 0 {
		mgetChunkSize = defaultSchedulerSnapshotMGetChunkSize
	}
	if writeChunkSize <= 0 {
		writeChunkSize = defaultSchedulerSnapshotWriteChunkSize
	}
	return &schedulerCache{
		rdb:             rdb,
		mgetChunkSize:   mgetChunkSize,
		writeChunkSize:  writeChunkSize,
		now:             time.Now,
		snapshotEntries: make(map[string]*schedulerSnapshotEntry),
		accountEntries:  make(map[schedulerAccountPoolKey]*schedulerAccountPoolEntry),
		cacheMaxBytes:   defaultSchedulerCacheMaxBytes,
		cleanupDone:     make(chan struct{}),
		cleanupCancel:   make(chan struct{}),
	}
}

// GetCandidateSnapshot 读取 bucket 的激活快照。解码后的精简记录按账号内容身份共享，
// 只有 ready、active 版本、全局修订号与该 bucket 所涉平台的修订号都与 Redis 一致且未超过最长复用时长时才复用；
// 否则重新从 Redis 加载。last_used 的独立缓存最多复用 200ms，本进程写入立即失效。
// 返回的候选 view 由本次调用独占，Account 母本发布后只读。
func (c *schedulerCache) GetCandidateSnapshot(ctx context.Context, bucket service.SchedulerBucket) (service.CandidateSet, bool, error) {
	bucketKey := bucket.String()
	tagKeys := schedulerSnapshotTagKeys(bucket)
	tags, err := c.rdb.MGet(ctx, tagKeys...).Result()
	if err != nil {
		return nil, false, err
	}
	if len(tags) != len(tagKeys) {
		return nil, false, fmt.Errorf("unexpected scheduler snapshot tag count: got %d, want %d", len(tags), len(tagKeys))
	}
	readyVal, err := schedulerCacheOptionalString(tags[0])
	if err != nil {
		return nil, false, err
	}
	activeVal, err := schedulerCacheOptionalString(tags[1])
	if err != nil {
		return nil, false, err
	}
	// 修订号缺失（nil）按空字符串比较：它是一个独立取值，不会与任何写入过的随机修订号相等。
	revisions := make([]string, 0, len(tags)-2)
	for _, tag := range tags[2:] {
		revision, err := schedulerCacheOptionalString(tag)
		if err != nil {
			return nil, false, err
		}
		revisions = append(revisions, revision)
	}
	if readyVal != "1" || activeVal == "" {
		c.dropSnapshotEntry(bucketKey)
		return nil, false, nil
	}

	now := c.now()
	runtimeVersion := xai.RuntimeModelMappingVersion()
	observedEntry := c.lookupSnapshotEntry(bucketKey)
	if entry := observedEntry; entry != nil && entry.runtimeVersion == runtimeVersion && entry.matches(activeVal, revisions, now) {
		accounts, err := c.snapshotCandidatesFromEntry(ctx, entry)
		if err != nil {
			return nil, false, err
		}
		if accounts != nil {
			c.bucketHits.Add(1)
			return accounts, true, nil
		}
	}
	c.bucketMisses.Add(1)

	identity, _ := json.Marshal([]any{bucketKey, activeVal, revisions, runtimeVersion})
	loaded, err := c.metadataLoads.Do(ctx, string(identity), func(ctx context.Context) (schedulerMetadataLoad, error) {
		ids, err := c.rdb.ZRange(ctx, schedulerSnapshotKey(bucket, activeVal), 0, -1).Result()
		if err != nil {
			return schedulerMetadataLoad{}, err
		}
		if len(ids) == 0 {
			// 空快照视为缓存未命中，触发数据库回退查询
			// 这解决了新分组创建后立即绑定账号时的竞态条件问题
			c.dropSnapshotEntryIfCurrent(bucketKey, observedEntry)
			return schedulerMetadataLoad{}, nil
		}

		keys := make([]string, 0, len(ids))
		lastUsedKeys := make([]string, 0, len(ids))
		for _, id := range ids {
			keys = append(keys, schedulerAccountMetaKey(id))
			lastUsedKeys = append(lastUsedKeys, schedulerLastUsedKey(id))
		}
		values, err := c.mgetChunked(ctx, keys)
		if err != nil {
			return schedulerMetadataLoad{}, err
		}

		accounts := make(service.CandidateSet, 0, len(values))
		accountKeys := make([]schedulerAccountPoolKey, 0, len(values))
		cacheable := true
		for i, val := range values {
			if val == nil {
				c.dropSnapshotEntryIfCurrent(bucketKey, observedEntry)
				return schedulerMetadataLoad{}, nil
			}
			id, err := strconv.ParseInt(ids[i], 10, 64)
			if err != nil {
				return schedulerMetadataLoad{}, err
			}
			account, key, retained, err := c.internSchedulerAccount(id, val, runtimeVersion, now)
			if err != nil {
				return schedulerMetadataLoad{}, err
			}
			accounts = append(accounts, service.NewCandidateView(account, account.LastUsedAt))
			accountKeys = append(accountKeys, key)
			cacheable = cacheable && retained
		}

		// 条目记录的是加载前读到的 (active, 修订号) 与当时的时钟：精简记录读取晚于这组取值，
		// 之后若再有改写，修订号或 active 必然不同，或在最长复用时长后过期。
		entry := &schedulerSnapshotEntry{
			active:         activeVal,
			revisions:      revisions,
			loadedAt:       now,
			accountKeys:    accountKeys,
			lastUsedKeys:   lastUsedKeys,
			runtimeVersion: runtimeVersion,
			lastAccess:     now,
		}
		if cacheable {
			current, tagErr := c.rdb.MGet(ctx, tagKeys...).Result()
			if tagErr != nil {
				return schedulerMetadataLoad{}, tagErr
			}
			unchanged := len(current) == len(tags)
			for i := range current {
				if i >= len(tags) || current[i] != tags[i] {
					unchanged = false
					break
				}
			}
			if unchanged && ctx.Err() == nil && runtimeVersion == xai.RuntimeModelMappingVersion() {
				c.storeSnapshotEntry(bucketKey, entry)
			}
		}

		return schedulerMetadataLoad{accounts: accounts, entry: entry}, nil
	})
	if err != nil {
		return nil, false, err
	}
	if len(loaded.accounts) == 0 {
		return nil, false, nil
	}
	// Never let a waiter's LastUsed refresh mutate the shared flight result.
	views := append(service.CandidateSet(nil), loaded.accounts...)
	views, err = c.snapshotCandidates(ctx, views, loaded.entry)
	return views, err == nil, err
}

func (e *schedulerSnapshotEntry) matches(active string, revisions []string, now time.Time) bool {
	if e.active != active || !slices.Equal(e.revisions, revisions) {
		return false
	}
	age := now.Sub(e.loadedAt)
	return age >= 0 && age < schedulerSnapshotCacheMaxAge
}

func (c *schedulerCache) snapshotCandidatesFromEntry(ctx context.Context, entry *schedulerSnapshotEntry) (service.CandidateSet, error) {
	accounts := c.resolveSchedulerCandidates(entry.accountKeys, c.now())
	if accounts == nil {
		return nil, nil
	}
	return c.snapshotCandidates(ctx, accounts, entry)
}

// Only hot LastUsed state and small views belong to the request.
func (c *schedulerCache) snapshotCandidates(ctx context.Context, accounts service.CandidateSet, entry *schedulerSnapshotEntry) (service.CandidateSet, error) {
	lastUsedValues, err := c.entryLastUsed(ctx, entry)
	if err != nil {
		return nil, err
	}
	if len(lastUsedValues) != len(accounts) {
		return nil, fmt.Errorf("unexpected scheduler last_used value count: got %d, want %d", len(lastUsedValues), len(accounts))
	}
	for i := range accounts {
		lastUsed := accounts[i].LastUsedAt
		if updated := lastUsedValues[i]; updated != nil && (lastUsed == nil || updated.After(*lastUsed)) {
			lastUsed = updated
		}
		accounts[i].LastUsedAt = lastUsed
	}
	return accounts, nil
}

func (c *schedulerCache) lookupSnapshotEntry(bucketKey string) *schedulerSnapshotEntry {
	c.snapshotMu.Lock()
	defer c.snapshotMu.Unlock()
	entry := c.snapshotEntries[bucketKey]
	if entry != nil {
		entry.lastAccess = c.now()
	}
	return entry
}

// storeSnapshotEntry 写入条目，并清除加载时间早于 schedulerSnapshotCacheEvictAge 的其它条目。
// 已有条目的加载时间晚于新条目时保留已有条目：它基于更晚读到的 (active, 修订号)。
func (c *schedulerCache) storeSnapshotEntry(bucketKey string, entry *schedulerSnapshotEntry) {
	c.snapshotMu.Lock()
	defer c.snapshotMu.Unlock()
	if current := c.snapshotEntries[bucketKey]; current == nil || !current.loadedAt.After(entry.loadedAt) {
		if current != nil {
			c.bucketBytes -= current.estimatedBytes
			delete(c.snapshotEntries, bucketKey)
		}
		entry.estimatedBytes = schedulerBucketEstimatedBytes(bucketKey, entry)
		if entry.lastAccess.IsZero() {
			entry.lastAccess = entry.loadedAt
		}
		if entry.estimatedBytes > c.cacheMaxBytes {
			delete(c.snapshotEntries, bucketKey)
			return
		}
		c.evictSchedulerCacheLocked(entry.loadedAt, entry.estimatedBytes)
		c.snapshotEntries[bucketKey] = entry
		c.bucketBytes += entry.estimatedBytes
	}
	for key, other := range c.snapshotEntries {
		if key != bucketKey && entry.loadedAt.Sub(other.lastAccess) > schedulerSnapshotCacheEvictAge {
			c.bucketBytes -= other.estimatedBytes
			delete(c.snapshotEntries, key)
			c.bucketEvictions.Add(1)
		}
	}
}

func (c *schedulerCache) dropSnapshotEntry(bucketKey string) {
	c.snapshotMu.RLock()
	_, ok := c.snapshotEntries[bucketKey]
	c.snapshotMu.RUnlock()
	if !ok {
		return
	}
	c.snapshotMu.Lock()
	if entry := c.snapshotEntries[bucketKey]; entry != nil {
		c.bucketBytes -= entry.estimatedBytes
	}
	delete(c.snapshotEntries, bucketKey)
	c.snapshotMu.Unlock()
}

func (c *schedulerCache) dropSnapshotEntryIfCurrent(bucketKey string, observed *schedulerSnapshotEntry) {
	c.snapshotMu.Lock()
	defer c.snapshotMu.Unlock()
	if entry := c.snapshotEntries[bucketKey]; entry != nil && entry == observed {
		c.bucketBytes -= entry.estimatedBytes
		delete(c.snapshotEntries, bucketKey)
	}
}

// schedulerSnapshotTagKeys 返回 GetSnapshot 一次读取的键：ready、active、全局修订号、bucket 平台的修订号，
// mixed 模式再加 antigravity 平台的修订号。按平台判定失效依赖 bucket 成员只取自 bucket 平台
// （mixed 模式另含开启混合调度的 antigravity 账号）；账号平台发生变化时，写入方另行写入全局修订号。
func schedulerSnapshotTagKeys(bucket service.SchedulerBucket) []string {
	keys := make([]string, 0, 5)
	keys = append(keys,
		schedulerBucketKey(schedulerReadyPrefix, bucket),
		schedulerBucketKey(schedulerActivePrefix, bucket),
		schedulerAccountMetaRevisionKey,
		schedulerAccountMetaRevisionKeyForPlatform(bucket.Platform),
	)
	if bucket.Mode == service.SchedulerModeMixed && bucket.Platform != service.PlatformAntigravity {
		keys = append(keys, schedulerAccountMetaRevisionKeyForPlatform(service.PlatformAntigravity))
	}
	return keys
}

// schedulerAccountMetaRevisionKeyForPlatform 返回平台修订号的键；平台为空时返回全局修订号的键。
func schedulerAccountMetaRevisionKeyForPlatform(platform string) string {
	if platform == "" {
		return schedulerAccountMetaRevisionKey
	}
	return schedulerAccountMetaPlatformRevisionPrefix + platform
}

func schedulerCacheOptionalString(value any) (string, error) {
	switch typed := value.(type) {
	case nil:
		return "", nil
	case string:
		return typed, nil
	case []byte:
		return string(typed), nil
	default:
		return "", fmt.Errorf("unexpected scheduler cache value type: %T", value)
	}
}

func (c *schedulerCache) CaptureBucketWriteToken(ctx context.Context, bucket service.SchedulerBucket) (service.SchedulerBucketWriteToken, error) {
	result, err := captureBucketWriteTokenScript.Run(ctx, c.rdb, []string{
		schedulerBucketKey(schedulerEpochPrefix, bucket),
		schedulerBucketKey(schedulerRetiredPrefix, bucket),
	}).Int64()
	if err != nil {
		return service.SchedulerBucketWriteToken{}, err
	}
	if err := schedulerBucketWriteResultError(result, bucket); err != nil {
		return service.SchedulerBucketWriteToken{}, err
	}
	return service.SchedulerBucketWriteToken{Bucket: bucket, Epoch: result}, nil
}

func (c *schedulerCache) RetireBucket(ctx context.Context, bucket service.SchedulerBucket) error {
	snapshotKeyPrefix := fmt.Sprintf("%s%d:%s:%s:v", schedulerSnapshotPrefix, bucket.GroupID, bucket.Platform, bucket.Mode)
	result, err := retireBucketScript.Run(ctx, c.rdb, []string{
		schedulerBucketKey(schedulerEpochPrefix, bucket),
		schedulerBucketKey(schedulerRetiredPrefix, bucket),
		schedulerBucketSetKey,
		schedulerBucketKey(schedulerReadyPrefix, bucket),
		schedulerBucketKey(schedulerActivePrefix, bucket),
	}, bucket.String(), snapshotKeyPrefix, snapshotGraceTTLSeconds).Int64()
	if err != nil {
		return err
	}
	if result < 1 {
		return fmt.Errorf("retire scheduler bucket %s returned invalid epoch %d", bucket.String(), result)
	}
	return nil
}

func (c *schedulerCache) ReopenBucket(ctx context.Context, bucket service.SchedulerBucket) (service.SchedulerBucketWriteToken, error) {
	snapshotKeyPrefix := fmt.Sprintf("%s%d:%s:%s:v", schedulerSnapshotPrefix, bucket.GroupID, bucket.Platform, bucket.Mode)
	result, err := reopenBucketScript.Run(ctx, c.rdb, []string{
		schedulerBucketKey(schedulerEpochPrefix, bucket),
		schedulerBucketKey(schedulerRetiredPrefix, bucket),
		schedulerBucketSetKey,
		schedulerBucketKey(schedulerReadyPrefix, bucket),
		schedulerBucketKey(schedulerActivePrefix, bucket),
	}, bucket.String(), snapshotKeyPrefix, snapshotGraceTTLSeconds).Int64()
	if err != nil {
		return service.SchedulerBucketWriteToken{}, err
	}
	if err := schedulerBucketWriteResultError(result, bucket); err != nil {
		return service.SchedulerBucketWriteToken{}, err
	}
	return service.SchedulerBucketWriteToken{Bucket: bucket, Epoch: result}, nil
}

func (c *schedulerCache) TryAcquireGroupLifecycleLease(ctx context.Context, groupID int64, ttl time.Duration) (service.SchedulerGroupLifecycleLease, bool, error) {
	if groupID <= 0 {
		return service.SchedulerGroupLifecycleLease{}, false, fmt.Errorf("%w: group id must be positive", service.ErrSchedulerGroupLifecycleLeaseInvalid)
	}
	if ttl <= 0 {
		return service.SchedulerGroupLifecycleLease{}, false, fmt.Errorf("%w: ttl must be positive", service.ErrSchedulerGroupLifecycleLeaseInvalid)
	}
	ownerToken, err := newSchedulerGroupLifecycleOwnerToken()
	if err != nil {
		return service.SchedulerGroupLifecycleLease{}, false, err
	}
	acquired, err := c.rdb.SetNX(ctx, schedulerGroupLifecycleLockKey(groupID), ownerToken, ttl).Result()
	if err != nil {
		return service.SchedulerGroupLifecycleLease{}, false, err
	}
	if !acquired {
		return service.SchedulerGroupLifecycleLease{}, false, nil
	}
	return service.SchedulerGroupLifecycleLease{GroupID: groupID, OwnerToken: ownerToken}, true, nil
}

func (c *schedulerCache) ReleaseGroupLifecycleLease(ctx context.Context, lease service.SchedulerGroupLifecycleLease) error {
	if !lease.ValidFor(lease.GroupID) {
		return service.ErrSchedulerGroupLifecycleLeaseInvalid
	}
	result, err := releaseGroupLifecycleLeaseScript.Run(
		ctx,
		c.rdb,
		[]string{schedulerGroupLifecycleLockKey(lease.GroupID)},
		lease.OwnerToken,
	).Int64()
	if err != nil {
		return err
	}
	if result == 0 {
		return fmt.Errorf("%w: group=%d", service.ErrSchedulerGroupLifecycleLeaseLost, lease.GroupID)
	}
	if result != 1 {
		return fmt.Errorf("release scheduler group lifecycle lease returned %d", result)
	}
	return nil
}

func newSchedulerGroupLifecycleOwnerToken() (string, error) {
	raw := make([]byte, schedulerGroupLifecycleOwnerTokenBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate scheduler group lifecycle owner token: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

func (c *schedulerCache) SetSnapshot(ctx context.Context, bucket service.SchedulerBucket, token service.SchedulerBucketWriteToken, accounts []service.Account) error {
	if !token.ValidFor(bucket) {
		return fmt.Errorf("%w: bucket=%s", service.ErrSchedulerBucketWriteFenced, bucket.String())
	}
	// 分配版本与激活指针是两个 fencing 边界；中间写入的数据只有通过第二次校验才能发布。
	version, err := c.allocateSnapshotVersion(ctx, bucket, token)
	if err != nil {
		return err
	}
	// 快照成员最终只依赖可编码账号的有序 ID；直接复用 ID 路径，避免为
	// 随后立即丢弃的完整 Account 再分配一份临时切片。
	if _, err := c.writeSnapshotVersionAndReturnAccountIDs(ctx, bucket, version, accounts); err != nil {
		return err
	}
	return c.activateSnapshotVersion(ctx, bucket, token, version)
}

// SetSnapshotAndReturnAccountIDs 完整发布快照，并返回实际成功编码并写入的有序账号 ID。
// 该可选能力只供同一重建批次复用，返回前仍会完成版本激活与 fencing 校验。
func (c *schedulerCache) SetSnapshotAndReturnAccountIDs(ctx context.Context, bucket service.SchedulerBucket, token service.SchedulerBucketWriteToken, accounts []service.Account) ([]int64, error) {
	if !token.ValidFor(bucket) {
		return nil, fmt.Errorf("%w: bucket=%s", service.ErrSchedulerBucketWriteFenced, bucket.String())
	}
	// 分配版本与激活指针是两个 fencing 边界；中间写入的数据只有通过第二次校验才能发布。
	version, err := c.allocateSnapshotVersion(ctx, bucket, token)
	if err != nil {
		return nil, err
	}
	accountIDs, err := c.writeSnapshotVersionAndReturnAccountIDs(ctx, bucket, version, accounts)
	if err != nil {
		return nil, err
	}
	if err := c.activateSnapshotVersion(ctx, bucket, token, version); err != nil {
		return nil, err
	}
	return accountIDs, nil
}

// SetSnapshotByAccountIDs 复用同批次首次完整写入后得到的账号成员。
// 每个桶仍独立分配版本、写入有序集合并执行激活 fencing，只省略重复的账号 JSON 与全局键写入。
func (c *schedulerCache) SetSnapshotByAccountIDs(ctx context.Context, bucket service.SchedulerBucket, token service.SchedulerBucketWriteToken, accountIDs []int64) error {
	if !token.ValidFor(bucket) {
		return fmt.Errorf("%w: bucket=%s", service.ErrSchedulerBucketWriteFenced, bucket.String())
	}
	version, err := c.allocateSnapshotVersion(ctx, bucket, token)
	if err != nil {
		return err
	}
	if err := c.writeSnapshotAccountIDs(ctx, bucket, version, accountIDs); err != nil {
		return err
	}
	return c.activateSnapshotVersion(ctx, bucket, token, version)
}

func (c *schedulerCache) allocateSnapshotVersion(ctx context.Context, bucket service.SchedulerBucket, token service.SchedulerBucketWriteToken) (string, error) {
	result, err := allocateSnapshotVersionScript.Run(ctx, c.rdb, []string{
		schedulerBucketKey(schedulerEpochPrefix, bucket),
		schedulerBucketKey(schedulerRetiredPrefix, bucket),
		schedulerBucketKey(schedulerVersionPrefix, bucket),
	}, token.Epoch).Int64()
	if err != nil {
		return "", err
	}
	if err := schedulerBucketWriteResultError(result, bucket); err != nil {
		return "", err
	}
	return strconv.FormatInt(result, 10), nil
}

func (c *schedulerCache) writeSnapshotVersionAndReturnAccountIDs(ctx context.Context, bucket service.SchedulerBucket, version string, accounts []service.Account) ([]int64, error) {
	accountIDs, err := c.writeAccountIDs(ctx, accounts)
	if err != nil {
		return nil, err
	}
	if err := c.writeSnapshotAccountIDs(ctx, bucket, version, accountIDs); err != nil {
		return nil, err
	}
	return accountIDs, nil
}

func (c *schedulerCache) writeSnapshotAccountIDs(ctx context.Context, bucket service.SchedulerBucket, version string, accountIDs []int64) error {
	members := schedulerSnapshotMembers(accountIDs)
	return c.writeSnapshotMembers(ctx, bucket, version, members)
}

func schedulerSnapshotMembers(accountIDs []int64) []redis.Z {
	if len(accountIDs) == 0 {
		return nil
	}
	// 使用序号作为 score，保持数据库返回的排序语义；重复 ID 继续交由 Redis ZADD
	// 按最后一个 score 覆盖，与直接从账号切片构造成员时的行为一致。
	members := make([]redis.Z, 0, len(accountIDs))
	for idx, accountID := range accountIDs {
		members = append(members, redis.Z{
			Score:  float64(idx),
			Member: strconv.FormatInt(accountID, 10),
		})
	}
	return members
}

func (c *schedulerCache) writeSnapshotMembers(ctx context.Context, bucket service.SchedulerBucket, version string, members []redis.Z) error {
	if len(members) == 0 {
		return nil
	}
	snapshotKey := schedulerSnapshotKey(bucket, version)
	pipe := c.rdb.Pipeline()
	for start := 0; start < len(members); start += c.writeChunkSize {
		end := start + c.writeChunkSize
		if end > len(members) {
			end = len(members)
		}
		pipe.ZAdd(ctx, snapshotKey, members[start:end]...)
	}
	_, err := pipe.Exec(ctx)
	return err
}

func (c *schedulerCache) activateSnapshotVersion(ctx context.Context, bucket service.SchedulerBucket, token service.SchedulerBucketWriteToken, version string) error {
	snapshotKey := schedulerSnapshotKey(bucket, version)
	// Phase 2: 原子 CAS 切换版本，同时再次校验退休状态与 writer epoch。
	// Lua 脚本保证：仅当新版本 >= 当前激活版本时才切换 active 指针，
	// 防止并发写入导致版本回滚。
	// 旧快照使用 EXPIRE 宽限期而非立即 DEL，避免 reader 竞态。
	activeKey := schedulerBucketKey(schedulerActivePrefix, bucket)
	readyKey := schedulerBucketKey(schedulerReadyPrefix, bucket)
	snapshotKeyPrefix := fmt.Sprintf("%s%d:%s:%s:v", schedulerSnapshotPrefix, bucket.GroupID, bucket.Platform, bucket.Mode)

	keys := []string{
		activeKey,
		readyKey,
		schedulerBucketSetKey,
		snapshotKey,
		schedulerBucketKey(schedulerEpochPrefix, bucket),
		schedulerBucketKey(schedulerRetiredPrefix, bucket),
	}
	args := []any{version, bucket.String(), snapshotKeyPrefix, snapshotGraceTTLSeconds, token.Epoch}

	result, err := activateSnapshotScript.Run(ctx, c.rdb, keys, args...).Int64()
	if err != nil {
		return err
	}
	return schedulerBucketWriteResultError(result, bucket)
}

func schedulerBucketWriteResultError(result int64, bucket service.SchedulerBucket) error {
	switch result {
	case -1:
		return fmt.Errorf("%w: bucket=%s", service.ErrSchedulerBucketRetired, bucket.String())
	case -2:
		return fmt.Errorf("%w: bucket=%s", service.ErrSchedulerBucketWriteFenced, bucket.String())
	default:
		return nil
	}
}

func (c *schedulerCache) GetAccount(ctx context.Context, accountID int64) (*service.Account, error) {
	id := strconv.FormatInt(accountID, 10)
	values, err := c.rdb.MGet(ctx, schedulerAccountKey(id), schedulerLastUsedKey(id)).Result()
	if err != nil {
		return nil, err
	}
	if len(values) != 2 || values[0] == nil {
		return nil, nil
	}
	account, err := decodeCachedAccount(values[0])
	if err != nil {
		return nil, err
	}
	if err := applySchedulerLastUsed(account, values[1]); err != nil {
		return nil, err
	}
	return account, nil
}

func (c *schedulerCache) SetAccount(ctx context.Context, account *service.Account) error {
	if account == nil || account.ID <= 0 {
		return nil
	}
	accountIDs, err := c.writeAccountIDs(ctx, []service.Account{*account})
	if err != nil {
		return err
	}
	if len(accountIDs) == 0 {
		return c.DeleteAccount(ctx, account.ID)
	}
	return nil
}

func (c *schedulerCache) DeleteAccount(ctx context.Context, accountID int64) error {
	if accountID <= 0 {
		return nil
	}
	id := strconv.FormatInt(accountID, 10)
	// 删除精简记录与推进全局修订号在同一个 MULTI 中原子执行：读到删除结果的读者也读到新修订号，
	// 进程内快照缓存不会给出已删除的账号。
	pipe := c.rdb.TxPipeline()
	pipe.Del(ctx, schedulerAccountKey(id), schedulerAccountMetaKey(id), schedulerLastUsedKey(id))
	pipe.Set(ctx, schedulerAccountMetaRevisionKey, newSchedulerAccountMetaRevision(), 0)
	_, err := pipe.Exec(ctx)
	return err
}

func (c *schedulerCache) UpdateLastUsed(ctx context.Context, updates map[int64]time.Time) error {
	if len(updates) == 0 {
		return nil
	}

	pipe := c.rdb.Pipeline()
	queued := 0
	metaDeleted := false
	keys := make([]string, 0, schedulerLastUsedUpdateChunkSize*2)
	args := make([]any, 0, schedulerLastUsedUpdateChunkSize)
	queueBatch := func() {
		if len(args) == 0 {
			return
		}
		updateSchedulerLastUsedScript.Eval(ctx, pipe, keys, args...)
		queued++
		keys = make([]string, 0, schedulerLastUsedUpdateChunkSize*2)
		args = make([]any, 0, schedulerLastUsedUpdateChunkSize)
	}
	for id, usedAt := range updates {
		if id <= 0 {
			continue
		}
		millis, err := schedulerLastUsedMillis(usedAt)
		if err != nil {
			slog.Warn("scheduler cache removes account with unencodable payload",
				"account_id", id,
				"error", err,
			)
			idText := strconv.FormatInt(id, 10)
			pipe.Del(ctx, schedulerAccountKey(idText), schedulerAccountMetaKey(idText), schedulerLastUsedKey(idText))
			queued++
			metaDeleted = true
			continue
		}
		idText := strconv.FormatInt(id, 10)
		keys = append(keys, schedulerAccountKey(idText), schedulerLastUsedKey(idText))
		args = append(args, millis)
		if len(args) >= schedulerLastUsedUpdateChunkSize {
			queueBatch()
		}
	}
	queueBatch()
	if queued == 0 {
		return nil
	}
	if metaDeleted {
		// 被删账号的平台未知，全局修订号排在同一 pipeline 的 DEL 之后。
		pipe.Set(ctx, schedulerAccountMetaRevisionKey, newSchedulerAccountMetaRevision(), 0)
	}
	_, err := pipe.Exec(ctx)
	// Even a partially failed pipeline may have updated side keys.
	c.lastUsedGeneration.Add(1)
	return err
}

func (c *schedulerCache) TryLockBucket(ctx context.Context, bucket service.SchedulerBucket, ttl time.Duration) (bool, error) {
	key := schedulerBucketKey(schedulerLockPrefix, bucket)
	return c.rdb.SetNX(ctx, key, time.Now().UnixNano(), ttl).Result()
}

func (c *schedulerCache) UnlockBucket(ctx context.Context, bucket service.SchedulerBucket) error {
	key := schedulerBucketKey(schedulerLockPrefix, bucket)
	return c.rdb.Del(ctx, key).Err()
}

func (c *schedulerCache) ListBuckets(ctx context.Context) ([]service.SchedulerBucket, error) {
	raw, err := c.rdb.SMembers(ctx, schedulerBucketSetKey).Result()
	if err != nil {
		return nil, err
	}
	out := make([]service.SchedulerBucket, 0, len(raw))
	for _, entry := range raw {
		bucket, ok := service.ParseSchedulerBucket(entry)
		if !ok {
			continue
		}
		out = append(out, bucket)
	}
	return out, nil
}

func (c *schedulerCache) GetOutboxWatermark(ctx context.Context) (int64, error) {
	val, err := c.rdb.Get(ctx, schedulerOutboxWatermarkKey).Result()
	if err == redis.Nil {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	id, err := strconv.ParseInt(val, 10, 64)
	if err != nil {
		return 0, err
	}
	return id, nil
}

func (c *schedulerCache) SetOutboxWatermark(ctx context.Context, id int64) error {
	return c.rdb.Set(ctx, schedulerOutboxWatermarkKey, strconv.FormatInt(id, 10), 0).Err()
}

func schedulerBucketKey(prefix string, bucket service.SchedulerBucket) string {
	return fmt.Sprintf("%s%d:%s:%s", prefix, bucket.GroupID, bucket.Platform, bucket.Mode)
}

func schedulerGroupLifecycleLockKey(groupID int64) string {
	return schedulerGroupLifecycleLockPrefix + strconv.FormatInt(groupID, 10)
}

func schedulerSnapshotKey(bucket service.SchedulerBucket, version string) string {
	return fmt.Sprintf("%s%d:%s:%s:v%s", schedulerSnapshotPrefix, bucket.GroupID, bucket.Platform, bucket.Mode, version)
}

func schedulerAccountKey(id string) string {
	return schedulerAccountPrefix + id
}

func schedulerAccountMetaKey(id string) string {
	return schedulerAccountMetaPrefix + id
}

func schedulerLastUsedKey(id string) string {
	return schedulerAccountLastUsedPrefix + id
}

func ptrTime(t time.Time) *time.Time {
	return &t
}

func schedulerLastUsedMillis(value time.Time) (int64, error) {
	if _, err := value.MarshalJSON(); err != nil {
		return 0, err
	}
	return value.UTC().UnixMilli(), nil
}

func applySchedulerLastUsed(account *service.Account, value any) error {
	if account == nil || value == nil {
		return nil
	}
	var raw string
	switch typed := value.(type) {
	case string:
		raw = typed
	case []byte:
		raw = string(typed)
	default:
		return fmt.Errorf("unexpected last_used cache type: %T", value)
	}
	millis, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid last_used cache value %q: %w", raw, err)
	}
	lastUsedAt := time.UnixMilli(millis).UTC()
	if account.LastUsedAt == nil || lastUsedAt.After(*account.LastUsedAt) {
		account.LastUsedAt = ptrTime(lastUsedAt)
	}
	return nil
}

func decodeCachedAccount(val any) (*service.Account, error) {
	var payload []byte
	switch raw := val.(type) {
	case string:
		payload = []byte(raw)
	case []byte:
		payload = raw
	default:
		return nil, fmt.Errorf("unexpected account cache type: %T", val)
	}
	var account service.Account
	if err := json.Unmarshal(payload, &account); err != nil {
		return nil, err
	}
	return &account, nil
}

// schedulerCachePayload 取出 Redis 返回的账号记录原文。
func schedulerCachePayload(val any) (string, error) {
	switch raw := val.(type) {
	case string:
		return raw, nil
	case []byte:
		return string(raw), nil
	default:
		return "", fmt.Errorf("unexpected account cache type: %T", val)
	}
}

// schedulerAccountCacheWrite 是一个已编码、待写入的账号载荷。
type schedulerAccountCacheWrite struct {
	keyID       string
	platform    string
	fullPayload []byte
	metaPayload []byte
}

// schedulerCachedAccountPayload 是写前从 Redis 读回的旧载荷；present 为 false 表示键不存在。
type schedulerCachedAccountPayload struct {
	full        string
	fullPresent bool
	meta        string
	metaPresent bool
}

// writeAccountIDs 逐块编码、读取旧载荷并只写变化的账号，避免 AOF/复制放大。
// 已编码载荷的存活范围限制在一个 chunk；未变化的账号仍返回有序 ID。
// 实际变更平台的修订号在最后一块写入之后发布，全部未变化时不推进修订号。
// 精简记录始终使用 SET GET 检查实际覆盖的平台，避免写前读取与并发写入交错时漏掉失效。
// 任一写入出错时后台推进全局修订号；未推进的改写由快照最长复用时长兜底。
func (c *schedulerCache) writeAccountIDs(ctx context.Context, accounts []service.Account) ([]int64, error) {
	if len(accounts) == 0 {
		return nil, nil
	}
	chunkSize := c.writeChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultSchedulerSnapshotWriteChunkSize
	}
	type metaWrite struct {
		platform string
		previous *redis.StatusCmd
	}
	accountIDs := make([]int64, 0, len(accounts))
	platforms := make([]string, 0, 2)
	unconditional := false
	execFailed := false
	platformChanged := false
	defer func() {
		if execFailed {
			c.scheduleGlobalAccountMetaRevision(ctx)
		}
	}()
	for start := 0; start < len(accounts); start += chunkSize {
		end := min(start+chunkSize, len(accounts))
		writes := make([]schedulerAccountCacheWrite, 0, end-start)
		for _, account := range accounts[start:end] {
			fullPayload, metaPayload, err := marshalSchedulerCacheAccount(account)
			if err != nil {
				slog.Warn("scheduler cache skips account with unencodable payload", "account_id", account.ID, "error", err)
				continue
			}
			writes = append(writes, schedulerAccountCacheWrite{
				keyID: strconv.FormatInt(account.ID, 10), platform: account.Platform,
				fullPayload: fullPayload, metaPayload: metaPayload,
			})
			// A lagging rebuild must not overwrite the newer LastUsed side key.
			accountIDs = append(accountIDs, account.ID)
		}
		var previous []schedulerCachedAccountPayload
		if !unconditional && len(writes) > 0 {
			cached, err := c.readSchedulerAccountPayloads(ctx, writes)
			previous = cached
			if err != nil {
				slog.Warn("scheduler cache falls back to unconditional account writes", "error", err)
				unconditional = true
			}
		}
		pipe := c.rdb.Pipeline()
		metaWrites := make([]metaWrite, 0, len(writes))
		for index, write := range writes {
			fullChanged, metaChanged := true, true
			if !unconditional {
				cached := previous[index]
				fullChanged = !cached.fullPresent || cached.full != string(write.fullPayload)
				metaChanged = !cached.metaPresent || cached.meta != string(write.metaPayload)
			}
			if !fullChanged && !metaChanged {
				continue
			}
			// Another writer may replace metadata between the two reads. Rewrite
			// the pair on either change and inspect the metadata actually replaced.
			pipe.Set(ctx, schedulerAccountKey(write.keyID), write.fullPayload, 0)
			metaWrites = append(metaWrites, metaWrite{
				platform: write.platform,
				previous: pipe.SetArgs(ctx, schedulerAccountMetaKey(write.keyID), write.metaPayload, redis.SetArgs{Get: true}),
			})
			if !slices.Contains(platforms, write.platform) {
				platforms = append(platforms, write.platform)
			}
		}
		if end == len(accounts) {
			for _, platform := range platforms {
				pipe.Set(ctx, schedulerAccountMetaRevisionKeyForPlatform(platform), newSchedulerAccountMetaRevision(), 0)
			}
		}
		if pipe.Len() == 0 {
			continue
		}
		cmds, err := pipe.Exec(ctx)
		if err != nil && !errors.Is(err, redis.Nil) {
			execFailed = true
			return nil, err
		}
		// A missing old value from SET GET is normal; other pipeline failures are not.
		for _, cmd := range cmds {
			if cmdErr := cmd.Err(); cmdErr != nil && !errors.Is(cmdErr, redis.Nil) {
				execFailed = true
				return nil, cmdErr
			}
		}
		for _, write := range metaWrites {
			if schedulerMetaPlatformChanged(write.previous, write.platform) {
				platformChanged = true
			}
		}
	}
	if platformChanged {
		c.advanceGlobalAccountMetaRevision(ctx)
	}
	return accountIDs, nil
}

// readSchedulerAccountPayloads 先比较精简记录，仅为精简记录未变化的账号读取完整记录。
// 精简记录已变化时完整记录也会写入，避免全量更新额外回读凭据与大字段。
func (c *schedulerCache) readSchedulerAccountPayloads(ctx context.Context, writes []schedulerAccountCacheWrite) ([]schedulerCachedAccountPayload, error) {
	keys := make([]string, len(writes))
	for index, write := range writes {
		keys[index] = schedulerAccountMetaKey(write.keyID)
	}
	values, err := c.mgetChunked(ctx, keys)
	if err != nil {
		return nil, err
	}
	if len(values) != len(keys) {
		return nil, fmt.Errorf("scheduler cache read %d cached metadata payloads for %d keys", len(values), len(keys))
	}
	cached := make([]schedulerCachedAccountPayload, len(writes))
	unchanged := make([]int, 0, len(writes))
	keys = keys[:0]
	for index, raw := range values {
		if raw == nil {
			continue
		}
		payload, err := schedulerCachePayload(raw)
		if err != nil {
			return nil, err
		}
		cached[index].meta = payload
		cached[index].metaPresent = true
		if payload != string(writes[index].metaPayload) {
			continue
		}
		keys = append(keys, schedulerAccountKey(writes[index].keyID))
		unchanged = append(unchanged, index)
	}
	if len(keys) == 0 {
		return cached, nil
	}
	values, err = c.mgetChunked(ctx, keys)
	if err != nil {
		return nil, err
	}
	if len(values) != len(keys) {
		return nil, fmt.Errorf("scheduler cache read %d cached account payloads for %d keys", len(values), len(keys))
	}
	for index, raw := range values {
		if raw == nil {
			continue
		}
		payload, err := schedulerCachePayload(raw)
		if err != nil {
			return nil, err
		}
		cached[unchanged[index]].full = payload
		cached[unchanged[index]].fullPresent = true
	}
	return cached, nil
}

// schedulerMetaPlatformChanged 判断 SET ... GET 取回的旧精简记录是否属于另一个平台；
// 旧值不是合法 JSON 或缺少字符串类型的顶层 Platform 时按已变化处理。
func schedulerMetaPlatformChanged(previous *redis.StatusCmd, platform string) bool {
	raw, err := previous.Result()
	if err != nil {
		return false
	}

	if !gjson.Valid(raw) {
		return true
	}
	old := gjson.Get(raw, "Platform")
	return old.Type != gjson.String || old.Str != platform
}

// scheduleGlobalAccountMetaRevision 在后台写入全局修订号，不阻塞调用方。
// 同一时刻至多一个后台写入：写入前先清除待写标记，写完后标记再次被置位就再写一轮，
// 因此每次调用之后都至少还有一次完整的写入发生在它之后。
func (c *schedulerCache) scheduleGlobalAccountMetaRevision(ctx context.Context) {
	c.globalRevisionPending.Store(true)
	if !c.globalRevisionWriting.CompareAndSwap(false, true) {
		return
	}
	go func() {
		for {
			c.globalRevisionPending.Store(false)
			c.advanceGlobalAccountMetaRevision(ctx)
			c.globalRevisionWriting.Store(false)
			if !c.globalRevisionPending.Load() || !c.globalRevisionWriting.CompareAndSwap(false, true) {
				return
			}
		}
	}()
}

// advanceGlobalAccountMetaRevision 单独写入新的全局修订号，使所有 bucket 的进程内快照失效。
// 不受调用方取消影响；失败只记录日志，由进程内快照缓存的最长复用时长兜底。
func (c *schedulerCache) advanceGlobalAccountMetaRevision(ctx context.Context) {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), schedulerAccountMetaRevisionWriteTimeout)
	defer cancel()
	if err := c.rdb.Set(writeCtx, schedulerAccountMetaRevisionKey, newSchedulerAccountMetaRevision(), 0).Err(); err != nil {
		slog.Warn("scheduler cache failed to advance account metadata revision", "error", err)
	}
}

func newSchedulerAccountMetaRevision() string {
	raw := make([]byte, schedulerAccountMetaRevisionBytes)
	// crypto/rand.Read 读取失败时直接终止进程，不会返回错误。
	_, _ = rand.Read(raw)
	return hex.EncodeToString(raw)
}

func marshalSchedulerCacheAccount(account service.Account) ([]byte, []byte, error) {
	// Hydration needs account configuration and group membership, not expanded
	// group objects (also repeated in AccountGroups). Keep the caller's graph intact.
	account.Groups = nil
	account.AccountGroups = filterSchedulerAccountGroups(account.AccountGroups)
	fullPayload, err := json.Marshal(account)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal account: %w", err)
	}
	metaPayload, err := json.Marshal(buildSchedulerMetadataAccount(account))
	if err != nil {
		return nil, nil, fmt.Errorf("marshal account metadata: %w", err)
	}
	return fullPayload, metaPayload, nil
}

func (c *schedulerCache) mgetChunked(ctx context.Context, keys []string) ([]any, error) {
	if len(keys) == 0 {
		return []any{}, nil
	}

	out := make([]any, 0, len(keys))
	chunkSize := c.mgetChunkSize
	if chunkSize <= 0 {
		chunkSize = defaultSchedulerSnapshotMGetChunkSize
	}
	const pipelineCommands = 8
	for start := 0; start < len(keys); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pipe := c.rdb.Pipeline()
		commands := make([]*redis.SliceCmd, 0, pipelineCommands)
		for len(commands) < pipelineCommands && start < len(keys) {
			end := min(start+chunkSize, len(keys))
			commands = append(commands, pipe.MGet(ctx, keys[start:end]...))
			start = end
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return nil, err
		}
		for _, cmd := range commands {
			part, err := cmd.Result()
			if err != nil {
				return nil, err
			}
			out = append(out, part...)
		}
	}
	return out, nil
}

func buildSchedulerMetadataAccount(account service.Account) service.Account {
	metadata := service.Account{
		ID:                      account.ID,
		Name:                    account.Name,
		Platform:                account.Platform,
		Type:                    account.Type,
		Concurrency:             account.Concurrency,
		LoadFactor:              account.LoadFactor,
		Priority:                account.Priority,
		RateMultiplier:          account.RateMultiplier,
		Status:                  account.Status,
		LastUsedAt:              account.LastUsedAt,
		ExpiresAt:               account.ExpiresAt,
		AutoPauseOnExpired:      account.AutoPauseOnExpired,
		Schedulable:             account.Schedulable,
		SchedulingRevision:      account.SchedulingRevision,
		RateLimitedAt:           account.RateLimitedAt,
		RateLimitResetAt:        account.RateLimitResetAt,
		OverloadUntil:           account.OverloadUntil,
		TempUnschedulableUntil:  account.TempUnschedulableUntil,
		TempUnschedulableReason: account.TempUnschedulableReason,
		SessionWindowStart:      account.SessionWindowStart,
		SessionWindowEnd:        account.SessionWindowEnd,
		SessionWindowStatus:     account.SessionWindowStatus,
		ParentAccountID:         account.ParentAccountID,
		QuotaDimension:          account.QuotaDimension,
		AccountGroups:           filterSchedulerAccountGroups(account.AccountGroups),
		GroupIDs:                filterSchedulerGroupIDs(account.GroupIDs, account.AccountGroups),
		Credentials:             filterSchedulerCredentials(account.Credentials),
		Extra:                   filterSchedulerExtra(account.Extra),
	}
	// Media admission runs on this projection before full-account hydration.
	// Preserve the live JWT tier precedence without copying tokens to metadata.
	if account.IsGrokOAuth() {
		tier := xai.SubscriptionTierFromJWT(account.GetCredential("access_token"))
		if tier == "" {
			tier = account.GetCredential("subscription_tier")
		}
		if tier != "" {
			if metadata.Credentials == nil {
				metadata.Credentials = make(map[string]any)
			}
			metadata.Credentials["subscription_tier"] = tier
		}
	}
	if override := account.CodexVideoReadBridgeOverride(); override != nil {
		if metadata.Extra == nil {
			metadata.Extra = make(map[string]any)
		}
		metadata.Extra[service.CodexVideoReadBridgeExtraKey] = *override
	}
	return metadata
}

func filterSchedulerAccountGroups(accountGroups []service.AccountGroup) []service.AccountGroup {
	if len(accountGroups) == 0 {
		return nil
	}
	needsProjection := false
	for _, group := range accountGroups {
		if group.GroupID <= 0 || group.Account != nil || group.Group != nil {
			needsProjection = true
			break
		}
	}
	if !needsProjection {
		return accountGroups
	}

	filtered := make([]service.AccountGroup, 0, len(accountGroups))
	for _, ag := range accountGroups {
		if ag.GroupID <= 0 {
			continue
		}
		filtered = append(filtered, service.AccountGroup{
			AccountID: ag.AccountID,
			GroupID:   ag.GroupID,
			Priority:  ag.Priority,
			CreatedAt: ag.CreatedAt,
		})
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func filterSchedulerGroupIDs(groupIDs []int64, accountGroups []service.AccountGroup) []int64 {
	if len(groupIDs) == 0 && len(accountGroups) == 0 {
		return nil
	}

	seen := make(map[int64]struct{}, len(groupIDs)+len(accountGroups))
	filtered := make([]int64, 0, len(groupIDs)+len(accountGroups))
	for _, id := range groupIDs {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		filtered = append(filtered, id)
	}
	for _, ag := range accountGroups {
		if ag.GroupID <= 0 {
			continue
		}
		if _, ok := seen[ag.GroupID]; ok {
			continue
		}
		seen[ag.GroupID] = struct{}{}
		filtered = append(filtered, ag.GroupID)
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func filterSchedulerCredentials(credentials map[string]any) map[string]any {
	if len(credentials) == 0 {
		return nil
	}
	// Candidate-list admission evaluates the account override before hydrating
	// the full account. Dropping it silently falls back to the platform threshold.
	keys := []string{"model_mapping", "compact_model_mapping", "project_id", "oauth_type", "plan_type", "auth_mode", "openai_auth_mode", "account_scheduling_threshold",
		// OpenAI OAuth video_read 候选过滤按 SupportsOpenAIEndpointCapability 校验
		// GetChatGPTAccountID() 非空；缺失 chatgpt_account_id 会导致快照态下全部直连
		// OAuth 账号在选号阶段被判 capability_mismatch，表现为 /v1/files 成功但 /v1/responses 503。
		"chatgpt_account_id",
		// OpenAI 端点能力集必须进投影：候选过滤按 SupportsOpenAIEndpointCapability 判
		// capability_mismatch，而 Seedance 分支直接读该键、不走「未配置即放行」。
		// 裁掉后 Seedance 账号在选号阶段必然被剔除，表现为 /v1/models 能列出模型、
		// 建任务恒定 503 seedance_no_eligible_account。
		"openai_capabilities",
		// Gemini 候选只读取非敏感能力配置；实际 API Key 在选号后加载完整账号再校验。
		"base_url", service.GeminiExplicitCacheUpstreamCredentialKey, service.GeminiExplicitCacheUpstreamMaxTTLCredentialKey,
		// Ollama Cloud 调度阈值过滤（GetOllamaCloudAccountMode）与 generic 跨平台池候选资格
		// （GetAPIProtocol / GetAnthropicProtocolBaseURL）均跑在本投影上：缺 account_mode
		// 会使 credits 账号误入 legacy 窗口评估，缺 api_protocol / api_base_urls 会使多协议账号
		// 在快照态丢失协议配置（如绕过非 APIKey 多协议账号防入池守卫）。
		"account_mode", "api_protocol", "api_base_urls"}
	filtered := make(map[string]any)
	for _, key := range keys {
		if value, ok := credentials[key]; ok && value != nil {
			filtered[key] = value
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func filterSchedulerExtra(extra map[string]any) map[string]any {
	if len(extra) == 0 {
		return nil
	}
	keys := []string{
		// Anthropic shared-window and Fable-only threshold checks run on this
		// projection. UpdateExtra refreshes both payloads without a bucket rebuild.
		"session_window_utilization",
		"passive_usage_7d_utilization",
		"passive_usage_7d_reset",
		"passive_usage_7d_oi_utilization",
		"passive_usage_7d_oi_reset",
		"quota_limit",
		"quota_used",
		"quota_daily_limit",
		"quota_daily_used",
		"quota_daily_start",
		"quota_daily_reset_mode",
		"quota_daily_reset_hour",
		"quota_weekly_limit",
		"quota_weekly_used",
		"quota_weekly_start",
		"quota_weekly_reset_mode",
		"quota_weekly_reset_day",
		"quota_weekly_reset_hour",
		"quota_reset_timezone",
		"mixed_scheduling",
		"window_cost_limit",
		"window_cost_sticky_reserve",
		// RPM 门与窗口费用门一样跑在本投影上：isAccountSchedulableForRPM 读 base_rpm，
		// 缺失时 GetBaseRPM() 返回 0 并直接放行，已配置限流的账号会被超额调度。
		"base_rpm",
		"rpm_strategy",
		"rpm_sticky_buffer",
		"max_sessions",
		"session_idle_timeout_minutes",
		"openai_oauth_responses_websockets_v2_enabled",
		"openai_oauth_responses_websockets_v2_mode",
		"openai_apikey_responses_websockets_v2_enabled",
		"openai_apikey_responses_websockets_v2_mode",
		"responses_websockets_v2_enabled",
		"openai_ws_enabled",
		"openai_ws_force_http",
		"openai_responses_mode",
		"openai_responses_supported",
		// 透传开关必须进投影：候选过滤(ListSchedulableAccounts)读的是本投影，
		// 而 Account.IsModelSupported 靠 extra 上的这两个键短路 model_mapping 白名单。
		// 裁掉它们，透传账号在选号阶段会退回按(常为过期的)白名单判定并被误判为
		// model_not_supported —— 转发阶段却仍按透传工作，表现为"单独测账号能通、
		// 走网关报 no available accounts"。
		"openai_passthrough",
		"openai_passthrough_model_filter",
		service.WebToolDelegationKey,
		service.DeepSeekResponsesHistoryRepairExtraKey,
		service.OpenAIOutputReplayExtraKey,
		service.OpenAIConcurrentSummariesExtraKey,
		service.OpenAIReasoningEffortUpdatesExtraKey,
		service.OpenAIAPIKeyModeExtraKey,
		service.CodexEngineModelsSyncExtraKey,
		service.OpenAIAPIKeyAutoAttributionEnabledExtraKey,
		service.OpenAIAttributionReplaceWhitelistEnabledExtraKey,
		service.ForceOpenAIFastExtraKey,
		service.ForceOpenAIUltrafastExtraKey,
		service.FreeOpenAIFastExtraKey,
		service.FreeOpenAIUltrafastExtraKey,
		service.OpenAIIgnoreDefaultServiceTierDowngradeExtraKey,
		service.OpenAIDaybreakBlueEnabledKey,
		service.OpenAIDaybreakRedEnabledKey,
		"openai_oauth_passthrough",
		// OpenAI video_read 账号级桥接开关必须进投影：候选过滤按
		// CodexVideoReadBridgeOverride 判断 OAuth 与 API Key 账号是否显式启用/禁用 video_read。
		service.CodexVideoReadBridgeExtraKey,
		service.CodexVideoReadBridgeLegacyExtraKey,
		// 生图尺寸档位在候选过滤阶段按本投影判定，裁掉后受限账号会接到不允许的档位。
		service.AccountExtraOpenAIImageSizeTiers,
		// ollama_cloud 空 mapping 的出站白名单必须进投影：候选过滤的
		// Account.IsModelSupported 以它为白名单（无清单即 deny-all）。
		// 裁掉它，白名单账号会在选号阶段被整体误判为 model_not_supported，
		// 表现为 ollama_cloud 分组恒 no available accounts。
		service.OllamaCloudAllowedModelsExtraKey,
		// ollama_cloud legacy 账号的 5h/7d 调度阈值停调跑在本投影上：
		// 缺该快照键会导致快照态 decodeOllamaCloudUsageSnapshot 恒为 nil 而失去停调保护。
		service.OllamaCloudUsageSnapshotExtraKey,
		"codex_5h_used_percent",
		"codex_7d_used_percent",
		"codex_5h_reset_at",
		"codex_7d_reset_at",
		"codex_5h_reset_after_seconds",
		"codex_7d_reset_after_seconds",
		"codex_usage_updated_at",
		"auto_pause_5h_threshold",
		"auto_pause_7d_threshold",
		"auto_pause_5h_disabled",
		"auto_pause_7d_disabled",
		// 自动用卡：卡可用的 OpenAI 号在暂停阈值与用卡阈值之间继续调度。
		// 候选过滤读的是本投影，缺这几个键时放行分支永远不会生效，
		// 账号会在暂停阈值处被一刀切停调，直到窗口自然重置。
		service.OpenAIAutoResetCreditEnabledExtraKey,
		service.OpenAIAutoResetCredit5hThresholdExtraKey,
		service.OpenAIAutoResetCredit7dThresholdExtraKey,
		service.OpenAIAutoResetCredit5hDisabledExtraKey,
		service.OpenAIAutoResetCredit7dDisabledExtraKey,
		service.OpenAIAutoResetCreditStateExtraKey,
		"model_rate_limits",
		service.UpstreamBillingProbeExtraKey,
		service.GrokMediaEligibleExtraKey,
		"grok_billing_snapshot",
		"grok_usage_snapshot",
	}
	filtered := make(map[string]any)
	for _, key := range keys {
		if value, ok := extra[key]; ok && value != nil {
			if key == service.UpstreamBillingProbeExtraKey {
				filteredProbe := filterSchedulerUpstreamBillingProbe(value)
				if filteredProbe == nil {
					continue
				}
				value = filteredProbe
			}
			filtered[key] = value
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func filterSchedulerUpstreamBillingProbe(value any) map[string]any {
	source, ok := value.(map[string]any)
	if !ok {
		return nil
	}

	status, ok := source["status"].(string)
	if !ok || status == "" {
		return nil
	}
	filtered := map[string]any{"status": status}
	for _, key := range []string{"received_at", "fresh_until", "next_probe_at"} {
		if field, exists := source[key]; exists && field != nil {
			filtered[key] = field
		}
	}
	data, ok := source["data"].(map[string]any)
	if !ok {
		return filtered
	}
	filteredData := make(map[string]any)
	for _, key := range []string{
		"billing_scope",
		"resolved_rate_multiplier",
		"regular_rate_multiplier",
		"temporary_rate_starts_at",
		"temporary_rate_ends_at",
		"peak_rate_enabled",
		"peak_start",
		"peak_end",
		"peak_rate_multiplier",
		"timezone",
	} {
		if field, exists := data[key]; exists && field != nil {
			filteredData[key] = field
		}
	}
	if len(filteredData) > 0 {
		filtered["data"] = filteredData
	}
	return filtered
}

// OpenAIModelCatalogRevision reuses scheduler metadata revisions. Last-used
// updates do not advance these tokens, so normal traffic cannot churn catalogs.
func (c *schedulerCache) OpenAIModelCatalogRevision(ctx context.Context) (string, error) {
	values, err := c.rdb.MGet(ctx, schedulerAccountMetaRevisionKey, schedulerAccountMetaRevisionKeyForPlatform(service.PlatformOpenAI)).Result()
	if err != nil {
		return "", err
	}
	global, err := schedulerCacheOptionalString(values[0])
	if err != nil {
		return "", err
	}
	platform, err := schedulerCacheOptionalString(values[1])
	if err != nil {
		return "", err
	}
	return global + ":" + platform, nil
}
