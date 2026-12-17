//go:build integration

package repository

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestBulkUpdateCodexVideoReadBridgeInheritance(t *testing.T) {
	ctx := t.Context()
	tx := testEntTx(t)
	repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
	account := &service.Account{Name: "video-inherit", Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth}
	require.NoError(t, json.Unmarshal([]byte(`{
		"codex_video_read_bridge_enabled":true,
		"openai":{"codex_video_read_bridge":true,"codex_video_read_bridge_enabled":true,"other":"keep"},
		"free_openai_fast":true
	}`), &account.Extra))
	id := mustCreateAccount(t, tx.Client(), account).ID
	update := func(raw string) *service.Account {
		t.Helper()
		var patch service.AccountBulkUpdate
		require.NoError(t, json.Unmarshal([]byte(raw), &patch.Extra))
		n, err := repo.BulkUpdate(ctx, []int64{id}, patch)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		got, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, true, got.Extra["free_openai_fast"])
		require.NotContains(t, got.Extra, service.CodexVideoReadBridgeLegacyExtraKey)
		nested, err := json.Marshal(got.Extra["openai"])
		require.NoError(t, err)
		require.JSONEq(t, `{"other":"keep"}`, string(nested))
		return got
	}
	disabled := update(`{"codex_video_read_bridge":false,"codex_video_read_bridge_enabled":null}`)
	override := disabled.CodexVideoReadBridgeOverride()
	require.NotNil(t, override)
	require.False(t, *override)
	inherited := update(`{"codex_video_read_bridge":null,"codex_video_read_bridge_enabled":null}`)
	require.NotContains(t, inherited.Extra, service.CodexVideoReadBridgeExtraKey)
	require.Nil(t, inherited.CodexVideoReadBridgeOverride())
}
