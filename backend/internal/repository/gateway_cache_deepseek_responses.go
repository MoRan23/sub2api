package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

const deepSeekResponsesReplayPrefix = "deepseek:responses:replay:"

var _ service.DeepSeekResponsesReplayCache = (*gatewayCache)(nil)

func deepSeekResponsesReplayKeys(scope string) []string {
	digest := sha256.Sum256([]byte(scope))
	prefix := deepSeekResponsesReplayPrefix + "{" + hex.EncodeToString(digest[:]) + "}:"
	return []string{prefix + "calls", prefix + "order", prefix + "expiry", prefix + "batches"}
}

func deepSeekResponsesCallRef(call service.DeepSeekResponsesCall) string {
	digest := sha256.Sum256([]byte(strconv.Itoa(len(call.OutputType)) + ":" + call.OutputType + call.CallID))
	return hex.EncodeToString(digest[:])
}

// Reads only the requested references and their distinct batch snapshots. Both
// lookups share one Redis execution so concurrent overwrites cannot mix batches.
var loadDeepSeekResponsesReplayScript = redis.NewScript(`
local clock = redis.call('TIME')
local now = tonumber(clock[1]) * 1000 + math.floor(tonumber(clock[2]) / 1000)
local calls = {}
local batches = {}
for _, ref in ipairs(cjson.decode(ARGV[1])) do
  local expiry = tonumber(redis.call('ZSCORE', KEYS[3], ref))
  if expiry and expiry > now then
    local batch = redis.call('HGET', KEYS[1], ref)
    if batch and batch ~= '' then
      calls[ref] = batch
      if batches[batch] == nil then
        batches[batch] = redis.call('HGET', KEYS[4], batch) or ''
      end
    end
  end
end
if next(calls) == nil then
  return '{"calls":{},"batches":{}}'
end
return cjson.encode({calls = calls, batches = batches})
`)

// Metadata scans stay bounded by the 256 retained references. Snapshots are read
// only by requested batch ID; garbage collection inspects their field names.
var storeDeepSeekResponsesReplayScript = redis.NewScript(`
local kinds = {'hash', 'zset', 'zset', 'hash'}
for i, key in ipairs(KEYS) do
  local kind = redis.call('TYPE', key).ok
  if kind ~= 'none' and kind ~= kinds[i] then
    return redis.error_reply('invalid DeepSeek Responses replay cache type')
  end
end
local count = redis.call('HLEN', KEYS[1])
if count ~= redis.call('ZCARD', KEYS[2]) or count ~= redis.call('ZCARD', KEYS[3]) then
  return redis.error_reply('inconsistent DeepSeek Responses replay references')
end
local latest = redis.call('ZREVRANGE', KEYS[2], 0, 0, 'WITHSCORES')
local sequence = tonumber(latest[2]) or 0
local clock = redis.call('TIME')
local now = tonumber(clock[1]) * 1000 + math.floor(tonumber(clock[2]) / 1000)
local ttl = tonumber(ARGV[1])
local limit = tonumber(ARGV[2])
local batch = ARGV[3]
local expired = redis.call('ZRANGEBYSCORE', KEYS[3], '-inf', now)
for _, ref in ipairs(expired) do
  redis.call('HDEL', KEYS[1], ref)
  redis.call('ZREM', KEYS[2], ref)
  redis.call('ZREM', KEYS[3], ref)
end
for _, ref in ipairs(cjson.decode(ARGV[5])) do
  sequence = sequence + 1
  redis.call('HSET', KEYS[1], ref, batch)
  redis.call('ZADD', KEYS[2], sequence, ref)
  redis.call('ZADD', KEYS[3], now + ttl, ref)
end
if ARGV[4] ~= '' then
  redis.call('HSET', KEYS[4], batch, ARGV[4])
end
local excess = redis.call('ZCARD', KEYS[2]) - limit
if excess > 0 then
  local evicted = redis.call('ZRANGE', KEYS[2], 0, excess - 1)
  for _, ref in ipairs(evicted) do
    redis.call('HDEL', KEYS[1], ref)
    redis.call('ZREM', KEYS[2], ref)
    redis.call('ZREM', KEYS[3], ref)
  end
end
local live = {}
for _, referenced in ipairs(redis.call('HVALS', KEYS[1])) do
  live[referenced] = true
end
for _, stored in ipairs(redis.call('HKEYS', KEYS[4])) do
  if not live[stored] then
    redis.call('HDEL', KEYS[4], stored)
  end
end
for _, key in ipairs(KEYS) do
  redis.call('PEXPIRE', key, ttl)
end
return 1
`)

func (c *gatewayCache) LoadDeepSeekResponsesReplay(ctx context.Context, scope string, calls []service.DeepSeekResponsesCall) (map[service.DeepSeekResponsesCall]service.DeepSeekResponsesReplay, error) {
	result := make(map[service.DeepSeekResponsesCall]service.DeepSeekResponsesReplay)
	if scope == "" || len(calls) == 0 {
		return result, nil
	}
	refs := make([]string, 0, len(calls))
	requested := make(map[string]service.DeepSeekResponsesCall, len(calls))
	for _, call := range calls {
		if call.OutputType == "" || call.CallID == "" {
			continue
		}
		ref := deepSeekResponsesCallRef(call)
		if _, exists := requested[ref]; exists {
			continue
		}
		requested[ref] = call
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		return result, nil
	}
	encoded, err := json.Marshal(refs)
	if err != nil {
		return nil, err
	}
	raw, err := loadDeepSeekResponsesReplayScript.Run(ctx, c.rdb, deepSeekResponsesReplayKeys(scope), string(encoded)).Text()
	if err != nil {
		return nil, err
	}
	var decoded struct {
		Calls   map[string]string `json:"calls"`
		Batches map[string]string `json:"batches"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return nil, err
	}
	replays := make(map[string]service.DeepSeekResponsesReplay, len(decoded.Batches))
	for batch, reasoning := range decoded.Batches {
		replay := service.DeepSeekResponsesReplay{BatchID: batch}
		if len(reasoning) <= service.DeepSeekResponsesReplayMaxReasoningBytes && json.Valid([]byte(reasoning)) {
			replay.Reasoning = json.RawMessage(reasoning)
		}
		replays[batch] = replay
	}
	for ref, call := range requested {
		replay, exists := replays[decoded.Calls[ref]]
		if !exists {
			continue
		}
		result[call] = replay
	}
	return result, nil
}

func (c *gatewayCache) StoreDeepSeekResponsesReplay(ctx context.Context, scope string, batchID string, calls []service.DeepSeekResponsesCall, reasoning json.RawMessage) error {
	if scope == "" || batchID == "" || len(calls) == 0 {
		return nil
	}
	refs := make([]string, 0, min(len(calls), service.DeepSeekResponsesReplayMaxCalls))
	seen := make(map[service.DeepSeekResponsesCall]struct{}, cap(refs))
	// Only the final 256 distinct calls can survive this write's eviction.
	for i := len(calls) - 1; i >= 0 && len(refs) < service.DeepSeekResponsesReplayMaxCalls; i-- {
		call := calls[i]
		if call.OutputType == "" || call.CallID == "" {
			continue
		}
		if _, exists := seen[call]; exists {
			continue
		}
		seen[call] = struct{}{}
		refs = append(refs, deepSeekResponsesCallRef(call))
	}
	if len(refs) == 0 {
		return nil
	}
	for i, j := 0, len(refs)-1; i < j; i, j = i+1, j-1 {
		refs[i], refs[j] = refs[j], refs[i]
	}
	if len(reasoning) > service.DeepSeekResponsesReplayMaxReasoningBytes {
		reasoning = nil
	}
	if len(reasoning) > 0 && !json.Valid(reasoning) {
		return errors.New("invalid DeepSeek Responses replay reasoning")
	}
	encoded, err := json.Marshal(refs)
	if err != nil {
		return err
	}
	return storeDeepSeekResponsesReplayScript.Run(ctx, c.rdb, deepSeekResponsesReplayKeys(scope),
		service.DeepSeekResponsesReplayTTL.Milliseconds(), service.DeepSeekResponsesReplayMaxCalls,
		batchID, string(reasoning), string(encoded)).Err()
}
