package dto

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestDeepSeekToolUsagePublicMetadata(t *testing.T) {
	row := &service.UsageLog{DeepSeekToolUsage: &service.DeepSeekToolUsage{
		CallID: "internal-call", Operation: "search", Count: 1, PricePer1K: 5, RateMultiplier: 0.5,
	}}
	public := UsageLogFromService(row)
	require.Equal(t, &DeepSeekToolUsage{Operation: "search", Count: 1, PricePer1K: 5, RateMultiplier: 0.5}, public.DeepSeekToolUsage)
	encoded, err := json.Marshal(public)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "internal-call")
	require.NotContains(t, string(encoded), "call_id")
	require.Nil(t, UsageLogFromService(&service.UsageLog{}).DeepSeekToolUsage)
}
