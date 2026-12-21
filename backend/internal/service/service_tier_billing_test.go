package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveBillingServiceTier(t *testing.T) {
	tests := []struct {
		name          string
		requested     string
		observed      string
		requestedCost *CostBreakdown
		observedCost  *CostBreakdown
		billing       string
		downgraded    bool
	}{
		{name: "openai priority served as cheaper default", requested: "priority", observed: "default", requestedCost: serviceTierTestCost(2), observedCost: serviceTierTestCost(1), billing: "default", downgraded: true},
		{name: "anthropic fast served as cheaper standard", requested: "fast", observed: "standard", requestedCost: serviceTierTestCost(2), observedCost: serviceTierTestCost(1), billing: "standard", downgraded: true},
		{name: "ultrafast served as cheaper priority", requested: "ultrafast", observed: "priority", requestedCost: serviceTierTestCost(3), observedCost: serviceTierTestCost(2), billing: "priority", downgraded: true},
		{name: "ultrafast served as cheaper default", requested: "ultrafast", observed: "default", requestedCost: serviceTierTestCost(3), observedCost: serviceTierTestCost(1), billing: "default", downgraded: true},
		{name: "ultrafast honoured", requested: "ultrafast", observed: "ultrafast", billing: "ultrafast"},
		{name: "ultrafast missing declaration", requested: "ultrafast", billing: "ultrafast"},
		{name: "response cannot raise cost with ultrafast", requested: "priority", observed: "ultrafast", requestedCost: serviceTierTestCost(2), observedCost: serviceTierTestCost(3), billing: "priority"},
		{name: "priority honoured", requested: "priority", observed: "priority", billing: "priority"},
		{name: "no declaration keeps request", requested: "priority", observed: "", billing: "priority"},
		{name: "no request no declaration", requested: "", observed: "", billing: ""},
		{name: "cheaper flex for untiered request", observed: "flex", requestedCost: serviceTierTestCost(1), observedCost: serviceTierTestCost(0.5), billing: "flex", downgraded: true},
		{name: "equal default keeps untiered request", observed: "default", requestedCost: serviceTierTestCost(1), observedCost: serviceTierTestCost(1), billing: ""},
		{name: "expensive flex keeps untiered request", observed: "flex", requestedCost: serviceTierTestCost(1), observedCost: serviceTierTestCost(2), billing: ""},
		{name: "priority response never raises untiered request", requested: "", observed: "priority", billing: ""},
		{name: "higher-cost priority response never raises default request", requested: "default", observed: "priority", requestedCost: serviceTierTestCost(1), observedCost: serviceTierTestCost(2), billing: "default"},
		{name: "higher-cost priority response never raises flex request", requested: "flex", observed: "priority", requestedCost: serviceTierTestCost(0.5), observedCost: serviceTierTestCost(2), billing: "flex"},
		{name: "higher-cost default never raises flex", requested: "flex", observed: "default", requestedCost: serviceTierTestCost(0.5), observedCost: serviceTierTestCost(1), billing: "flex"},
		{name: "equal-cost observed alias is safe to adopt", requested: "default", observed: "standard", requestedCost: serviceTierTestCost(1), observedCost: serviceTierTestCost(1), billing: "standard"},
		{name: "default echoed for untiered request", requested: "", observed: "default", billing: ""},
		{name: "unknown response tier ignored", requested: "priority", observed: "turbo", requestedCost: serviceTierTestCost(2), observedCost: serviceTierTestCost(1), billing: "priority"},
		{name: "missing pricing evidence keeps request", requested: "priority", observed: "default", billing: "priority"},
		{name: "case and whitespace normalised", requested: " Priority ", observed: "DEFAULT", requestedCost: serviceTierTestCost(2), observedCost: serviceTierTestCost(1), billing: "default", downgraded: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolveBillingServiceTierWithCosts(tt.requested, tt.observed, tt.requestedCost, tt.observedCost)
			require.Equal(t, tt.billing, got.Billing)
			require.Equal(t, tt.downgraded, got.Downgraded)
		})
	}
}

func serviceTierTestCost(total float64) *CostBreakdown {
	return &CostBreakdown{TotalCost: total, ActualCost: total}
}

func TestResolveBillingServiceTierUsesResolvedCustomMultipliers(t *testing.T) {
	tokens := UsageTokens{InputTokens: 100, OutputTokens: 50, CacheReadTokens: 25}
	fastMultiplier := 0.4
	flexMultiplier := 3.0
	pricing := &ModelPricing{
		InputPricePerToken:     1,
		OutputPricePerToken:    2,
		CacheReadPricePerToken: 0.5,
		FastMultiplier:         &fastMultiplier,
		FlexMultiplier:         &flexMultiplier,
	}
	billing := &BillingService{}
	priorityCost := billing.computeTokenBreakdown(pricing, tokens, 1, "priority", false)
	flexCost := billing.computeTokenBreakdown(pricing, tokens, 1, "flex", false)

	t.Run("observed priority is adopted when custom fast is cheaper than requested flex", func(t *testing.T) {
		got := ResolveBillingServiceTierWithCosts("flex", "priority", flexCost, priorityCost)
		require.Equal(t, "priority", got.Billing)
		require.True(t, got.Downgraded)
	})

	t.Run("observed flex is rejected when custom flex is more expensive than requested priority", func(t *testing.T) {
		got := ResolveBillingServiceTierWithCosts("priority", "flex", priorityCost, flexCost)
		require.Equal(t, "priority", got.Billing)
		require.False(t, got.Downgraded)
	})

	t.Run("mixed tool turns compare actual channel prices independently", func(t *testing.T) {
		result := &OpenAIForwardResult{TurnUsages: []OpenAIUsage{
			{InputTokens: 100, RequestedServiceTier: "flex", ObservedServiceTier: "priority", HasTurnServiceTier: true},
			{OutputTokens: 50, RequestedServiceTier: "priority", ObservedServiceTier: "flex", HasTurnServiceTier: true},
		}}
		last := resolveOpenAITurnUsageServiceTiers(&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, result,
			func(usage UsageTokens, tier string) *CostBreakdown {
				return billing.computeTokenBreakdown(pricing, usage, 1, tier, false)
			})
		require.Equal(t, "priority", last.Billing)
		for _, turn := range result.TurnUsages {
			require.True(t, turn.HasBillingServiceTier)
			require.Equal(t, "priority", turn.BillingServiceTier)
		}
	})
}

func TestApplyServiceTierBillingResolutionOnlyRewritesDowngrades(t *testing.T) {
	t.Run("codex exception only covers OpenAI default", func(t *testing.T) {
		require.True(t, codexOAuthResponseTierIsNonAuthoritative("default"))
		require.False(t, codexOAuthResponseTierIsNonAuthoritative("standard"))
		require.False(t, codexOAuthResponseTierIsNonAuthoritative("flex"))
	})

	t.Run("openai downgrade rewrites tier", func(t *testing.T) {
		requested := "priority"
		result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: "default"}
		resolution := ApplyOpenAIServiceTierBillingResolution(
			&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey},
			result,
			serviceTierTestCost(2),
			serviceTierTestCost(1),
		)
		require.True(t, resolution.Downgraded)
		require.NotNil(t, result.ServiceTier)
		require.Equal(t, "default", *result.ServiceTier)
	})

	t.Run("openai honoured tier keeps pointer", func(t *testing.T) {
		requested := "priority"
		result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: "priority"}
		require.False(t, ApplyOpenAIServiceTierBillingResolution(&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, result).Downgraded)
		require.Same(t, &requested, result.ServiceTier)
	})

	t.Run("openai untiered request stays nil", func(t *testing.T) {
		result := &OpenAIForwardResult{UpstreamResponseServiceTier: "priority"}
		require.False(t, ApplyOpenAIServiceTierBillingResolution(&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, result).Downgraded)
		require.Nil(t, result.ServiceTier)
	})

	t.Run("openai default request is never raised", func(t *testing.T) {
		requested := "default"
		result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: "priority"}
		require.False(t, ApplyOpenAIServiceTierBillingResolution(&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, result, serviceTierTestCost(1), serviceTierTestCost(2)).Downgraded)
		require.Same(t, &requested, result.ServiceTier)
	})

	t.Run("openai flex request is never raised", func(t *testing.T) {
		requested := "flex"
		result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: "priority"}
		require.False(t, ApplyOpenAIServiceTierBillingResolution(&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, result, serviceTierTestCost(1), serviceTierTestCost(2)).Downgraded)
		require.Same(t, &requested, result.ServiceTier)
	})

	for _, accountType := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
		t.Run("codex "+accountType+" keeps outbound priority despite default echo", func(t *testing.T) {
			requested := "priority"
			result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: "default"}
			resolution := ApplyOpenAIServiceTierBillingResolution(
				&Account{Platform: PlatformOpenAI, Type: accountType},
				result,
				serviceTierTestCost(2),
				serviceTierTestCost(1),
			)
			require.False(t, resolution.Downgraded)
			require.Equal(t, "priority", resolution.Requested)
			require.Equal(t, "default", resolution.Observed)
			require.Equal(t, "priority", resolution.Billing)
			require.Same(t, &requested, result.ServiceTier)
		})

		t.Run("codex "+accountType+" still accepts an explicit flex downgrade", func(t *testing.T) {
			requested := "priority"
			result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: "flex"}
			resolution := ApplyOpenAIServiceTierBillingResolution(
				&Account{Platform: PlatformOpenAI, Type: accountType},
				result,
				serviceTierTestCost(2),
				serviceTierTestCost(1),
			)
			require.True(t, resolution.Downgraded)
			require.Equal(t, "flex", resolution.Billing)
			require.Equal(t, "flex", *result.ServiceTier)
		})

		t.Run("codex "+accountType+" response never promotes an untiered request", func(t *testing.T) {
			result := &OpenAIForwardResult{UpstreamResponseServiceTier: "priority"}
			resolution := ApplyOpenAIServiceTierBillingResolution(
				&Account{Platform: PlatformOpenAI, Type: accountType},
				result,
			)
			require.False(t, resolution.Downgraded)
			require.Empty(t, resolution.Billing)
			require.Nil(t, result.ServiceTier)
		})
	}

	t.Run("non-openai oauth still uses the generic response contract", func(t *testing.T) {
		requested := "priority"
		result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: "default"}
		resolution := ApplyOpenAIServiceTierBillingResolution(
			&Account{Platform: PlatformGrok, Type: AccountTypeOAuth},
			result,
			serviceTierTestCost(2),
			serviceTierTestCost(1),
		)
		require.True(t, resolution.Downgraded)
		require.Equal(t, "default", resolution.Billing)
		require.Equal(t, "default", *result.ServiceTier)
	})

	t.Run("relay switched to official endpoint honors default", func(t *testing.T) {
		account := &Account{
			Platform:    PlatformOpenAI,
			Type:        AccountTypeAPIKey,
			Credentials: map[string]any{"base_url": "https://relay.example/v1"},
			Extra:       map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: true},
		}
		require.Equal(t, "priority", ResolveOpenAIServiceTierBillingWithCosts(account, "priority", "default", serviceTierTestCost(2), serviceTierTestCost(1)).Billing)
		for _, baseURL := range []string{"", "https://api.openai.com", "https://API.OPENAI.COM.:443/v1", "not a url", "ftp://relay.example"} {
			account.Credentials["base_url"] = baseURL
			resolution := ResolveOpenAIServiceTierBillingWithCosts(account, "priority", "default", serviceTierTestCost(2), serviceTierTestCost(1))
			require.True(t, resolution.Downgraded, baseURL)
			require.Equal(t, "default", resolution.Billing, baseURL)
		}
	})

	t.Run("openai apikey opt-in keeps outbound priority and ultrafast despite default echo", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			requested string
			observed  string
		}{
			{name: "priority", requested: "priority", observed: "default"},
			{name: "fast", requested: "fast", observed: "default"},
			{name: "ultrafast", requested: "ultrafast", observed: "default"},
			{name: "uppercase and whitespace default", requested: "priority", observed: " DEFAULT "},
		} {
			t.Run(tc.name, func(t *testing.T) {
				requested := tc.requested
				result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: tc.observed}
				account := &Account{
					Platform:    PlatformOpenAI,
					Type:        AccountTypeAPIKey,
					Credentials: map[string]any{"base_url": "https://relay.example/v1"},
					Extra:       map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: true},
				}
				resolution := ApplyOpenAIServiceTierBillingResolution(account, result, serviceTierTestCost(2), serviceTierTestCost(1))
				require.False(t, resolution.Downgraded)
				require.Equal(t, tc.requested, resolution.Requested)
				require.Equal(t, "default", resolution.Observed)
				require.Equal(t, tc.requested, resolution.Billing)
				require.Same(t, &requested, result.ServiceTier)
			})
		}
	})

	t.Run("openai apikey opt-in still accepts explicit cheaper downgrades", func(t *testing.T) {
		cases := []struct {
			name      string
			requested string
			observed  string
			want      string
		}{
			{name: "priority to flex", requested: "priority", observed: "flex", want: "flex"},
			{name: "ultrafast to priority", requested: "ultrafast", observed: "priority", want: "priority"},
			{name: "ultrafast to flex", requested: "ultrafast", observed: "flex", want: "flex"},
			{name: "priority to standard", requested: "priority", observed: "standard", want: "standard"},
		}
		account := &Account{
			Platform:    PlatformOpenAI,
			Type:        AccountTypeAPIKey,
			Credentials: map[string]any{"base_url": "https://relay.example/v1"},
			Extra:       map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				requested := tc.requested
				result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: tc.observed}
				resolution := ApplyOpenAIServiceTierBillingResolution(account, result, serviceTierTestCost(2), serviceTierTestCost(1))
				require.True(t, resolution.Downgraded)
				require.Equal(t, tc.want, resolution.Billing)
				require.Equal(t, tc.want, *result.ServiceTier)
			})
		}
	})

	t.Run("openai apikey opt-in never promotes untiered or flex requests", func(t *testing.T) {
		account := &Account{
			Platform:    PlatformOpenAI,
			Type:        AccountTypeAPIKey,
			Credentials: map[string]any{"base_url": "https://relay.example/v1"},
			Extra:       map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: true},
		}
		untiered := &OpenAIForwardResult{UpstreamResponseServiceTier: "priority"}
		res := ApplyOpenAIServiceTierBillingResolution(account, untiered, serviceTierTestCost(1), serviceTierTestCost(2))
		require.False(t, res.Downgraded)
		require.Empty(t, res.Billing)
		require.Nil(t, untiered.ServiceTier)

		flex := "flex"
		flexResult := &OpenAIForwardResult{ServiceTier: &flex, UpstreamResponseServiceTier: "default"}
		flexRes := ApplyOpenAIServiceTierBillingResolution(account, flexResult, serviceTierTestCost(1), serviceTierTestCost(2))
		require.False(t, flexRes.Downgraded)
		require.Equal(t, "flex", flexRes.Billing)
		require.Same(t, &flex, flexResult.ServiceTier)
	})

	t.Run("openai apikey disabled or malformed opt-in still downgrades default echo", func(t *testing.T) {
		for _, extra := range []map[string]any{
			nil,
			{},
			{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: false},
			{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: "true"},
		} {
			requested := "ultrafast"
			result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: "default"}
			resolution := ApplyOpenAIServiceTierBillingResolution(
				&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://relay.example/v1"}, Extra: extra},
				result,
				serviceTierTestCost(2),
				serviceTierTestCost(1),
			)
			require.True(t, resolution.Downgraded)
			require.Equal(t, "default", resolution.Billing)
			require.Equal(t, "default", *result.ServiceTier)
		}
	})

	t.Run("non-openai apikey ignores openai default-downgrade flag", func(t *testing.T) {
		requested := "priority"
		result := &OpenAIForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: "default"}
		resolution := ApplyOpenAIServiceTierBillingResolution(
			&Account{
				Platform: PlatformGrok,
				Type:     AccountTypeAPIKey,
				Extra:    map[string]any{OpenAIIgnoreDefaultServiceTierDowngradeExtraKey: true},
			},
			result,
			serviceTierTestCost(2),
			serviceTierTestCost(1),
		)
		require.True(t, resolution.Downgraded)
		require.Equal(t, "default", resolution.Billing)
		require.Equal(t, "default", *result.ServiceTier)
	})

	t.Run("anthropic standard speed rewrites fast", func(t *testing.T) {
		requested := "fast"
		result := &ForwardResult{ServiceTier: &requested, UpstreamResponseServiceTier: "standard"}
		require.True(t, ApplyForwardServiceTierBillingResolution(result, serviceTierTestCost(2), serviceTierTestCost(1)).Downgraded)
		require.Equal(t, "standard", *result.ServiceTier)
	})

	t.Run("nil results are ignored", func(t *testing.T) {
		require.False(t, ApplyOpenAIServiceTierBillingResolution(nil, nil).Downgraded)
		require.False(t, ApplyForwardServiceTierBillingResolution(nil).Downgraded)
	})
}
