package dto

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestWebToolDelegationUserAndAdminViews(t *testing.T) {
	log := &service.UsageLog{AccountID: 81, Account: &service.Account{ID: 81, Name: "private-account"}, WebToolDelegation: &service.WebToolDelegation{
		ParentID: "p", Round: 2, Operation: "search", TargetGroupID: 44, TargetGroup: "private-group", Provider: "openai", Mode: "hosted", Calls: 1, ToolCost: 0.02, TokenCost: 0.03, Failure: "private-diagnostic",
	}}
	user, err := json.Marshal(UsageLogFromService(log))
	require.NoError(t, err)
	require.NotContains(t, string(user), "private-")
	require.Zero(t, gjson.GetBytes(user, "account_id").Int())
	require.JSONEq(t, `{"parent_id":"p","round":2,"operation":"search","calls":1,"tool_cost":0.02,"token_cost":0.03}`, gjson.GetBytes(user, "web_tool_delegation").Raw)
	admin, err := json.Marshal(UsageLogFromServiceAdmin(log))
	require.NoError(t, err)
	require.Equal(t, int64(81), gjson.GetBytes(admin, "account_id").Int())
	require.Equal(t, "private-group", gjson.GetBytes(admin, "web_tool_delegation.target_group").Str)
	require.Equal(t, "private-diagnostic", gjson.GetBytes(admin, "web_tool_delegation.failure").Str)
}
