package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type deepSeekFailingReplayCache struct {
	GatewayCache
	loadErr      error
	storeErr     error
	loadCalls    int
	storeCalls   int
	loadBounded  bool
	storeBounded bool
	storedScope  string
}

func (c *deepSeekFailingReplayCache) LoadDeepSeekResponsesReplay(ctx context.Context, _ string, _ []DeepSeekResponsesCall) (map[DeepSeekResponsesCall]DeepSeekResponsesReplay, error) {
	c.loadCalls++
	deadline, ok := ctx.Deadline()
	c.loadBounded = ok && time.Until(deadline) <= deepSeekResponsesCacheTimeout
	return nil, c.loadErr
}

func (c *deepSeekFailingReplayCache) StoreDeepSeekResponsesReplay(ctx context.Context, scope, _ string, _ []DeepSeekResponsesCall, _ json.RawMessage) error {
	c.storeCalls++
	deadline, ok := ctx.Deadline()
	c.storeBounded = ok && time.Until(deadline) <= deepSeekResponsesCacheTimeout
	c.storedScope = scope
	return c.storeErr
}

func TestDeepSeekResponsesReplayScopeIsolatesAuthenticatedExecution(t *testing.T) {
	body := []byte(`{"model":"deepseek-flash","input":[]}`)
	c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
	account := deepSeekForwardAccount(PlatformDeepseek, APIProtocolResponses, false, nil)
	key := getAPIKeyFromContext(c)
	originalKey := *key
	originalAccount := *account
	scope := deepSeekResponsesReplayScope(c, account, "deepseek-flash", "original-execution")
	require.NotEmpty(t, scope)
	require.Equal(t, scope, deepSeekResponsesReplayScope(c, account, "deepseek-flash", "original-execution"))
	cases := []struct {
		name   string
		change func() (string, string)
	}{
		{"user", func() (string, string) { key.UserID++; return "deepseek-flash", "original-execution" }},
		{"key", func() (string, string) { key.ID++; return "deepseek-flash", "original-execution" }},
		{"group", func() (string, string) {
			groupID := *key.GroupID + 1
			key.GroupID = &groupID
			return "deepseek-flash", "original-execution"
		}},
		{"account", func() (string, string) { account.ID++; return "deepseek-flash", "original-execution" }},
		{"model", func() (string, string) { return "deepseek-v4-pro", "original-execution" }},
		{"execution", func() (string, string) { return "deepseek-flash", "other-execution" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			*key = originalKey
			*account = originalAccount
			model, execution := tc.change()
			require.NotEqual(t, scope, deepSeekResponsesReplayScope(c, account, model, execution))
		})
	}
	require.Empty(t, deepSeekResponsesReplayScope(c, account, "deepseek-flash", ""))
	key.ID = 0
	require.Empty(t, deepSeekResponsesReplayScope(c, account, "deepseek-flash", "original-execution"))
}

func TestDeepSeekResponsesReplayCacheFailuresAreBoundedAndFailOpen(t *testing.T) {
	body := []byte(`{"model":"deepseek-flash","input":[` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"done"}]}`)
	c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
	account := deepSeekForwardAccount(PlatformDeepseek, APIProtocolResponses, false, nil)
	cache := &deepSeekFailingReplayCache{loadErr: errors.New("load unavailable"), storeErr: errors.New("store unavailable")}
	svc := &OpenAIGatewayService{cache: cache}
	state := svc.newDeepSeekResponsesReplayState(c, account, "deepseek-flash", "original-execution", false)
	prepared, err := state.prepare(context.Background(), body)
	require.NoError(t, err)
	require.True(t, gjson.ValidBytes(prepared))
	require.Equal(t, 1, cache.loadCalls)
	require.True(t, cache.loadBounded)
	frozenScope := state.scope
	getAPIKeyFromContext(c).UserID++
	account.ID++
	resp := deepSeekForwardResponse(false)
	state.wrap(context.Background(), resp)
	output, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.True(t, gjson.ValidBytes(output))
	require.Equal(t, 1, cache.storeCalls)
	require.True(t, cache.storeBounded)
	require.Equal(t, frozenScope, cache.storedScope)
}

func TestDeepSeekResponsesReplayWithoutIdentityStillPreparesCurrentHistory(t *testing.T) {
	body := []byte(`{"model":"deepseek-flash","input":[` + deepSeekForwardReasoning + `,` + deepSeekForwardCallOne + `,{"type":"function_call_output","call_id":"call_native_one","output":"done"}]}`)
	c, _ := deepSeekForwardContext(body, "/v1/responses", OpenAIClientTransportHTTP)
	account := deepSeekForwardAccount(PlatformDeepseek, APIProtocolResponses, false, nil)
	cache := &deepSeekFailingReplayCache{}
	svc := &OpenAIGatewayService{cache: cache}
	expected, err := prepareDeepSeekResponsesHistory(body, nil)
	require.NoError(t, err)
	state := svc.newDeepSeekResponsesReplayState(c, account, "deepseek-flash", "", false)
	prepared, err := state.prepare(context.Background(), body)
	require.NoError(t, err)
	require.Equal(t, expected, prepared)
	require.Empty(t, state.scope)
	resp := deepSeekForwardResponse(false)
	state.wrap(context.Background(), resp)
	_, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Zero(t, cache.loadCalls)
	require.Zero(t, cache.storeCalls)
}
