package repository

import (
	"context"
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

func TestDeepSeekAlphaReferenceCacheIsolationAndTTL(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := NewDeepSeekAlphaReferenceCache(client)
	scope := service.DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3, SessionID: "session{untrusted}"}
	ref := service.DeepSeekAlphaReference{ID: "turn-test", URL: "https://example.com", Title: "Title", Links: []string{"https://example.com/next"}}
	require.NoError(t, store.Put(context.Background(), scope, []service.DeepSeekAlphaReference{ref}))
	actual, err := store.Get(context.Background(), scope, ref.ID)
	require.NoError(t, err)
	require.Equal(t, ref, *actual)
	scopes := []service.DeepSeekAlphaScope{
		{UserID: 2, APIKeyID: 2, GroupID: 3, SessionID: scope.SessionID},
		{UserID: 1, APIKeyID: 3, GroupID: 3, SessionID: scope.SessionID},
		{UserID: 1, APIKeyID: 2, GroupID: 4, SessionID: scope.SessionID},
		{UserID: 1, APIKeyID: 2, GroupID: 3, SessionID: "another"},
	}
	for _, other := range scopes {
		_, err = store.Get(context.Background(), other, ref.ID)
		require.ErrorIs(t, err, service.ErrDeepSeekAlphaReferenceNotFound)
	}
	server.FastForward(service.DeepSeekAlphaReferenceTTL)
	_, err = store.Get(context.Background(), scope, ref.ID)
	require.ErrorIs(t, err, service.ErrDeepSeekAlphaReferenceNotFound)
}

func TestDeepSeekAlphaReferenceCacheConcurrentCapAndPerEntryExpiry(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := NewDeepSeekAlphaReferenceCache(client)
	scope := service.DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3, SessionID: "session"}
	var workers sync.WaitGroup
	for batch := range 20 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			refs := make([]service.DeepSeekAlphaReference, 16)
			for index := range refs {
				refs[index] = service.DeepSeekAlphaReference{ID: fmt.Sprintf("ref-%d-%d", batch, index), URL: "https://example.com"}
			}
			if err := store.Put(context.Background(), scope, refs); err != nil {
				t.Error(err)
			}
		}()
	}
	workers.Wait()
	keys := deepSeekAlphaReferenceKeys(scope)
	require.EqualValues(t, 256, client.HLen(context.Background(), keys[0]).Val())
	require.EqualValues(t, 256, client.ZCard(context.Background(), keys[1]).Val())
	expired := service.DeepSeekAlphaReference{ID: "expired", URL: "https://example.com"}
	require.NoError(t, store.Put(context.Background(), scope, []service.DeepSeekAlphaReference{expired}))
	require.NoError(t, client.ZAdd(context.Background(), keys[1], redis.Z{Score: float64(time.Now().Add(-time.Second).UnixMilli()), Member: "expired"}).Err())
	_, err := store.Get(context.Background(), scope, "expired")
	require.ErrorIs(t, err, service.ErrDeepSeekAlphaReferenceNotFound)
	require.False(t, client.HExists(context.Background(), keys[0], "expired").Val())
	require.Positive(t, client.HLen(context.Background(), keys[0]).Val())
}

func TestDeepSeekAlphaReferenceCacheRejectsOversizeBeforeWriting(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store := NewDeepSeekAlphaReferenceCache(client)
	scope := service.DeepSeekAlphaScope{UserID: 1, APIKeyID: 2, GroupID: 3, SessionID: "s"}
	ref := service.DeepSeekAlphaReference{ID: "huge", URL: "https://example.com", Title: strings.Repeat("x", service.DeepSeekAlphaMaxReferenceBytes)}
	require.Error(t, store.Put(context.Background(), scope, []service.DeepSeekAlphaReference{ref}))
	ref.Title = ""
	ref.Links = make([]string, 257)
	require.Error(t, store.Put(context.Background(), scope, []service.DeepSeekAlphaReference{ref}))
	require.Empty(t, server.Keys())
}
