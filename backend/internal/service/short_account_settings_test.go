package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIShortTermSettingsValidation(t *testing.T) {
	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	require.False(t, account.IsOpenAIShortTermEnabled())
	require.Nil(t, account.ShortTermExpectedExpiry())
	for _, patch := range []map[string]any{
		{OpenAIShortTermEnabledExtraKey: "true"},
		{OpenAIShortTermEnabledExtraKey: nil},
		{OpenAIExpectedExpiresAtExtraKey: 123},
		{OpenAIExpectedExpiresAtExtraKey: "2026-11-30T10:00"},
		{OpenAIExpectedExpiresAtExtraKey: ""},
	} {
		require.Error(t, ValidateOpenAIShortTermSettings(account, patch))
	}
	parent := int64(1)
	for _, target := range []*Account{
		{Platform: PlatformOpenAI, Type: AccountTypeAPIKey},
		{Platform: PlatformOpenAI, Type: AccountTypeSetupToken},
		{Platform: PlatformGemini, Type: AccountTypeOAuth},
		{Platform: PlatformOpenAI, Type: AccountTypeOAuth, ParentAccountID: &parent},
	} {
		require.NoError(t, ValidateOpenAIShortTermSettings(target, nil))
		require.Error(t, ValidateOpenAIShortTermSettings(target, map[string]any{OpenAIShortTermEnabledExtraKey: false}))
	}
	patch := map[string]any{OpenAIShortTermEnabledExtraKey: true, OpenAIExpectedExpiresAtExtraKey: "2026-11-30T10:00:00+08:00"}
	require.NoError(t, ValidateOpenAIShortTermSettings(account, patch))
	require.Equal(t, "2026-11-30T02:00:00Z", patch[OpenAIExpectedExpiresAtExtraKey])
	account.Extra = patch
	require.Equal(t, time.Date(2026, 11, 30, 2, 0, 0, 0, time.UTC), *account.ShortTermExpectedExpiry())
	account.Extra[OpenAIShortTermEnabledExtraKey] = false
	require.Nil(t, account.ShortTermExpectedExpiry())
	require.NoError(t, ValidateOpenAIShortTermSettings(account, map[string]any{OpenAIShortTermEnabledExtraKey: true, OpenAIExpectedExpiresAtExtraKey: nil}))
}

func TestOpenAIShortTermSettingsPreserveAdminIntentAndScheduling(t *testing.T) {
	current := &Account{ID: 7, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Status: StatusActive, Schedulable: true, Extra: map[string]any{
		OpenAIShortTermEnabledExtraKey: true, OpenAIExpectedExpiresAtExtraKey: "2000-01-01T00:00:00Z",
	}}
	require.True(t, current.IsSchedulable(), "expected expiry is advisory")
	target := *current
	target.Extra = map[string]any{OpenAIShortTermEnabledExtraKey: false}
	require.NoError(t, PreserveAccountConfiguration(current, &target, AccountConfigurationIntent{}))
	require.True(t, target.IsOpenAIShortTermEnabled())
	require.Equal(t, current.ShortTermExpectedExpiry(), target.ShortTermExpectedExpiry())
	ctx := withAccountConfigurationIntent(context.Background(), []int64{7}, map[string]any{OpenAIShortTermEnabledExtraKey: false}, nil)
	require.Empty(t, AccountConfigurationIntentFromContext(ctx, 8).Extra)
	require.NoError(t, PreserveAccountConfiguration(current, &target, AccountConfigurationIntentFromContext(ctx, 7)))
	require.False(t, target.IsOpenAIShortTermEnabled())
	require.Equal(t, current.Extra[OpenAIExpectedExpiresAtExtraKey], target.Extra[OpenAIExpectedExpiresAtExtraKey])
	require.True(t, current.IsOpenAIShortTermEnabled(), "snapshot preservation must not mutate current account")
	require.NoError(t, PreserveAccountConfiguration(current, &target, AccountConfigurationIntent{Extra: map[string]any{OpenAIExpectedExpiresAtExtraKey: nil}}))
	require.Nil(t, target.ShortTermExpectedExpiry())
}

func TestOpenAIShortTermSettingsJSONAndCloneRoundTrip(t *testing.T) {
	extra := map[string]any{OpenAIShortTermEnabledExtraKey: true, OpenAIExpectedExpiresAtExtraKey: "2026-11-30T10:00:00Z"}
	cloned, err := duplicateAccountExtra(extra)
	require.NoError(t, err)
	data, err := json.Marshal(cloned)
	require.NoError(t, err)
	var imported map[string]any
	require.NoError(t, json.Unmarshal(data, &imported))
	account, err := buildAccountForCreate(&CreateAccountInput{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, imported)
	require.NoError(t, err)
	require.True(t, account.IsOpenAIShortTermEnabled())
	require.Equal(t, extra[OpenAIExpectedExpiresAtExtraKey], account.Extra[OpenAIExpectedExpiresAtExtraKey])
}
