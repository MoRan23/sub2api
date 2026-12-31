package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func deepSeekCyberCatalogAccount(t *testing.T, platform, mapping string) Account {
	t.Helper()
	account := Account{ID: 1, Platform: platform, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true}
	require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":`+mapping+`}`), &account.Credentials))
	return account
}

func deepSeekCyberCatalogModels(t *testing.T, body []byte) []json.RawMessage {
	t.Helper()
	var catalog struct {
		Models []json.RawMessage `json:"models"`
	}
	require.NoError(t, json.Unmarshal(body, &catalog))
	return catalog.Models
}

func TestDeepSeekCyberCatalogPreservesCompleteAttachment(t *testing.T) {
	for _, platform := range []string{PlatformDeepseek, PlatformOpenAI, PlatformAnthropic, PlatformComposite} {
		t.Run(platform, func(t *testing.T) {
			accountPlatform := platform
			if platform == PlatformComposite {
				accountPlatform = PlatformDeepseek
			}
			account := deepSeekCyberCatalogAccount(t, accountPlatform, `{"deepseek-flash-cyber":"deepseek-flash-cyber"}`)
			body, err := buildCodexModelsManifestForAccounts(platform, []string{deepSeekFlashCyberCatalogModel}, []Account{account}, &Group{DeepSeekCyberCatalogOverride: true}, nil, true)
			require.NoError(t, err)
			models := deepSeekCyberCatalogModels(t, body)
			require.Len(t, models, 1)
			require.JSONEq(t, string(deepSeekFlashCyberDescriptorJSON), string(models[0]))
		})
	}
	body, err := BuildCodexModelsManifest([]string{deepSeekFlashCyberCatalogModel})
	require.NoError(t, err)
	require.NotContains(t, string(body), `"multi_agent_version":"v2"`)
}

func TestDeepSeekCyberOpenAIGroupCatalogAuthorizationAndETag(t *testing.T) {
	group := &Group{ID: 1, Platform: PlatformOpenAI, DeepSeekCyberCatalogOverride: true}
	account := deepSeekCyberCatalogAccount(t, PlatformOpenAI, `{"deepseek-flash-cyber":"deepseek-flash-cyber"}`)
	upstream := catalogFixture(`{"models":[{"slug":"deepseek-flash-cyber","display_name":"Old name","supports_search_tool":false,"context_window":42}]}`)
	response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, nil, upstream, upstream, "", true, nil)
	require.NoError(t, err)
	models := deepSeekCyberCatalogModels(t, response.Body)
	require.Len(t, models, 1)
	require.JSONEq(t, string(deepSeekFlashCyberDescriptorJSON), string(models[0]))
	cached, _, err := buildOpenAIGroupModelsCatalog(group, []Account{account}, []Account{account}, nil, upstream, upstream, response.ETag, true, nil)
	require.NoError(t, err)
	require.True(t, cached.NotModified)

	other := deepSeekCyberCatalogAccount(t, PlatformOpenAI, `{"ordinary-model":"ordinary-model"}`)
	response, _, err = buildOpenAIGroupModelsCatalog(group, []Account{other}, []Account{other}, nil, upstream, upstream, "", true, nil)
	require.NoError(t, err)
	require.NotContains(t, string(response.Body), `"slug":"deepseek-flash-cyber"`)
}

func TestDeepSeekCyberMappedAliasPreservesIdentityAndConflicts(t *testing.T) {
	expected, err := projectDeepSeekFlashCyberDescriptor("private-model")
	require.NoError(t, err)
	for _, platform := range []string{PlatformDeepseek, PlatformAnthropic, PlatformComposite} {
		accountPlatform := platform
		if platform == PlatformComposite {
			accountPlatform = PlatformDeepseek
		}
		account := deepSeekCyberCatalogAccount(t, accountPlatform, `{"private-model":"deepseek-flash-cyber"}`)
		body, err := buildCodexModelsManifestForAccounts(platform, []string{"private-model"}, []Account{account}, &Group{DeepSeekCyberCatalogOverride: true}, nil, true)
		require.NoError(t, err)
		require.JSONEq(t, string(expected), string(deepSeekCyberCatalogModels(t, body)[0]))
	}
	account := deepSeekCyberCatalogAccount(t, PlatformDeepseek, `{"private-model":"deepseek-flash-cyber"}`)
	peer := deepSeekCyberCatalogAccount(t, PlatformDeepseek, `{"private-model":"deepseek-v4-pro"}`)
	body, err := buildCodexModelsManifestForAccounts(PlatformDeepseek, []string{"private-model"}, []Account{account, peer}, &Group{DeepSeekCyberCatalogOverride: true}, nil, true)
	require.NoError(t, err)
	require.NotContains(t, string(body), `"multi_agent_version":"v2"`)

	peer.Platform = PlatformOpenAI
	body, err = buildCodexModelsManifestForAccounts(PlatformComposite, []string{"private-model"}, []Account{account, peer}, &Group{DeepSeekCyberCatalogOverride: true}, nil, true)
	require.NoError(t, err)
	require.NotContains(t, string(body), `"multi_agent_version":"v2"`)
	routes := []CompositeModelRoute{{PublicModel: "private-model", MatchType: CompositeRouteMatchExact, TargetPlatform: PlatformDeepseek, UpstreamModel: deepSeekFlashCyberCatalogModel, Endpoint: CompositeRouteEndpointResponses, Enabled: true}}
	body, err = buildCodexModelsManifestForAccounts(PlatformComposite, []string{"private-model"}, []Account{account, peer}, &Group{DeepSeekCyberCatalogOverride: true}, routes, true)
	require.NoError(t, err)
	require.JSONEq(t, string(expected), string(deepSeekCyberCatalogModels(t, body)[0]))
	body, err = buildCodexModelsManifestForAccounts(PlatformComposite, []string{"private-model"}, []Account{account, peer}, &Group{DeepSeekCyberCatalogOverride: true}, routes, false)
	require.NoError(t, err)
	require.NotContains(t, string(body), `"multi_agent_version":"v2"`)
}

func TestDeepSeekCyberMappedPublicMetadataWins(t *testing.T) {
	account := deepSeekCyberCatalogAccount(t, PlatformDeepseek, `{"public-model":"deepseek-flash-cyber"}`)
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
		"public-model": {ID: "public-model", DisplayName: "Public model", ContextWindow: 123456},
	}})
	body, err := buildCodexModelsManifestForAccounts(PlatformDeepseek, []string{"public-model"}, []Account{account}, &Group{DeepSeekCyberCatalogOverride: true}, nil, true)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(deepSeekCyberCatalogModels(t, body)[0], &fields))
	require.JSONEq(t, `"Public model"`, string(fields["display_name"]))
	require.JSONEq(t, `123456`, string(fields["context_window"]))
	var instructions string
	require.NoError(t, json.Unmarshal(fields["base_instructions"], &instructions))
	require.Equal(t, codexInstructionsTemplateForModel("public-model"), instructions)
	require.NotEqual(t, deepSeekCodexInstructions, instructions)

	public := json.RawMessage(`{"slug":"public-model","display_name":"Public model","unknown":null}`)
	for _, source := range []string{"fixed", "official", "public"} {
		catalog := map[string]json.RawMessage{"public-model": public}
		var fixed, official, publicCatalog map[string]json.RawMessage
		switch source {
		case "fixed":
			fixed = catalog
		case "official":
			official = catalog
		case "public":
			publicCatalog = catalog
		}
		raw, metadataID := selectOpenAIGroupCodexDescriptorWithDeepSeekOverride("public-model", deepSeekFlashCyberCatalogModel, fixed, official, publicCatalog, true)
		require.Equal(t, "public-model", metadataID)
		require.Equal(t, public, raw)
	}
}

func requireDeepSeekCodexProfile(t *testing.T, raw json.RawMessage) {
	t.Helper()
	var model struct {
		Mode     string                       `json:"tool_mode"`
		Patch    string                       `json:"apply_patch_tool_type"`
		Search   *bool                        `json:"supports_search_tool"`
		Web      string                       `json:"web_search_tool_type"`
		Base     string                       `json:"base_instructions"`
		Messages configuredCodexModelMessages `json:"model_messages"`
	}
	require.NoError(t, json.Unmarshal(raw, &model))
	require.Equal(t, "code_mode_only", model.Mode)
	require.Equal(t, "freeform", model.Patch)
	require.NotNil(t, model.Search)
	require.False(t, *model.Search)
	require.Equal(t, "text_and_image", model.Web)
	require.Contains(t, model.Base, "You are Codex, an agent based on GPT-6. You and the user share one workspace,")
	require.Equal(t, deepSeekCodexInstructions, model.Base)
	require.Equal(t, model.Base, model.Messages.InstructionsTemplate)
}

func TestDeepSeekCyberCatalogSharesOnlyToolsAndInstructions(t *testing.T) {
	requireDeepSeekCodexProfile(t, deepSeekFlashCyberDescriptorJSON)
	for _, id := range []string{deepSeekFlashCyberCatalogModel, "deepseek-flash", "deepseek-v4-pro", "deepseek-v4.1-flash-1214", "deepseek-v4.1-flash-fast", "provider/deepseek-v4.1-flash-eco", "deepseek-flash-cyber-custom"} {
		body, err := BuildCodexModelsManifest([]string{id})
		require.NoError(t, err)
		raw := deepSeekCyberCatalogModels(t, body)[0]
		requireDeepSeekCodexProfile(t, raw)
		require.NotContains(t, string(raw), `"multi_agent_version":"v2"`)
	}
	other, err := BuildCodexModelsManifest([]string{"gpt-6-cyber", "not-deepseek-flash"})
	require.NoError(t, err)
	models := decodeCodexManifestModels(t, other)
	require.Len(t, models, 2)
	for _, model := range models {
		require.Equal(t, codexInstructionsTemplateForModel(model["slug"].(string)), model["base_instructions"])
		require.NotEqual(t, deepSeekCodexInstructions, model["base_instructions"])
		require.NotEqual(t, "code_mode_only", model["tool_mode"])
	}
	body, err := BuildCodexModelsManifest(nil)
	require.NoError(t, err)
	require.Empty(t, deepSeekCyberCatalogModels(t, body))
	before := string(deepSeekFlashCyberDescriptorJSON)
	_, err = projectDeepSeekFlashCyberDescriptor("private-model")
	require.NoError(t, err)
	require.Equal(t, before, string(deepSeekFlashCyberDescriptorJSON))
	require.JSONEq(t, `"deepseek-flash-cyber"`, string(deepSeekFlashCyberDescriptorFields["slug"]))
}

func TestDeepSeekCodexProfileOverridesStaleCatalogFields(t *testing.T) {
	const entry = `{"slug":"deepseek-v4.1-flash-1214","tool_mode":null,"apply_patch_tool_type":null,"supports_search_tool":true,"web_search_tool_type":"text","base_instructions":"old","model_messages":{"instructions_template":"old","extension":42},"truncation_policy":null}`
	source := []byte(`{"models":[` + entry + `]}`)
	merged, changed, err := mergeConfiguredCodexModelsManifest(source, nil, &Group{}, nil, nil, false)
	require.NoError(t, err)
	require.True(t, changed)
	_, changed, err = mergeConfiguredCodexModelsManifest(merged, nil, &Group{}, nil, nil, false)
	require.NoError(t, err)
	require.False(t, changed)
	apiKey, err := completeAPIKeyCodexModelsManifestMetadata(source, true, nil)
	require.NoError(t, err)
	alias, err := projectOfficialCodexDescriptor(json.RawMessage(entry), "private-model", "deepseek-v4.1-flash-1214", nil, codexModelMetadataOverride{})
	require.NoError(t, err)
	require.Equal(t, "private-model", parseRawJSONView(alias).Get("slug").String())
	for _, raw := range []json.RawMessage{deepSeekCyberCatalogModels(t, merged)[0], deepSeekCyberCatalogModels(t, apiKey)[0], alias} {
		requireDeepSeekCodexProfile(t, raw)
		require.Equal(t, int64(42), parseRawJSONView(raw).Get("model_messages.extension").Int())
		require.Equal(t, "tokens", parseRawJSONView(raw).Get("truncation_policy.mode").String())
	}
	account := deepSeekCyberCatalogAccount(t, PlatformOpenAI, `{"alias":"deepseek-v4.1-flash-fast"}`)
	body := convertOpenAIModelListToCodexManifestForAccount([]byte(`{"data":[{"id":"alias","tool_mode":null,"supports_search_tool":true,"apply_patch_tool_type":null}]}`), &account)
	requireDeepSeekCodexProfile(t, deepSeekCyberCatalogModels(t, body)[0])
}

func TestDeepSeekCyberCatalogOverrideOptIn(t *testing.T) {
	for _, platform := range []string{PlatformDeepseek, PlatformOpenAI, PlatformAnthropic, PlatformComposite} {
		t.Run(platform, func(t *testing.T) {
			accountPlatform := platform
			if platform == PlatformComposite {
				accountPlatform = PlatformDeepseek
			}
			account := deepSeekCyberCatalogAccount(t, accountPlatform, `{"deepseek-flash-cyber":"deepseek-flash-cyber","private-model":"deepseek-flash-cyber"}`)
			models := []string{deepSeekFlashCyberCatalogModel, "private-model"}
			legacy, err := buildCodexModelsManifestForAccounts(platform, models, []Account{account}, nil, nil, true)
			require.NoError(t, err)
			group := &Group{ID: 1, Platform: platform}
			disabled, err := buildCodexModelsManifestForAccounts(platform, models, []Account{account}, group, nil, true)
			require.NoError(t, err)
			require.JSONEq(t, string(legacy), string(disabled))
			require.NotContains(t, string(disabled), `"multi_agent_version":"v2"`)
			group.DeepSeekCyberCatalogOverride = true
			enabled, err := buildCodexModelsManifestForAccounts(platform, models, []Account{account}, group, nil, true)
			require.NoError(t, err)
			require.JSONEq(t, string(deepSeekFlashCyberDescriptorJSON), string(deepSeekCyberCatalogModels(t, enabled)[0]))
			for _, body := range [][]byte{disabled, enabled} {
				var catalog struct {
					Models []struct {
						Policy configuredCodexTruncationPolicy `json:"truncation_policy"`
					} `json:"models"`
				}
				require.NoError(t, json.Unmarshal(body, &catalog))
				require.Len(t, catalog.Models, 2)
				for _, model := range catalog.Models {
					require.Equal(t, configuredCodexTruncationPolicy{Mode: "tokens", Limit: 10_000}, model.Policy)
				}
			}
			group.DeepSeekCyberCatalogOverride = false
			restored, err := buildCodexModelsManifestForAccounts(platform, models, []Account{account}, group, nil, true)
			require.NoError(t, err)
			require.JSONEq(t, string(disabled), string(restored))
		})
	}
	_, overridden := codexUserModelDescriptorOverride(deepSeekFlashCyberCatalogModel)
	require.False(t, overridden, "group configuration must not change shared account sources")
}

func TestDeepSeekCyberCatalogOverrideCacheAndUpstreamPreservation(t *testing.T) {
	svc := new(OpenAIGatewayService)
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	account := deepSeekCyberCatalogAccount(t, PlatformOpenAI, `{"deepseek-flash-cyber":"deepseek-flash-cyber"}`)
	upstream := catalogFixture(`{"models":[{"slug":"deepseek-flash-cyber","display_name":"Provider original","context_window":42,"provider_field":null}]}`)
	load := func(etag string) *OpenAIModelsResponse {
		t.Helper()
		result, _, err := svc.cachedOpenAIGroupModelsCatalog(context.Background(), group, []Account{account}, []Account{account}, nil, upstream, upstream, etag, "", "same-accounts", true, nil)
		require.NoError(t, err)
		return result
	}
	disabled := load("")
	requireDeepSeekCodexProfile(t, deepSeekCyberCatalogModels(t, disabled.Body)[0])
	require.Contains(t, string(disabled.Body), `"display_name":"Provider original"`)
	require.Contains(t, string(disabled.Body), `"provider_field":null`)
	require.NotContains(t, string(disabled.Body), `"multi_agent_version":"v2"`)
	group.DeepSeekCyberCatalogOverride = true
	enabled := load(disabled.ETag)
	require.False(t, enabled.NotModified)
	require.NotEqual(t, disabled.ETag, enabled.ETag)
	require.JSONEq(t, string(deepSeekFlashCyberDescriptorJSON), string(deepSeekCyberCatalogModels(t, enabled.Body)[0]))
	require.True(t, load(enabled.ETag).NotModified)
	group.DeepSeekCyberCatalogOverride = false
	restored := load(enabled.ETag)
	require.False(t, restored.NotModified)
	require.Equal(t, disabled.ETag, restored.ETag)
	require.Equal(t, disabled.Body, restored.Body)
}
