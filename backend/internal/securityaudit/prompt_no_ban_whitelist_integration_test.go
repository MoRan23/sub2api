package securityaudit

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestNoBanWhitelistMigrateSaveAndReload(t *testing.T) {
	db := openPromptAuditIntegrationDB(t)
	ctx := context.Background()
	_, err := db.ExecContext(ctx, `
		INSERT INTO users(id, email, deleted_at) VALUES
			(1,'one@example.test',NULL), (2,'two@example.test',NULL), (3,'deleted@example.test',NOW());
	`)
	require.NoError(t, err)
	settings := postgresPromptAuditSettingRepository{db: db}
	require.NoError(t, settings.Set(ctx, SettingKeyRiskControl, "true"))
	require.NoError(t, settings.Set(ctx, SettingKeyPromptAuditConfig, `{"config_version":1,"no_ban_whitelist_keys":[{"user_id":1,"api_key_id":11},{"user_id":1,"api_key_id":12}]}`))
	manager := NewConfigManager(db, settings, nil, promptAuditTestEncryptor(t), testTotpKeyConfig())
	require.NoError(t, manager.Reload(ctx))
	current, err := manager.Public()
	require.NoError(t, err)
	require.Equal(t, []int64{1}, current.NoBanUserIDs)
	req := promptAuditUpdateRequest(1, 1, "")
	req.KeywordBlockingEnabled = true
	req.BlockedKeywords = []string{"blocked"}
	ids := []int64{2, 1, 2}
	req.NoBanUserIDs = &ids
	saved, err := manager.Save(ctx, req, 1)
	require.NoError(t, err)
	require.Equal(t, int64(2), saved.ConfigVersion)
	require.Equal(t, []int64{1, 2}, saved.NoBanUserIDs, "users do not need an API key")
	raw, err := settings.GetValue(ctx, SettingKeyPromptAuditConfig)
	require.NoError(t, err)
	require.Contains(t, raw, `"no_ban_user_ids":[1,2]`)
	require.NotContains(t, raw, "no_ban_whitelist_keys")
	require.NotContains(t, raw, "@example.test")
	second := NewConfigManager(db, settings, nil, promptAuditTestEncryptor(t), testTotpKeyConfig())
	require.NoError(t, second.Reload(ctx))
	active, ok := second.Active()
	require.True(t, ok)
	require.True(t, active.NoBanWhitelistsUser(1))
	require.True(t, active.NoBanWhitelistsUser(2))
	require.False(t, active.NoBanWhitelistsUser(3))
	for _, tc := range []struct {
		name string
		id   int64
	}{
		{"missing user", 99},
		{"deleted user", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := req
			bad.ExpectedConfigVersion = 2
			items := []int64{1, tc.id}
			bad.NoBanUserIDs = &items
			_, err := manager.Save(ctx, bad, 1)
			require.Equal(t, "prompt_audit_invalid_no_ban_user", infraerrors.Reason(err))
			after, err := settings.GetValue(ctx, SettingKeyPromptAuditConfig)
			require.NoError(t, err)
			require.Equal(t, raw, after, "invalid user rolls back the entire config save")
		})
	}
	req.ExpectedConfigVersion = 2
	req.NoBanUserIDs = nil
	saved, err = manager.Save(ctx, req, 1)
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2}, saved.NoBanUserIDs)
	_, err = db.ExecContext(ctx, `UPDATE users SET deleted_at=NOW() WHERE id=2`)
	require.NoError(t, err)
	req.ExpectedConfigVersion = 3
	req.NoBanUserIDs = &saved.NoBanUserIDs
	saved, err = manager.Save(ctx, req, 1)
	require.NoError(t, err)
	require.Equal(t, []int64{1, 2}, saved.NoBanUserIDs, "an existing deleted user does not block unrelated edits")
	req.ExpectedConfigVersion = 4
	require.NoError(t, json.Unmarshal([]byte(`{"no_ban_user_ids":[]}`), &req))
	saved, err = manager.Save(ctx, req, 1)
	require.NoError(t, err)
	require.Empty(t, saved.NoBanUserIDs)
	require.NoError(t, second.Reload(ctx))
	active, ok = second.Active()
	require.True(t, ok)
	require.False(t, active.NoBanWhitelistsUser(1))
	service := &PromptService{config: second}
	decision, err := service.CheckKeyword(ctx, Request{UserID: 1, APIKeyID: 11, Protocol: "openai_responses", Body: []byte(`{"input":"blocked"}`)})
	require.NoError(t, err)
	require.Equal(t, ErrorCodeKeywordBlocked, decision.ErrorCode)
}

func TestNoBanUserIdentityBatchWithoutKeys(t *testing.T) {
	db := openPromptAuditIntegrationDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO users(id,email,deleted_at) VALUES
		(1,'one@example.test',NULL), (2,'deleted@example.test',NOW())`)
	require.NoError(t, err)
	router := promptAdminRouter(&PromptService{repo: NewPostgreSQLRepository(db)})
	const path = "/admin/prompt-audit/keyword-whitelist-identities"
	rec := promptAdminRequest(t, router, http.MethodPost, path, KeywordWhitelistIdentityRequest{UserIDs: []int64{1, 1, 2, 3}})
	require.Equal(t, http.StatusOK, rec.Code)
	var result struct {
		Data KeywordWhitelistIdentityResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result))
	require.Empty(t, result.Data.Items)
	require.ElementsMatch(t, []WhitelistUser{{ID: 1, Email: "one@example.test"}, {ID: 2, Deleted: true}, {ID: 3, Deleted: true}}, result.Data.Users)
	require.NotContains(t, rec.Body.String(), "api_key_id")
	require.NotContains(t, rec.Body.String(), "deleted@example.test")
}
