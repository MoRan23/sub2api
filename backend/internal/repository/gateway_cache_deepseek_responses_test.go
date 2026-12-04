package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func newDeepSeekResponsesReplayTestClient(t *testing.T, server *miniredis.Miniredis) (*redis.Client, service.DeepSeekResponsesReplayCache) {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache, ok := NewGatewayCache(client).(service.DeepSeekResponsesReplayCache)
	require.True(t, ok)
	return client, cache
}

func TestGatewayCacheDeepSeekResponsesReplaySharedClients(t *testing.T) {
	server := miniredis.RunT(t)
	client, writer := newDeepSeekResponsesReplayTestClient(t, server)
	_, reader := newDeepSeekResponsesReplayTestClient(t, server)
	ctx := context.Background()
	first := service.DeepSeekResponsesCall{OutputType: "function_call_output", CallID: "call-1"}
	second := service.DeepSeekResponsesCall{OutputType: "custom_tool_call_output", CallID: "call-1"}
	reasoning := json.RawMessage(`[{"type":"reasoning","id":"r-1","encrypted_content":"test"}]`)
	require.NoError(t, writer.StoreDeepSeekResponsesReplay(ctx, "scope-a", "batch-1", []service.DeepSeekResponsesCall{first, first, second}, reasoning))

	got, err := reader.LoadDeepSeekResponsesReplay(ctx, "scope-a", []service.DeepSeekResponsesCall{second, first, first})
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, service.DeepSeekResponsesReplay{BatchID: "batch-1", Reasoning: reasoning}, got[first])
	require.Equal(t, got[first], got[second])
	keys := deepSeekResponsesReplayKeys("scope-a")
	require.EqualValues(t, 2, client.HLen(ctx, keys[0]).Val())
	require.EqualValues(t, 2, client.ZCard(ctx, keys[1]).Val())
	require.EqualValues(t, 1, client.HLen(ctx, keys[3]).Val(), "a batch snapshot must be stored once")

	require.NoError(t, writer.StoreDeepSeekResponsesReplay(ctx, "scope-a", "batch-1", []service.DeepSeekResponsesCall{first}, nil))
	got, err = reader.LoadDeepSeekResponsesReplay(ctx, "scope-a", []service.DeepSeekResponsesCall{first})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, reasoning, got[first].Reasoning, "batch-only refresh preserves an existing snapshot")
}

func TestGatewayCacheDeepSeekResponsesReplayIsolation(t *testing.T) {
	server := miniredis.RunT(t)
	client, cache := newDeepSeekResponsesReplayTestClient(t, server)
	ctx := context.Background()
	calls := []service.DeepSeekResponsesCall{
		{OutputType: "a", CallID: "bc"},
		{OutputType: "ab", CallID: "c"},
		{OutputType: "a\x00b", CallID: "c"},
		{OutputType: "a", CallID: "b\x00c"},
	}
	for i, call := range calls {
		require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope-a", fmt.Sprintf("batch-%d", i), []service.DeepSeekResponsesCall{call}, nil))
	}
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope-b", "other-batch", calls[:1], json.RawMessage(`[{"scope":"b"}]`)))
	got, err := cache.LoadDeepSeekResponsesReplay(ctx, "scope-a", calls)
	require.NoError(t, err)
	require.Len(t, got, len(calls))
	for i, call := range calls {
		require.Equal(t, fmt.Sprintf("batch-%d", i), got[call].BatchID)
		require.Empty(t, got[call].Reasoning)
	}
	missing, err := cache.LoadDeepSeekResponsesReplay(ctx, "scope-c", calls)
	require.NoError(t, err)
	require.Empty(t, missing)
	for _, key := range server.Keys() {
		require.True(t, strings.HasPrefix(key, deepSeekResponsesReplayPrefix))
		require.NotContains(t, key, "scope-a")
		require.NotContains(t, key, "scope-b")
	}

	// A read must not visit another reference's snapshot, even within its scope.
	keys := deepSeekResponsesReplayKeys("scope-a")
	require.NoError(t, client.HSet(ctx, keys[3], "batch-1", "broken-json").Err())
	got, err = cache.LoadDeepSeekResponsesReplay(ctx, "scope-a", calls[:1])
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "batch-0", got[calls[0]].BatchID)
}

func TestGatewayCacheDeepSeekResponsesReplayTTL(t *testing.T) {
	server := miniredis.RunT(t)
	server.SetTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	_, cache := newDeepSeekResponsesReplayTestClient(t, server)
	ctx := context.Background()
	oldCall := service.DeepSeekResponsesCall{OutputType: "function_call_output", CallID: "old"}
	newCall := service.DeepSeekResponsesCall{OutputType: "function_call_output", CallID: "new"}
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "old-batch", []service.DeepSeekResponsesCall{oldCall}, json.RawMessage(`[]`)))
	keys := deepSeekResponsesReplayKeys("scope")
	for _, key := range keys {
		require.Equal(t, service.DeepSeekResponsesReplayTTL, server.TTL(key))
	}

	server.FastForward(6 * 24 * time.Hour)
	server.SetTime(time.Date(2026, 1, 7, 0, 0, 0, 0, time.UTC))
	got, err := cache.LoadDeepSeekResponsesReplay(ctx, "scope", []service.DeepSeekResponsesCall{oldCall})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, 24*time.Hour, server.TTL(keys[0]), "reads do not renew TTL")
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "new-batch", []service.DeepSeekResponsesCall{newCall}, nil))
	for _, key := range keys {
		require.Equal(t, service.DeepSeekResponsesReplayTTL, server.TTL(key))
	}

	server.FastForward(2 * 24 * time.Hour)
	server.SetTime(time.Date(2026, 1, 9, 0, 0, 0, 0, time.UTC))
	got, err = cache.LoadDeepSeekResponsesReplay(ctx, "scope", []service.DeepSeekResponsesCall{oldCall, newCall})
	require.NoError(t, err)
	require.Len(t, got, 1, "scope refresh must not extend an old call's lifetime")
	require.Equal(t, "new-batch", got[newCall].BatchID)
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "new-batch", []service.DeepSeekResponsesCall{newCall}, nil))
	require.False(t, server.Exists(keys[3]), "expiry removes the final reference's snapshot on the next write")
	server.FastForward(service.DeepSeekResponsesReplayTTL)
	got, err = cache.LoadDeepSeekResponsesReplay(ctx, "scope", []service.DeepSeekResponsesCall{newCall})
	require.NoError(t, err)
	require.Empty(t, got)
	for _, key := range keys {
		require.False(t, server.Exists(key))
	}
}

func TestGatewayCacheDeepSeekResponsesReplayEviction(t *testing.T) {
	server := miniredis.RunT(t)
	client, cache := newDeepSeekResponsesReplayTestClient(t, server)
	ctx := context.Background()
	calls := make([]service.DeepSeekResponsesCall, service.DeepSeekResponsesReplayMaxCalls+1)
	for i := range calls {
		calls[i] = service.DeepSeekResponsesCall{OutputType: "function_call_output", CallID: fmt.Sprintf("call-%d", i)}
		require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", fmt.Sprintf("batch-%d", i), calls[i:i+1], json.RawMessage(`[]`)))
	}
	got, err := cache.LoadDeepSeekResponsesReplay(ctx, "scope", calls)
	require.NoError(t, err)
	require.Len(t, got, service.DeepSeekResponsesReplayMaxCalls)
	require.NotContains(t, got, calls[0])
	keys := deepSeekResponsesReplayKeys("scope")
	require.EqualValues(t, service.DeepSeekResponsesReplayMaxCalls, client.HLen(ctx, keys[0]).Val())
	require.EqualValues(t, service.DeepSeekResponsesReplayMaxCalls, client.ZCard(ctx, keys[1]).Val())
	require.EqualValues(t, service.DeepSeekResponsesReplayMaxCalls, client.ZCard(ctx, keys[2]).Val())
	require.EqualValues(t, service.DeepSeekResponsesReplayMaxCalls, client.HLen(ctx, keys[3]).Val())
	require.False(t, client.HExists(ctx, keys[3], "batch-0").Val())

	// Refreshing one call moves it after the retained calls without adding a slot.
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "batch-1", calls[1:2], nil))
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "batch-new", calls[:1], nil))
	got, err = cache.LoadDeepSeekResponsesReplay(ctx, "scope", calls[:3])
	require.NoError(t, err)
	require.Contains(t, got, calls[1])
	require.NotContains(t, got, calls[2])
	require.False(t, client.HExists(ctx, keys[3], "batch-2").Val())

	// A large single write retains the final 256 distinct references.
	batchCalls := append(append([]service.DeepSeekResponsesCall{}, calls...), calls[0], calls[0])
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "large-scope", "one-batch", batchCalls, json.RawMessage(`[]`)))
	got, err = cache.LoadDeepSeekResponsesReplay(ctx, "large-scope", calls)
	require.NoError(t, err)
	require.Len(t, got, service.DeepSeekResponsesReplayMaxCalls)
	require.Contains(t, got, calls[0])
	require.NotContains(t, got, calls[1])
	require.EqualValues(t, 1, client.HLen(ctx, deepSeekResponsesReplayKeys("large-scope")[3]).Val())
}

func TestGatewayCacheDeepSeekResponsesReplayOverwrite(t *testing.T) {
	server := miniredis.RunT(t)
	client, cache := newDeepSeekResponsesReplayTestClient(t, server)
	ctx := context.Background()
	calls := []service.DeepSeekResponsesCall{{OutputType: "function_call_output", CallID: "1"}, {OutputType: "function_call_output", CallID: "2"}}
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "original", calls, json.RawMessage(`[{"id":"original"}]`)))
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "replacement", calls[:1], nil))
	batches := deepSeekResponsesReplayKeys("scope")[3]
	require.True(t, client.HExists(ctx, batches, "original").Val())
	got, err := cache.LoadDeepSeekResponsesReplay(ctx, "scope", calls)
	require.NoError(t, err)
	require.Equal(t, "replacement", got[calls[0]].BatchID)
	require.Empty(t, got[calls[0]].Reasoning)
	require.Equal(t, "original", got[calls[1]].BatchID)
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "replacement", calls[1:], nil))
	require.False(t, server.Exists(batches), "the snapshot is removed only after its final reference is overwritten")
}

func TestGatewayCacheDeepSeekResponsesReplaySnapshotValidation(t *testing.T) {
	server := miniredis.RunT(t)
	client, cache := newDeepSeekResponsesReplayTestClient(t, server)
	ctx := context.Background()
	call := service.DeepSeekResponsesCall{OutputType: "function_call_output", CallID: "call"}
	calls := []service.DeepSeekResponsesCall{call}
	exact := json.RawMessage(`"` + strings.Repeat("r", service.DeepSeekResponsesReplayMaxReasoningBytes-2) + `"`)
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "exact", calls, exact))
	got, err := cache.LoadDeepSeekResponsesReplay(ctx, "scope", calls)
	require.NoError(t, err)
	require.Equal(t, exact, got[call].Reasoning)

	over := json.RawMessage(`"` + strings.Repeat("r", service.DeepSeekResponsesReplayMaxReasoningBytes-1) + `"`)
	require.NoError(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "large", calls, over))
	got, err = cache.LoadDeepSeekResponsesReplay(ctx, "scope", calls)
	require.NoError(t, err)
	require.Equal(t, "large", got[call].BatchID)
	require.Empty(t, got[call].Reasoning)
	batches := deepSeekResponsesReplayKeys("scope")[3]
	require.False(t, server.Exists(batches))
	require.Error(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "invalid", calls, json.RawMessage(`{`)))

	for _, malformed := range []string{"{", string(over)} {
		require.NoError(t, client.HSet(ctx, batches, "large", malformed).Err())
		got, err = cache.LoadDeepSeekResponsesReplay(ctx, "scope", calls)
		require.NoError(t, err)
		require.Equal(t, "large", got[call].BatchID)
		require.Empty(t, got[call].Reasoning)
	}
	require.NoError(t, client.Del(ctx, batches).Err())
	require.NoError(t, client.Set(ctx, batches, "wrong type", 0).Err())
	_, err = cache.LoadDeepSeekResponsesReplay(ctx, "scope", calls)
	require.Error(t, err)
	require.Error(t, cache.StoreDeepSeekResponsesReplay(ctx, "scope", "new", calls, nil))
	require.Equal(t, "large", client.HGet(ctx, deepSeekResponsesReplayKeys("scope")[0], deepSeekResponsesCallRef(call)).Val(), "type errors are detected before mutations")
}

func TestGatewayCacheDeepSeekResponsesReplayConcurrentAtomicity(t *testing.T) {
	server := miniredis.RunT(t)
	client, first := newDeepSeekResponsesReplayTestClient(t, server)
	_, second := newDeepSeekResponsesReplayTestClient(t, server)
	ctx := context.Background()
	caches := []service.DeepSeekResponsesReplayCache{first, second}
	shared := service.DeepSeekResponsesCall{OutputType: "function_call_output", CallID: "shared"}
	const writers = 8
	const rounds = 40
	errors := make(chan error, writers)
	var workers sync.WaitGroup
	for worker := range writers {
		workers.Go(func() {
			cache := caches[worker%len(caches)]
			for round := range rounds {
				batch := fmt.Sprintf("batch-%d-%d", worker, round)
				call := service.DeepSeekResponsesCall{OutputType: "function_call_output", CallID: batch}
				reasoning := json.RawMessage(fmt.Sprintf(`{"batch":%q}`, batch))
				if err := cache.StoreDeepSeekResponsesReplay(ctx, "scope", batch, []service.DeepSeekResponsesCall{shared, call}, reasoning); err != nil {
					errors <- err
					return
				}
				got, err := cache.LoadDeepSeekResponsesReplay(ctx, "scope", []service.DeepSeekResponsesCall{shared})
				if err != nil {
					errors <- err
					return
				}
				replay, exists := got[shared]
				if !exists || string(replay.Reasoning) != fmt.Sprintf(`{"batch":%q}`, replay.BatchID) {
					errors <- fmt.Errorf("mixed or missing replay: %+v", replay)
					return
				}
			}
		})
	}
	workers.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	keys := deepSeekResponsesReplayKeys("scope")
	refs, err := client.HGetAll(ctx, keys[0]).Result()
	require.NoError(t, err)
	require.Len(t, refs, service.DeepSeekResponsesReplayMaxCalls)
	require.EqualValues(t, len(refs), client.ZCard(ctx, keys[1]).Val())
	require.EqualValues(t, len(refs), client.ZCard(ctx, keys[2]).Val())
	live := make(map[string]struct{}, len(refs))
	for ref, batch := range refs {
		live[batch] = struct{}{}
		require.NoError(t, client.ZScore(ctx, keys[1], ref).Err())
		require.NoError(t, client.ZScore(ctx, keys[2], ref).Err())
		require.Equal(t, fmt.Sprintf(`{"batch":%q}`, batch), client.HGet(ctx, keys[3], batch).Val())
	}
	require.EqualValues(t, len(live), client.HLen(ctx, keys[3]).Val(), "all orphan snapshots are removed")
	for _, key := range keys {
		require.Equal(t, service.DeepSeekResponsesReplayTTL, server.TTL(key))
	}
}
