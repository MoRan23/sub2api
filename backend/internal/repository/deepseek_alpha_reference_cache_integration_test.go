//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestDeepSeekAlphaReferenceCacheRealRedis(t *testing.T) {
	ctx := context.Background()
	rdb := testRedis(t)
	store := NewDeepSeekAlphaReferenceCache(rdb)
	scope := service.DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3, SessionID: "session{untrusted}"}
	adapter := service.NewDeepSeekAlphaAdapter(store)
	response, err := adapter.Execute(ctx, scope, []byte(`{"id":"session{untrusted}","model":"deepseek-flash-cyber","commands":{"open":[{"ref_id":"https://example.com/page"}]}}`), func(_ context.Context, operation string, _ []byte) ([]byte, error) {
		if operation != "fetch" {
			return nil, fmt.Errorf("unexpected operation: %s", operation)
		}
		return []byte(`{"content":"private-page-body-sentinel\n[Next](https://example.com/next)"}`), nil
	})
	require.NoError(t, err)
	require.Len(t, response.Results, 1)
	require.Contains(t, response.Output, "private-page-body-sentinel")
	refID := response.Results[0].RefID
	keys := deepSeekAlphaReferenceKeys(scope)
	value, err := rdb.HGet(ctx, keys[0], refID).Result()
	require.NoError(t, err)
	require.NotContains(t, value, "private-page-body-sentinel")
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(value), &fields))
	require.Len(t, fields, 4)
	for _, field := range []string{"id", "url", "title", "links"} {
		require.Contains(t, fields, field)
	}
	reference, err := store.Get(ctx, scope, refID)
	require.NoError(t, err)
	require.Equal(t, "https://example.com/page", reference.URL)
	require.Equal(t, []string{"https://example.com/next"}, reference.Links)
	for _, key := range keys {
		ttl, err := rdb.PTTL(ctx, key).Result()
		require.NoError(t, err)
		assertTTLWithin(t, ttl, service.DeepSeekAlphaReferenceTTL-time.Minute, service.DeepSeekAlphaReferenceTTL)
	}
	for _, other := range []service.DeepSeekAlphaScope{
		{UserID: 2, APIKeyID: 2, GroupID: 3, SessionID: scope.SessionID},
		{UserID: 1, APIKeyID: 3, GroupID: 3, SessionID: scope.SessionID},
		{UserID: 1, APIKeyID: 2, GroupID: 4, SessionID: scope.SessionID},
		{UserID: 1, APIKeyID: 2, GroupID: 3, SessionID: "different"},
	} {
		_, err := store.Get(ctx, other, refID)
		require.ErrorIs(t, err, service.ErrDeepSeekAlphaReferenceNotFound)
	}

	live := service.DeepSeekAlphaReference{ID: "still-live", URL: "https://example.com/live", Title: "Live"}
	require.NoError(t, store.Put(ctx, scope, []service.DeepSeekAlphaReference{live}))
	require.NoError(t, rdb.ZAdd(ctx, keys[1], redis.Z{Score: float64(time.Now().Add(-time.Second).UnixMilli()), Member: refID}).Err())
	_, err = store.Get(ctx, scope, refID)
	require.ErrorIs(t, err, service.ErrDeepSeekAlphaReferenceNotFound)
	require.ErrorIs(t, rdb.HGet(ctx, keys[0], refID).Err(), redis.Nil)
	stillLive, err := store.Get(ctx, scope, live.ID)
	require.NoError(t, err)
	require.Equal(t, live, *stillLive)

	parallelScope := scope
	parallelScope.SessionID = "parallel"
	var workers sync.WaitGroup
	failures := make(chan error, 20)
	for batch := range 20 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			refs := make([]service.DeepSeekAlphaReference, 16)
			for index := range refs {
				refs[index] = service.DeepSeekAlphaReference{ID: fmt.Sprintf("ref-%d-%d", batch, index), URL: "https://example.com"}
			}
			failures <- store.Put(ctx, parallelScope, refs)
		}()
	}
	workers.Wait()
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	parallelKeys := deepSeekAlphaReferenceKeys(parallelScope)
	stored, err := rdb.HGetAll(ctx, parallelKeys[0]).Result()
	require.NoError(t, err)
	require.Len(t, stored, service.DeepSeekAlphaMaxReferences)
	count, err := rdb.ZCard(ctx, parallelKeys[1]).Result()
	require.NoError(t, err)
	require.EqualValues(t, service.DeepSeekAlphaMaxReferences, count)
	for id := range stored {
		got, err := store.Get(ctx, parallelScope, id)
		require.NoError(t, err)
		require.Equal(t, id, got.ID)
	}
}
