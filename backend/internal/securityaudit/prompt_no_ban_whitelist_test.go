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
	require.Empty(t, current.NoBanUserIDs)
	request := UpdateConfigRequest{Strategy: "priority", WorkerCount: 1, QueueCapacity: 10, Scanners: []string{"pii"}, AllGroups: true}
	ids := []int64{2, 1, 1}
	request.NoBanUserIDs = &ids
	next, err := manager.buildNextStorage(current, request, 1)
	require.NoError(t, err)
	want := []int64{1, 2}
	require.Equal(t, want, next.NoBanUserIDs)
	raw, err := json.Marshal(next)
	require.NoError(t, err)
	stored, err := ParseStorageConfig(string(raw))
	require.NoError(t, err)
	require.Equal(t, want, stored.NoBanUserIDs)
	require.Contains(t, changeSummary(stored), `"no_ban_user_count":2`)
	active, err := ActiveFromStorage(stored, true, prefixEncryptor{})
	require.NoError(t, err)
	public := PublicFromStorage(stored, true, nil)
	public.NoBanUserIDs[0] = 999
	clone := cloneActiveConfig(active)
	clone.NoBanUserIDs[0] = 999
	storageClone := cloneStorageConfig(stored)
	storageClone.NoBanUserIDs[0] = 999
	require.Equal(t, want, stored.NoBanUserIDs)
	require.Equal(t, want, active.NoBanUserIDs)
	for _, payload := range []string{`{}`, `{"no_ban_user_ids":null}`} {
		request.NoBanUserIDs = nil
		require.NoError(t, json.Unmarshal([]byte(payload), &request))
		preserved, err := manager.buildNextStorage(stored, request, 1)
		require.NoError(t, err)
		require.Equal(t, want, preserved.NoBanUserIDs)
	}
	require.NoError(t, json.Unmarshal([]byte(`{"no_ban_user_ids":[]}`), &request))
	cleared, err := manager.buildNextStorage(stored, request, 1)
	require.NoError(t, err)
	require.Empty(t, cleared.NoBanUserIDs)
	publicJSON, err := json.Marshal(PublicFromStorage(cleared, true, nil))
	require.NoError(t, err)
	require.Contains(t, string(publicJSON), `"no_ban_user_ids":[]`)
	require.NotContains(t, string(publicJSON), "no_ban_whitelist_keys")
}

func TestNoBanWhitelistMigratesOnlyWhenUserListAbsent(t *testing.T) {
	const legacy = `"no_ban_whitelist_keys":[{"user_id":42,"api_key_id":11},{"user_id":42,"api_key_id":12},{"user_id":9,"api_key_id":2}]`
	cfg, err := ParseStorageConfig(`{` + legacy + `}`)
	require.NoError(t, err)
	require.Equal(t, []int64{9, 42}, cfg.NoBanUserIDs)
	for _, list := range []string{`[]`, `null`} {
		cfg, err = ParseStorageConfig(`{` + legacy + `,"no_ban_user_ids":` + list + `}`)
		require.NoError(t, err)
		require.Empty(t, cfg.NoBanUserIDs)
	}
	_, err = ParseStorageConfig(`{"no_ban_whitelist_keys":[{"user_id":42,"api_key_id":0}]}`)
	require.Error(t, err)
}

func TestNoBanWhitelistRejectsInvalidIDsAndTooManyUsers(t *testing.T) {
	for _, ids := range [][]int64{{0}, {-1}, {1, 0}} {
		err := validateUpdateConfigRequest(UpdateConfigRequest{NoBanUserIDs: &ids})
		require.Equal(t, "prompt_audit_invalid_no_ban_user", infraerrors.Reason(err))
		cfg := DefaultStorageConfig()
		cfg.NoBanUserIDs = ids
		raw, err := json.Marshal(cfg)
		require.NoError(t, err)
		_, err = ParseStorageConfig(string(raw))
		require.Error(t, err)
	}
	tooMany := make([]int64, MaxNoBanUsers+1)
	require.Equal(t, "prompt_audit_too_many_no_ban_users", infraerrors.Reason(validateUpdateConfigRequest(UpdateConfigRequest{NoBanUserIDs: &tooMany})))
	for _, raw := range []string{`{"no_ban_user_ids":["1"]}`, `{"no_ban_user_ids":[1.5]}`} {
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
		{"listed user", 42, 11, true},
		{"same user new key", 42, 12, true},
		{"different owner", 43, 11, false},
		{"no user", 0, 11, false},
		{"no key", 42, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, text := range []string{"jailbreak-secret", "orchid prune"} {
				cfg := enforcementServiceConfig(t)
				cfg.NoBanUserIDs = []int64{42}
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
	cfg.NoBanUserIDs = []int64{42}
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
	config.cfg.KeywordWhitelistKeys = []KeywordWhitelistKey{{UserID: 42, APIKeyID: 11}}
	decision, err = svc.CheckKeyword(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, DecisionAllow, decision.Kind)
	require.Len(t, probe.inputs, 1, "existing bypass whitelist still skips local enforcement")
}

func TestNoBanWhitelistRecordFailureKeepsExistingClientMessage(t *testing.T) {
	cfg := enforcementServiceConfig(t)
	cfg.NoBanUserIDs = []int64{42}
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
