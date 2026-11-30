package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

type deepSeekAlphaReferenceCache struct{ rdb *redis.Client }

func NewDeepSeekAlphaReferenceCache(rdb *redis.Client) service.DeepSeekAlphaReferenceStore {
	return &deepSeekAlphaReferenceCache{rdb: rdb}
}

func deepSeekAlphaReferenceKeys(scope service.DeepSeekAlphaScope) []string {
	// The session ID is untrusted and may contain Redis cluster hash-tag syntax.
	digest := sha256.Sum256([]byte(scope.SessionID))
	tag := fmt.Sprintf("{%d:%d:%d:%s}", scope.UserID, scope.APIKeyID, scope.GroupID, hex.EncodeToString(digest[:]))
	return []string{"deepseek:alpha:refs:" + tag, "deepseek:alpha:expiry:" + tag}
}

var deepSeekAlphaPutReferences = redis.NewScript(`
local now = tonumber(ARGV[1])
local expired = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', now)
if #expired > 0 then
 redis.call('HDEL', KEYS[1], unpack(expired))
 redis.call('ZREM', KEYS[2], unpack(expired))
end
for i = 4, #ARGV, 2 do
 redis.call('HSET', KEYS[1], ARGV[i], ARGV[i + 1])
 redis.call('ZADD', KEYS[2], now + tonumber(ARGV[2]), ARGV[i])
end
local excess = redis.call('ZCARD', KEYS[2]) - tonumber(ARGV[3])
if excess > 0 then
 local evicted = redis.call('ZRANGE', KEYS[2], 0, excess - 1)
 redis.call('HDEL', KEYS[1], unpack(evicted))
 redis.call('ZREM', KEYS[2], unpack(evicted))
end
redis.call('PEXPIRE', KEYS[1], ARGV[2])
redis.call('PEXPIRE', KEYS[2], ARGV[2])
return 1
`)

var deepSeekAlphaGetReference = redis.NewScript(`
local expiry = redis.call('ZSCORE', KEYS[2], ARGV[1])
if not expiry then return false end
if tonumber(expiry) <= tonumber(ARGV[2]) then
 redis.call('HDEL', KEYS[1], ARGV[1])
 redis.call('ZREM', KEYS[2], ARGV[1])
 return false
end
return redis.call('HGET', KEYS[1], ARGV[1])
`)

func (c *deepSeekAlphaReferenceCache) Get(ctx context.Context, scope service.DeepSeekAlphaScope, id string) (*service.DeepSeekAlphaReference, error) {
	value, err := deepSeekAlphaGetReference.Run(ctx, c.rdb, deepSeekAlphaReferenceKeys(scope), id, time.Now().UnixMilli()).Text()
	if errors.Is(err, redis.Nil) {
		return nil, service.ErrDeepSeekAlphaReferenceNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read search reference: %w", err)
	}
	var reference service.DeepSeekAlphaReference
	if err := json.Unmarshal([]byte(value), &reference); err != nil {
		return nil, fmt.Errorf("decode search reference: %w", err)
	}
	return &reference, nil
}

func (c *deepSeekAlphaReferenceCache) Put(ctx context.Context, scope service.DeepSeekAlphaScope, references []service.DeepSeekAlphaReference) error {
	if len(references) == 0 {
		return nil
	}
	if len(references) > service.DeepSeekAlphaMaxReferences {
		return errors.New("too many search references")
	}
	// Use the client's variadic argument representation only at the Redis boundary.
	arguments := make([]interface{}, 0, 3+2*len(references))
	arguments = append(arguments, time.Now().UnixMilli(), service.DeepSeekAlphaReferenceTTL.Milliseconds(), service.DeepSeekAlphaMaxReferences)
	for _, reference := range references {
		if len(reference.Links) > service.DeepSeekAlphaMaxLinks {
			return errors.New("too many search reference links")
		}
		value, err := json.Marshal(reference)
		if err != nil {
			return err
		}
		if len(value) > service.DeepSeekAlphaMaxReferenceBytes {
			return errors.New("search reference exceeds storage limit")
		}
		arguments = append(arguments, reference.ID, value)
	}
	return deepSeekAlphaPutReferences.Run(ctx, c.rdb, deepSeekAlphaReferenceKeys(scope), arguments...).Err()
}
