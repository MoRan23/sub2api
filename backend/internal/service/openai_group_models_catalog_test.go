package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func buildOpenAIGroupModelsCatalog(group *Group, visible, accounts []Account, fixed []pinnedOpenAIModelsResult, official, public *OpenAIModelsResponse, ifNoneMatch string, codex bool, selected *Account, automatic ...pinnedOpenAIModelsResult) (*OpenAIModelsResponse, *Account, error) {
	return buildFilteredOpenAIGroupModelsCatalog(nil, group, visible, accounts, fixed, official, public, ifNoneMatch, codex, selected, automatic...)
}

func groupCatalogAccount(id int64, mapping map[string]any) Account {
	return Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
		Credentials: map[string]any{"model_mapping": mapping}}
}

func catalogFixture(body string) *OpenAIModelsResponse {
	return &OpenAIModelsResponse{Body: []byte(body)}
}

func TestOpenAIGroupCatalogOfficialDescriptorsRemainComplete(t *testing.T) {
	const messages = `{"content_filter_guidance":"  Keep original guidance.  ","plugins":{"unknown_plugin_field":null},"tools":{"indirect_description_prefixes":{"namespaces":{"functions":"prefix"},"mcp_servers":{"search":"  search guidance  "}},"unknown_tool_field":[1,null]},"unknown_message_field":{"enabled":true}}`
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	account := groupCatalogAccount(1, map[string]any{"gpt-5.6-sol": "gpt-5.6-sol", "alias": "gpt-5.6-sol"})
	live := catalogFixture(`{"models":[{"slug":"gpt-5.6-sol","display_name":"Official Sol","context_window":272000,"shell_type":"shell_command","use_responses_lite":true,"supports_search_tool":true,"code_mode_only":true,"unknown":{"enabled":true},"explicit_null":null,"web_search_provider":"search_mcp","model_messages":` + messages + `}],"catalog_version":"live"}`)
	public := catalogFixture(`{"models":[{"slug":"gpt-5.6-sol","context_window":500000}]}`)
	response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, nil, live, public, "", true, nil)
	require.NoError(t, err)
	models := decodeCodexManifestModels(t, response.Body)
	require.Len(t, models, 2)
	for _, model := range models {
		require.Equal(t, "list", model["visibility"])
		require.EqualValues(t, 272000, model["context_window"])
		require.Equal(t, "unified_exec", model["shell_type"])
		require.Equal(t, true, model["use_responses_lite"])
		require.Equal(t, true, model["supports_search_tool"])
		require.Equal(t, true, model["code_mode_only"])
		require.Equal(t, "search_mcp", model["web_search_provider"])
		projectedMessages, err := json.Marshal(model["model_messages"])
		require.NoError(t, err)
		require.JSONEq(t, messages, string(projectedMessages))
		require.Contains(t, model, "explicit_null")
		require.Equal(t, map[string]any{"enabled": true}, model["unknown"])
	}
	require.Equal(t, "Official Sol", models[0]["display_name"])
	require.Equal(t, "alias", models[1]["display_name"])
	require.Contains(t, string(live.Body), `"shell_type":"shell_command"`, "source bytes stay immutable")
	conditional, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, nil, live, public, response.ETag, true, nil)
	require.NoError(t, err)
	require.True(t, conditional.NotModified)
}

func TestOpenAIGroupCatalogDaybreakBlueFastIncludesMappedPublicModel(t *testing.T) {
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	account := groupCatalogAccount(1, map[string]any{
		"gpt-daybreak-blue-latest": "gpt-daybreak-blue-latest",
		"gpt-5.6-sol":              "gpt-daybreak-blue-latest",
		"gpt-6-sol":                "gpt-6-sol",
	})
	official := catalogFixture(`{"models":[{"slug":"gpt-daybreak-blue-latest","display_name":"Daybreak Blue","visibility":"hide","default_service_tier":null,"service_tiers":[],"additional_speed_tiers":[],"context_window":272000,"unknown":{"enabled":true}},{"slug":"gpt-6-sol","visibility":"hide","service_tiers":[],"additional_speed_tiers":[]}]}`)
	original := string(official.Body)
	empty := catalogFixture(`{"models":[]}`)
	for _, catalogs := range [][2]*OpenAIModelsResponse{{official, official}, {empty, official}, {empty, empty}} {
		response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, nil, catalogs[0], catalogs[1], "", true, nil)
		require.NoError(t, err)
		models := decodeCodexManifestModels(t, response.Body)
		require.Len(t, models, 3)
		for _, model := range models {
			require.Equal(t, "list", model["visibility"])
			if model["slug"] == "gpt-6-sol" {
				if catalogs[1] == official {
					require.Empty(t, model["additional_speed_tiers"])
					require.Empty(t, model["service_tiers"])
				}
				continue
			}
			require.Equal(t, []any{"fast"}, model["additional_speed_tiers"])
			require.Equal(t, []any{map[string]any{"id": "priority", "name": "Fast", "description": "1.5x speed, increased usage"}}, model["service_tiers"])
			if catalogs[1] == official {
				require.Contains(t, model, "default_service_tier")
				require.Nil(t, model["default_service_tier"])
				require.EqualValues(t, 272000, model["context_window"])
				require.Equal(t, map[string]any{"enabled": true}, model["unknown"])
			}
			if model["slug"] == "gpt-5.6-sol" {
				expectedName := "gpt-5.6-sol"
				if catalogs[1] == empty {
					expectedName = "GPT-5.6-Sol"
				}
				require.Equal(t, expectedName, model["display_name"])
			}
		}
		require.Equal(t, original, string(official.Body), "capability source must stay immutable")
	}
}

func TestOpenAIGroupCatalogMappingPreservesNativePublicDescriptor(t *testing.T) {
	const sol = `{"slug":"gpt-5.6-sol","display_name":"Official Sol","visibility":"hide","context_window":272000,"shell_type":"shell_command","truncation_policy":{"mode":"tokens","limit":16000},"service_tiers":[{"id":"priority","name":"Fast","description":"upstream Sol tier"}],"additional_speed_tiers":["fast"],"unknown":{"nested":[1,null]},"model_messages":{"instructions_template":"Sol instructions"},"supports_search_tool":false}`
	const blue = `{"slug":"gpt-daybreak-blue-latest","display_name":"Daybreak Blue","visibility":"hide","context_window":999999,"service_tiers":[],"additional_speed_tiers":[],"model_messages":{"instructions_template":"Blue instructions"},"supports_search_tool":true}`
	both := catalogFixture(`{"models":[` + sol + `,` + blue + `]}`)
	onlyBlue := catalogFixture(`{"models":[` + blue + `]}`)
	empty := catalogFixture(`{"models":[]}`)
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"gpt-5.6-sol"}}}
	account := groupCatalogAccount(1, map[string]any{"gpt-5.6-sol": "gpt-daybreak-blue-latest"})
	fixed := catalogFixture(`{"data":[{"id":"gpt-5.6-sol"}]}`)
	fixed.upstreamSourceBody = both.Body
	secondary := catalogFixture(`{"data":[{"id":"gpt-5.6-sol","context_window":42}]}`)
	secondary.upstreamSourceBody = secondary.Body
	var expected map[string]any
	require.NoError(t, json.Unmarshal([]byte(sol), &expected))
	expected["shell_type"] = "unified_exec"
	expected["visibility"] = "list"
	for _, tc := range []struct {
		name   string
		live   *OpenAIModelsResponse
		public *OpenAIModelsResponse
		fixed  []pinnedOpenAIModelsResult
	}{
		{name: "live", live: both, public: onlyBlue},
		{name: "public fallback", live: empty, public: both},
		{name: "fixed source", live: onlyBlue, public: onlyBlue, fixed: []pinnedOpenAIModelsResult{{account: &account, response: fixed}}},
		{name: "first fixed descriptor wins", live: onlyBlue, public: onlyBlue, fixed: []pinnedOpenAIModelsResult{{account: &account, response: fixed}, {account: &account, response: secondary}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, tc.fixed, tc.live, tc.public, "", true, nil)
			require.NoError(t, err)
			models := decodeCodexManifestModels(t, response.Body)
			require.Len(t, models, 1)
			require.Equal(t, expected, models[0])
			require.Equal(t, "gpt-daybreak-blue-latest", account.GetModelMapping()["gpt-5.6-sol"])
			require.Contains(t, string(both.Body), `"shell_type":"shell_command"`)
		})
	}
}

func TestOpenAIGroupCatalogHiddenBlueIsListedWhenRoutable(t *testing.T) {
	const blue = "gpt-daybreak-blue-latest"
	source := catalogFixture(`{"models":[{"slug":"gpt-daybreak-blue-latest","display_name":"Daybreak Blue","visibility":"hide","supported_in_api":true}]}`)
	for _, tc := range []struct {
		name       string
		allowlist  []string
		account    Account
		fixed      bool
		visibility string
	}{
		{name: "unrestricted source is listed", account: groupCatalogAccount(1, nil), visibility: "list"},
		{name: "wildcard choice is listed", allowlist: []string{"gpt-*"}, account: groupCatalogAccount(1, nil), visibility: "list"},
		{name: "exact group choice is listed", allowlist: []string{blue}, account: groupCatalogAccount(1, nil), visibility: "list"},
		{name: "fixed source exact choice is listed", allowlist: []string{blue}, account: groupCatalogAccount(1, nil), fixed: true, visibility: "list"},
		{name: "blocked account does not expose Blue", allowlist: []string{blue}, account: groupCatalogAccount(1, map[string]any{"gpt-6-sol": "gpt-6-sol"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: len(tc.allowlist) > 0, Models: tc.allowlist}}
			accounts := []Account{tc.account}
			var fixed []pinnedOpenAIModelsResult
			if tc.fixed {
				projected, err := projectAccountModelsBody(source.Body, &tc.account, group, true)
				require.NoError(t, err)
				projected, err = standardOpenAIModelsBody(projected, true)
				require.NoError(t, err)
				fixed = []pinnedOpenAIModelsResult{{account: &tc.account, response: &OpenAIModelsResponse{Body: projected, upstreamSourceBody: source.Body}}}
			}
			response, _, err := buildOpenAIGroupModelsCatalog(group, accounts, accounts, fixed, source, source, "", true, nil)
			require.NoError(t, err)
			models := decodeCodexManifestModels(t, response.Body)
			if tc.visibility == "" {
				require.Empty(t, models)
				return
			}
			require.Len(t, models, 1)
			require.Equal(t, blue, models[0]["slug"])
			require.Equal(t, tc.visibility, models[0]["visibility"])
			require.Equal(t, true, models[0]["supported_in_api"])
			require.Contains(t, string(source.Body), `"visibility":"hide"`)
			conditional, _, err := buildOpenAIGroupModelsCatalog(group, accounts, accounts, fixed, source, source, response.ETag, true, nil)
			require.NoError(t, err)
			require.True(t, conditional.NotModified)
		})
	}
}

func TestOpenAIGroupCatalogMappedNativeStandardMetadata(t *testing.T) {
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	account := groupCatalogAccount(1, map[string]any{"gpt-5.6-sol": "gpt-daybreak-blue-latest"})
	source := []byte(`{"data":[{"id":"gpt-5.6-sol","display_name":"Account Sol","visibility":"none","context_window":111111,"service_tiers":[],"additional_speed_tiers":[],"unknown":null,"shell_type":"shell_command"},{"id":"gpt-daybreak-blue-latest","context_window":999999}]}`)
	projected, err := projectAccountModelsBody(source, &account, group, false)
	require.NoError(t, err)
	fixed := []pinnedOpenAIModelsResult{{account: &account, response: &OpenAIModelsResponse{Body: projected, upstreamSourceBody: source}}}
	official := catalogFixture(`{"models":[{"slug":"gpt-5.6-sol","context_window":272000,"model_messages":{"instructions_template":"Sol instructions"}},{"slug":"gpt-daybreak-blue-latest","context_window":999999,"model_messages":{"instructions_template":"Blue instructions"}}]}`)
	for _, tc := range []struct {
		codex   bool
		catalog *OpenAIModelsResponse
	}{
		{false, official},
		{true, official},
		{true, catalogFixture(`{"models":[]}`)},
	} {
		codex := tc.codex
		response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, fixed, tc.catalog, tc.catalog, "", codex, nil)
		require.NoError(t, err)
		var models []map[string]any
		if codex {
			models = decodeCodexManifestModels(t, response.Body)
		} else {
			var list struct {
				Data []map[string]any `json:"data"`
			}
			require.NoError(t, json.Unmarshal(response.Body, &list))
			models = list.Data
		}
		require.Len(t, models, 1)
		require.Equal(t, "Account Sol", models[0]["display_name"])
		require.EqualValues(t, 111111, models[0]["context_window"])
		require.Equal(t, []any{}, models[0]["service_tiers"])
		require.Equal(t, []any{}, models[0]["additional_speed_tiers"])
		require.Contains(t, models[0], "unknown")
		require.Nil(t, models[0]["unknown"])
		require.Equal(t, "unified_exec", models[0]["shell_type"])
		if codex {
			require.Equal(t, "list", models[0]["visibility"])
			instructions := "Sol instructions"
			if tc.catalog != official {
				var descriptor struct {
					Messages struct {
						Instructions string `json:"instructions_template"`
					} `json:"model_messages"`
				}
				require.NoError(t, json.Unmarshal(bundledOfficialCodexDescriptors["gpt-5.6-sol"], &descriptor))
				instructions = descriptor.Messages.Instructions
			}
			require.Equal(t, instructions, models[0]["model_messages"].(map[string]any)["instructions_template"])
		}
	}
	require.Contains(t, string(source), `"shell_type":"shell_command"`)
	require.Contains(t, string(source), `"visibility":"none"`)
}

func TestOpenAIGroupCatalogCyberOverrideAndUnknownSynthesis(t *testing.T) {
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	account := groupCatalogAccount(1, map[string]any{"6 Cyber": "gpt-6-cyber", "gpt-5.6-cyber": "gpt-5.6-cyber", "custom-provider-model": "custom-provider-model"})
	empty := catalogFixture(`{"models":[]}`)
	response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, nil, empty, empty, "", true, nil)
	require.NoError(t, err)
	models := decodeCodexManifestModels(t, response.Body)
	require.Len(t, models, 3)
	byID := make(map[string]map[string]any)
	for _, model := range models {
		byID[model["slug"].(string)] = model
	}
	for alias, canonical := range map[string]string{"6 Cyber": "gpt-6-cyber", "gpt-5.6-cyber": "gpt-5.6-cyber"} {
		raw, ok := codexUserModelDescriptorOverride(canonical)
		require.True(t, ok)
		var expected map[string]any
		require.NoError(t, json.Unmarshal(raw, &expected))
		expected["slug"] = alias
		expected["shell_type"] = "unified_exec"
		if alias != canonical {
			expected["display_name"] = alias
		}
		require.Equal(t, expected, byID[alias])
	}
	require.Equal(t, "unified_exec", byID["custom-provider-model"]["shell_type"])
	require.NotEmpty(t, byID["custom-provider-model"]["supported_reasoning_levels"])
}

func TestOpenAIGroupCatalogFixedSourceOnlyControlsVisibleIDs(t *testing.T) {
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	account := groupCatalogAccount(1, nil)
	fixed := []pinnedOpenAIModelsResult{{account: &account, response: catalogFixture(`{"data":[{"id":"gpt-6-sol","object":"model","created":4,"owned_by":"vendor","context_window":111,"shell_type":"shell_command","provider_extension":true},{"id":"gpt-image-2.6-flare"}]}`)}}
	official := catalogFixture(`{"models":[{"slug":"gpt-6-sol","id":"official-internal-id","object":"internal-model-info","created":999,"owned_by":"internal","context_window":123456,"shell_type":"shell_command","supports_search_tool":true},{"slug":"gpt-6-astra","context_window":999999}]}`)
	manifest, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, fixed, official, official, "", true, nil)
	require.NoError(t, err)
	models := decodeCodexManifestModels(t, manifest.Body)
	require.Len(t, models, 1)
	require.Equal(t, "gpt-6-sol", models[0]["slug"])
	require.EqualValues(t, 123456, models[0]["context_window"])
	require.True(t, models[0]["supports_search_tool"].(bool))
	standard, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, fixed, official, official, "", false, nil)
	require.NoError(t, err)
	var list struct {
		Data []map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(standard.Body, &list))
	require.Len(t, list.Data, 2)
	require.Equal(t, true, list.Data[0]["provider_extension"])
	require.Equal(t, "gpt-6-sol", list.Data[0]["id"])
	require.Equal(t, "model", list.Data[0]["object"])
	require.Equal(t, "vendor", list.Data[0]["owned_by"])
	require.EqualValues(t, 4, list.Data[0]["created"])
	require.EqualValues(t, 123456, list.Data[0]["context_window"])
	require.Equal(t, "unified_exec", list.Data[0]["shell_type"])
	require.Equal(t, "gpt-image-2.6-flare", list.Data[1]["id"])
	require.NotContains(t, string(standard.Body), "gpt-6-astra")
	fixed[0].response = catalogFixture(`{"data":[]}`)
	empty, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, fixed, official, official, "", true, nil)
	require.NoError(t, err)
	require.Empty(t, decodeCodexManifestModels(t, empty.Body))
}

func TestOpenAIGroupCatalogExactWhitelistRequiresRouteAndUsesPublicMetadata(t *testing.T) {
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"gpt-6-sol", "alias", "unroutable"}}}
	account := groupCatalogAccount(1, map[string]any{"gpt-6-sol": "gpt-6-sol", "alias": "gpt-6-sol"})
	live := catalogFixture(`{"models":[]}`)
	public := catalogFixture(`{"models":[{"slug":"gpt-6-sol","context_window":777777,"shell_type":"shell_command"}]}`)
	for _, codex := range []bool{false, true} {
		response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, nil, live, public, "", codex, nil)
		require.NoError(t, err)
		require.NotContains(t, string(response.Body), "unroutable")
		if codex {
			models := decodeCodexManifestModels(t, response.Body)
			require.Len(t, models, 2)
			require.EqualValues(t, 777777, models[0]["context_window"])
		} else {
			var list struct {
				Data []map[string]any `json:"data"`
			}
			require.NoError(t, json.Unmarshal(response.Body, &list))
			require.Len(t, list.Data, 2)
		}
	}
}

func TestOpenAIGroupCatalogPassthroughUnknownModelIgnoresStaleMapping(t *testing.T) {
	account := groupCatalogAccount(1, map[string]any{"custom-llm": "gpt-image-2.6-flare"})
	account.Type = AccountTypeOAuth
	account.Extra = map[string]any{"openai_passthrough": true}
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"custom-llm"}}}
	empty := catalogFixture(`{"models":[]}`)
	for _, fixed := range [][]pinnedOpenAIModelsResult{nil, {{account: &account, response: catalogFixture(`{"data":[{"id":"custom-llm"}]}`)}}} {
		for _, codex := range []bool{false, true} {
			response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, fixed, empty, empty, "", codex, nil)
			require.NoError(t, err)
			require.Contains(t, string(response.Body), "custom-llm")
			require.NotContains(t, string(response.Body), "gpt-image-2.6-flare")
		}
	}
	require.Equal(t, "gpt-image-2.6-flare", account.GetModelMapping()["custom-llm"], "source account remains immutable")
}

func TestOpenAIGroupCatalogRawChatPassthroughKeepsEffectiveMapping(t *testing.T) {
	account := groupCatalogAccount(1, map[string]any{"custom-alias": "gpt-6-sol"})
	account.Extra = map[string]any{"openai_passthrough": true, "openai_responses_supported": false}
	require.True(t, shouldForwardOpenAIResponsesViaRawChatCompletions(&account))
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"custom-alias"}}}
	official := catalogFixture(`{"models":[{"slug":"gpt-6-sol","context_window":123456}]}`)
	response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, nil, official, official, "", true, nil)
	require.NoError(t, err)
	models := decodeCodexManifestModels(t, response.Body)
	require.Len(t, models, 1)
	require.Equal(t, "custom-alias", models[0]["slug"])
	require.EqualValues(t, 123456, models[0]["context_window"])
}

func TestOpenAIGroupCatalogAPIKeyOnlyDoesNotProbeAccounts(t *testing.T) {
	account := groupCatalogAccount(1, nil)
	var calls int
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(*http.Request, string, int64, int) (*http.Response, error) { calls++; return nil, context.Canceled }})
	svc.accountRepo = codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{1: {account}}}
	response, selected, err := svc.BuildOpenAIGroupModelsCatalog(context.Background(), &Group{ID: 1, Platform: PlatformOpenAI}, "", "", true)
	require.NoError(t, err)
	require.Nil(t, selected)
	require.NotEmpty(t, decodeCodexManifestModels(t, response.Body))
	require.Zero(t, calls)
	svc.codexModelCapabilities.mu.Lock()
	require.Empty(t, svc.codexModelCapabilities.entries, "public metadata must never become account authorization evidence")
	require.Empty(t, svc.codexModelCapabilities.observations)
	svc.codexModelCapabilities.mu.Unlock()
}

func TestOpenAIGroupCatalogOAuthSourcesAreBounded(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		calls = append(calls, req.Header.Get("Authorization"))
		mu.Unlock()
		http.Error(w, `{"error":{"message":"offline"}}`, http.StatusServiceUnavailable)
	}))
	defer server.Close()
	originalURL := chatgptCodexModelsURL
	chatgptCodexModelsURL = server.URL
	defer func() { chatgptCodexModelsURL = originalURL }()
	svc := &OpenAIGatewayService{}
	accounts := make([]Account, 0, 6)
	for i := int64(1); i <= 6; i++ {
		account := newCodexModelsTestAccount()
		account.ID = i
		account.Status = StatusActive
		account.Schedulable = true
		account.Priority = int(i)
		account.Credentials["access_token"] = string(rune('0' + i))
		accounts = append(accounts, *account)
	}
	svc.accountRepo = groupCatalogOAuthAccountRepo{codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{1: accounts}}}
	manifest, selected := svc.fetchGroupOfficialCodexModels(context.Background(), &Group{ID: 1, Platform: PlatformOpenAI}, accounts, "")
	require.Nil(t, manifest)
	require.Nil(t, selected)
	require.Equal(t, []string{"Bearer 1", "Bearer 2", "Bearer 3", "Bearer 4"}, calls)
}

type groupCatalogOAuthAccountRepo struct {
	codexModelsVisibilityAccountRepo
}

func (r groupCatalogOAuthAccountRepo) GetByID(_ context.Context, id int64) (*Account, error) {
	for _, accounts := range r.byGroup {
		for _, account := range accounts {
			if account.ID == id {
				return &account, nil
			}
		}
	}
	return nil, ErrNoAvailableAccounts
}

func TestOpenAIGroupCatalogSourceRefreshUsesOverallDeadline(t *testing.T) {
	svc := newCodexModelsAPIKeyTestService(nil)
	deadline := time.Now().Add(time.Second)
	ctx := context.WithValue(context.Background(), officialCatalogDeadlineContextKey{}, deadline)
	for _, key := range []string{"source-one", "source-two"} {
		result := <-svc.refreshCachedOpenAIModels(key, openAIModelsRequest{refreshDeadline: officialCatalogRefreshDeadline(ctx)}, func(fetchCtx context.Context, _ string) (*OpenAIModelsResponse, error) {
			got, ok := fetchCtx.Deadline()
			require.True(t, ok)
			require.Equal(t, deadline, got)
			return catalogFixture(`{"models":[]}`), nil
		})
		require.NoError(t, result.Err)
	}
}

func TestOpenAIGroupCatalogHiddenAutoModesRespectScopeAndRawDescriptor(t *testing.T) {
	const raw = `{"slug":"codex-auto-balanced","visibility":"hide","shell_type":"shell_command","unknown":null,"model_messages":{"instructions_template":"source"}}`
	live := catalogFixture(`{"models":[` + raw + `,{"slug":"codex-auto-visible","visibility":"list"}]}`)
	empty := catalogFixture(`{"models":[]}`)
	for _, tc := range []struct {
		name       string
		keep       bool
		allowlist  []string
		blocked    bool
		fixed      bool
		publicOnly bool
		explicit   bool
		present    bool
	}{
		{name: "default disabled"},
		{name: "enabled lists retained mode", keep: true, present: true},
		{name: "exact selection lists", keep: true, allowlist: []string{"codex-auto-balanced"}, explicit: true, present: true},
		{name: "allowlist excludes", keep: true, allowlist: []string{"gpt-6-sol"}},
		{name: "account excludes", keep: true, blocked: true},
		{name: "fixed source lists retained mode", keep: true, fixed: true, present: true},
		{name: "public fallback cannot add hidden", keep: true, publicOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := &Group{ID: 1, Platform: PlatformOpenAI, CodexModelsManifestConfig: GroupCodexModelsManifestConfig{KeepHiddenAutoModes: tc.keep}, ModelAllowlist: GroupModelAllowlist{Enabled: len(tc.allowlist) > 0, Models: tc.allowlist}}
			account := groupCatalogAccount(1, nil)
			if tc.blocked {
				account = groupCatalogAccount(1, map[string]any{"gpt-6-sol": "gpt-6-sol"})
			}
			var fixed []pinnedOpenAIModelsResult
			official, public := live, empty
			if tc.publicOnly {
				official, public = live, live
			}
			if tc.fixed {
				fixed = []pinnedOpenAIModelsResult{{account: &account, response: &OpenAIModelsResponse{Body: []byte(`{"data":[]}`), upstreamSourceBody: live.Body}}}
				official = empty
			}
			response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, fixed, official, public, "", true, nil)
			require.NoError(t, err)
			models := decodeCodexManifestModels(t, response.Body)
			var found map[string]any
			for _, model := range models {
				require.NotEqual(t, "codex-auto-visible", model["slug"])
				if model["slug"] == "codex-auto-balanced" {
					found = model
				}
			}
			if !tc.present {
				require.Nil(t, found)
				return
			}
			require.NotNil(t, found)
			require.Equal(t, "list", found["visibility"])
			require.Equal(t, `{"models":[`+raw+`,{"slug":"codex-auto-visible","visibility":"list"}]}`, string(live.Body))
			expected := make(map[string]json.RawMessage)
			require.NoError(t, json.Unmarshal([]byte(raw), &expected))
			expected["visibility"] = json.RawMessage(`"list"`)
			expected["truncation_policy"] = json.RawMessage(`{"mode":"tokens","limit":10000}`)
			if tc.explicit {
				expected["shell_type"] = json.RawMessage(`"unified_exec"`)
			}
			expectedJSON, err := json.Marshal(expected)
			require.NoError(t, err)
			foundJSON, err := json.Marshal(found)
			require.NoError(t, err)
			require.JSONEq(t, string(expectedJSON), string(foundJSON))
		})
	}
}

func TestOpenAIGroupCatalogCacheNotModifiedKeepsSourceAuthorization(t *testing.T) {
	svc := &OpenAIGatewayService{}
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	account := groupCatalogAccount(1, map[string]any{"gpt-6-sol": "gpt-6-sol"})
	live := catalogFixture(`{"models":[{"slug":"gpt-6-sol"}]}`)
	live.sourceScopes = []codexModelsETagSource{{ETag: `"source"`, Identity: codexModelsETagSourceIdentity(&account)}}
	empty := catalogFixture(`{"models":[]}`)
	first, _, err := svc.cachedOpenAIGroupModelsCatalog(context.Background(), group, []Account{account}, []Account{account}, nil, live, empty, "", "0.173.0", "version", true, &account)
	require.NoError(t, err)
	second, _, err := svc.cachedOpenAIGroupModelsCatalog(context.Background(), group, []Account{account}, []Account{account}, nil, live, empty, first.ETag, "0.173.0", "version", true, &account)
	require.NoError(t, err)
	require.True(t, second.NotModified)
	require.Empty(t, second.Body)
	require.Equal(t, first.sourceScopes, second.sourceScopes)
	require.NotEmpty(t, first.Body)
}
