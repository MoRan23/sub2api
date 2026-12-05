package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func modelCatalogResponse(status int, body, etag string) *http.Response {
	header := make(http.Header)
	if etag != "" {
		header.Set("ETag", etag)
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func TestAPIKeyModelCatalogDefaultUsesOneCodexRequest(t *testing.T) {
	for _, scenario := range []struct {
		baseURL string
		wantURL string
	}{
		{baseURL: "", wantURL: "https://api.openai.com/codex/models?client_version=0.174.0"},
		{baseURL: "https://api.openai.com/v1", wantURL: "https://api.openai.com/codex/models?client_version=0.174.0"},
		{baseURL: "https://provider.example", wantURL: "https://provider.example/codex/models?client_version=0.174.0"},
		{baseURL: "https://provider.example/tenant/v1?tenant=acme", wantURL: "https://provider.example/tenant/codex/models?client_version=0.174.0&tenant=acme"},
		{baseURL: "https://provider.example/v4", wantURL: "https://provider.example/codex/models?client_version=0.174.0"},
		{baseURL: "https://provider.example/tenant/codex/models?tenant=acme", wantURL: "https://provider.example/tenant/codex/models?client_version=0.174.0&tenant=acme"},
	} {
		t.Run(scenario.baseURL, func(t *testing.T) {
			var urls []string
			svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				urls = append(urls, req.URL.String())
				return modelCatalogResponse(http.StatusOK, `{"data":[{"id":"gpt-6.2-sol"}]}`, `"standard-v1"`), nil
			}})
			account := newCodexModelsAPIKeyTestAccount(scenario.baseURL)
			first, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
			require.NoError(t, err)
			require.Equal(t, []string{"gpt-6.2-sol"}, codexManifestModelSlugs(t, first.Body))
			cached, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", first.ETag)
			require.NoError(t, err)
			require.True(t, cached.NotModified)
			require.Equal(t, []string{scenario.wantURL}, urls)
		})
	}
}

func TestAPIKeyModelCatalogUsesCompleteCustomURL(t *testing.T) {
	var urls, authorization []string
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		urls = append(urls, req.URL.String())
		authorization = append(authorization, req.Header.Get("Authorization"))
		return modelCatalogResponse(http.StatusOK, `{"models":[{"slug":"custom-model","base_instructions":"provider prompt"}]}`, `"catalog-v1"`), nil
	}})
	account := newCodexModelsAPIKeyTestAccount("https://inference.example/v1")
	account.Credentials["model_catalog_url"] = "https://catalog.example/tenant/catalog.json?tenant=acme&client_version=old&filter=a%2Fb"
	_, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
	require.NoError(t, err)
	standard, err := svc.FetchOpenAIModelsList(context.Background(), account)
	require.NoError(t, err)
	require.JSONEq(t, `{"object":"list","data":[{"id":"custom-model","object":"model","created":0,"owned_by":"openai"}]}`, string(standard.Body))
	require.Equal(t, []string{
		"https://catalog.example/tenant/catalog.json?client_version=0.174.0&filter=a%2Fb&tenant=acme",
		"https://catalog.example/tenant/catalog.json?tenant=acme&client_version=old&filter=a%2Fb",
	}, urls)
	require.Equal(t, []string{"Bearer sk-upstream", "Bearer sk-upstream"}, authorization)
}

func TestAPIKeyModelCatalogFailureDoesNotFallback(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		catalogURL string
		wantPath   string
		status     int
	}{
		{name: "default not found", wantPath: "/codex/models", status: http.StatusNotFound},
		{name: "custom not found", catalogURL: "https://provider.example/catalog/custom", wantPath: "/catalog/custom", status: http.StatusNotFound},
		{name: "custom unauthorized", catalogURL: "https://provider.example/catalog/custom", wantPath: "/catalog/custom", status: http.StatusUnauthorized},
		{name: "custom unavailable", catalogURL: "https://provider.example/catalog/custom", wantPath: "/catalog/custom", status: http.StatusServiceUnavailable},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var paths []string
			svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				paths = append(paths, req.URL.Path)
				if req.URL.Path == scenario.wantPath {
					return modelCatalogResponse(scenario.status, `{"error":"catalog unavailable"}`, ""), nil
				}
				return modelCatalogResponse(http.StatusOK, `{"data":[{"id":"fallback-model"}]}`, ""), nil
			}})
			account := newCodexModelsAPIKeyTestAccount("https://provider.example")
			account.Credentials["model_catalog_url"] = scenario.catalogURL
			_, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
			require.Error(t, err)
			require.Equal(t, []string{scenario.wantPath}, paths)
			_, err = svc.FetchOpenAIModelsList(context.Background(), account)
			require.Error(t, err)
			require.Equal(t, []string{scenario.wantPath, scenario.wantPath}, paths)
		})
	}
}

func TestAPIKeyModelCatalogCustomURLOverridesOfficialBaseURL(t *testing.T) {
	const catalog = `{"models":[{"slug":"provider-model","base_instructions":"original provider prompt","context_window":1048576,"input_modalities":["text","image"],"provider_extension":{"enabled":true}}]}`
	var urls []string
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		urls = append(urls, req.URL.String())
		return modelCatalogResponse(http.StatusOK, catalog, `"provider-v1"`), nil
	}})
	account := newCodexModelsAPIKeyTestAccount("https://api.openai.com/v1")
	account.Credentials["model_catalog_url"] = "https://catalog.example/codex/models"
	response, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
	require.NoError(t, err)
	require.Equal(t, []string{"provider-model"}, codexManifestModelSlugs(t, response.Body))
	require.NoError(t, svc.CompleteAPIKeyCodexModelsManifestForClient(response, account))
	require.Equal(t, []string{"provider-model"}, codexManifestModelSlugs(t, response.Body))
	_, models, err := modelCatalogEntries(response.Body, "models")
	require.NoError(t, err)
	var model map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(models[0], &model))
	require.JSONEq(t, `"original provider prompt"`, string(model["base_instructions"]))
	require.JSONEq(t, `1048576`, string(model["context_window"]))
	require.JSONEq(t, `["text","image"]`, string(model["input_modalities"]))
	require.JSONEq(t, `{"enabled":true}`, string(model["provider_extension"]))
	require.Equal(t, []string{"https://catalog.example/codex/models?client_version=0.174.0"}, urls)
}

func TestAPIKeyModelCatalogPreservesNativeProviderCatalogThroughGroup(t *testing.T) {
	ids := []string{"deepseek-v4.1-flash-1017-uncensored", "ergo-1.0-cyber", "glm-5.3-flash-uncensored", "glm-5.3-uncensored", "hy4-uncensored", "kimi-k3.1-pro-uncensored", "qwen4-35b-a3b-uncensored"}
	var original []byte
	if path := os.Getenv("SUB2_CODEX_MODELS_FIXTURE"); path != "" {
		var err error
		original, err = os.ReadFile(path)
		require.NoError(t, err)
	}
	if len(original) == 0 {
		models := make([]json.RawMessage, 0, 9)
		for _, id := range append(append([]string(nil), ids...), "deepseek-v4.1-flash-1017", "kimi-k3.1-pro") {
			models = append(models, json.RawMessage(fmt.Sprintf(`{"slug":%q,"display_name":"Provider model","base_instructions":"  Original provider prompt\n","model_messages":null,"context_window":1048576,"max_context_window":1048576,"default_reasoning_level":"max","supported_reasoning_levels":[{"effort":"none"},{"effort":"max"}],"input_modalities":["text","image"],"unknown":{"precise":9007199254740993,"values":[null,false]}}`, id)))
		}
		var err error
		original, err = json.Marshal(struct {
			Models []json.RawMessage `json:"models"`
		}{Models: models})
		require.NoError(t, err)
	}
	_, repo := groupAPIKeyCatalogTestAccounts(1)
	account := repo.accounts[1]
	account.Credentials["model_catalog_url"] = "https://catalog.example/codex/models?tenant=acme"
	repo.accounts[1] = account
	var paths []string
	var calls atomic.Int32
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		calls.Add(1)
		paths = append(paths, req.URL.String())
		return modelCatalogResponse(http.StatusOK, string(original), `"native-v1"`), nil
	}})
	svc.accountRepo = automaticCatalogIntegrationRepo{repo}
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: ids}}
	response, selected, err := svc.BuildOpenAIGroupModelsCatalog(context.Background(), group, "0.174.0", "", true)
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.EqualValues(t, 1, selected.ID)
	_, before, err := modelCatalogEntries(original, "models")
	require.NoError(t, err)
	_, after, err := modelCatalogEntries(response.Body, "models")
	require.NoError(t, err)
	expected, actual := indexCodexCatalogModels(before), indexCodexCatalogModels(after)
	require.Len(t, actual, len(ids))
	for _, id := range ids {
		var want, got map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(expected[id], &want))
		require.NoError(t, json.Unmarshal(actual[id], &got))
		want["visibility"] = json.RawMessage(`"list"`)
		want["shell_type"] = json.RawMessage(`"unified_exec"`)
		require.Len(t, got, len(want), id)
		for field, value := range want {
			require.JSONEq(t, string(value), string(got[field]), "%s.%s", id, field)
		}
	}
	conditional, _, err := svc.BuildOpenAIGroupModelsCatalog(context.Background(), group, "0.174.0", response.ETag, true)
	require.NoError(t, err)
	require.True(t, conditional.NotModified)
	require.EqualValues(t, 1, calls.Load())
	require.Equal(t, []string{"https://catalog.example/codex/models?client_version=0.174.0&tenant=acme"}, paths)
}

func TestAPIKeyModelCatalogPreservesStandardProviderMetadataThroughGroup(t *testing.T) {
	const original = `{"data":[{"id":"provider-model","display_name":"Provider model","base_instructions":"  Original provider prompt\n","model_messages":null,"context_window":1048576,"max_context_window":1048576,"input_modalities":["text","image"],"provider_extension":{"precise":9007199254740993,"values":[null,false]}}]}`
	_, repo := groupAPIKeyCatalogTestAccounts(1)
	account := repo.accounts[1]
	account.Credentials["model_catalog_url"] = "https://catalog.example/standard/catalog"
	repo.accounts[1] = account
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		return modelCatalogResponse(http.StatusOK, original, `"standard-v1"`), nil
	}})
	svc.accountRepo = automaticCatalogIntegrationRepo{repo}
	group := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"provider-model"}}}
	response, _, err := svc.BuildOpenAIGroupModelsCatalog(context.Background(), group, "0.174.0", "", true)
	require.NoError(t, err)
	_, before, err := modelCatalogEntries([]byte(original), "data")
	require.NoError(t, err)
	_, after, err := modelCatalogEntries(response.Body, "models")
	require.NoError(t, err)
	require.Len(t, after, 1)
	var want, got map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(before[0], &want))
	require.NoError(t, json.Unmarshal(after[0], &got))
	for field, value := range want {
		if field == "id" {
			require.JSONEq(t, string(value), string(got["slug"]))
			continue
		}
		require.JSONEq(t, string(value), string(got[field]), field)
	}
	standard, err := svc.FetchOpenAIModelsList(context.Background(), &account)
	require.NoError(t, err)
	_, entries, err := modelCatalogEntries(standard.Body, "data")
	require.NoError(t, err)
	require.Len(t, entries, 1)
	var standardFields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(entries[0], &standardFields))
	for field, value := range want {
		require.JSONEq(t, string(value), string(standardFields[field]), field)
	}
}

func TestAPIKeyModelCatalogURLChangesIsolateCacheAndETags(t *testing.T) {
	const firstCatalog = `{"models":[{"slug":"custom-model","base_instructions":"first provider prompt"}]}`
	const secondCatalog = `{"models":[{"slug":"custom-model","base_instructions":"second provider prompt"}]}`
	const standardCatalog = `{"data":[{"id":"custom-model","base_instructions":"standard provider prompt"}]}`
	var paths, validators []string
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		validators = append(validators, req.Header.Get("If-None-Match"))
		if req.Header.Get("If-None-Match") == `"shared-tag"` {
			return modelCatalogResponse(http.StatusNotModified, "", `"shared-tag"`), nil
		}
		if req.URL.Path == "/first/catalog" {
			return modelCatalogResponse(http.StatusOK, firstCatalog, `"shared-tag"`), nil
		}
		if req.URL.Path == "/second/catalog" {
			return modelCatalogResponse(http.StatusOK, secondCatalog, `"shared-tag"`), nil
		}
		return modelCatalogResponse(http.StatusOK, standardCatalog, `"shared-tag"`), nil
	}})
	account := newCodexModelsAPIKeyTestAccount("https://provider.example")
	account.Credentials["model_catalog_url"] = "https://provider.example/first/catalog"
	first, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
	require.NoError(t, err)
	require.JSONEq(t, firstCatalog, string(first.upstreamSourceBody))
	account.Credentials["model_catalog_url"] = "https://provider.example/second/catalog"
	second, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
	require.NoError(t, err)
	require.False(t, second.NotModified)
	require.JSONEq(t, secondCatalog, string(second.upstreamSourceBody))
	refreshCtx := context.WithValue(context.Background(), forceOpenAIModelsRefreshContextKey{}, true)
	refreshed, err := svc.FetchCodexModelsManifest(refreshCtx, account, "0.174.0", "")
	require.NoError(t, err)
	require.JSONEq(t, secondCatalog, string(refreshed.upstreamSourceBody))
	account.Credentials["model_catalog_url"] = ""
	standard, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
	require.NoError(t, err)
	require.False(t, standard.NotModified)
	require.JSONEq(t, standardCatalog, string(standard.upstreamSourceBody))
	refreshed, err = svc.FetchCodexModelsManifest(refreshCtx, account, "0.174.0", "")
	require.NoError(t, err)
	require.JSONEq(t, standardCatalog, string(refreshed.upstreamSourceBody))
	account.Credentials["model_catalog_url"] = "https://provider.example/first/catalog"
	restored, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
	require.NoError(t, err)
	require.Equal(t, first.Body, restored.Body)
	account.Credentials["model_catalog_url"] = " "
	restored, err = svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
	require.NoError(t, err)
	require.Equal(t, standard.Body, restored.Body)
	require.Equal(t, []string{"/first/catalog", "/second/catalog", "/second/catalog", "/codex/models", "/codex/models"}, paths)
	require.Equal(t, []string{"", "", `"shared-tag"`, "", `"shared-tag"`}, validators)
}
