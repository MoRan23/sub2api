//go:build unit

package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

type deepSeekCyberAccounts struct {
	AccountRepository
	accounts []Account
}

func (r *deepSeekCyberAccounts) ListByGroup(context.Context, int64) ([]Account, error) {
	return r.accounts, nil
}

func TestAdminDeepSeekCyberCatalogEligibilityAndUpdate(t *testing.T) {
	ctx := context.Background()
	for _, platform := range []string{PlatformDeepseek, PlatformOpenAI, PlatformAnthropic, PlatformComposite} {
		t.Run(platform, func(t *testing.T) {
			group := &Group{ID: 1, Name: "cyber", Platform: platform}
			repo := &groupRepoStubForAdmin{getByID: group}
			accounts := &deepSeekCyberAccounts{}
			invalidator := &authCacheInvalidatorStub{}
			svc := &adminServiceImpl{groupRepo: repo, accountRepo: accounts, authCacheInvalidator: invalidator}
			enabled := true
			_, err := svc.UpdateGroup(ctx, 1, &UpdateGroupInput{DeepSeekCyberCatalogOverride: &enabled})
			require.Error(t, err)
			require.False(t, group.DeepSeekCyberCatalogOverride)
			accountPlatform := platform
			if platform == PlatformComposite {
				accountPlatform = PlatformOpenAI
			}
			accounts.accounts = []Account{{ID: 7, Platform: accountPlatform, Type: AccountTypeAPIKey, Status: StatusError, Schedulable: false}}
			require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"deepseek-flash-cyber":"deepseek-flash-cyber"}}`), &accounts.accounts[0].Credentials))
			got, err := svc.GetGroup(ctx, 1)
			require.NoError(t, err)
			require.NotNil(t, got.DeepSeekCyberCatalogEligible)
			require.True(t, *got.DeepSeekCyberCatalogEligible)
			got, err = svc.UpdateGroup(ctx, 1, &UpdateGroupInput{DeepSeekCyberCatalogOverride: &enabled})
			require.NoError(t, err)
			require.True(t, got.DeepSeekCyberCatalogOverride)
			require.True(t, cloneGroupForDuplicate(got, "").DeepSeekCyberCatalogOverride)
			require.Equal(t, []int64{1}, invalidator.groupIDs)
			accounts.accounts = nil
			got, err = svc.UpdateGroup(ctx, 1, &UpdateGroupInput{Name: "renamed"})
			require.NoError(t, err)
			require.True(t, got.DeepSeekCyberCatalogOverride)
			enabled = false
			got, err = svc.UpdateGroup(ctx, 1, &UpdateGroupInput{DeepSeekCyberCatalogOverride: &enabled})
			require.NoError(t, err)
			require.False(t, got.DeepSeekCyberCatalogOverride)
		})
	}
}

func TestAdminDeepSeekCyberCatalogCreateAndPlatformLimits(t *testing.T) {
	svc := &adminServiceImpl{groupRepo: &groupRepoStubForAdmin{}}
	_, err := svc.CreateGroup(context.Background(), &CreateGroupInput{Name: "new", Platform: PlatformOpenAI, RateMultiplier: 1, DeepSeekCyberCatalogOverride: true})
	require.Error(t, err)
	group, err := svc.CreateGroup(context.Background(), &CreateGroupInput{Name: "new", Platform: PlatformOpenAI, RateMultiplier: 1})
	require.NoError(t, err)
	require.False(t, group.DeepSeekCyberCatalogOverride)
	anthropicAccount := deepSeekCyberCatalogAccount(t, PlatformAnthropic, `{"deepseek-flash-cyber":"deepseek-flash-cyber"}`)
	require.True(t, deepSeekCyberCatalogAccountEligible(&anthropicAccount, &Group{Platform: PlatformComposite}))
	require.False(t, deepSeekCyberCatalogAccountEligible(&anthropicAccount, &Group{Platform: PlatformOpenAI}))
	require.False(t, deepSeekCyberCatalogAccountEligible(&anthropicAccount, &Group{Platform: PlatformAnthropic, RequireOAuthOnly: true}))
	unsupportedAccount := deepSeekCyberCatalogAccount(t, PlatformGemini, `{"deepseek-flash-cyber":"deepseek-flash-cyber"}`)
	require.False(t, deepSeekCyberCatalogAccountEligible(&unsupportedAccount, &Group{Platform: PlatformComposite}))
	ordinaryAccount := deepSeekCyberCatalogAccount(t, PlatformAnthropic, `{"claude-sonnet-4-5":"claude-sonnet-4-5"}`)
	require.False(t, deepSeekCyberCatalogAccountEligible(&ordinaryAccount, &Group{Platform: PlatformAnthropic}))
	require.False(t, deepSeekCyberCatalogAccountEligible(&Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, &Group{Platform: PlatformOpenAI}))
}
