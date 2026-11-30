package securityaudit

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestNoBanWhitelistConfigRoundTripAndPartialUpdate(t *testing.T) {
	manager := &ConfigManager{encryptor: prefixEncryptor{}}
	current, err := ParseStorageConfig(`{}`)
	require.NoError(t, err)
	require.Empty(t, current.NoBanWhitelistKeys)
	request := UpdateConfigRequest{Strategy: "priority", WorkerCount: 1, QueueCapacity: 10, Scanners: []string{"pii"}, AllGroups: true}
	pairs := []KeywordWhitelistKey{{UserID: 2, APIKeyID: 22}, {UserID: 1, APIKeyID: 11}, {UserID: 1, APIKeyID: 11}}
	request.NoBanWhitelistKeys = &pairs
	next, err := manager.buildNextStorage(current, request, 1)
	require.NoError(t, err)
	want := []KeywordWhitelistKey{{UserID: 1, APIKeyID: 11}, {UserID: 2, APIKeyID: 22}}
	require.Equal(t, want, next.NoBanWhitelistKeys)
	raw, err := json.Marshal(next)
	require.NoError(t, err)
	stored, err := ParseStorageConfig(string(raw))
	require.NoError(t, err)
	require.Equal(t, want, stored.NoBanWhitelistKeys)
	require.Contains(t, changeSummary(stored), `"no_ban_whitelist_key_count":2`)
	active, err := ActiveFromStorage(stored, true, prefixEncryptor{})
	require.NoError(t, err)
	public := PublicFromStorage(stored, true, nil)
	public.NoBanWhitelistKeys[0].UserID = 999
	clone := cloneActiveConfig(active)
	clone.NoBanWhitelistKeys[0].APIKeyID = 999
	storageClone := cloneStorageConfig(stored)
	storageClone.NoBanWhitelistKeys[0].UserID = 999
	require.Equal(t, want, stored.NoBanWhitelistKeys)
	require.Equal(t, want, active.NoBanWhitelistKeys)
	for _, payload := range []string{`{}`, `{"no_ban_whitelist_keys":null}`} {
		request.NoBanWhitelistKeys = nil
		require.NoError(t, json.Unmarshal([]byte(payload), &request))
		preserved, err := manager.buildNextStorage(stored, request, 1)
		require.NoError(t, err)
		require.Equal(t, want, preserved.NoBanWhitelistKeys)
	}
	require.NoError(t, json.Unmarshal([]byte(`{"no_ban_whitelist_keys":[]}`), &request))
	cleared, err := manager.buildNextStorage(stored, request, 1)
	require.NoError(t, err)
	require.Empty(t, cleared.NoBanWhitelistKeys)
	publicJSON, err := json.Marshal(PublicFromStorage(cleared, true, nil))
	require.NoError(t, err)
	require.Contains(t, string(publicJSON), `"no_ban_whitelist_keys":[]`)
}

func TestNoBanWhitelistRejectsInvalidIDsAndTooManyKeys(t *testing.T) {
	for _, pairs := range [][]KeywordWhitelistKey{
		{{UserID: 0, APIKeyID: 1}}, {{UserID: 1, APIKeyID: 0}},
		{{UserID: -1, APIKeyID: 1}}, {{UserID: 1, APIKeyID: -1}},
	} {
		err := validateUpdateConfigRequest(UpdateConfigRequest{NoBanWhitelistKeys: &pairs})
		require.Equal(t, "prompt_audit_invalid_keyword_whitelist_key", infraerrors.Reason(err))
		cfg := DefaultStorageConfig()
		cfg.NoBanWhitelistKeys = pairs
		raw, err := json.Marshal(cfg)
		require.NoError(t, err)
		_, err = ParseStorageConfig(string(raw))
		require.Error(t, err)
	}
	tooMany := make([]KeywordWhitelistKey, MaxKeywordWhitelistKeys+1)
	require.Equal(t, "prompt_audit_too_many_keyword_whitelist_keys", infraerrors.Reason(validateUpdateConfigRequest(UpdateConfigRequest{NoBanWhitelistKeys: &tooMany})))
	for _, raw := range []string{`{"no_ban_whitelist_keys":[{"user_id":"1","api_key_id":2}]}`, `{"no_ban_whitelist_keys":[{"user_id":1,"api_key_id":1.5}]}`} {
		var req UpdateConfigRequest
		require.Error(t, json.Unmarshal([]byte(raw), &req))
	}
}

func TestNoBanWhitelistStillBlocksAndPreservesEnforcement(t *testing.T) {
	for _, tc := range []struct {
		name        string
		user, key   int64
		whitelisted bool
	}{
		{"exact pair", 42, 11, true},
		{"same user other key", 42, 12, false},
		{"different owner", 43, 11, false},
		{"no user", 0, 11, false},
		{"no key", 42, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, text := range []string{"jailbreak-secret", "orchid prune"} {
				cfg := enforcementServiceConfig(t)
				cfg.NoBanWhitelistKeys = []KeywordWhitelistKey{{UserID: 42, APIKeyID: 11}}
				probe := &enforcementStoreProbe{outcome: &EnforcementOutcome{Recorded: true, Counted: true, ViolationCount: 12, WindowHours: 24}}
				svc := &PromptService{config: &fakeConfigStore{cfg: cfg, active: true}}
				svc.SetEnforcementDependencies(probe, nil)
				body, err := json.Marshal(map[string]string{"input": text})
				require.NoError(t, err)
				decision := NewCoordinator(nil, svc).Check(context.Background(), Request{
					UserID: tc.user, APIKeyID: tc.key, EnforcementID: "turn", Protocol: "responses", Body: body,
				})
				require.Equal(t, http.StatusForbidden, decision.HTTPStatus)
				require.Len(t, probe.inputs, 1)
				require.Equal(t, tc.whitelisted, probe.inputs[0].Policy.NoBanWhitelisted)
				require.True(t, probe.inputs[0].Policy.AutoBanEnabled)
				require.True(t, probe.inputs[0].Policy.EmailOnHit)
				require.Equal(t, 5, probe.inputs[0].Policy.EmailMergeMinutes)
				require.Contains(t, decision.ClientMessage, "24 小时已记录 12 次")
				raw, err := json.Marshal(decision)
				require.NoError(t, err)
				require.NotContains(t, string(raw), "noBanWhitelisted")
				require.NotContains(t, string(raw), "no_ban_whitelisted")
			}
		})
	}
}

func TestNoBanWhitelistRespectsEmailSettingAndBypassPrecedence(t *testing.T) {
	cfg := enforcementServiceConfig(t)
	cfg.NoBanWhitelistKeys = []KeywordWhitelistKey{{UserID: 42, APIKeyID: 11}}
	cfg.WarningEmailEnabled = false
	probe := &enforcementStoreProbe{}
	config := &fakeConfigStore{cfg: cfg, active: true}
	svc := &PromptService{config: config}
	svc.SetEnforcementDependencies(probe, nil)
	req := Request{UserID: 42, APIKeyID: 11, EnforcementID: "turn", Protocol: "responses", Body: []byte(`{"input":"jailbreak-secret"}`)}
	decision, err := svc.CheckKeyword(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, DecisionBlock, decision.Kind)
	require.Len(t, probe.inputs, 1)
	require.False(t, probe.inputs[0].Policy.EmailOnHit)
	require.True(t, probe.inputs[0].Policy.NoBanWhitelisted)
	config.cfg.KeywordWhitelistKeys = cfg.NoBanWhitelistKeys
	decision, err = svc.CheckKeyword(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, DecisionAllow, decision.Kind)
	require.Len(t, probe.inputs, 1, "existing bypass whitelist still skips local enforcement")
}

func TestNoBanWhitelistRecordFailureKeepsExistingClientMessage(t *testing.T) {
	cfg := enforcementServiceConfig(t)
	cfg.NoBanWhitelistKeys = []KeywordWhitelistKey{{UserID: 42, APIKeyID: 11}}
	probe := &enforcementStoreProbe{err: errors.New("database unavailable")}
	svc := &PromptService{config: &fakeConfigStore{cfg: cfg, active: true}}
	svc.SetEnforcementDependencies(probe, nil)
	decision := NewCoordinator(nil, svc).Check(context.Background(), Request{
		UserID: 42, APIKeyID: 11, EnforcementID: "turn", Protocol: "responses", Body: []byte(`{"input":"jailbreak-secret"}`),
	})
	require.Equal(t, http.StatusForbidden, decision.HTTPStatus)
	require.Contains(t, decision.ClientMessage, "记录次数暂不可用")
	require.Contains(t, decision.ClientMessage, "否则将封号")
	require.Nil(t, decision.Prompt.Enforcement)
}
