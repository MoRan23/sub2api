package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func automaticCatalogFixture(t *testing.T, group *Group, account *Account, raw string) pinnedOpenAIModelsResult {
	t.Helper()
	response, err := (&OpenAIGatewayService{}).cachedPinnedOpenAIGroupSource(context.Background(), group, account, &OpenAIModelsResponse{Body: []byte(raw), upstreamSourceBody: []byte(raw)})
	require.NoError(t, err)
	return pinnedOpenAIModelsResult{account: account, response: response}
}

func TestAutomaticGroupCatalogPreservesCompleteProviderMetadata(t *testing.T) {
	ids := []string{"deepseek-v4.1-flash-1017-uncensored", "ergo-1.0-cyber", "glm-5.3-flash-uncensored", "glm-5.3-uncensored", "hy4-uncensored", "kimi-k3.1-pro-uncensored", "qwen4-35b-a3b-uncensored"}
	var original []byte
	if path := os.Getenv("SUB2_CODEX_MODELS_FIXTURE"); path != "" {
		var err error
		original, err = os.ReadFile(path)
		require.NoError(t, err)
	}
	if len(original) == 0 {
		models := make([]map[string]interface{}, 0, 9)
		for _, id := range append(append([]string(nil), ids...), "deepseek-v4.1-flash-1017", "kimi-k3.1-pro") {
			models = append(models, map[string]interface{}{
				"slug": id, "display_name": "Provider " + id, "context_window": 1048576, "max_context_window": 1048576,
				"default_reasoning_level": "max", "supported_reasoning_levels": []map[string]string{{"effort": "none"}, {"effort": "low"}, {"effort": "high"}, {"effort": "max"}},
				"input_modalities": []string{"text", "image"}, "base_instructions": strings.Repeat(" provider instructions\n", 1024),
				"model_messages": nil, "unknown_nested": json.RawMessage(`{"integer":9007199254740993,"values":[null,false]}`),
			})
		}
		var err error
		original, err = json.Marshal(map[string]interface{}{"models": models})
		require.NoError(t, err)
	}
	mapping := make(map[string]interface{}, len(ids))
	for _, id := range ids {
		mapping[id] = id
	}
	account := groupCatalogAccount(1, mapping)
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	source := automaticCatalogFixture(t, group, &account, string(original))
	empty := catalogFixture(`{"models":[]}`)
	response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, nil, empty, empty, "", true, nil, source)
	require.NoError(t, err)
	_, before, err := modelCatalogEntries(original, "models")
	require.NoError(t, err)
	expected := indexCodexCatalogModels(before)
	_, after, err := modelCatalogEntries(response.Body, "models")
	require.NoError(t, err)
	actual := indexCodexCatalogModels(after)
	require.Len(t, actual, len(ids))
	for _, id := range ids {
		var want, got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(expected[id], &want))
		require.NoError(t, json.Unmarshal(actual[id], &got))
		want["visibility"] = json.RawMessage(`"list"`)
		want["shell_type"] = json.RawMessage(`"unified_exec"`)
		require.Len(t, got, len(want), id)
		for key, value := range want {
			require.JSONEq(t, string(value), string(got[key]), "%s.%s", id, key)
		}
	}
	var kimi struct {
		ContextWindow int      `json:"context_window"`
		Default       string   `json:"default_reasoning_level"`
		Modalities    []string `json:"input_modalities"`
	}
	require.NoError(t, json.Unmarshal(actual["kimi-k3.1-pro-uncensored"], &kimi))
	require.Equal(t, 1048576, kimi.ContextWindow)
	require.Equal(t, "max", kimi.Default)
	require.Equal(t, []string{"text", "image"}, kimi.Modalities)
}

func TestAutomaticGroupCatalogMetadataIsAuthorizedAndNativeFirst(t *testing.T) {
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	first := groupCatalogAccount(1, map[string]interface{}{"alias": "target", "own": "own"})
	second := groupCatalogAccount(2, map[string]interface{}{"secret": "secret", "alias": "alias", "own": "own"})
	a := automaticCatalogFixture(t, group, &first, `{"models":[{"slug":"target","base_instructions":"target"},{"slug":"own","base_instructions":"first"},{"slug":"secret","base_instructions":"disallowed"}]}`)
	b := automaticCatalogFixture(t, group, &second, `{"models":[{"slug":"alias","base_instructions":"native"},{"slug":"own","base_instructions":"second"}]}`)
	empty := catalogFixture(`{"models":[]}`)
	response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{first, second}, []Account{first, second}, nil, empty, empty, "", true, nil, a, b)
	require.NoError(t, err)
	models := decodeCodexManifestModels(t, response.Body)
	byID := make(map[string]map[string]interface{})
	for _, model := range models {
		byID[model["slug"].(string)] = model
	}
	require.Equal(t, "native", byID["alias"]["base_instructions"])
	require.Equal(t, "first", byID["own"]["base_instructions"])
	require.NotEqual(t, "disallowed", byID["secret"]["base_instructions"], "another account's authorization cannot expose disallowed metadata")
	require.Equal(t, codexInstructionsTemplateForModel("secret"), byID["secret"]["base_instructions"])
	group.ModelRoutingEnabled = true
	group.ModelRouting = map[string][]int64{"own": {2}}
	response, _, err = buildOpenAIGroupModelsCatalog(group, []Account{first, second}, []Account{first, second}, nil, empty, empty, "", true, nil, a, b)
	require.NoError(t, err)
	for _, model := range decodeCodexManifestModels(t, response.Body) {
		if model["slug"] == "own" {
			require.Equal(t, "second", model["base_instructions"])
		}
	}
}

func TestAutomaticGroupCatalogDeepSeekFlashImageDefaults(t *testing.T) {
	t.Parallel()
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	empty := catalogFixture(`{"models":[]}`)
	for _, tc := range []struct {
		target string
		fields string
		image  bool
	}{
		{"deepseek-flash", "", true},
		{"deepseek-flash-cyber", "", true},
		{"deepseek/deepseek-v4.1-flash-fast", "", true},
		{"DeepSeek-V4.1-Flash-1214", `,"input_modalities":null`, true},
		{"deepseek-v4.1-flash", `,"input_modalities":["text"]`, false},
		{"deepseek-v4.1-flash-fast", `,"input_modalities":[]`, false},
		{"deepseek-v4-pro", "", false},
		{"glm-5.3-flash", "", false},
	} {
		t.Run(tc.target, func(t *testing.T) {
			account := deepSeekCyberCatalogAccount(t, PlatformOpenAI, `{"alias":"`+tc.target+`"}`)
			accounts := []Account{account}
			raw := `{"models":[{"slug":"` + tc.target + `"` + tc.fields + `}]}`
			source := automaticCatalogFixture(t, group, &account, raw)
			response, _, err := buildOpenAIGroupModelsCatalog(group, accounts, accounts, nil, empty, empty, "", true, nil, source)
			require.NoError(t, err)
			var manifest struct {
				Models []upstreamModelCapabilityEntry `json:"models"`
			}
			require.NoError(t, json.Unmarshal(response.Body, &manifest))
			require.Len(t, manifest.Models, 1)
			require.Equal(t, "alias", manifest.Models[0].Slug)
			if tc.image {
				require.Equal(t, []string{"text", "image"}, manifest.Models[0].InputModalities)
				return
			}
			require.NotContains(t, manifest.Models[0].InputModalities, "image")
		})
	}
}

func TestAutomaticGroupCatalogPartialMetadataDoesNotReplaceBaseInstructions(t *testing.T) {
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	account := groupCatalogAccount(1, map[string]interface{}{"alias": "custom"})
	source := automaticCatalogFixture(t, group, &account, `{"data":[{"id":"custom","base_instructions":"source prompt","display_name":"Upstream","unknown":null,"context_window":1234567}]}`)
	empty := catalogFixture(`{"models":[]}`)
	response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, nil, empty, empty, "", true, nil, source)
	require.NoError(t, err)
	models := decodeCodexManifestModels(t, response.Body)
	require.Len(t, models, 1)
	require.Equal(t, "alias", models[0]["display_name"])
	require.Equal(t, "source prompt", models[0]["base_instructions"])
	require.NotContains(t, models[0], "model_messages")
	require.Contains(t, models[0], "unknown")
	require.Nil(t, models[0]["unknown"])
}

type automaticCatalogIntegrationRepo struct {
	*groupAPIKeyCatalogTestRepo
}

func (r automaticCatalogIntegrationRepo) ListCatalogAccountProjections(_ context.Context, groupID int64) ([]Account, error) {
	accounts := make([]Account, 0, len(r.accounts))
	for _, account := range r.accounts {
		if containsInt64(account.GroupIDs, groupID) {
			accounts = append(accounts, account)
		}
	}
	sort.Slice(accounts, func(i, j int) bool { return accounts[i].ID < accounts[j].ID })
	return accounts, nil
}

func TestOpenAIGroupCatalogAutomaticallyUsesAPIKeysAndCaches(t *testing.T) {
	_, repo := groupAPIKeyCatalogTestAccounts(1, 2)
	var calls atomic.Int32
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		calls.Add(1)
		return groupAPIKeyCatalogTestResponse(id), nil
	}})
	svc.accountRepo = automaticCatalogIntegrationRepo{repo}
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"custom-*"}}}
	response, selected, err := svc.BuildOpenAIGroupModelsCatalog(context.Background(), group, "0.174.0", "", true)
	require.NoError(t, err)
	require.EqualValues(t, 1, selected.ID)
	models := decodeCodexManifestModels(t, response.Body)
	require.Len(t, models, 2)
	require.EqualValues(t, 2, calls.Load())
	gets := repo.gets.Load()
	conditional, _, err := svc.BuildOpenAIGroupModelsCatalog(context.Background(), group, "0.174.0", response.ETag, true)
	require.NoError(t, err)
	require.True(t, conditional.NotModified)
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, gets, repo.gets.Load())
}

func TestOpenAIGroupCatalogOAuthFailureFallsBackToAPIKeys(t *testing.T) {
	_, repo := groupAPIKeyCatalogTestAccounts(1)
	oauth := newCodexModelsTestAccount()
	oauth.ID, oauth.GroupIDs, oauth.Status, oauth.Schedulable = 2, []int64{1}, StatusActive, true
	repo.accounts[oauth.ID] = *oauth
	var apiCalls, oauthCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		oauthCalls.Add(1)
		http.Error(w, `{"error":"unavailable"}`, http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	originalURL := chatgptCodexModelsURL
	chatgptCodexModelsURL = server.URL
	t.Cleanup(func() { chatgptCodexModelsURL = originalURL })
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		apiCalls.Add(1)
		return groupAPIKeyCatalogTestResponse(id), nil
	}})
	svc.accountRepo = automaticCatalogIntegrationRepo{repo}
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"custom-1"}}}
	response, selected, err := svc.BuildOpenAIGroupModelsCatalog(context.Background(), group, "0.174.0", "", true)
	require.NoError(t, err)
	require.EqualValues(t, 1, selected.ID)
	require.Len(t, decodeCodexManifestModels(t, response.Body), 1)
	require.EqualValues(t, 1, apiCalls.Load())
	require.EqualValues(t, 1, oauthCalls.Load())
}

func TestOpenAIGroupCatalogUsableOAuthSkipsAutomaticAPIKeys(t *testing.T) {
	_, repo := groupAPIKeyCatalogTestAccounts(1)
	oauth := newCodexModelsTestAccount()
	oauth.ID, oauth.GroupIDs, oauth.Status, oauth.Schedulable = 2, []int64{1}, StatusActive, true
	repo.accounts[oauth.ID] = *oauth
	var apiCalls, oauthCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		oauthCalls.Add(1)
		_, _ = io.WriteString(w, `{"models":[{"slug":"custom-1","base_instructions":"oauth"}]}`)
	}))
	t.Cleanup(server.Close)
	originalURL := chatgptCodexModelsURL
	chatgptCodexModelsURL = server.URL
	t.Cleanup(func() { chatgptCodexModelsURL = originalURL })
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		apiCalls.Add(1)
		return groupAPIKeyCatalogTestResponse(id), nil
	}})
	svc.accountRepo = automaticCatalogIntegrationRepo{repo}
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"custom-1"}}}
	for range 2 {
		response, selected, err := svc.BuildOpenAIGroupModelsCatalog(context.Background(), group, "0.174.0", "", true)
		require.NoError(t, err)
		require.Equal(t, oauth.ID, selected.ID)
		require.Equal(t, "oauth", decodeCodexManifestModels(t, response.Body)[0]["base_instructions"])
	}
	require.Zero(t, apiCalls.Load())
	require.EqualValues(t, 1, oauthCalls.Load())
}
