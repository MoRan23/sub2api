package service

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestNormalizeCodexModelsETag(t *testing.T) {
	t.Parallel()

	for input, want := range map[string]string{
		`W/"abc"`:   "abc",
		`w/"abc"`:   "abc",
		`"abc"`:     "abc",
		`abc`:       "abc",
		` W/"abc" `: "abc",
		``:          "",
	} {
		require.Equal(t, want, normalizeCodexModelsETag(input), input)
	}
}

func TestCodexModelsETagRegistryLookupAndExpiry(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	registry := newCodexModelsETagRegistry(16, time.Hour)
	registry.record(7, []string{`W/"upstream-a"`, `"upstream-b"`}, `W/"served"`, now)

	served, ok := registry.lookup(7, `"upstream-a"`, now)
	require.True(t, ok)
	require.Equal(t, `W/"served"`, served)
	served, ok = registry.lookup(7, `W/"upstream-b"`, now)
	require.True(t, ok)
	require.Equal(t, `W/"served"`, served)

	_, ok = registry.lookup(8, `"upstream-a"`, now)
	require.False(t, ok, "mappings are group-scoped")
	_, ok = registry.lookup(7, `"upstream-a"`, now.Add(2*time.Hour))
	require.False(t, ok, "expired mappings are not used")
}

func TestCodexModelsETagRegistryIgnoresIncompleteRecords(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	registry := newCodexModelsETagRegistry(16, time.Hour)
	registry.record(0, []string{`"upstream"`}, `"served"`, now)
	registry.record(1, nil, `"served"`, now)
	registry.record(1, []string{`"upstream"`}, "", now)
	require.Empty(t, registry.entries)
}

func TestCodexModelsETagRegistryEvictsOldestBeyondCapacity(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	registry := newCodexModelsETagRegistry(2, time.Hour)
	registry.record(1, []string{`"a"`}, `"served-a"`, now)
	registry.record(1, []string{`"b"`}, `"served-b"`, now.Add(time.Second))
	registry.record(1, []string{`"c"`}, `"served-c"`, now.Add(2*time.Second))

	require.Len(t, registry.entries, 2)
	_, ok := registry.lookup(1, `"a"`, now.Add(2*time.Second))
	require.False(t, ok)
	_, ok = registry.lookup(1, `"c"`, now.Add(2*time.Second))
	require.True(t, ok)
}

func TestRewriteCodexResponseMetadataModelsETag(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	const groupID int64 = 9
	registry := newCodexModelsETagRegistry(16, time.Hour)
	registry.record(groupID, []string{`W/"upstream-catalog"`}, `W/"gateway-manifest"`, now)
	registry.record(groupID, []string{`W/"verbatim"`}, `W/"verbatim"`, now)

	t.Run("translates known upstream ETag", func(t *testing.T) {
		message := []byte(`{"type":"codex.response.metadata","headers":{"x-models-etag":"W/\"upstream-catalog\"","x-other":"kept"}}`)
		out := rewriteCodexResponseMetadataModelsETagWith(registry, groupID, message, now)
		require.Equal(t, `W/"gateway-manifest"`, gjson.GetBytes(out, "headers.x-models-etag").String())
		require.Equal(t, "kept", gjson.GetBytes(out, "headers.x-other").String())
	})

	t.Run("keeps an ETag that already matches", func(t *testing.T) {
		message := []byte(`{"type":"codex.response.metadata","headers":{"x-models-etag":"W/\"verbatim\""}}`)
		out := rewriteCodexResponseMetadataModelsETagWith(registry, groupID, message, now)
		require.Equal(t, message, out)
	})

	t.Run("removes an unknown ETag", func(t *testing.T) {
		message := []byte(`{"type":"codex.response.metadata","headers":{"x-models-etag":"W/\"unknown\"","x-other":"kept"}}`)
		out := rewriteCodexResponseMetadataModelsETagWith(registry, groupID, message, now)
		require.False(t, gjson.GetBytes(out, "headers.x-models-etag").Exists())
		require.Equal(t, "kept", gjson.GetBytes(out, "headers.x-other").String())
	})

	t.Run("removes the ETag for another group", func(t *testing.T) {
		message := []byte(`{"type":"codex.response.metadata","headers":{"x-models-etag":"W/\"upstream-catalog\""}}`)
		out := rewriteCodexResponseMetadataModelsETagWith(registry, groupID+1, message, now)
		require.False(t, gjson.GetBytes(out, "headers.x-models-etag").Exists())
	})

	t.Run("matches the header name case-insensitively", func(t *testing.T) {
		message := []byte(`{"type":"codex.response.metadata","headers":{"X-Models-ETag":"W/\"upstream-catalog\""}}`)
		out := rewriteCodexResponseMetadataModelsETagWith(registry, groupID, message, now)
		require.Equal(t, `W/"gateway-manifest"`, gjson.GetBytes(out, "headers.X-Models-ETag").String())
	})

	t.Run("handles array header values", func(t *testing.T) {
		message := []byte(`{"type":"codex.response.metadata","headers":{"x-models-etag":["W/\"upstream-catalog\""]}}`)
		out := rewriteCodexResponseMetadataModelsETagWith(registry, groupID, message, now)
		require.Equal(t, `W/"gateway-manifest"`, gjson.GetBytes(out, "headers.x-models-etag").String())
	})

	t.Run("leaves other messages untouched", func(t *testing.T) {
		for _, message := range [][]byte{
			[]byte(`{"type":"response.output_text.delta","delta":"codex.response.metadata"}`),
			[]byte(`{"type":"codex.response.metadata"}`),
			[]byte(`{"type":"codex.response.metadata","headers":"x-models-etag"}`),
			[]byte(`{"type":"codex.response.metadata","headers":{"x-other":"value"}}`),
			[]byte(`not json`),
		} {
			require.Equal(t, message, rewriteCodexResponseMetadataModelsETagWith(registry, groupID, message, now), string(message))
		}
	})
}

func TestRecordCodexModelsManifestETagUsesEveryUpstreamSource(t *testing.T) {
	t.Parallel()

	const groupID int64 = 77_001
	svc := &OpenAIGatewayService{}
	merged := &OpenAIModelsResponse{
		Body:        []byte(`{"models":[]}`),
		ETag:        `W/"merged"`,
		sourceETags: []string{`W/"account-1"`, `W/"account-2"`},
	}
	svc.RecordCodexModelsManifestETag(groupID, merged)

	now := time.Now()
	for _, upstream := range []string{`W/"account-1"`, `W/"account-2"`} {
		served, ok := codexModelsETags.lookup(groupID, upstream, now)
		require.True(t, ok, upstream)
		require.Equal(t, `W/"merged"`, served)
	}

	single := &OpenAIModelsResponse{ETag: `W/"single"`, upstreamETag: `W/"single"`}
	svc.RecordCodexModelsManifestETag(groupID, single)
	served, ok := codexModelsETags.lookup(groupID, `W/"single"`, now)
	require.True(t, ok)
	require.Equal(t, `W/"single"`, served)

	local := &OpenAIModelsResponse{ETag: `W/"local-only"`}
	require.Empty(t, local.upstreamCatalogETags())
}

func TestCodexModelsETagRegistryTTLIsShort(t *testing.T) {
	t.Parallel()

	require.Equal(t, 10*time.Minute, codexModelsETagRegistryTTL)

	now := time.Unix(1_800_000_000, 0)
	registry := newCodexModelsETagRegistry(16, codexModelsETagRegistryTTL)
	registry.record(7, []string{`"u"`}, `"served"`, now)
	_, ok := registry.lookup(7, `"u"`, now.Add(9*time.Minute))
	require.True(t, ok)
	_, ok = registry.lookup(7, `"u"`, now.Add(11*time.Minute))
	require.False(t, ok, "mappings past the TTL must not be used")
}

func TestCodexModelsETagRegistryClearGroup(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_800_000_000, 0)
	registry := newCodexModelsETagRegistry(16, time.Hour)
	registry.record(7, []string{`"a"`, `"b"`}, `"served-7"`, now)
	registry.record(8, []string{`"a"`}, `"served-8"`, now)
	registry.clearGroup(7)
	registry.clearGroup(0)
	(*codexModelsETagRegistry)(nil).clearGroup(7)

	_, ok := registry.lookup(7, `"a"`, now)
	require.False(t, ok)
	_, ok = registry.lookup(7, `"b"`, now)
	require.False(t, ok)
	served, ok := registry.lookup(8, `"a"`, now)
	require.True(t, ok)
	require.Equal(t, `"served-8"`, served)
}

func TestRecordCodexModelsManifestETagWithoutUpstreamClearsGroup(t *testing.T) {
	t.Parallel()

	const groupID int64 = 77_002
	svc := &OpenAIGatewayService{}
	svc.RecordCodexModelsManifestETag(groupID, &OpenAIModelsResponse{ETag: `W/"scheduled"`, upstreamETag: `W/"up"`})
	_, ok := codexModelsETags.lookup(groupID, `W/"up"`, time.Now())
	require.True(t, ok)

	// Group switched to the configuration branch: no upstream ETag.
	svc.RecordCodexModelsManifestETag(groupID, &OpenAIModelsResponse{ETag: `W/"configured"`})
	_, ok = codexModelsETags.lookup(groupID, `W/"up"`, time.Now())
	require.False(t, ok, "stale mapping must be dropped")
}

func TestCodexModelsETagClientScopeIsolation(t *testing.T) {
	group := &Group{ID: 77003, Platform: PlatformOpenAI}
	account := &Account{ID: 3, OpenAIOAuthAuthorizationGeneration: "generation-1"}
	contextFor := func(keyID int64, os, version string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/models?client_version="+version, nil)
		c.Request = c.Request.WithContext(ContextWithOpenAIRequestOS(c.Request.Context(), OpenAIRequestOS{Family: os, Captured: true}))
		c.Set("api_key", &APIKey{ID: keyID, Group: group})
		return c
	}
	windows := contextFor(1, "windows", "0.173.0")
	linux := contextFor(1, "linux", "0.173.0")
	svc := &OpenAIGatewayService{}
	manifest := &OpenAIModelsResponse{ETag: `W/"windows"`, sourceScopes: []codexModelsETagSource{{ETag: `"same-upstream"`, Identity: codexModelsETagSourceIdentity(account)}}}
	svc.RecordCodexModelsManifestETagForClient(windows, group, manifest)
	manifest.ETag = `W/"linux"`
	svc.RecordCodexModelsManifestETagForClient(linux, group, manifest)
	message := []byte(`{"type":"codex.response.metadata","headers":{"x-models-etag":"same-upstream","other":"kept"}}`)
	require.Equal(t, `W/"windows"`, gjson.GetBytes(rewriteCodexResponseMetadataModelsETagForClient(windows, account, message), "headers.x-models-etag").String())
	require.Equal(t, `W/"linux"`, gjson.GetBytes(rewriteCodexResponseMetadataModelsETagForClient(linux, account, message), "headers.x-models-etag").String())
	for _, c := range []*gin.Context{contextFor(2, "windows", "0.173.0"), contextFor(1, "windows", "0.174.0")} {
		require.False(t, gjson.GetBytes(rewriteCodexResponseMetadataModelsETagForClient(c, account, message), "headers.x-models-etag").Exists())
	}
	renewed := *account
	renewed.OpenAIOAuthAuthorizationGeneration = "generation-2"
	require.False(t, gjson.GetBytes(rewriteCodexResponseMetadataModelsETagForClient(windows, &renewed, message), "headers.x-models-etag").Exists())
	svc.RecordCodexModelsManifestETagForClient(windows, group, &OpenAIModelsResponse{ETag: `"local"`})
	require.False(t, gjson.GetBytes(rewriteCodexResponseMetadataModelsETagForClient(windows, account, message), "headers.x-models-etag").Exists())
	require.Equal(t, `W/"linux"`, gjson.GetBytes(rewriteCodexResponseMetadataModelsETagForClient(linux, account, message), "headers.x-models-etag").String())
}

func TestCodexModelsNotModifiedPreservesSourceScopes(t *testing.T) {
	manifest := &OpenAIModelsResponse{ETag: `W/"served"`, Body: []byte(`{"models":[]}`), upstreamETag: `"source"`, sourceScopes: []codexModelsETagSource{{ETag: `"source"`, Identity: "authorization"}}}
	response := openAIModelsResponseForClient(manifest, manifest.ETag)
	require.True(t, response.NotModified)
	require.Empty(t, response.Body)
	require.Equal(t, manifest.sourceScopes, response.sourceScopes)
	require.Equal(t, manifest.upstreamCatalogETags(), response.upstreamCatalogETags())
	require.NotEmpty(t, manifest.Body)
}

func TestCodexModelsETagMissingRequestDoesNotUseUnscopedMapping(t *testing.T) {
	group := &Group{ID: 77004, Platform: PlatformOpenAI}
	svc := &OpenAIGatewayService{}
	svc.RecordCodexModelsManifestETag(group.ID, &OpenAIModelsResponse{ETag: `"legacy"`, upstreamETag: `"source"`})
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Set("api_key", &APIKey{ID: 1, Group: group})
	message := []byte(`{"type":"codex.response.metadata","headers":{"x-models-etag":"source","other":"kept"}}`)
	for _, ctx := range []*gin.Context{nil, c} {
		svc.RecordCodexModelsManifestETagForClient(ctx, group, &OpenAIModelsResponse{ETag: `"local"`})
		result := rewriteCodexResponseMetadataModelsETagForClient(ctx, nil, message)
		require.False(t, gjson.GetBytes(result, "headers.x-models-etag").Exists())
		require.Equal(t, "kept", gjson.GetBytes(result, "headers.other").String())
	}
}
