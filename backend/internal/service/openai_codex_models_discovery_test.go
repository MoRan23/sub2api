package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func codexDiscoveryResponse(status int, body, etag string) *http.Response {
	header := make(http.Header)
	if etag != "" {
		header.Set("ETag", etag)
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func TestNativeAPIKeyCodexModelsURL(t *testing.T) {
	for _, scenario := range []struct {
		input string
		want  string
	}{
		{input: "https://provider.example/models", want: "https://provider.example/codex/models"},
		{input: "https://provider.example/v1/models?client_version=0.174.0", want: "https://provider.example/codex/models?client_version=0.174.0"},
		{input: "https://provider.example/tenant/v1/models?tenant=acme&client_version=0.174.0", want: "https://provider.example/tenant/codex/models?tenant=acme&client_version=0.174.0"},
		{input: "https://provider.example/tenant/v2beta/models", want: "https://provider.example/tenant/codex/models"},
		{input: "https://provider.example/codex/models", want: ""},
		{input: "https://provider.example/tenant/codex/models?tenant=acme", want: ""},
		{input: "https://provider.example/tenant/codex/v1/models?tenant=acme", want: "https://provider.example/tenant/codex/models?tenant=acme"},
	} {
		t.Run(scenario.input, func(t *testing.T) {
			parsed, err := url.Parse(scenario.input)
			require.NoError(t, err)
			require.Equal(t, scenario.want, nativeAPIKeyCodexModelsURL(parsed))
			require.Equal(t, scenario.input, parsed.String(), "input URL must remain immutable")
		})
	}
}

func TestCodexDiscoveryPreservesNativeProviderCatalogThroughGroup(t *testing.T) {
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
	var nativeCalls, standardCalls atomic.Int32
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		if req.URL.Path == "/codex/models" {
			nativeCalls.Add(1)
			return codexDiscoveryResponse(http.StatusOK, string(original), `"native-v1"`), nil
		}
		standardCalls.Add(1)
		return codexDiscoveryResponse(http.StatusOK, `{"data":[{"id":"kimi-k3.1-pro-uncensored","context_length":1048576}]}`, `"standard-v1"`), nil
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
	require.EqualValues(t, 1, nativeCalls.Load())
	require.Zero(t, standardCalls.Load())
}

func TestCodexDiscoveryUnavailableNativeFallsBackAndCaches(t *testing.T) {
	for _, scenario := range []struct {
		name   string
		status int
		body   string
		err    error
	}{
		{name: "not found", status: http.StatusNotFound, body: `{"error":"not supported"}`},
		{name: "method not allowed", status: http.StatusMethodNotAllowed, body: `{"error":"not supported"}`},
		{name: "unauthorized", status: http.StatusUnauthorized, body: `{"error":"not supported"}`},
		{name: "forbidden", status: http.StatusForbidden, body: `{"error":"not supported"}`},
		{name: "rate limited", status: http.StatusTooManyRequests, body: `{"error":"rate limited"}`},
		{name: "server error", status: http.StatusInternalServerError, body: `{"error":"server error"}`},
		{name: "connection error", err: errors.New("connection refused")},
		{name: "unsolicited not modified", status: http.StatusNotModified},
		{name: "standard list at native path", status: http.StatusOK, body: `{"data":[{"id":"custom-model"}]}`},
		{name: "html at native path", status: http.StatusOK, body: "<html>provider home</html>"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var nativeCalls, standardCalls atomic.Int32
			svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				if req.URL.Path == "/codex/models" {
					nativeCalls.Add(1)
					if scenario.err != nil {
						return nil, scenario.err
					}
					return codexDiscoveryResponse(scenario.status, scenario.body, ""), nil
				}
				standardCalls.Add(1)
				return codexDiscoveryResponse(http.StatusOK, `{"data":[{"id":"custom-model","context_window":1234567}]}`, `"standard-v1"`), nil
			}})
			account := newCodexModelsAPIKeyTestAccount("https://provider.example/v1")
			first, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
			if err != nil {
				t.Fatal(err)
			}
			require.Equal(t, []string{"custom-model"}, codexManifestModelSlugs(t, first.Body))
			second, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", first.ETag)
			require.NoError(t, err)
			require.True(t, second.NotModified)
			require.EqualValues(t, 1, nativeCalls.Load())
			require.EqualValues(t, 1, standardCalls.Load())
		})
	}
}

func TestCodexDiscoveryETagsStayWithTheirEndpoint(t *testing.T) {
	var phase, nativeCalls, standardCalls atomic.Int32
	var nativeValidators, standardValidators []string
	const native = `{"models":[{"slug":"custom-model","base_instructions":"native prompt","context_window":1048576}]}`
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		if req.URL.Path == "/codex/models" {
			nativeCalls.Add(1)
			nativeValidators = append(nativeValidators, req.Header.Get("If-None-Match"))
			if phase.Load() == 0 || phase.Load() == 3 {
				return codexDiscoveryResponse(http.StatusNotFound, `{"error":"not supported"}`, ""), nil
			}
			if req.Header.Get("If-None-Match") == `"shared-tag"` {
				return codexDiscoveryResponse(http.StatusNotModified, "", `"shared-tag"`), nil
			}
			return codexDiscoveryResponse(http.StatusOK, native, `"shared-tag"`), nil
		}
		standardCalls.Add(1)
		standardValidators = append(standardValidators, req.Header.Get("If-None-Match"))
		if req.Header.Get("If-None-Match") == `"shared-tag"` {
			return codexDiscoveryResponse(http.StatusNotModified, "", `"shared-tag"`), nil
		}
		return codexDiscoveryResponse(http.StatusOK, `{"data":[{"id":"custom-model"}]}`, `"shared-tag"`), nil
	}})
	account := newCodexModelsAPIKeyTestAccount("https://provider.example")
	first, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
	require.NoError(t, err)
	require.True(t, first.convertedFromOpenAIModelList)
	refreshCtx := context.WithValue(context.Background(), forceOpenAIModelsRefreshContextKey{}, true)
	fallbackRevalidated, err := svc.FetchCodexModelsManifest(refreshCtx, account, "0.174.0", "")
	require.NoError(t, err)
	require.Equal(t, first.Body, fallbackRevalidated.Body)
	phase.Store(1)
	upgraded, err := svc.FetchCodexModelsManifest(refreshCtx, account, "0.174.0", first.ETag)
	require.NoError(t, err)
	require.False(t, upgraded.NotModified)
	require.JSONEq(t, native, string(upgraded.upstreamSourceBody))
	phase.Store(2)
	revalidated, err := svc.FetchCodexModelsManifest(refreshCtx, account, "0.174.0", "")
	require.NoError(t, err)
	require.JSONEq(t, native, string(revalidated.upstreamSourceBody))
	phase.Store(3)
	fallback, err := svc.FetchCodexModelsManifest(refreshCtx, account, "0.174.0", "")
	require.NoError(t, err)
	require.True(t, fallback.convertedFromOpenAIModelList)
	require.Equal(t, []string{"", "", "", `"shared-tag"`, `"shared-tag"`}, nativeValidators)
	require.Equal(t, []string{"", `"shared-tag"`, ""}, standardValidators)
	require.EqualValues(t, 5, nativeCalls.Load())
	require.EqualValues(t, 3, standardCalls.Load())
}

func TestCodexDiscoveryInitialTimeoutLeavesBudgetForStandardEndpoint(t *testing.T) {
	var nativeCalls, standardCalls atomic.Int32
	var probeBudget time.Duration
	var standardContextErr error
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		if req.URL.Path == "/codex/models" {
			nativeCalls.Add(1)
			deadline, ok := req.Context().Deadline()
			if !ok {
				return nil, fmt.Errorf("native probe has no deadline")
			}
			probeBudget = time.Until(deadline)
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
		standardCalls.Add(1)
		standardContextErr = req.Context().Err()
		return codexDiscoveryResponse(http.StatusOK, `{"data":[{"id":"custom-model"}]}`, ""), nil
	}})
	account := newCodexModelsAPIKeyTestAccount("https://provider.example")
	response, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
	require.NoError(t, err)
	require.True(t, response.convertedFromOpenAIModelList)
	require.Positive(t, probeBudget)
	require.LessOrEqual(t, probeBudget, 2*time.Second)
	require.NoError(t, standardContextErr)
	require.EqualValues(t, 1, nativeCalls.Load())
	require.EqualValues(t, 1, standardCalls.Load())
}

func TestCodexDiscoveryUnsolicitedNotModifiedCannotRenewAnotherSource(t *testing.T) {
	for _, nativeFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("native initially %t", nativeFirst), func(t *testing.T) {
			var refreshing atomic.Bool
			var nativeValidators, standardValidators []string
			const native = `{"models":[{"slug":"custom-model","base_instructions":"native prompt"}]}`
			const standard = `{"data":[{"id":"custom-model","provider_revision":1}]}`
			const refreshedStandard = `{"data":[{"id":"custom-model","provider_revision":2}]}`
			svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				if req.URL.Path == "/codex/models" {
					nativeValidators = append(nativeValidators, req.Header.Get("If-None-Match"))
					if nativeFirst && !refreshing.Load() {
						return codexDiscoveryResponse(http.StatusOK, native, `"same-tag"`), nil
					}
					if !nativeFirst && refreshing.Load() {
						return codexDiscoveryResponse(http.StatusNotModified, "", `"same-tag"`), nil
					}
					return codexDiscoveryResponse(http.StatusNotFound, `{"error":"not supported"}`, ""), nil
				}
				standardValidators = append(standardValidators, req.Header.Get("If-None-Match"))
				if nativeFirst {
					return codexDiscoveryResponse(http.StatusNotModified, "", `"same-tag"`), nil
				}
				if refreshing.Load() {
					return codexDiscoveryResponse(http.StatusOK, refreshedStandard, `"same-tag"`), nil
				}
				return codexDiscoveryResponse(http.StatusOK, standard, `"same-tag"`), nil
			}})
			account := newCodexModelsAPIKeyTestAccount("https://provider.example")
			first, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
			require.NoError(t, err)
			refreshing.Store(true)
			refreshCtx := context.WithValue(context.Background(), forceOpenAIModelsRefreshContextKey{}, true)
			refreshed, err := svc.FetchCodexModelsManifest(refreshCtx, account, "0.174.0", "")
			if nativeFirst {
				require.Error(t, err)
				cached, fetchErr := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
				require.NoError(t, fetchErr)
				require.Equal(t, first.Body, cached.Body)
				require.Equal(t, first.observedAt, cached.observedAt, "unsolicited standard 304 cannot renew native metadata")
				require.Equal(t, []string{"", `"same-tag"`}, nativeValidators)
				require.Equal(t, []string{""}, standardValidators)
				return
			}
			require.NoError(t, err)
			require.JSONEq(t, refreshedStandard, string(refreshed.upstreamSourceBody))
			require.Equal(t, []string{"", ""}, nativeValidators)
			require.Equal(t, []string{"", `"same-tag"`}, standardValidators)
		})
	}
}

func TestCodexDiscoveryNativeFailureDoesNotReplaceCachedMetadata(t *testing.T) {
	var failing atomic.Bool
	var standardCalls atomic.Int32
	const native = `{"models":[{"slug":"custom-model","base_instructions":"native prompt","context_window":1048576}]}`
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		if req.URL.Path != "/codex/models" {
			standardCalls.Add(1)
			return codexDiscoveryResponse(http.StatusOK, `{"data":[{"id":"custom-model"}]}`, `"standard"`), nil
		}
		if failing.Load() {
			return codexDiscoveryResponse(http.StatusServiceUnavailable, `{"error":"temporarily unavailable"}`, ""), nil
		}
		return codexDiscoveryResponse(http.StatusOK, native, `"native"`), nil
	}})
	account := newCodexModelsAPIKeyTestAccount("https://provider.example")
	first, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
	require.NoError(t, err)
	failing.Store(true)
	refreshCtx := context.WithValue(context.Background(), forceOpenAIModelsRefreshContextKey{}, true)
	_, err = svc.FetchCodexModelsManifest(refreshCtx, account, "0.174.0", "")
	require.Error(t, err)
	cached, err := svc.FetchCodexModelsManifest(context.Background(), account, "0.174.0", "")
	require.NoError(t, err)
	require.Equal(t, first.Body, cached.Body)
	require.JSONEq(t, native, string(cached.upstreamSourceBody))
	require.Zero(t, standardCalls.Load())
}

func TestCodexDiscoveryOfficialAPIKeepsStandardEndpoint(t *testing.T) {
	var paths []string
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
		paths = append(paths, req.URL.Path)
		return codexDiscoveryResponse(http.StatusOK, `{"data":[{"id":"gpt-6.2-sol"}]}`, ""), nil
	}})
	_, err := svc.FetchCodexModelsManifest(context.Background(), newCodexModelsAPIKeyTestAccount("https://api.openai.com/v1"), "0.174.0", "")
	require.NoError(t, err)
	require.Equal(t, []string{"/v1/models"}, paths)
}
