//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestMergeV0232PlaceholderToolsPreserveDeepSeekHistory(t *testing.T) {
	const input = `[` + deepSeekForwardReasoning + `,` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"done"}]`
	body := []byte(`{"model":"deepseek-flash","store":false,"tools":[{"type":"None"},{"type":"function","name":"first"}],"tool_choice":"none","input":` + input + `}`)
	out, changed, err := normalizeOpenAIResponsesCompatibilityBodyWithOptions(body, structuredInputRetryTestAccount(), openAIResponsesCompatibilityOptions{
		PreserveDeepSeekHTTPHistory: true,
	})
	require.NoError(t, err)
	require.True(t, changed)
	require.Equal(t, input, gjson.GetBytes(out, "input").Raw)
	require.Equal(t, `[{"type":"function","name":"first"}]`, gjson.GetBytes(out, "tools").Raw)
	require.Equal(t, "none", gjson.GetBytes(out, "tool_choice").String())
}

func TestMergeV0232OpusFastHonorsChannelPrice(t *testing.T) {
	const model = "claude-opus-5-6"
	svc := newTestBillingService()
	groupID := int64(8907)
	card := ChannelModelPricing{
		Platform: PlatformOpenAI, Models: []string{model},
		InputPrice: pricingMultiplier(3e-6), FastMultiplier: pricingMultiplier(1.25),
	}
	resolver := NewModelPricingResolver(newChannelServiceWithPricings(groupID, []ChannelModelPricing{card}), svc)
	tokens := UsageTokens{InputTokens: 1000}
	cost, err := svc.CalculateCostUnified(CostInput{
		Ctx: t.Context(), Model: model, GroupID: &groupID,
		Tokens: tokens, RateMultiplier: 1, ServiceTier: "fast", Resolver: resolver,
	})
	require.NoError(t, err)
	require.InDelta(t, 0.00375, cost.InputCost, 1e-12)
	fallback, err := svc.CalculateCostWithServiceTier(model, tokens, 1, "fast")
	require.NoError(t, err)
	require.InDelta(t, 0.008, fallback.InputCost, 1e-12)
}
