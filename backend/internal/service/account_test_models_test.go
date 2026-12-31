package service

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func registerOAuthPickerAccountFixture(t *testing.T, svc *AccountTestService, account *Account) {
	t.Helper()
	// Discovery reloads the same account credential snapshot used by the picker;
	// both services therefore need the repository, including background refreshes.
	registerAuxiliaryOSFixture(t, svc.openAIGatewayService, account)
	svc.accountRepo = svc.openAIGatewayService.accountRepo
}

func TestFetchOpenAIAccountModelsOAuthPopulatesPickerFields(t *testing.T) {
	_, calls := newCodexModelsOAuthCacheServer(t, `{"models":[
		{"slug":"new-oauth-model","display_name":"New OAuth Model"},
		{"slug":"gpt-5.6-sol"},
		{"slug":"blank-display-name","display_name":"   "},
		{"slug":"gpt-6-astra"}
	]}`)
	gateway := &OpenAIGatewayService{}
	svc := &AccountTestService{openAIGatewayService: gateway}
	account := newCodexModelsTestAccount()
	registerOAuthPickerAccountFixture(t, svc, account)
	ctx := context.Background()

	before, err := gateway.FetchOpenAIModelsList(ctx, account)
	require.NoError(t, err)
	models, err := svc.FetchOpenAIAccountModels(ctx, account)
	require.NoError(t, err)
	require.Greater(t, len(models), 2)
	// Upstream display name wins; a missing one falls back to the local catalog name,
	// then to the raw slug.
	for i, expected := range []struct{ id, displayName string }{
		{id: "new-oauth-model", displayName: "New OAuth Model"},
		{id: "gpt-5.6-sol", displayName: "GPT-5.6 Sol"},
		{id: "blank-display-name", displayName: "blank-display-name"},
		{id: "gpt-6-astra", displayName: "GPT-6 Astra"},
	} {
		require.Equal(t, expected.id, models[i].ID)
		require.Equal(t, expected.displayName, models[i].DisplayName)
		require.Equal(t, "model", models[i].Type)
	}
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	require.Contains(t, ids, "gpt-image-2.5-flare")
	require.Contains(t, ids, "gpt-image-2.5-sunburst")

	after, err := gateway.FetchOpenAIModelsList(ctx, account)
	require.NoError(t, err)
	require.Equal(t, before.Body, after.Body, "picker fields must not change the shared catalog")
	require.Contains(t, string(after.Body), `"display_name":"New OAuth Model"`, "the shared catalog keeps the upstream display name")
	require.EqualValues(t, 1, calls.Load(), "picker must reuse the shared discovery cache")
}

func TestFetchOpenAIAccountModelsOAuthCacheUsesOSAndAuthorization(t *testing.T) {
	_, calls := newCodexModelsOAuthCacheServer(t, `{"models":[{"slug":"model"}]}`)
	account, repo := oauthOSCredentialFixture(t)
	gateway := &OpenAIGatewayService{accountRepo: repo}
	svc := &AccountTestService{accountRepo: repo, openAIGatewayService: gateway}
	ctx := context.Background()

	_, err := gateway.FetchOpenAIModelsList(ctx, account)
	require.NoError(t, err)
	_, err = svc.FetchOpenAIAccountModels(ctx, account)
	require.NoError(t, err)
	require.EqualValues(t, 1, calls.Load(), "raw discovery and the picker must share the default OS and authorization cache")

	_, err = svc.FetchOpenAIAccountModels(ctx, account, OpenAIOSLinux)
	require.NoError(t, err)
	require.EqualValues(t, 2, calls.Load(), "a distinct OS identity must retain its own catalog cache")
	linux, err := ResolveOpenAIOAuthCredentialAccount(ctx, repo, account, OpenAIOSLinux)
	require.NoError(t, err)
	_, err = gateway.FetchOpenAIModelsList(ctx, linux)
	require.NoError(t, err)
	require.EqualValues(t, 2, calls.Load(), "direct discovery must reuse a picker-populated cache for the same OS")

	// Reauthorization can keep the same token text; the generation still fences
	// old catalogs independently of the request Authorization header.
	repo.slots[OpenAIOSLinux].AuthorizationGeneration = "next-shared-generation"
	_, err = svc.FetchOpenAIAccountModels(ctx, account, OpenAIOSLinux)
	require.NoError(t, err)
	require.EqualValues(t, 3, calls.Load(), "a new authorization must not reuse the previous generation's catalog")
	_, err = gateway.FetchOpenAIModelsList(ctx, account)
	require.NoError(t, err)
	require.EqualValues(t, 4, calls.Load(), "reauthorization also invalidates the other OS catalog partition")
	_, err = svc.FetchOpenAIAccountModels(ctx, account)
	require.NoError(t, err)
	require.EqualValues(t, 4, calls.Load(), "the default picker reuses direct discovery after reauthorization")
}

func TestFetchOpenAIAccountModelsAPIKeyPopulatesPickerFields(t *testing.T) {
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		return ordinaryModelsUpstreamResponse(`{"data":[
			{"id":"new-api-model","owned_by":"provider","created":123},
			{"id":"blank-label","display_name":"  ","type":""},
			{"id":"named-model","display_name":"Provider Model","type":"model"}
		]}`), nil
	}})
	svc := &AccountTestService{openAIGatewayService: gateway}
	models, err := svc.FetchOpenAIAccountModels(context.Background(), newCodexModelsAPIKeyTestAccount("https://models.example/v1"))
	require.NoError(t, err)
	require.Len(t, models, 3)
	for i, name := range []string{"new-api-model", "blank-label", "Provider Model"} {
		require.Equal(t, name, models[i].DisplayName)
		require.Equal(t, "model", models[i].Type)
	}
	require.Equal(t, "provider", models[0].OwnedBy)
	require.EqualValues(t, 123, models[0].Created)
	require.Equal(t, "named-model", models[2].ID)
}

func TestFetchOpenAIAccountModelsAPIKeyAppliesAccountModelMapping(t *testing.T) {
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		return ordinaryModelsUpstreamResponse(`{"data":[
			{"id":"upstream-target","owned_by":"provider","created":123},
			{"id":"direct-model","owned_by":"provider"},
			{"id":"unconfigured-model","owned_by":"provider"}
		]}`), nil
	}})
	svc := &AccountTestService{openAIGatewayService: gateway}
	account := newCodexModelsAPIKeyTestAccount("https://models.example/v1")
	account.Credentials["model_mapping"] = map[string]any{
		"configured-alias": "upstream-target",
		"direct-model":     "direct-model",
	}

	models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
	require.NoError(t, err)
	require.Len(t, models, 2)
	ids := []string{models[0].ID, models[1].ID}
	require.ElementsMatch(t, []string{"configured-alias", "direct-model"}, ids)
	require.NotContains(t, ids, "unconfigured-model")
	alias := models[0]
	if alias.ID != "configured-alias" {
		alias = models[1]
	}
	require.Equal(t, "configured-alias", alias.ID)
	require.Equal(t, "configured-alias", alias.DisplayName)
	require.Equal(t, "provider", alias.OwnedBy)
	require.EqualValues(t, 123, alias.Created)
}

// A compatible upstream may serve only text models from /v1/models while the
// account's explicit mapping still routes to GPT image models. The test picker
// must offer those configured image models, and nothing this account did not
// configure.
func TestFetchOpenAIAccountModelsAPIKeyKeepsMappedImageModels(t *testing.T) {
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		return ordinaryModelsUpstreamResponse(`{"data":[
			{"id":"gpt-5.6-sol","owned_by":"provider"},
			{"id":"gpt-6.3-astra","owned_by":"provider"}
		]}`), nil
	}})
	svc := &AccountTestService{openAIGatewayService: gateway}
	account := newCodexModelsAPIKeyTestAccount("https://models.example/v1")
	account.Credentials["model_mapping"] = map[string]any{
		"gpt-image-2":            "gpt-image-2",
		"gpt-image-2.5-flare":    "gpt-image-2.5-flare",
		"gpt-image-2.5-sunburst": "gpt-image-2.5-sunburst",
		"gpt-image-2.6-flare":    "gpt-image-2.6-flare",
		"gpt-image-2.6-sunburst": "gpt-image-2.6-sunburst",
		"paint":                  "gpt-image-2.5-flare",
	}

	models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []string{
		"gpt-image-2", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst",
		"gpt-image-2.6-flare", "gpt-image-2.6-sunburst", "paint",
	}, pickerModelIDs(models))

	byID := make(map[string]openai.Model, len(models))
	for _, model := range models {
		byID[model.ID] = model
	}
	require.Equal(t, "GPT Image 2.6 Sunburst", byID["gpt-image-2.6-sunburst"].DisplayName)
	require.Equal(t, "paint", byID["paint"].DisplayName)
	for _, id := range []string{"gpt-image-2.6-sunburst", "paint"} {
		require.Equal(t, "openai", byID[id].OwnedBy)
		require.Equal(t, "model", byID[id].Type)
		require.Equal(t, "model", byID[id].Object)
	}
	require.NotContains(t, pickerModelIDs(models), "gpt-image-1", "unconfigured local image models stay out")
	require.NotContains(t, pickerModelIDs(models), "gpt-5.6-sol", "catalog text models outside the mapping stay filtered")
}

// With filtered passthrough the mapping keys are the account allowlist and the
// public name is sent unchanged. Configured image keys missing from the
// upstream catalog must therefore appear just like in mapping mode.
func TestFetchOpenAIAccountModelsAPIKeyPassthroughFilterKeepsAllowlistedImageModels(t *testing.T) {
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		return ordinaryModelsUpstreamResponse(`{"data":[
			{"id":"gpt-5.6-sol","owned_by":"provider"},
			{"id":"gpt-6.3-astra","owned_by":"provider"}
		]}`), nil
	}})
	svc := &AccountTestService{openAIGatewayService: gateway}
	account := newCodexModelsAPIKeyTestAccount("https://models.example/v1")
	account.Extra = map[string]any{"openai_passthrough": true, "openai_passthrough_model_filter": true}
	account.Credentials["model_mapping"] = map[string]any{
		"gpt-5.6-sol":            "gpt-5.6-sol",
		"gpt-image-2":            "gpt-image-2",
		"gpt-image-2.5-flare":    "gpt-image-2.5-flare",
		"gpt-image-2.5-sunburst": "gpt-image-2.5-sunburst",
		"gpt-image-2.6-flare":    "gpt-image-2.6-flare",
		"gpt-image-2.6-sunburst": "gpt-image-2.6-sunburst",
		"paint":                  "gpt-image-2.5-flare",
		"gpt-unlisted-text":      "gpt-unlisted-text",
	}

	models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []string{
		"gpt-5.6-sol",
		"gpt-image-2", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst",
		"gpt-image-2.6-flare", "gpt-image-2.6-sunburst",
	}, pickerModelIDs(models))
	require.NotContains(t, pickerModelIDs(models), "gpt-6.3-astra", "catalog entries outside the allowlist stay filtered")
	require.NotContains(t, pickerModelIDs(models), "paint", "passthrough sends the public name, not the mapping target")
	require.NotContains(t, pickerModelIDs(models), "gpt-unlisted-text", "this fix stays scoped to configured image models")
	require.NotContains(t, pickerModelIDs(models), "gpt-image-1", "unconfigured local image models stay out")
}

// An image-shaped mapping key whose target is not an image model must not be
// synthesized when that target is missing from the catalog.
func TestFetchOpenAIAccountModelsAPIKeyDoesNotSynthesizeImagesFromTextTargets(t *testing.T) {
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		return ordinaryModelsUpstreamResponse(`{"data":[{"id":"gpt-6-astra","owned_by":"provider"}]}`), nil
	}})
	svc := &AccountTestService{openAIGatewayService: gateway}
	account := newCodexModelsAPIKeyTestAccount("https://models.example/v1")
	account.Credentials["model_mapping"] = map[string]any{
		"gpt-image-2.5-lookalike": "missing-text-target",
		"gpt-image-2.6-sunburst":  "missing-text-target",
	}

	models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
	require.NoError(t, err)
	require.Empty(t, models, "a missing text target must not become a testable image choice")
}

func TestFetchOpenAIAccountModelsAPIKeyTrimsImageMappingTargetsAndSkipsBlankKeys(t *testing.T) {
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		return ordinaryModelsUpstreamResponse(`{"data":[{"id":"gpt-6-astra","owned_by":"provider"}]}`), nil
	}})
	svc := &AccountTestService{openAIGatewayService: gateway}
	account := newCodexModelsAPIKeyTestAccount("https://models.example/v1")
	account.Credentials["model_mapping"] = map[string]any{
		"   ":   "gpt-image-2",
		"paint": "  gpt-image-2.6-sunburst  ",
	}

	models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []string{"paint"}, pickerModelIDs(models))
}

func TestFetchOpenAIAccountModelsPreservesEmptyCatalog(t *testing.T) {
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		return ordinaryModelsUpstreamResponse(`{"data":[]}`), nil
	}})
	svc := &AccountTestService{openAIGatewayService: gateway}
	models, err := svc.FetchOpenAIAccountModels(context.Background(), newCodexModelsAPIKeyTestAccount("https://models.example/v1"))
	require.NoError(t, err)
	require.Empty(t, models, "an empty upstream catalog must not become a static model list")
}

func TestFetchOpenAIAccountModelsOAuthLabelsLocalImageModelsLikeUpstream(t *testing.T) {
	newCodexModelsOAuthCacheServer(t, `{"models":[{"slug":"gpt-5.6-sol"}]}`)
	svc := &AccountTestService{openAIGatewayService: &OpenAIGatewayService{}}
	account := newCodexModelsTestAccount()
	registerOAuthPickerAccountFixture(t, svc, account)
	// This case is about label sources, so it must configure the upstream slug it
	// asserts on: the picker is scoped to the account mapping, and an unconfigured
	// slug is intentionally absent (see the exclusion test below).
	account.Credentials["model_mapping"] = map[string]any{
		"gpt-5.6-sol":         "gpt-5.6-sol",
		"gpt-image-2.5-flare": "gpt-image-2.5-flare",
	}
	models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
	require.NoError(t, err)
	byID := make(map[string]string, len(models))
	for _, model := range models {
		byID[model.ID] = model.DisplayName
	}
	require.Equal(t, "GPT-5.6 Sol", byID["gpt-5.6-sol"], "upstream slug must not be the only label source")
	require.Equal(t, "GPT Image 2.5 Flare", byID["gpt-image-2.5-flare"], "locally added models use the same naming rule")
}

func TestFetchOpenAIAccountModelsOAuthRespectsImageAllowlist(t *testing.T) {
	newCodexModelsOAuthCacheServer(t, `{"models":[{"slug":"gpt-6-astra"}]}`)
	svc := &AccountTestService{openAIGatewayService: &OpenAIGatewayService{}}
	account := newCodexModelsTestAccount()
	registerOAuthPickerAccountFixture(t, svc, account)
	account.Credentials["model_mapping"] = map[string]any{"gpt-image-2.5-flare": "gpt-image-2.5-flare"}
	models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
	require.NoError(t, err)
	ids := []string{}
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	require.Contains(t, ids, "gpt-image-2.5-flare")
	require.NotContains(t, ids, "gpt-image-2.5-sunburst")
}

func pickerModelIDs(models []openai.Model) []string {
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

// The picker is scoped to the account mapping: an upstream slug the account does
// not configure must not become a testable choice.
func TestFetchOpenAIAccountModelsOAuthExcludesUnconfiguredTextModels(t *testing.T) {
	newCodexModelsOAuthCacheServer(t, `{"models":[{"slug":"gpt-5.6-sol"},{"slug":"gpt-6-astra"}]}`)
	svc := &AccountTestService{openAIGatewayService: &OpenAIGatewayService{}}
	account := newCodexModelsTestAccount()
	registerOAuthPickerAccountFixture(t, svc, account)
	account.Credentials["model_mapping"] = map[string]any{"gpt-5.6-sol": "gpt-5.6-sol"}

	models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []string{"gpt-5.6-sol"}, pickerModelIDs(models))
}

// An alias may point at a local image model that Codex discovery never lists, so
// the picker has to resolve the target before deciding to offer the public name.
func TestFetchOpenAIAccountModelsOAuthLocalImageAlias(t *testing.T) {
	newCodexModelsOAuthCacheServer(t, `{"models":[{"slug":"gpt-6-astra"}]}`)
	svc := &AccountTestService{openAIGatewayService: &OpenAIGatewayService{}}
	account := newCodexModelsTestAccount()
	registerOAuthPickerAccountFixture(t, svc, account)
	account.Credentials["model_mapping"] = map[string]any{"paint": "gpt-image-2.5-flare"}

	models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []string{"paint"}, pickerModelIDs(models))
	require.Equal(t, "paint", models[0].DisplayName)
}

// Image-shaped aliases whose target is text must not be synthesized as image
// models. This fork still exposes every concrete administrator-configured alias
// when discovery omits its target, using the configured-model fallback label.
func TestFetchOpenAIAccountModelsOAuthImageNamesMappedToText(t *testing.T) {
	for _, publicID := range []string{"gpt-image-2.5-lookalike", "gpt-image-2.5-flare"} {
		for _, target := range []string{"text-target-missing", "gpt-6-astra"} {
			t.Run(publicID+"/"+target, func(t *testing.T) {
				newCodexModelsOAuthCacheServer(t, `{"models":[{"slug":"gpt-6-astra","display_name":"Upstream Text Model"}]}`)
				svc := &AccountTestService{openAIGatewayService: &OpenAIGatewayService{}}
				account := newCodexModelsTestAccount()
				registerOAuthPickerAccountFixture(t, svc, account)
				account.Credentials["model_mapping"] = map[string]any{publicID: target}

				models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
				require.NoError(t, err)
				if target == "text-target-missing" {
					require.Equal(t, []string{publicID}, pickerModelIDs(models), "keep the explicit configured alias without adding unrelated image models")
					require.Equal(t, openaiCodexDisplayName(publicID), models[0].DisplayName)
					return
				}
				require.Equal(t, []string{publicID}, pickerModelIDs(models))
				require.Equal(t, publicID, models[0].DisplayName, "a real text target uses the projected alias label")
			})
		}
	}
}

func TestFetchOpenAIAccountModelsOAuthPassthroughIgnoresMappingTargets(t *testing.T) {
	for _, flag := range []string{"openai_passthrough", "openai_oauth_passthrough"} {
		t.Run(flag, func(t *testing.T) {
			newCodexModelsOAuthCacheServer(t, `{"models":[{"slug":"gpt-6-astra"}]}`)
			svc := &AccountTestService{openAIGatewayService: &OpenAIGatewayService{}}
			account := newCodexModelsTestAccount()
			registerOAuthPickerAccountFixture(t, svc, account)
			account.Extra = map[string]any{flag: true}
			account.Credentials["model_mapping"] = map[string]any{
				"gpt-image-custom":    "text-target-missing",
				"gpt-image-2.5-flare": "text-target-missing",
				"paint":               "gpt-image-2.5-flare",
			}

			models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
			require.NoError(t, err)
			ids := pickerModelIDs(models)
			require.Contains(t, ids, "gpt-6-astra", "passthrough preserves the upstream catalog")
			require.Contains(t, ids, "gpt-image-2.5-flare")
			require.Contains(t, ids, "gpt-image-2.5-sunburst")
			require.Contains(t, ids, "gpt-image-custom", "preserve existing native image choices in passthrough")
			require.NotContains(t, ids, "paint", "passthrough must not revive a stale mapping alias")
		})
	}
}

func TestFetchOpenAIAccountModelsAPIKeyPassthroughIgnoresMapping(t *testing.T) {
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		return ordinaryModelsUpstreamResponse(`{"data":[{"id":"target"},{"id":"other"}]}`), nil
	}})
	svc := &AccountTestService{openAIGatewayService: gateway}
	account := newCodexModelsAPIKeyTestAccount("https://models.example/v1")
	account.Extra = map[string]any{"openai_passthrough": true}
	account.Credentials["model_mapping"] = map[string]any{
		"paint":                  "gpt-image-2.5-flare",
		"gpt-image-2.6-sunburst": "gpt-image-2.6-sunburst",
	}

	models, err := svc.FetchOpenAIAccountModels(context.Background(), account)
	require.NoError(t, err)
	require.Equal(t, []string{"target", "other"}, pickerModelIDs(models),
		"unfiltered passthrough ignores the mapping, including configured image models")
}

func TestFetchOpenAIAccountModelsMappingChangesReuseRawCache(t *testing.T) {
	var calls atomic.Int32
	gateway := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(_ *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		calls.Add(1)
		return ordinaryModelsUpstreamResponse(`{"data":[
			{"id":"target","owned_by":"provider","created":123},
			{"id":"gpt-a","owned_by":"source-a-provider","created":789},
			{"id":"gpt-special","owned_by":"source-special-provider","created":987},
			{"id":"other","owned_by":"other-provider","created":456}
		]}`), nil
	}})
	svc := &AccountTestService{openAIGatewayService: gateway}
	account := newCodexModelsAPIKeyTestAccount("https://models.example/v1")
	account.Credentials["model_mapping"] = map[string]any{"gpt-*": "target", "gpt-special": "other"}
	ctx := context.Background()

	before, err := gateway.FetchOpenAIModelsList(ctx, account)
	require.NoError(t, err)
	original := append([]byte(nil), before.Body...)
	models, err := svc.FetchOpenAIAccountModels(ctx, account)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"gpt-a", "gpt-special"}, pickerModelIDs(models))
	for _, model := range models {
		switch model.ID {
		case "gpt-a":
			require.EqualValues(t, 789, model.Created)
			require.Equal(t, "source-a-provider", model.OwnedBy)
		case "gpt-special":
			require.EqualValues(t, 987, model.Created, "an existing public source keeps its own descriptor even with an exact mapping")
			require.Equal(t, "source-special-provider", model.OwnedBy)
		}
	}

	account.Credentials["model_mapping"] = map[string]any{"second": "other"}
	models, err = svc.FetchOpenAIAccountModels(ctx, account)
	require.NoError(t, err)
	require.Equal(t, []string{"second"}, pickerModelIDs(models), "mapping changes apply without refreshing discovery")
	require.EqualValues(t, 456, models[0].Created, "an alias without a source descriptor inherits its unique target")
	require.Equal(t, "other-provider", models[0].OwnedBy)
	after, err := gateway.FetchOpenAIModelsList(ctx, account)
	require.NoError(t, err)
	require.Equal(t, original, after.Body, "projection must not mutate the shared catalog")
	require.EqualValues(t, 1, calls.Load(), "both mappings must reuse the same discovery cache")
}
