package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
)

func TestWebToolReplaySharedAndExpired(t *testing.T) {
	server := miniredis.RunT(t)
	client, _ := newDeepSeekResponsesReplayTestClient(t, server)
	other, _ := newDeepSeekResponsesReplayTestClient(t, server)
	a := NewGatewayCache(client).(service.WebToolReplayCache)
	b := NewGatewayCache(other).(service.WebToolReplayCache)
	ctx := context.Background()
	require.NoError(t, a.SaveWebToolBatch(ctx, []string{"a1", "a2"}, []byte("first")))
	require.NoError(t, b.SaveWebToolBatch(ctx, []string{"b1"}, []byte("other")))
	require.NoError(t, b.SaveWebToolBatch(ctx, []string{"a1"}, []byte("late retry")))
	for id, want := range map[string]string{"a1": "first", "a2": "first", "b1": "other", "unknown": ""} {
		data, err := b.LoadWebToolBatch(ctx, []string{"missing", id})
		require.NoError(t, err)
		require.Equal(t, want, string(data))
	}
	server.FastForward(31 * time.Minute)
	data, err := a.LoadWebToolBatch(ctx, []string{"a1", "a2"})
	require.NoError(t, err)
	require.Empty(t, data)
}

func TestWebToolAtomicEvidence(t *testing.T) {
	id := "web_search:delegate:server"
	cmd := &service.UsageBillingCommand{RequestID: id, BalanceCost: 0.20, APIKeyQuotaCost: 0.20}
	evidence := &service.WebToolDelegation{ParentID: "p", TargetGroupID: 31, Mode: "hosted", Operation: "search", Provider: service.PlatformOpenAI, UnitPrice: 0.05, Calls: 2, ToolCost: 0.05, TokenCost: 0.15}
	row := &service.UsageLog{RequestID: id, TotalCost: 0.4, ActualCost: 0.2, InputTokens: 1, WebToolDelegation: evidence}
	require.NoError(t, validateAtomicUsageEvidence(cmd, row))
	cmd.SubscriptionCost = 0.2
	require.Error(t, validateAtomicUsageEvidence(cmd, row))
	cmd.SubscriptionCost = 0
	evidence.TokenCost = 0.3
	require.Error(t, validateAtomicUsageEvidence(cmd, row))
	evidence.Mode = "alpha"
	require.Error(t, validateAtomicUsageEvidence(cmd, row))
}
