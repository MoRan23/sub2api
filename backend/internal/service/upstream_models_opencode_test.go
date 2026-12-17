//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenCodeModelCatalog(t *testing.T) {
	raw, err := os.ReadFile("testdata/opencode_models.json")
	require.NoError(t, err)
	account := rawChatCompletionsTestAccount()
	account.Credentials["base_url"] = "https://opencode.ai/inference/go/openai/v1"
	repo := &upstreamModelMetadataRepoStub{}
	upstream := &httpUpstreamRecorder{responses: []*http.Response{{
		StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(raw)),
	}}}
	svc := &AccountTestService{accountRepo: repo, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}
	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), account)
	require.NoError(t, err)
	require.Len(t, catalog.Models, 37)
	require.Empty(t, catalog.Warnings)
	require.Len(t, upstream.requests, 1)
	require.Equal(t, account.ID, repo.accountID)
	persisted, err := json.Marshal(repo.updates)
	require.NoError(t, err)
	account.Extra = nil
	require.NoError(t, json.Unmarshal(persisted, &account.Extra))
	snapshot := account.GetUpstreamModelMetadataSnapshot()
	require.NotNil(t, snapshot)
	require.Len(t, snapshot.Models, 37)
	require.Equal(t, "upstream", snapshot.Source)
	require.EqualValues(t, 384_000, snapshot.Models["deepseek-v4.1-flash"].MaxOutputTokens)
	require.Empty(t, snapshot.Models["deepseek-v4.1-flash-fast"].DefaultReasoningLevel)

	options, err := candyTestUpstreamModelOptions(account, raw)
	require.NoError(t, err)
	require.Len(t, options, 30)
	for _, option := range options {
		metadata := snapshot.Models[option.ID]
		require.Equal(t, "chat", metadata.Type, option.ID)
		require.NotNil(t, metadata.Reasoning, option.ID)
		require.True(t, *metadata.Reasoning, option.ID)
		require.ElementsMatch(t, metadata.SupportedReasoningLevels, option.ReasoningEfforts, option.ID)
	}

	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: catalog.Models}}
	empty := catalogFixture(`{"models":[]}`)
	source := automaticCatalogFixture(t, group, account, string(raw))
	accounts := []Account{*account}
	standard, _, err := buildOpenAIGroupModelsCatalog(group, accounts, accounts, nil, empty, empty, "", false, nil, source)
	require.NoError(t, err)
	require.Len(t, gjson.GetBytes(standard.Body, "data").Array(), 37)
	full, _, err := buildOpenAIGroupModelsCatalog(group, accounts, accounts, nil, empty, empty, "", true, nil, source)
	require.NoError(t, err)
	require.NotEmpty(t, full.ETag)
	cached, _, err := buildOpenAIGroupModelsCatalog(group, accounts, accounts, nil, empty, empty, full.ETag, true, nil, source)
	require.NoError(t, err)
	require.True(t, cached.NotModified)
	single := &OpenAIModelsResponse{Body: raw, upstreamSourceBody: raw, convertedFromOpenAIModelList: true}
	require.NoError(t, (&OpenAIGatewayService{}).CompleteAPIKeyCodexModelsManifestForClient(single, account))
	for name, body := range map[string][]byte{"group": full.Body, "single": single.Body} {
		t.Run(name, func(t *testing.T) {
			models := decodeCodexManifestModels(t, body)
			require.Len(t, models, 30)
			images, audio := 0, 0
			var automatic []string
			defaults := map[string]string{"kimi-k3.1-pro": "max", "minimax-m4": "max", "subq-savant-1.4-free": "high", "deepseek-v4.1-flash-fast": "high"}
			for _, model := range models {
				id := model["slug"].(string)
				metadata := snapshot.Models[id]
				require.Equal(t, "chat", metadata.Type, id)
				require.EqualValues(t, metadata.ContextWindow, model["context_window"], id)
				require.ElementsMatch(t, metadata.InputModalities, model["input_modalities"], id)
				if slices.Contains(metadata.InputModalities, "image") {
					images++
				}
				if slices.Contains(metadata.InputModalities, "audio") {
					audio++
				}
				if level := defaults[id]; level != "" {
					require.Equal(t, level, model["default_reasoning_level"], id)
				}
				levels := effortsFromManifestModel(t, model)
				require.ElementsMatch(t, metadata.SupportedReasoningLevels, levels, id)
				if len(levels) == 0 {
					automatic = append(automatic, id)
					require.Nil(t, model["default_reasoning_level"], id)
				}
				for _, feature := range []string{"use_responses_lite", "supports_search_tool", "supports_image_detail_original"} {
					require.NotEqual(t, true, model[feature], "%s: %s", id, feature)
				}
			}
			require.ElementsMatch(t, []string{"longcat-2.5", "mimo-v2.6-flash", "mimo-v2.6-pro", "minimax-m3", "qwen3.7-plus", "iceman-contributor-free"}, automatic)
			require.Equal(t, 26, images)
			require.Equal(t, 3, audio)
		})
	}
}

func TestUpstreamModelPartialSnapshot(t *testing.T) {
	const raw = `{"data":[
		{"id":"automatic","reasoning":{"supported":true},"limit":{"context":456789}},
		{"id":"partial","input_modalities":["IMAGE/JPEG","image/png","audio/wav","application/pdf","video/mp4"]},
		{"id":"opaque","reasoning":"vendor","context_window":123456},
		{"id":"direct","reasoning":{"supported":true,"default":{"type":"effort","value":"max"},"effort":["minimal","max"]}},
		{"id":"invalid","capabilities":{"reasoning":{"supported":true,"default":{"type":"effort","value":"max"},"effort":["minimal","low"]}}},
		{"id":"no-chat","type":"decision"}
	]}`
	account := rawChatCompletionsTestAccount()
	account.Credentials["base_url"] = "https://upstream.example/v1"
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
		"automatic": {ContextWindow: 2000, InputModalities: []string{"text"}, SupportedReasoningLevels: []string{"high"}, DefaultReasoningLevel: "high"},
		"retired":   {ContextWindow: 100},
	}})
	upstream := &httpUpstreamRecorder{responses: []*http.Response{
		{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewBufferString(raw))},
		{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody},
	}}
	svc := &AccountTestService{accountRepo: &upstreamModelMetadataRepoStub{}, httpUpstream: upstream, cfg: upstreamModelSyncTestConfig()}
	catalog, err := svc.SyncUpstreamModelCatalog(context.Background(), account)
	require.NoError(t, err)
	require.Len(t, catalog.Warnings, 1)
	require.Equal(t, UpstreamModelMetadataPartialCode, catalog.Warnings[0].Code)
	snapshot := account.GetUpstreamModelMetadataSnapshot()
	require.NotNil(t, snapshot)
	require.Len(t, snapshot.Models, 6)
	require.NotContains(t, snapshot.Models, "retired")
	automatic := snapshot.Models["automatic"]
	require.EqualValues(t, 456789, automatic.ContextWindow)
	require.Equal(t, []string{"text"}, automatic.InputModalities)
	require.True(t, *automatic.Reasoning)
	require.Nil(t, automatic.SupportedReasoningLevels)
	require.Empty(t, automatic.DefaultReasoningLevel)
	require.Equal(t, []string{"image", "audio"}, snapshot.Models["partial"].InputModalities)
	require.EqualValues(t, 123456, snapshot.Models["opaque"].ContextWindow)
	require.Nil(t, snapshot.Models["opaque"].Reasoning)
	require.Equal(t, "max", snapshot.Models["direct"].DefaultReasoningLevel)
	require.Empty(t, snapshot.Models["invalid"].DefaultReasoningLevel)
	require.Equal(t, "decision", snapshot.Models["no-chat"].Type)
	options, err := candyTestUpstreamModelOptions(account, []byte(`{"data":[{"id":"no-chat"},{"id":"direct"}]}`))
	require.NoError(t, err)
	require.Len(t, options, 1)
	require.Equal(t, "direct", options[0].ID)
}

func TestAPIKeyCodexNativeLiveCapabilities(t *testing.T) {
	account := rawChatCompletionsTestAccount()
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
		"automatic":      {ContextWindow: 1000, InputModalities: []string{"text"}, SupportedReasoningLevels: []string{"low"}, DefaultReasoningLevel: "low"},
		"saved-decision": {Type: "decision"},
	}})
	response := catalogFixture(`{"models":[
		{"slug":"automatic","input_modalities":["text","image/webp","audio/mpeg","video/webm"],"capabilities":{"reasoning":{"supported":true}},"limit":{"context":345678},"supports_image_detail_original":true,"extension":null},
		{"slug":"native","reasoning":{"supported":true,"effort":["low","high"],"default":{"type":"effort","value":"high"}}},
		{"slug":"deepseek-v4.1-flash-fast","input_modalities":["application/pdf","video/mp4"],"supported_reasoning_levels":[{"effort":"high","hint":42}],"default_reasoning_level":null},
		{"slug":"saved-decision"},
		{"slug":"not-chat","type":"embedding"}
	]}`)
	require.NoError(t, (&OpenAIGatewayService{}).CompleteAPIKeyCodexModelsManifestForClient(response, account))
	models := decodeCodexManifestModels(t, response.Body)
	require.Len(t, models, 3)
	require.EqualValues(t, 345678, models[0]["context_window"])
	require.EqualValues(t, 345678, models[0]["max_context_window"])
	require.ElementsMatch(t, []string{"text", "image", "audio"}, models[0]["input_modalities"])
	require.Empty(t, effortsFromManifestModel(t, models[0]))
	require.NotContains(t, models[0], "default_reasoning_level")
	require.True(t, models[0]["supports_image_detail_original"].(bool))
	require.Contains(t, models[0], "extension")
	require.Equal(t, []string{"low", "high"}, effortsFromManifestModel(t, models[1]))
	require.Equal(t, "high", models[1]["default_reasoning_level"])
	require.Empty(t, models[2]["input_modalities"])
	require.Contains(t, models[2], "default_reasoning_level")
	require.Nil(t, models[2]["default_reasoning_level"])
	require.EqualValues(t, 42, gjson.GetBytes(response.Body, "models.2.supported_reasoning_levels.0.hint").Int())
}

func TestThirdPartyResponsesEffort(t *testing.T) {
	enabled, disabled := true, false
	for _, tc := range []struct {
		name, model, effort, want string
		reasoning                 *bool
		levels                    []string
		top, passthrough, policy  bool
	}{
		{name: "listed minimal", model: "muse-ember-1.1", effort: "minimal", want: "minimal", reasoning: &enabled, levels: []string{"minimal", "high"}},
		{name: "listed none", model: "hy4", effort: "none", want: "none", reasoning: &enabled, levels: []string{"none", "high"}},
		{name: "automatic", model: "longcat-2.5", effort: "none", want: "none", reasoning: &enabled},
		{name: "unknown", model: "unknown", effort: "none", want: "none"},
		{name: "unknown top level", model: "unknown", effort: "none", want: "none", top: true},
		{name: "unknown minimal", model: "unknown", effort: "minimal", want: "minimal"},
		{name: "GPT alias", model: "gpt-6.3-astra", effort: "minimal", want: "minimal"},
		{name: "placeholder", model: "no-thinking", effort: "none", reasoning: &disabled},
		{name: "mapped target placeholder", model: "alias", effort: "none", reasoning: &disabled, top: true},
		{name: "only strip none", model: "no-thinking", effort: "minimal", want: "minimal", reasoning: &disabled},
		{name: "passthrough", model: "hy4-flash", effort: "none", want: "none", passthrough: true},
		{name: "admin mapping and ceiling", model: "hy4", effort: "none", want: "high", policy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := rawChatCompletionsTestAccount()
			target := tc.model
			if target == "alias" {
				require.NoError(t, json.Unmarshal([]byte(`{"model_mapping":{"alias":"no-thinking"}}`), &account.Credentials))
				target = "no-thinking"
			}
			if tc.reasoning != nil {
				account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
					target: {ID: target, Reasoning: tc.reasoning, SupportedReasoningLevels: tc.levels},
				}})
			}
			if tc.passthrough {
				require.NoError(t, json.Unmarshal([]byte(`{"openai_passthrough":true}`), &account.Extra))
			}
			fields, path := `"reasoning":{"summary":"auto","effort":%q}`, "reasoning.effort"
			if tc.top {
				fields, path = `"reasoning_effort":%q`, "reasoning_effort"
			}
			body := []byte(fmt.Sprintf(`{"model":%q,"input":"hi",`+fields+`}`, tc.model, tc.effort))
			if tc.policy {
				normalized, changed, err := ApplyOpenAIReasoningEffortPolicy(body, "high", []ReasoningEffortMapping{{From: "none", To: "max"}}, ReasoningEffortOverLimitDowngrade)
				require.NoError(t, err)
				require.True(t, changed)
				body = normalized
			}
			upstream := &httpUpstreamRecorder{err: errors.New("capture")}
			gateway := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
			c := adaptiveProtocolTestContext("/v1/responses", body)
			_, _ = gateway.Forward(context.Background(), c, account, body)
			require.NotNil(t, upstream.lastReq)
			require.Equal(t, "/v1/responses", upstream.lastReq.URL.Path)
			require.Equal(t, target, gjson.GetBytes(upstream.lastBody, "model").String())
			effort := gjson.GetBytes(upstream.lastBody, path)
			require.Equal(t, tc.want != "", effort.Exists())
			require.Equal(t, tc.want, effort.String())
			if !tc.top {
				require.Equal(t, "auto", gjson.GetBytes(upstream.lastBody, "reasoning.summary").String())
			}
		})
	}
}

func TestOpenAIGroupCatalogPinnedMembershipAndPerAccountCapabilities(t *testing.T) {
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	api := rawChatCompletionsTestAccount()
	official := catalogFixture(`{"models":[{"slug":"shared","context_window":200000,"supported_reasoning_levels":[{"effort":"low"},{"effort":"high"}]}]}`)
	first := groupCatalogAccount(2, nil)
	first.Type = AccountTypeOAuth
	official.catalogAccountID = first.ID
	second := groupCatalogAccount(3, nil)
	second.Type = AccountTypeOAuth
	second.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
		"shared": {ContextWindow: 400000, InputModalities: []string{"text", "image"}, SupportedReasoningLevels: []string{"high", "max"}},
	}})
	list := `{"data":[{"id":"shared","context_window":1000000,"input_modalities":["text","image/jpeg","audio/mpeg"],"supported_reasoning_levels":["low","high","max"]}]}`
	fixed := []pinnedOpenAIModelsResult{automaticCatalogFixture(t, group, api, list)}
	public := catalogFixture(`{"models":[]}`)
	for _, tc := range []struct {
		routes         []int64
		window         int
		levels, inputs []string
	}{
		{nil, 200000, []string{"high"}, []string{"text", "image"}},
		{[]int64{api.ID, second.ID}, 400000, []string{"high", "max"}, []string{"text", "image"}},
		{[]int64{api.ID}, 1000000, []string{"low", "high", "max"}, []string{"text", "image", "audio"}},
	} {
		group.ModelRoutingEnabled = len(tc.routes) > 0
		group.ModelRouting = map[string][]int64{"shared": tc.routes}
		response, _, err := buildOpenAIGroupModelsCatalog(group, []Account{*api, first, second}, []Account{*api}, fixed, official, public, "", true, api)
		require.NoError(t, err)
		models := decodeCodexManifestModels(t, response.Body)
		require.Len(t, models, 1)
		require.EqualValues(t, tc.window, models[0]["context_window"])
		require.Equal(t, tc.levels, effortsFromManifestModel(t, models[0]))
		require.ElementsMatch(t, tc.inputs, models[0]["input_modalities"])
	}
}

func TestOpenAIGroupCatalogNonChatSnapshotOnly(t *testing.T) {
	account := groupCatalogAccount(1, nil)
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: map[string]UpstreamModelMetadata{
		"router": {Type: "decision"},
	}})
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"router"}}}
	empty := catalogFixture(`{"models":[]}`)
	accounts := []Account{account}
	codex, _, err := buildOpenAIGroupModelsCatalog(group, accounts, accounts, nil, empty, empty, "", true, nil)
	require.NoError(t, err)
	require.Empty(t, decodeCodexManifestModels(t, codex.Body))
	standard, _, err := buildOpenAIGroupModelsCatalog(group, accounts, accounts, nil, empty, empty, "", false, nil)
	require.NoError(t, err)
	require.Equal(t, "router", gjson.GetBytes(standard.Body, "data.0.id").String())
}

func TestOpenAIGroupCatalogMediaOnlyInStandardList(t *testing.T) {
	group := &Group{ID: 1, Platform: PlatformOpenAI}
	accounts := []Account{groupCatalogAccount(1, nil)}
	empty := catalogFixture(`{"models":[]}`)
	standard, _, err := buildOpenAIGroupModelsCatalog(group, accounts, accounts, nil, empty, empty, "", false, nil)
	require.NoError(t, err)
	require.True(t, gjson.GetBytes(standard.Body, `data.#(id=="gpt-image-2.6-flare")`).Exists())
	codex, _, err := buildOpenAIGroupModelsCatalog(group, accounts, accounts, nil, empty, empty, "", true, nil)
	require.NoError(t, err)
	require.Empty(t, decodeCodexManifestModels(t, codex.Body))
}

func TestOpenCodeModelCatalogRoutedLuna(t *testing.T) {
	const id = "gpt-6-luna"
	raw, err := os.ReadFile("testdata/opencode_models.json")
	require.NoError(t, err)
	_, metadata, err := extractUpstreamModelCatalog(raw, false)
	require.NoError(t, err)
	account := rawChatCompletionsTestAccount()
	account.SetUpstreamModelMetadataSnapshot(UpstreamModelMetadataSnapshot{Models: metadata})
	oauth := groupCatalogAccount(2, nil)
	oauth.Type = AccountTypeOAuth
	group := &Group{ID: 2, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{id}}}
	official := catalogFixture(`{"models":[{"slug":"gpt-6-luna","context_window":272000,"max_context_window":872000,"input_modalities":["text"],"supported_reasoning_levels":[{"effort":"low","vendor":1},{"effort":"medium"},{"effort":"high"}],"default_reasoning_level":"medium","use_responses_lite":true,"supports_search_tool":true,"supports_image_detail_original":true}]}`)
	accounts := []Account{oauth, *account, groupCatalogAccount(3, nil)}
	for _, exclusive := range []bool{false, true} {
		group.ModelRoutingEnabled = exclusive
		group.ModelRouting = map[string][]int64{id: {account.ID}}
		result, _, err := buildOpenAIGroupModelsCatalog(group, accounts, accounts, nil, official, catalogFixture(`{"models":[]}`), "", true, &oauth)
		require.NoError(t, err)
		models := decodeCodexManifestModels(t, result.Body)
		require.Len(t, models, 1)
		model := models[0]
		require.Equal(t, false, model["use_responses_lite"])
		require.Equal(t, false, model["supports_search_tool"])
		require.Equal(t, false, model["supports_image_detail_original"])
		if exclusive {
			require.EqualValues(t, 1_050_000, model["context_window"])
			require.EqualValues(t, 1_050_000, model["max_context_window"])
			require.ElementsMatch(t, []string{"text", "image"}, model["input_modalities"])
			require.Equal(t, metadata[id].SupportedReasoningLevels, effortsFromManifestModel(t, model))
			continue
		}
		require.EqualValues(t, 272_000, model["context_window"])
		require.EqualValues(t, 872_000, model["max_context_window"])
		require.ElementsMatch(t, []string{"text"}, model["input_modalities"])
		require.Equal(t, []string{"low", "medium", "high"}, effortsFromManifestModel(t, model))
		require.EqualValues(t, 1, gjson.GetBytes(result.Body, "models.0.supported_reasoning_levels.0.vendor").Int())
	}
}
