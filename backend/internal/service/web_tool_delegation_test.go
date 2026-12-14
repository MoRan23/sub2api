package service

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/webdelegate"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestWebToolDelegationConfig(t *testing.T) {
	a := &Account{}
	got, err := a.WebToolConfig()
	require.NoError(t, err)
	require.False(t, got.Enabled)
	for _, tc := range []struct {
		data string
		bad  bool
	}{
		{`{"enabled":true}`, false},
		{`{"enabled":true,"provider":"openai","openai_model":"   "}`, true},
		{`{"enabled":true,"provider":"unknown"}`, true},
		{`{"enabled":true,"target_group_id":-1}`, true},
		{`{"enabled":true,"max_rounds":0}`, true},
		{`{"enabled":true,"max_rounds":11}`, true},
		{`{"enabled":true,"max_rounds":1.2}`, true},
		{`{"enabled":true,"provider":"openai","openai_model":" m ","allow_model_fallback":false,"target_group_id":99,"max_rounds":8}`, false},
	} {
		require.NoError(t, json.Unmarshal([]byte(`{"web_tool_delegation":`+tc.data+`}`), &a.Extra))
		cfg, err := a.WebToolConfig()
		if tc.bad {
			require.Error(t, err, tc.data)
			continue
		}
		require.NoError(t, err)
		require.True(t, cfg.Enabled)
		if cfg.Provider == "auto" {
			require.Equal(t, 5, cfg.MaxRounds)
			require.True(t, cfg.AllowModelFallback)
			require.Zero(t, cfg.TargetGroupID)
			continue
		}
		require.Equal(t, 8, cfg.MaxRounds)
		require.Equal(t, "m", cfg.OpenAIModel)
		require.Equal(t, int64(99), cfg.TargetGroupID)
		require.False(t, cfg.AllowModelFallback)
	}
}

func TestWebToolDelegationTargetValidation(t *testing.T) {
	group := &Group{ID: 33, Platform: PlatformOpenAI, Status: StatusActive}
	groups := &engineCurrentPricingGroupRepo{group: group}
	admin := adminServiceImpl{groupRepo: groups}
	a := &Account{}
	validate := func(config string) error {
		a.Extra = nil
		require.NoError(t, json.Unmarshal([]byte(`{"web_tool_delegation":`+config+`}`), &a.Extra))
		return admin.validateWebToolDelegation(t.Context(), a)
	}
	require.NoError(t, validate(`{"enabled":false,"target_group_id":33}`))
	require.NoError(t, validate(`{"enabled":true}`))
	require.Empty(t, groups.ids)
	require.Error(t, validate(`{"enabled":true,"target_group_id":33}`))
	require.Error(t, validate(`{"enabled":true,"target_group_id":33,"provider":"deepseek"}`))
	require.NoError(t, validate(`{"enabled":true,"target_group_id":33,"openai_model":"gpt-5"}`))
	group.Platform = PlatformComposite
	require.NoError(t, validate(`{"enabled":true,"target_group_id":33,"provider":"deepseek"}`))
	group.Status = StatusDisabled
	require.Error(t, validate(`{"enabled":true,"target_group_id":33}`))
	groups.group, groups.err = nil, ErrGroupNotFound
	require.Error(t, validate(`{"enabled":true,"target_group_id":33}`))
}

func TestWebToolTargetPriceSourceWalletAndIdempotency(t *testing.T) {
	for _, mode := range []string{"alpha", "hosted", "deepseek"} {
		for _, subscription := range []bool{false, true} {
			svc, input, repo, ordinary := grokSafetyBillingFixture(t)
			source := input.APIKey.Group
			source.Platform = PlatformDeepseek
			source.RateMultiplier = 19
			source.ModelPricing = nil
			if subscription {
				source.SubscriptionType = SubscriptionTypeSubscription
				input.Subscription = &UserSubscription{ID: 77, GroupID: source.ID}
			}
			search, inputPrice, outputPrice, dsPrice := 0.05, 0.0002, 0.0005, 20.0
			target := &Group{ID: 31, Name: "search only", Platform: PlatformOpenAI, WebSearchPricePerCall: &search, DeepSeekSearchPricePer1K: &dsPrice,
				ModelPricing: []ChannelModelPricing{{Models: []string{"web-model"}, BillingMode: BillingModeToken, InputPrice: &inputPrice, OutputPrice: &outputPrice}}}
			pricing := &WebToolPricing{Group: target, Multiplier: 0.5, At: time.Now()}
			input.Account.Platform = PlatformOpenAI
			detail := &WebToolDelegation{ParentID: "parent", Operation: "search", Round: 1, Mode: mode, Calls: 1}
			input.Result = &OpenAIForwardResult{Model: "web-model", RequestID: "web_search:delegate:1", WebToolDelegation: detail}
			want := 0.025
			switch mode {
			case "hosted":
				detail.Calls = 2
				input.Result.Usage = OpenAIUsage{InputTokens: 1000, OutputTokens: 200}
				want = 0.2
			case "deepseek":
				input.Account.Platform = PlatformDeepseek
				target.Platform = PlatformDeepseek
				input.Result.DeepSeekToolUsage = &DeepSeekToolUsage{CallID: "09c13a49-e026-427f-98d4-a87905a52106", Operation: "search", Count: 1, PricePer1K: dsPrice, RateMultiplier: pricing.Multiplier}
				input.Result.RequestID = input.Result.DeepSeekToolUsage.RequestID()
				want = 0.01
			}
			ctx := context.WithValue(context.Background(), ctxkey.ClientRequestID, "parent-request")
			for i := 0; i < 2; i++ {
				require.NoError(t, svc.RecordWebToolUsage(ctx, *input, pricing), mode)
			}
			require.Len(t, repo.logs, 1, mode)
			require.Zero(t, ordinary.calls)
			row, cmd := repo.logs[0], repo.commands[0]
			require.Same(t, source, input.APIKey.Group)
			require.Equal(t, source.ID, *row.GroupID)
			require.Equal(t, target.ID, row.WebToolDelegation.TargetGroupID)
			require.Equal(t, input.Result.RequestID, cmd.RequestID)
			require.InDelta(t, want, row.ActualCost, 1e-10, mode)
			require.InDelta(t, want, detail.TokenCost+detail.ToolCost, 1e-10, mode)
			require.InDelta(t, want*2, row.TotalCost, 1e-10, mode)
			require.InDelta(t, want*6, cmd.AccountQuotaCost, 1e-10, mode)
			require.InDelta(t, want, cmd.APIKeyQuotaCost, 1e-10)
			require.InDelta(t, want, cmd.APIKeyRateLimitCost, 1e-10)
			if subscription {
				require.Zero(t, cmd.BalanceCost)
				require.InDelta(t, want, cmd.SubscriptionCost, 1e-10)
				require.Equal(t, int64(77), *cmd.SubscriptionID)
				require.Zero(t, cmd.PlatformQuotaCost)
				continue
			}
			require.Zero(t, cmd.SubscriptionCost)
			require.InDelta(t, want, cmd.BalanceCost, 1e-10)
			require.Equal(t, target.Platform, cmd.Platform)
			require.InDelta(t, want, cmd.PlatformQuotaCost, 1e-10)
		}
	}
}

func TestWebToolMixedKeysBindSessionAndAccount(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	group, other := int64(41), int64(42)
	key := &APIKey{ID: 1, UserID: 2, GroupID: &group}
	account := &Account{ID: 3}
	req := webdelegate.Prepare(webdelegate.Responses, []byte(`{"model":"m","tools":[{"type":"web_search"}],"input":"question"}`))
	keys := func() []string {
		return webToolReplayKeys(c, key, account, req, []string{"same-external"}, "same-response")
	}
	c.Request.Header.Set("Session-Id", "one")
	base := keys()
	require.Len(t, base, 1)
	c.Request.Header.Set("Session-Id", "two")
	require.NotEqual(t, base, keys())
	c.Request.Header.Set("Session-Id", "one")
	require.Equal(t, base, keys())
	account.ID++
	require.NotEqual(t, base, keys())
	account.ID--
	key.ID++
	require.NotEqual(t, base, keys())
	key.ID--
	key.GroupID = &other
	require.NotEqual(t, base, keys())
	key.GroupID = &group
	req.Protocol = webdelegate.Chat
	require.NotEqual(t, base, keys())
	req.Protocol = webdelegate.Responses
	require.Equal(t, base, keys())
}
